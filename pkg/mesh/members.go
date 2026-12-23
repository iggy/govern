package mesh

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// membersFile is the name of the persisted membership table inside the data dir.
const membersFile = "members.json"

// Table is this node's copy of the mesh membership: every member's latest
// signed record plus when it was last heard from. Every node holds the whole
// table (the fleet is small), so any node can resolve targets or find any
// member's addresses without asking anyone.
//
// Membership is not liveness: a member that goes offline stays in the table
// with a stale LastSeen, so data derived from the table does not flap while a
// node reboots.
type Table struct {
	cluster string
	self    peer.ID
	path    string // empty: not persisted

	mu      sync.RWMutex
	entries map[peer.ID]*tableEntry
	// selfSeqFloor is the highest sequence number seen for our own PeerID in
	// a record we did not just produce (e.g. one peers kept from before a
	// restart). Our next record must beat it or peers will ignore it.
	selfSeqFloor uint64
	dirty        bool
	// admitted, if set, gates Merge: records of peers that aren't admitted
	// members are dropped.
	admitted func(peer.ID) bool
}

type tableEntry struct {
	signed   *SignedMemberRecord
	record   MemberRecord
	lastSeen time.Time
}

// MemberState is a member's record together with locally observed liveness.
type MemberState struct {
	Record   MemberRecord
	LastSeen time.Time
}

// persistedTable is the on-disk format of members.json.
type persistedTable struct {
	Cluster string            `json:"cluster"`
	Members []persistedMember `json:"members"`
}

type persistedMember struct {
	Signed   *SignedMemberRecord `json:"signed"`
	LastSeen time.Time           `json:"last_seen"`
}

// NewTable returns an empty table for cluster. If dataDir is non-empty the
// table is persisted to <dataDir>/members.json.
func NewTable(cluster string, self peer.ID, dataDir string) *Table {
	t := &Table{cluster: cluster, self: self, entries: map[peer.ID]*tableEntry{}}
	if dataDir != "" {
		t.path = filepath.Join(dataDir, membersFile)
	}
	return t
}

// SetAdmission makes Merge drop records of peers for which admitted returns
// false. Set it before Load.
func (t *Table) SetAdmission(admitted func(peer.ID) bool) {
	t.mu.Lock()
	t.admitted = admitted
	t.mu.Unlock()
}

// ErrNotAdmitted is returned by Merge for a record of a peer that isn't an
// admitted member.
var ErrNotAdmitted = errors.New("member record from a peer that is not admitted")

// Load reads the persisted table, if any. Records that fail verification or
// belong to another cluster are skipped. A missing file is not an error.
func (t *Table) Load() error {
	if t.path == "" {
		return nil
	}
	data, err := os.ReadFile(t.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", t.path, err)
	}
	var pt persistedTable
	if err := json.Unmarshal(data, &pt); err != nil {
		return fmt.Errorf("parse %s: %w", t.path, err)
	}
	if pt.Cluster != t.cluster {
		return fmt.Errorf("%s belongs to cluster %q, not %q", t.path, pt.Cluster, t.cluster)
	}
	for _, pm := range pt.Members {
		if pm.Signed == nil {
			continue
		}
		rec, _, err := t.Merge(pm.Signed)
		if err != nil {
			continue
		}
		pid, _ := peer.Decode(rec.PeerID)
		t.Touch(pid, pm.LastSeen)
	}
	t.mu.Lock()
	t.dirty = false
	t.mu.Unlock()
	return nil
}

// Save writes the table to disk if it changed since the last save. The write is
// atomic (temp file + rename) so a crash never leaves a truncated table.
func (t *Table) Save() error {
	if t.path == "" {
		return nil
	}
	t.mu.Lock()
	if !t.dirty {
		t.mu.Unlock()
		return nil
	}
	pt := persistedTable{Cluster: t.cluster}
	for _, e := range t.entries {
		pt.Members = append(pt.Members, persistedMember{Signed: e.signed, LastSeen: e.lastSeen})
	}
	t.dirty = false
	t.mu.Unlock()

	sort.Slice(pt.Members, func(i, j int) bool {
		return string(pt.Members[i].Signed.Record) < string(pt.Members[j].Signed.Record)
	})
	data, err := json.MarshalIndent(pt, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal member table: %w", err)
	}
	tmp := t.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.markDirty()
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, t.path); err != nil {
		t.markDirty()
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	return nil
}

func (t *Table) markDirty() {
	t.mu.Lock()
	t.dirty = true
	t.mu.Unlock()
}

// Merge verifies s and stores it if it is newer (higher Seq) than what the
// table holds for that peer. It returns the decoded record and whether the
// table changed. A record for our own PeerID is never stored from outside;
// it only raises the floor our next self-record must exceed.
func (t *Table) Merge(s *SignedMemberRecord) (MemberRecord, bool, error) {
	rec, err := s.Open(t.cluster)
	if err != nil {
		return rec, false, err
	}
	pid, err := peer.Decode(rec.PeerID)
	if err != nil {
		return rec, false, err
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if pid == t.self {
		// A copy of our own record can only come from an earlier run of
		// this node (peers or members.json kept it). Never store it, but
		// make sure our next record outranks it or peers would ignore us.
		if rec.Seq > t.selfSeqFloor {
			t.selfSeqFloor = rec.Seq
		}
		return rec, false, nil
	}
	if t.admitted != nil && !t.admitted(pid) {
		return rec, false, ErrNotAdmitted
	}
	cur, ok := t.entries[pid]
	if ok && cur.record.Seq >= rec.Seq {
		return rec, false, nil
	}
	lastSeen := rec.Timestamp
	if ok && cur.lastSeen.After(lastSeen) {
		lastSeen = cur.lastSeen
	}
	t.entries[pid] = &tableEntry{signed: s, record: rec, lastSeen: lastSeen}
	t.dirty = true
	return rec, true, nil
}

// SetSelf stores our own freshly signed record, bypassing the "never accept
// our own record from outside" rule in Merge.
func (t *Table) SetSelf(s *SignedMemberRecord) error {
	rec, err := s.Open(t.cluster)
	if err != nil {
		return err
	}
	if rec.PeerID != t.self.String() {
		return ErrPeerIDMismatch
	}
	t.mu.Lock()
	t.entries[t.self] = &tableEntry{signed: s, record: rec, lastSeen: rec.Timestamp}
	t.dirty = true
	t.mu.Unlock()
	return nil
}

// NextSelfSeq returns a sequence number for a new self-record. Sequence numbers
// are wall-clock nanoseconds so they keep increasing across restarts without
// being persisted, but are forced above anything already seen in case the clock
// went backwards.
func (t *Table) NextSelfSeq(now time.Time) uint64 {
	t.mu.RLock()
	defer t.mu.RUnlock()
	seq := uint64(now.UnixNano())
	if e, ok := t.entries[t.self]; ok && e.record.Seq >= seq {
		seq = e.record.Seq + 1
	}
	if t.selfSeqFloor >= seq {
		seq = t.selfSeqFloor + 1
	}
	return seq
}

// Prune removes every member (other than this node) that admitted rejects,
// e.g. after a revocation, and returns their PeerIDs.
func (t *Table) Prune(admitted func(peer.ID) bool) []peer.ID {
	t.mu.Lock()
	defer t.mu.Unlock()
	var removed []peer.ID
	for pid := range t.entries {
		if pid != t.self && !admitted(pid) {
			delete(t.entries, pid)
			removed = append(removed, pid)
		}
	}
	if len(removed) > 0 {
		t.dirty = true
	}
	return removed
}

// Touch records that pid was heard from at time at.
func (t *Table) Touch(pid peer.ID, at time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.entries[pid]; ok && at.After(e.lastSeen) {
		e.lastSeen = at
		// lastSeen alone isn't worth a disk write every heartbeat; it is
		// saved along with the next real change or at shutdown.
	}
}

// Get returns the member with the given PeerID.
func (t *Table) Get(pid peer.ID) (MemberState, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	e, ok := t.entries[pid]
	if !ok {
		return MemberState{}, false
	}
	return MemberState{Record: e.record, LastSeen: e.lastSeen}, true
}

// Members returns every member (including this node), sorted by hostname then
// PeerID.
func (t *Table) Members() []MemberState {
	t.mu.RLock()
	out := make([]MemberState, 0, len(t.entries))
	for _, e := range t.entries {
		out = append(out, MemberState{Record: e.record, LastSeen: e.lastSeen})
	}
	t.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Record, out[j].Record
		if a.Hostname != b.Hostname {
			return a.Hostname < b.Hostname
		}
		return a.PeerID < b.PeerID
	})
	return out
}

// Signed returns every stored signed record, for sending to a peer.
func (t *Table) Signed() []*SignedMemberRecord {
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]*SignedMemberRecord, 0, len(t.entries))
	for _, e := range t.entries {
		out = append(out, e.signed)
	}
	return out
}

// resolveTargets selects the members a Target addresses. roles gives each
// member's operator-assigned roles. Every hostname, PeerID or role selector
// that matched no member is returned in unmatched, so a typo is reported
// instead of silently doing nothing.
func resolveTargets(t Target, members []MemberRecord, roles func(peerID string) []string) (matched []MemberRecord, unmatched []string) {
	seen := map[string]bool{}
	add := func(m MemberRecord) {
		if !seen[m.PeerID] {
			seen[m.PeerID] = true
			matched = append(matched, m)
		}
	}
	for _, h := range t.Hostnames {
		found := false
		for _, m := range members {
			if m.Hostname == h {
				add(m)
				found = true
			}
		}
		if !found {
			unmatched = append(unmatched, h)
		}
	}
	for _, p := range t.PeerIDs {
		found := false
		for _, m := range members {
			if m.PeerID == p {
				add(m)
				found = true
			}
		}
		if !found {
			unmatched = append(unmatched, p)
		}
	}
	for _, r := range t.Roles {
		found := false
		for _, m := range members {
			if roles != nil && slices.Contains(roles(m.PeerID), r) {
				add(m)
				found = true
			}
		}
		if !found {
			unmatched = append(unmatched, "role:"+r)
		}
	}
	if t.All {
		// still resolve the selectors above so typos are reported
		return members, unmatched
	}
	return matched, unmatched
}
