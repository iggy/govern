package mesh

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	manet "github.com/multiformats/go-multiaddr/net"
	"github.com/rs/zerolog"
)

const (
	// membersProtocol exchanges full membership tables when two nodes
	// connect (anti-entropy). The table is tiny at the fleet sizes govern
	// targets, so there's no point being clever.
	membersProtocol protocol.ID = "/govern/members/2.0.0"

	heartbeatInterval   = 30 * time.Second
	antiEntropyInterval = 5 * time.Minute
	saveInterval        = 30 * time.Second
	// memberAddrTTL is how long member addresses stay in the peerstore. Each
	// heartbeat refreshes them, so stale addresses age out on their own.
	memberAddrTTL = time.Hour
	// maxSyncMessage bounds what a peer can make us read during a sync.
	maxSyncMessage = 4 << 20
)

// syncMessage is one side of a members-protocol exchange. Auth records are
// merged before member records, so a record of a just-admitted member isn't
// dropped for arriving first.
type syncMessage struct {
	Cluster string                `json:"cluster"`
	Auth    []*SignedAuthRecord   `json:"auth,omitempty"`
	Records []*SignedMemberRecord `json:"records,omitempty"`
	Error   string                `json:"error,omitempty"`
}

// membership keeps the local Table in sync with the rest of the mesh: it
// publishes our own record, gossips heartbeats, exchanges full tables on every
// new connection, and persists the table.
type membership struct {
	cluster  string
	hostname string
	host     *Host
	table    *Table
	auth     *AuthStore
	topic    *pubsub.Topic
	sub      *pubsub.Subscription
	// authTopic carries auth records (admissions, revocations, operator
	// changes) as soon as an operator issues them.
	authTopic *pubsub.Topic
	authSub   *pubsub.Subscription
	logger    zerolog.Logger
	// republish asks the heartbeat loop to publish a new self-record now,
	// e.g. because our addresses changed.
	republish chan struct{}
	// fqdn is looked up once in the background at start (DNS can be slow)
	// and goes into every self-record after that.
	fqdn atomic.Value // string
}

func topicName(cluster string) string     { return "govern/" + cluster + "/members/v1" }
func authTopicName(cluster string) string { return "govern/" + cluster + "/auth/v1" }

func newMembership(h *Host, ps *pubsub.PubSub, table *Table, auth *AuthStore, cluster string, logger zerolog.Logger) (*membership, error) {
	hostname, _ := os.Hostname()
	m := &membership{
		cluster:   cluster,
		hostname:  hostname,
		host:      h,
		table:     table,
		auth:      auth,
		logger:    logger.With().Str("component", "mesh-members").Logger(),
		republish: make(chan struct{}, 1),
	}

	// Drop forged or foreign records before GossipSub forwards them.
	err := ps.RegisterTopicValidator(topicName(cluster),
		func(_ context.Context, _ peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
			var s SignedMemberRecord
			if err := json.Unmarshal(msg.Data, &s); err != nil {
				return pubsub.ValidationReject
			}
			rec, err := s.Open(cluster)
			if err != nil {
				return pubsub.ValidationReject
			}
			if pid, err := peer.Decode(rec.PeerID); err != nil || !auth.Admitted(pid) {
				// may just be ahead of its admission; the next sync
				// carries both in the right order
				return pubsub.ValidationIgnore
			}
			return pubsub.ValidationAccept
		})
	if err != nil {
		return nil, fmt.Errorf("register member topic validator: %w", err)
	}
	err = ps.RegisterTopicValidator(authTopicName(cluster),
		func(_ context.Context, _ peer.ID, msg *pubsub.Message) pubsub.ValidationResult {
			var s SignedAuthRecord
			if err := json.Unmarshal(msg.Data, &s); err != nil {
				return pubsub.ValidationReject
			}
			rec, err := s.Open(cluster)
			if err != nil {
				return pubsub.ValidationReject
			}
			if !auth.Acceptable(rec) {
				return pubsub.ValidationIgnore
			}
			return pubsub.ValidationAccept
		})
	if err != nil {
		return nil, fmt.Errorf("register auth topic validator: %w", err)
	}
	if m.authTopic, err = ps.Join(authTopicName(cluster)); err != nil {
		return nil, fmt.Errorf("join auth topic: %w", err)
	}
	if m.authSub, err = m.authTopic.Subscribe(); err != nil {
		return nil, fmt.Errorf("subscribe to auth topic: %w", err)
	}
	if m.topic, err = ps.Join(topicName(cluster)); err != nil {
		return nil, fmt.Errorf("join member topic: %w", err)
	}
	if m.sub, err = m.topic.Subscribe(); err != nil {
		return nil, fmt.Errorf("subscribe to member topic: %w", err)
	}

	h.Host().SetStreamHandler(membersProtocol, m.handleSync)
	h.SetRelayCandidates(m.publicMembers)
	return m, nil
}

// start publishes our record and runs the membership loops until ctx ends.
func (m *membership) start(ctx context.Context) error {
	for _, ms := range m.table.Members() {
		m.learnAddrs(ms.Record)
	}
	if err := m.publishSelf(ctx); err != nil {
		return err
	}

	go func() {
		if f := lookupFQDN(ctx, m.hostname); f != "" {
			m.fqdn.Store(f)
			m.requestRepublish()
		}
	}()
	go m.consumeGossip(ctx)
	go m.consumeAuthGossip(ctx)
	go m.heartbeatLoop(ctx)
	go m.watchConnections(ctx)
	go m.saveLoop(ctx)
	go m.host.Maintain(ctx, m.memberAddrInfos)
	return nil
}

func (m *membership) stop() {
	m.sub.Cancel()
	_ = m.topic.Close()
	m.authSub.Cancel()
	_ = m.authTopic.Close()
	if err := m.table.Save(); err != nil {
		m.logger.Warn().Err(err).Msg("failed to save member table")
	}
}

// selfRecord builds and signs a fresh record describing this node.
func (m *membership) selfRecord() (*SignedMemberRecord, error) {
	now := time.Now().UTC()
	fqdn, _ := m.fqdn.Load().(string)
	rec := MemberRecord{
		PeerID:    m.host.ID().String(),
		Cluster:   m.cluster,
		Hostname:  m.hostname,
		Addrs:     multiaddrsToStrings(m.host.Addrs()),
		Facts:     localFactSummary(fqdn),
		Version:   Version,
		Seq:       m.table.NextSelfSeq(now),
		Timestamp: now,
	}
	return SignMemberRecord(rec, m.host.Key())
}

func (m *membership) publishSelf(ctx context.Context) error {
	s, err := m.selfRecord()
	if err != nil {
		return err
	}
	if err := m.table.SetSelf(s); err != nil {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// Publishing with no peers yet is fine; the next connection's sync
	// carries the record anyway.
	if err := m.topic.Publish(ctx, data); err != nil && ctx.Err() == nil {
		return fmt.Errorf("publish member record: %w", err)
	}
	return nil
}

func (m *membership) heartbeatLoop(ctx context.Context) {
	addrSub, err := m.host.Host().EventBus().Subscribe(new(event.EvtLocalAddressesUpdated))
	var addrCh <-chan interface{}
	if err == nil {
		defer addrSub.Close()
		addrCh = addrSub.Out()
	}
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-addrCh:
		case <-m.republish:
		}
		if err := m.publishSelf(ctx); err != nil && ctx.Err() == nil {
			m.logger.Warn().Err(err).Msg("failed to publish member record")
		}
	}
}

func (m *membership) consumeGossip(ctx context.Context) {
	for {
		msg, err := m.sub.Next(ctx)
		if err != nil {
			return
		}
		if msg.ReceivedFrom == m.host.ID() {
			continue
		}
		var s SignedMemberRecord
		if err := json.Unmarshal(msg.Data, &s); err != nil {
			continue
		}
		_ = m.merge(&s)
	}
}

func (m *membership) consumeAuthGossip(ctx context.Context) {
	for {
		msg, err := m.authSub.Next(ctx)
		if err != nil {
			return
		}
		if msg.ReceivedFrom == m.host.ID() {
			continue
		}
		var s SignedAuthRecord
		if err := json.Unmarshal(msg.Data, &s); err != nil {
			continue
		}
		m.mergeAuth([]*SignedAuthRecord{&s})
	}
}

// mergeAuth stores auth records and returns the ones that were new.
func (m *membership) mergeAuth(records []*SignedAuthRecord) []*SignedAuthRecord {
	added, err := m.auth.Merge(records)
	if err != nil {
		m.logger.Warn().Err(err).Msg("failed to save auth records")
	}
	return added
}

// PublishAuth stores auth records and gossips the new ones. It is how a
// locally issued admission or revocation enters the mesh.
func (m *membership) PublishAuth(ctx context.Context, records []*SignedAuthRecord) []*SignedAuthRecord {
	added := m.mergeAuth(records)
	m.gossipAuth(ctx, added)
	return added
}

func (m *membership) gossipAuth(ctx context.Context, records []*SignedAuthRecord) {
	for _, r := range records {
		if data, err := json.Marshal(r); err == nil {
			_ = m.authTopic.Publish(ctx, data)
		}
	}
}

// merge adds a record to the table and reacts to what changed. It reports
// whether the table changed.
func (m *membership) merge(s *SignedMemberRecord) bool {
	rec, changed, err := m.table.Merge(s)
	if err != nil {
		m.logger.Debug().Err(err).Msg("rejected member record")
		return false
	}
	if rec.PeerID == m.host.ID().String() {
		// a stale copy of our own record outranks the current one: issue
		// a newer one so peers stop believing the old addresses
		if rec.Seq >= m.currentSelfSeq() {
			m.requestRepublish()
		}
		return false
	}
	pid, _ := peer.Decode(rec.PeerID)
	m.table.Touch(pid, time.Now())
	if changed {
		m.learnAddrs(rec)
		m.logger.Debug().Str("peer", rec.PeerID).Str("hostname", rec.Hostname).Msg("member record updated")
	}
	return changed
}

func (m *membership) currentSelfSeq() uint64 {
	if ms, ok := m.table.Get(m.host.ID()); ok {
		return ms.Record.Seq
	}
	return 0
}

func (m *membership) requestRepublish() {
	select {
	case m.republish <- struct{}{}:
	default:
	}
}

// learnAddrs puts a member's advertised addresses in the peerstore so streams
// and dials can reach it.
func (m *membership) learnAddrs(rec MemberRecord) {
	pid, err := peer.Decode(rec.PeerID)
	if err != nil || pid == m.host.ID() {
		return
	}
	m.host.Host().Peerstore().AddAddrs(pid, stringsToMultiaddrs(rec.Addrs), memberAddrTTL)
}

// watchConnections syncs tables with every peer we become connected to, and
// periodically with a connected member as a safety net.
func (m *membership) watchConnections(ctx context.Context) {
	sub, err := m.host.Host().EventBus().Subscribe(new(event.EvtPeerConnectednessChanged))
	if err != nil {
		m.logger.Error().Err(err).Msg("cannot watch connections; membership sync limited to gossip")
		return
	}
	defer sub.Close()
	ticker := time.NewTicker(antiEntropyInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-sub.Out():
			if !ok {
				return
			}
			e := ev.(event.EvtPeerConnectednessChanged)
			switch e.Connectedness {
			case network.Connected, network.Limited:
				go m.syncWith(ctx, e.Peer)
			}
		case <-ticker.C:
			for _, p := range m.host.Host().Network().Peers() {
				if _, ok := m.table.Get(p); ok {
					go m.syncWith(ctx, p)
					break
				}
			}
		}
	}
}

// syncWith exchanges full tables with p.
func (m *membership) syncWith(ctx context.Context, p peer.ID) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s, err := m.host.Host().NewStream(network.WithAllowLimitedConn(ctx, "govern-members"), p, membersProtocol)
	if err != nil {
		// not every peer speaks govern (e.g. a stray mDNS responder)
		m.logger.Debug().Err(err).Str("peer", p.String()).Msg("member sync: open stream")
		return
	}
	defer s.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = s.SetDeadline(dl)
	}
	if err := json.NewEncoder(s).Encode(m.syncPayload()); err != nil {
		return
	}
	_ = s.CloseWrite()
	var reply syncMessage
	if err := json.NewDecoder(io.LimitReader(s, maxSyncMessage)).Decode(&reply); err != nil {
		m.logger.Debug().Err(err).Str("peer", p.String()).Msg("member sync: read reply")
		return
	}
	if reply.Error != "" {
		m.logger.Warn().Str("peer", p.String()).Str("error", reply.Error).Msg("member sync refused")
		return
	}
	m.mergeAll(ctx, p, reply)
}

func (m *membership) handleSync(s network.Stream) {
	defer s.Close()
	_ = s.SetDeadline(time.Now().Add(30 * time.Second))
	var msg syncMessage
	if err := json.NewDecoder(io.LimitReader(s, maxSyncMessage)).Decode(&msg); err != nil {
		_ = s.Reset()
		return
	}
	if msg.Cluster != m.cluster {
		_ = json.NewEncoder(s).Encode(syncMessage{
			Cluster: m.cluster,
			Error:   fmt.Sprintf("cluster mismatch: this node is in %q, you are in %q", m.cluster, msg.Cluster),
		})
		return
	}
	m.mergeAll(context.Background(), s.Conn().RemotePeer(), msg)
	_ = json.NewEncoder(s).Encode(m.syncPayload())
}

func (m *membership) syncPayload() syncMessage {
	return syncMessage{Cluster: m.cluster, Auth: m.auth.Signed(), Records: m.table.Signed()}
}

// mergeAll merges the records a peer sent during a sync. Records that were
// news to us are re-gossiped: a sync only involves two nodes, and without this
// two nodes joining through the same seed at the same moment would not learn
// about each other until the next heartbeat. Records are signed by their
// owner, so relaying them is safe.
func (m *membership) mergeAll(ctx context.Context, from peer.ID, msg syncMessage) {
	if msg.Cluster != m.cluster {
		return
	}
	m.gossipAuth(ctx, m.mergeAuth(msg.Auth))
	for _, r := range msg.Records {
		if r == nil || !m.merge(r) {
			continue
		}
		if data, err := json.Marshal(r); err == nil {
			_ = m.topic.Publish(ctx, data)
		}
	}
	m.table.Touch(from, time.Now())
}

func (m *membership) saveLoop(ctx context.Context) {
	ticker := time.NewTicker(saveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := m.table.Save(); err != nil {
				m.logger.Warn().Err(err).Msg("failed to save member table")
			}
		}
	}
}

// memberAddrInfos lists every other member with its advertised addresses, for
// connection maintenance.
func (m *membership) memberAddrInfos() []peer.AddrInfo {
	var out []peer.AddrInfo
	for _, ms := range m.table.Members() {
		pid, err := peer.Decode(ms.Record.PeerID)
		if err != nil || pid == m.host.ID() {
			continue
		}
		out = append(out, peer.AddrInfo{ID: pid, Addrs: stringsToMultiaddrs(ms.Record.Addrs)})
	}
	return out
}

// publicMembers lists members with at least one public address: the relay
// candidates for NAT'd nodes.
func (m *membership) publicMembers() []peer.AddrInfo {
	var out []peer.AddrInfo
	for _, ai := range m.memberAddrInfos() {
		for _, a := range ai.Addrs {
			if manet.IsPublicAddr(a) {
				out = append(out, ai)
				break
			}
		}
	}
	return out
}
