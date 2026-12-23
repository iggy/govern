package mesh

import (
	"context"
	"crypto/rand"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/discovery/mdns"
	relayv2 "github.com/libp2p/go-libp2p/p2p/protocol/circuitv2/relay"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/multiformats/go-multiaddr"
	"github.com/rs/zerolog"
)

// memberProtectTag marks member connections in the connection manager so they
// are never trimmed: the mesh is a deliberate full mesh.
const memberProtectTag = "govern-member"

// Connection maintenance defaults.
const (
	maintainInterval = time.Second
	dialTimeout      = 15 * time.Second
	minDialBackoff   = time.Second
	maxDialBackoff   = time.Minute
)

// HostConfig configures the libp2p networking layer for a govern node.
type HostConfig struct {
	// ListenAddrs are the multiaddrs to listen on. If empty, TCP and QUIC on
	// all interfaces with random ports are used.
	ListenAddrs []string
	// Seeds are multiaddrs (with /p2p/<peerid>) of existing members. A
	// brand-new node needs at least one; afterwards every persisted member
	// is a seed. Seeds hold no authority.
	Seeds []string
	// Cluster names the mesh. It scopes the mDNS tag so separate meshes on
	// one LAN don't find each other.
	Cluster string
	// DataDir holds the persistent identity key. Empty means an ephemeral
	// identity.
	DataDir string
	// ForceReachabilityPrivate hints that this node is behind NAT and should
	// reserve relay slots up front instead of waiting for AutoNAT.
	ForceReachabilityPrivate bool
	// DisableMDNS turns off LAN discovery (mDNS is only an accelerator).
	DisableMDNS bool
	// Auth decides which peers may connect. Required.
	Auth *AuthStore
}

// Host wraps a libp2p host and keeps it connected to every known member.
type Host struct {
	host   host.Host
	key    crypto.PrivKey
	seeds  []peer.AddrInfo
	gater  *admissionGater
	logger zerolog.Logger
	mdns   mdns.Service

	relayMu         sync.RWMutex
	relayCandidates func() []peer.AddrInfo

	dialMu sync.Mutex
	dials  map[peer.ID]*dialState
}

type dialState struct {
	next     time.Time
	backoff  time.Duration
	inflight bool
}

// NewHost builds and starts a libp2p host with mandatory encryption (TLS 1.3,
// Noise fallback), QUIC and TCP transports, and NAT traversal (port mapping,
// hole punching, AutoRelay through public members). There is no DHT: peers are
// found through the membership table, seeds, and optionally mDNS. Only
// admitted members (and configured seeds) may connect.
func NewHost(cfg HostConfig, logger zerolog.Logger) (*Host, error) {
	logger = logger.With().Str("component", "mesh-host").Logger()
	if cfg.Auth == nil {
		return nil, fmt.Errorf("host config: no auth store")
	}

	privKey, err := loadOrCreateIdentity(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("set up identity: %w", err)
	}

	listenAddrs := cfg.ListenAddrs
	if len(listenAddrs) == 0 {
		listenAddrs = []string{
			"/ip4/0.0.0.0/tcp/0",
			"/ip4/0.0.0.0/udp/0/quic-v1",
			"/ip6/::/tcp/0",
			"/ip6/::/udp/0/quic-v1",
		}
	}

	seeds, err := parsePeers(cfg.Seeds)
	if err != nil {
		return nil, fmt.Errorf("invalid seed: %w", err)
	}

	m := &Host{
		key:    privKey,
		seeds:  seeds,
		gater:  newAdmissionGater(cfg.Auth, seeds),
		logger: logger,
		dials:  map[peer.ID]*dialState{},
	}

	opts := []libp2p.Option{
		libp2p.Identity(privKey),
		libp2p.ListenAddrStrings(listenAddrs...),
		libp2p.Security(libp2ptls.ID, libp2ptls.New),
		libp2p.Security(noise.ID, noise.New),
		libp2p.DefaultTransports,
		libp2p.EnableNATService(),
		libp2p.NATPortMap(),
		// Hole punching is an optimisation; relays through public members
		// are what NAT'd nodes actually rely on.
		libp2p.EnableHolePunching(),
		libp2p.EnableAutoRelayWithPeerSource(m.relayPeerSource),
		// The default relay limits (2 min / 128 KiB per connection) would
		// truncate facts and command output. Unlimited is safe only because
		// the gater lets nobody but members connect, so this is never an
		// open relay (ADR 0002 §2–3).
		libp2p.EnableRelayService(relayv2.WithInfiniteLimits()),
		libp2p.ConnectionGater(m.gater),
	}
	if cfg.ForceReachabilityPrivate {
		opts = append(opts, libp2p.ForceReachabilityPrivate())
	}

	h, err := libp2p.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("create libp2p host: %w", err)
	}
	m.host = h

	if !cfg.DisableMDNS {
		m.mdns = mdns.NewMdnsService(h, "govern-"+cfg.Cluster, &mdnsNotifee{h: m})
		if err := m.mdns.Start(); err != nil {
			logger.Warn().Err(err).Msg("mDNS discovery unavailable")
			m.mdns = nil
		}
	}

	logger.Info().
		Str("peer_id", h.ID().String()).
		Strs("addrs", multiaddrsToStrings(h.Addrs())).
		Msg("libp2p host started")
	return m, nil
}

// ID returns this node's stable peer identity.
func (m *Host) ID() peer.ID { return m.host.ID() }

// Key returns this node's identity key (used to sign its member record).
func (m *Host) Key() crypto.PrivKey { return m.key }

// Host exposes the underlying libp2p host for protocol wiring.
func (m *Host) Host() host.Host { return m.host }

// Addrs returns the multiaddrs this node is reachable on.
func (m *Host) Addrs() []multiaddr.Multiaddr { return m.host.Addrs() }

// Connectedness reports how we are connected to p. Limited means only via a
// relay.
func (m *Host) Connectedness(p peer.ID) network.Connectedness {
	return m.host.Network().Connectedness(p)
}

// SetRelayCandidates sets the function AutoRelay asks for relay-capable peers
// (public members). Call before Maintain.
func (m *Host) SetRelayCandidates(f func() []peer.AddrInfo) {
	m.relayMu.Lock()
	m.relayCandidates = f
	m.relayMu.Unlock()
}

func (m *Host) relayPeerSource(ctx context.Context, num int) <-chan peer.AddrInfo {
	m.relayMu.RLock()
	f := m.relayCandidates
	m.relayMu.RUnlock()

	candidates := append([]peer.AddrInfo(nil), m.seeds...)
	if f != nil {
		candidates = append(candidates, f()...)
	}
	ch := make(chan peer.AddrInfo, len(candidates))
	seen := map[peer.ID]bool{m.host.ID(): true}
	for _, c := range candidates {
		if len(ch) >= num {
			break
		}
		if !seen[c.ID] {
			seen[c.ID] = true
			ch <- c
		}
	}
	close(ch)
	return ch
}

// Maintain keeps this node connected to every member returned by members, and
// to every seed, until ctx is cancelled. Unreachable peers are retried forever
// with exponential backoff, so start order doesn't matter and a restarted node
// is found again as soon as it is back.
func (m *Host) Maintain(ctx context.Context, members func() []peer.AddrInfo) {
	// Reset backoff as soon as a peer drops so we reconnect promptly.
	sub, err := m.host.EventBus().Subscribe(new(event.EvtPeerConnectednessChanged))
	if err == nil {
		go func() {
			defer sub.Close()
			for {
				select {
				case <-ctx.Done():
					return
				case ev, ok := <-sub.Out():
					if !ok {
						return
					}
					e := ev.(event.EvtPeerConnectednessChanged)
					if e.Connectedness == network.NotConnected {
						m.resetBackoff(e.Peer)
					}
				}
			}
		}()
	}

	ticker := time.NewTicker(maintainInterval)
	defer ticker.Stop()
	for {
		targets := members()
		known := map[peer.ID]bool{}
		for _, t := range targets {
			known[t.ID] = true
			m.host.ConnManager().Protect(t.ID, memberProtectTag)
		}
		for _, s := range m.seeds {
			if !known[s.ID] {
				targets = append(targets, s)
			}
		}
		for _, t := range targets {
			if t.ID != m.host.ID() {
				m.maybeDial(ctx, t)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Host) maybeDial(ctx context.Context, ai peer.AddrInfo) {
	if c := m.Connectedness(ai.ID); c == network.Connected || c == network.Limited {
		m.resetBackoff(ai.ID)
		return
	}

	m.dialMu.Lock()
	st, ok := m.dials[ai.ID]
	if !ok {
		st = &dialState{backoff: minDialBackoff}
		m.dials[ai.ID] = st
	}
	if st.inflight || time.Now().Before(st.next) {
		m.dialMu.Unlock()
		return
	}
	st.inflight = true
	m.dialMu.Unlock()

	go func() {
		dctx, cancel := context.WithTimeout(ctx, dialTimeout)
		defer cancel()
		err := m.host.Connect(network.WithAllowLimitedConn(dctx, "govern-member"), ai)

		m.dialMu.Lock()
		defer m.dialMu.Unlock()
		st.inflight = false
		if err == nil {
			st.backoff = minDialBackoff
			st.next = time.Time{}
			m.logger.Debug().Str("peer", ai.ID.String()).Msg("connected to member")
			return
		}
		// jitter keeps a fleet that lost the same peer from redialing in
		// lockstep
		wait := st.backoff + time.Duration(mrand.Int64N(int64(st.backoff)/2+1))
		st.next = time.Now().Add(wait)
		st.backoff = min(st.backoff*2, maxDialBackoff)
		m.logger.Debug().Err(err).Str("peer", ai.ID.String()).Dur("retry_in", wait).Msg("dial failed")
	}()
}

func (m *Host) resetBackoff(p peer.ID) {
	m.dialMu.Lock()
	if st, ok := m.dials[p]; ok && !st.inflight {
		st.backoff = minDialBackoff
		st.next = time.Time{}
	}
	m.dialMu.Unlock()
}

// DropUnadmitted closes connections to every peer the gater would no longer
// let in (e.g. after a revocation): the gater only runs when a connection is
// set up.
func (m *Host) DropUnadmitted() {
	for _, p := range m.host.Network().Peers() {
		if !m.gater.allowed(p) {
			m.host.ConnManager().Unprotect(p, memberProtectTag)
			m.host.Peerstore().ClearAddrs(p)
			_ = m.host.Network().ClosePeer(p)
			m.logger.Info().Str("peer", p.String()).Msg("disconnected peer that is no longer admitted")
		}
	}
}

// Close shuts down discovery and the libp2p host.
func (m *Host) Close() error {
	if m.mdns != nil {
		_ = m.mdns.Close()
	}
	return m.host.Close()
}

// mdnsNotifee dials peers found on the LAN. The membership sync that runs on
// every new connection does the rest.
type mdnsNotifee struct {
	h *Host
}

func (n *mdnsNotifee) HandlePeerFound(p peer.AddrInfo) {
	if p.ID == n.h.host.ID() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := n.h.host.Connect(ctx, p); err != nil {
		n.h.logger.Debug().Err(err).Str("peer", p.ID.String()).Msg("failed to connect to mDNS peer")
	}
}

// identityFile holds the node's libp2p private key inside the data dir.
const identityFile = "identity.key"

// LoadOrCreateIdentity returns this node's PeerID, creating the identity key in
// dataDir on first use.
func LoadOrCreateIdentity(dataDir string) (peer.ID, error) {
	key, err := loadOrCreateIdentity(dataDir)
	if err != nil {
		return "", err
	}
	return peerIDFromKey(key)
}

func peerIDFromKey(key crypto.PrivKey) (peer.ID, error) {
	return peer.IDFromPrivateKey(key)
}

// loadOrCreateIdentity returns the node's persistent Ed25519 private key,
// generating and saving one on first run so the PeerID is stable across
// restarts.
func loadOrCreateIdentity(dataDir string) (crypto.PrivKey, error) {
	if dataDir == "" {
		priv, _, err := crypto.GenerateEd25519Key(rand.Reader)
		return priv, err
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	keyPath := filepath.Join(dataDir, identityFile)

	if data, err := os.ReadFile(keyPath); err == nil {
		priv, err := crypto.UnmarshalPrivateKey(data)
		if err != nil {
			return nil, fmt.Errorf("unmarshal identity key: %w", err)
		}
		return priv, nil
	}

	priv, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate identity key: %w", err)
	}
	data, err := crypto.MarshalPrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal identity key: %w", err)
	}
	if err := os.WriteFile(keyPath, data, 0o600); err != nil {
		return nil, fmt.Errorf("write identity key: %w", err)
	}
	return priv, nil
}

// parsePeers turns "/ip4/.../p2p/12D3Koo..." multiaddr strings into AddrInfos.
func parsePeers(addrs []string) ([]peer.AddrInfo, error) {
	infos := make([]peer.AddrInfo, 0, len(addrs))
	for _, a := range addrs {
		if a == "" {
			continue
		}
		ma, err := multiaddr.NewMultiaddr(a)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", a, err)
		}
		info, err := peer.AddrInfoFromP2pAddr(ma)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", a, err)
		}
		infos = append(infos, *info)
	}
	return infos, nil
}

func multiaddrsToStrings(addrs []multiaddr.Multiaddr) []string {
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = a.String()
	}
	return out
}

func stringsToMultiaddrs(addrs []string) []multiaddr.Multiaddr {
	out := make([]multiaddr.Multiaddr, 0, len(addrs))
	for _, a := range addrs {
		if ma, err := multiaddr.NewMultiaddr(a); err == nil {
			out = append(out, ma)
		}
	}
	return out
}
