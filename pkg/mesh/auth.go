package mesh

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// authRecordDomain separates auth record signatures from every other
// operator-signed message (commands), so one can never be replayed as the
// other.
const authRecordDomain = "govern/auth-record/v1\x00"

// authFile is the name of the persisted trust state inside the data dir.
const authFile = "auth.json"

// AuthKind says what an AuthRecord asserts.
type AuthKind string

const (
	// AuthAdmit: PeerID Subject is a member, with Roles. A later admit for
	// the same peer replaces its roles.
	AuthAdmit AuthKind = "admit"
	// AuthRevoke: PeerID Subject is no longer a member, permanently. A
	// revoked node must generate a new identity to rejoin.
	AuthRevoke AuthKind = "revoke"
	// AuthOperatorAdd: operator ID Subject is trusted to issue commands and
	// auth records.
	AuthOperatorAdd AuthKind = "operator-add"
	// AuthOperatorRevoke: operator ID Subject is no longer trusted,
	// permanently. Records it issued stop counting, except its own
	// revocations (see AuthStore).
	AuthOperatorRevoke AuthKind = "operator-revoke"
)

// AuthRecord is an operator's signed statement about mesh membership or
// operator trust. Records travel with the membership table: anyone may relay
// them, nobody can forge them.
type AuthRecord struct {
	Kind    AuthKind `json:"kind"`
	Cluster string   `json:"cluster"`
	// Subject is a PeerID (admit, revoke) or an operator ID (operator-*).
	Subject   string    `json:"subject"`
	Roles     []string  `json:"roles,omitempty"`
	Issuer    string    `json:"issuer"` // operator ID of the signer
	Timestamp time.Time `json:"timestamp"`
}

// SignedAuthRecord is the wire and on-disk form of an AuthRecord. Record holds
// the exact signed bytes (see SignedMemberRecord for why it is []byte).
type SignedAuthRecord struct {
	Record    []byte `json:"record"`
	Signature []byte `json:"signature"`
}

// SignAuthRecord fills in rec.Issuer (and Timestamp if zero) and signs it.
func SignAuthRecord(rec AuthRecord, key ed25519.PrivateKey) (*SignedAuthRecord, error) {
	rec.Issuer = OperatorIDOf(key)
	if rec.Timestamp.IsZero() {
		rec.Timestamp = time.Now().UTC()
	}
	if err := rec.validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("marshal auth record: %w", err)
	}
	sig := ed25519.Sign(key, append([]byte(authRecordDomain), data...))
	return &SignedAuthRecord{Record: data, Signature: sig}, nil
}

func (r AuthRecord) validate() error {
	if r.Cluster == "" {
		return errors.New("auth record has no cluster")
	}
	switch r.Kind {
	case AuthAdmit, AuthRevoke:
		if _, err := peer.Decode(r.Subject); err != nil {
			return fmt.Errorf("auth record subject %q is not a peer id: %w", r.Subject, err)
		}
	case AuthOperatorAdd, AuthOperatorRevoke:
		if _, err := ParseOperatorID(r.Subject); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown auth record kind %q", r.Kind)
	}
	return nil
}

// Open verifies the signature against the issuer named in the record and
// returns it. It does NOT say whether the issuer is trusted; AuthStore does.
func (s *SignedAuthRecord) Open(cluster string) (AuthRecord, error) {
	var rec AuthRecord
	if err := json.Unmarshal(s.Record, &rec); err != nil {
		return rec, fmt.Errorf("decode auth record: %w", err)
	}
	if err := verifyOperatorSig(rec.Issuer, authRecordDomain, s.Record, s.Signature); err != nil {
		return rec, err
	}
	if err := rec.validate(); err != nil {
		return rec, err
	}
	if cluster != "" && rec.Cluster != cluster {
		return rec, fmt.Errorf("%w: %q", ErrWrongCluster, rec.Cluster)
	}
	return rec, nil
}

func (s *SignedAuthRecord) key() string {
	h := sha256.Sum256(s.Record)
	return string(h[:])
}

// Admission is a member's current admission as derived from auth records.
type Admission struct {
	PeerID string    `json:"peer_id"`
	Roles  []string  `json:"roles,omitempty"`
	Issuer string    `json:"issuer"`
	Since  time.Time `json:"since"`
}

// AuthState summarizes an AuthStore for display.
type AuthState struct {
	Cluster      string      `json:"cluster"`
	Roots        []string    `json:"roots"`
	Operators    []string    `json:"operators"` // currently trusted
	Admissions   []Admission `json:"admissions"`
	RevokedPeers []string    `json:"revoked_peers,omitempty"`
	RevokedOps   []string    `json:"revoked_operators,omitempty"`
}

// AuthStore holds every auth record this node knows and derives from them who
// is a member and which operators are trusted.
//
// Trust starts from the root operators (from the join token). An operator is
// "introduced" if it is a root or was added by an introduced operator. A
// revocation counts if any introduced operator issued it — including one that
// was itself revoked later. That is deliberately fail-safe: a stolen operator
// key can lock operators or nodes out, but once revoked it can't vouch for
// anything, and anything it added stops being trusted.
//
// Records whose issuer was never introduced are not stored at all, so
// strangers can't fill the store.
type AuthStore struct {
	cluster string
	path    string // empty: not persisted

	mu      sync.RWMutex
	roots   []string
	records map[string]*authEntry

	// derived by recompute
	trusted      map[string]bool
	revokedOps   map[string]bool
	introduced   map[string]bool
	admitted     map[peer.ID]Admission
	revokedPeers map[peer.ID]bool

	onChange func()
}

type authEntry struct {
	signed *SignedAuthRecord
	rec    AuthRecord
}

type persistedAuth struct {
	Cluster string              `json:"cluster"`
	Roots   []string            `json:"roots"`
	Records []*SignedAuthRecord `json:"records"`
}

// NewAuthStore returns an empty store for cluster. If dataDir is non-empty it
// is persisted to <dataDir>/auth.json.
func NewAuthStore(cluster, dataDir string) *AuthStore {
	a := &AuthStore{cluster: cluster, records: map[string]*authEntry{}}
	if dataDir != "" {
		a.path = filepath.Join(dataDir, authFile)
	}
	a.recompute()
	return a
}

// Cluster returns the cluster the store belongs to.
func (a *AuthStore) Cluster() string { return a.cluster }

// ReadAuthCluster returns the cluster recorded in <dataDir>/auth.json, or ""
// if there is none.
func ReadAuthCluster(dataDir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dataDir, authFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var pa persistedAuth
	if err := json.Unmarshal(data, &pa); err != nil {
		return "", fmt.Errorf("parse %s: %w", authFile, err)
	}
	return pa.Cluster, nil
}

// Load reads the persisted store. A missing file is not an error (the node
// then trusts nobody and admits nobody).
func (a *AuthStore) Load() error {
	if a.path == "" {
		return nil
	}
	data, err := os.ReadFile(a.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", a.path, err)
	}
	var pa persistedAuth
	if err := json.Unmarshal(data, &pa); err != nil {
		return fmt.Errorf("parse %s: %w", a.path, err)
	}
	if pa.Cluster != a.cluster {
		return fmt.Errorf("%s belongs to cluster %q, not %q", a.path, pa.Cluster, a.cluster)
	}
	if err := a.AddRoots(pa.Roots...); err != nil {
		return err
	}
	_, err = a.merge(pa.Records, false)
	return err
}

// Save writes the store atomically.
func (a *AuthStore) Save() error {
	if a.path == "" {
		return nil
	}
	a.mu.RLock()
	pa := persistedAuth{Cluster: a.cluster, Roots: slices.Clone(a.roots)}
	for _, e := range a.records {
		pa.Records = append(pa.Records, e.signed)
	}
	a.mu.RUnlock()
	sort.Slice(pa.Records, func(i, j int) bool {
		return string(pa.Records[i].Record) < string(pa.Records[j].Record)
	})
	data, err := json.MarshalIndent(pa, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal auth store: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(a.path), 0o700); err != nil {
		return err
	}
	tmp := a.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, a.path); err != nil {
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	return nil
}

// OnChange registers f to run (without locks held) whenever membership or
// operator trust changes.
func (a *AuthStore) OnChange(f func()) {
	a.mu.Lock()
	a.onChange = f
	a.mu.Unlock()
}

// AddRoots adds root operators (trusted unless revoked).
func (a *AuthStore) AddRoots(ids ...string) error {
	for _, id := range ids {
		if _, err := ParseOperatorID(id); err != nil {
			return err
		}
	}
	a.mu.Lock()
	for _, id := range ids {
		if !slices.Contains(a.roots, id) {
			a.roots = append(a.roots, id)
		}
	}
	a.recompute()
	a.mu.Unlock()
	return nil
}

// Merge verifies and stores records, returning the ones that were new and
// accepted (for re-gossiping). Records with a bad signature, for another
// cluster, or from an issuer that was never introduced are dropped. Order
// doesn't matter: an operator-add later in the batch can make an earlier
// record acceptable. The error only reports a failure to persist; the records
// are accepted in memory regardless.
func (a *AuthStore) Merge(records []*SignedAuthRecord) ([]*SignedAuthRecord, error) {
	return a.merge(records, true)
}

func (a *AuthStore) merge(records []*SignedAuthRecord, notify bool) ([]*SignedAuthRecord, error) {
	type cand struct {
		s   *SignedAuthRecord
		rec AuthRecord
	}
	var pending []cand
	for _, s := range records {
		if s == nil {
			continue
		}
		rec, err := s.Open(a.cluster)
		if err != nil {
			continue
		}
		pending = append(pending, cand{s, rec})
	}

	a.mu.Lock()
	before := a.fingerprint()
	var added []*SignedAuthRecord
	for progress := true; progress; {
		progress = false
		rest := pending[:0]
		for _, c := range pending {
			k := c.s.key()
			if _, dup := a.records[k]; dup {
				continue
			}
			if !a.introduced[c.rec.Issuer] {
				rest = append(rest, c)
				continue
			}
			a.records[k] = &authEntry{signed: c.s, rec: c.rec}
			added = append(added, c.s)
			if c.rec.Kind == AuthOperatorAdd {
				a.recompute() // may introduce issuers of pending records
			}
			progress = true
		}
		pending = rest
	}
	a.recompute()
	changed := a.fingerprint() != before
	onChange := a.onChange
	a.mu.Unlock()

	var err error
	if len(added) > 0 {
		err = a.Save()
	}
	if notify && changed && onChange != nil {
		onChange()
	}
	return added, err
}

// fingerprint summarizes derived state so Merge can tell whether anything
// observable changed. Callers hold a.mu.
func (a *AuthStore) fingerprint() string {
	var b strings.Builder
	for _, id := range sortedKeys(a.trusted) {
		b.WriteString(id + ";")
	}
	b.WriteString("|")
	ids := make([]string, 0, len(a.admitted))
	for p := range a.admitted {
		ids = append(ids, p.String())
	}
	sort.Strings(ids)
	for _, id := range ids {
		p, _ := peer.Decode(id)
		b.WriteString(id + "=" + strings.Join(a.admitted[p].Roles, ",") + ";")
	}
	return b.String()
}

// recompute derives trust and membership from roots and records. Callers hold
// a.mu (or own a before it is shared).
func (a *AuthStore) recompute() {
	byKind := map[AuthKind][]AuthRecord{}
	for _, e := range a.records {
		byKind[e.rec.Kind] = append(byKind[e.rec.Kind], e.rec)
	}

	// introduced: roots, plus anyone added by an introduced operator
	introduced := map[string]bool{}
	for _, r := range a.roots {
		introduced[r] = true
	}
	for grew := true; grew; {
		grew = false
		for _, r := range byKind[AuthOperatorAdd] {
			if introduced[r.Issuer] && !introduced[r.Subject] {
				introduced[r.Subject] = true
				grew = true
			}
		}
	}

	revokedOps := map[string]bool{}
	for _, r := range byKind[AuthOperatorRevoke] {
		if introduced[r.Issuer] {
			revokedOps[r.Subject] = true
		}
	}

	// trusted: unrevoked roots, plus unrevoked operators added by a trusted one
	trusted := map[string]bool{}
	for _, r := range a.roots {
		if !revokedOps[r] {
			trusted[r] = true
		}
	}
	for grew := true; grew; {
		grew = false
		for _, r := range byKind[AuthOperatorAdd] {
			if trusted[r.Issuer] && !trusted[r.Subject] && !revokedOps[r.Subject] {
				trusted[r.Subject] = true
				grew = true
			}
		}
	}

	revokedPeers := map[peer.ID]bool{}
	for _, r := range byKind[AuthRevoke] {
		if introduced[r.Issuer] {
			p, _ := peer.Decode(r.Subject)
			revokedPeers[p] = true
		}
	}

	// admitted: latest admit from a trusted operator wins
	admitted := map[peer.ID]Admission{}
	for _, r := range byKind[AuthAdmit] {
		if !trusted[r.Issuer] {
			continue
		}
		p, _ := peer.Decode(r.Subject)
		if revokedPeers[p] {
			continue
		}
		cur, ok := admitted[p]
		if ok && (cur.Since.After(r.Timestamp) ||
			(cur.Since.Equal(r.Timestamp) && cur.Issuer >= r.Issuer)) {
			continue
		}
		roles := slices.Clone(r.Roles)
		sort.Strings(roles)
		admitted[p] = Admission{PeerID: r.Subject, Roles: roles, Issuer: r.Issuer, Since: r.Timestamp}
	}

	a.introduced = introduced
	a.revokedOps = revokedOps
	a.trusted = trusted
	a.revokedPeers = revokedPeers
	a.admitted = admitted
}

// Trusts reports whether operator id may issue commands and auth records.
func (a *AuthStore) Trusts(id string) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.trusted[id]
}

// Admitted reports whether p is a current member.
func (a *AuthStore) Admitted(p peer.ID) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	_, ok := a.admitted[p]
	return ok
}

// Revoked reports whether p has been revoked.
func (a *AuthStore) Revoked(p peer.ID) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.revokedPeers[p]
}

// Roles returns p's operator-assigned roles.
func (a *AuthStore) Roles(p peer.ID) []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return slices.Clone(a.admitted[p].Roles)
}

// Acceptable reports whether a verified record's issuer is one the store
// would accept records from.
func (a *AuthStore) Acceptable(rec AuthRecord) bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.introduced[rec.Issuer]
}

// Signed returns every stored record, for sending to a peer.
func (a *AuthStore) Signed() []*SignedAuthRecord {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]*SignedAuthRecord, 0, len(a.records))
	for _, e := range a.records {
		out = append(out, e.signed)
	}
	return out
}

// TrustedOperators returns the currently trusted operator IDs, sorted.
func (a *AuthStore) TrustedOperators() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return sortedKeys(a.trusted)
}

// State summarizes the store for display.
func (a *AuthStore) State() AuthState {
	a.mu.RLock()
	defer a.mu.RUnlock()
	st := AuthState{
		Cluster:    a.cluster,
		Roots:      slices.Clone(a.roots),
		Operators:  sortedKeys(a.trusted),
		RevokedOps: sortedKeys(a.revokedOps),
		Admissions: []Admission{},
	}
	for _, ad := range a.admitted {
		st.Admissions = append(st.Admissions, ad)
	}
	sort.Slice(st.Admissions, func(i, j int) bool { return st.Admissions[i].PeerID < st.Admissions[j].PeerID })
	for p := range a.revokedPeers {
		st.RevokedPeers = append(st.RevokedPeers, p.String())
	}
	sort.Strings(st.RevokedPeers)
	return st
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
