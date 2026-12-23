package mesh

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	joinTokenPrefix = "govern-join-v1:"
	joinFile        = "join.json"
)

// JoinToken is what a new node needs to join: which cluster, where to find an
// existing member, which operators to trust, and its own admission. It holds no
// secrets: everything in it is public keys and signed records. It is not
// signed as a whole, so only accept tokens from a source you trust (the
// operators in it become this node's roots).
type JoinToken struct {
	Cluster   string              `json:"cluster"`
	Seeds     []string            `json:"seeds,omitempty"`
	Operators []string            `json:"operators"`
	Records   []*SignedAuthRecord `json:"records"`
}

// Encode returns the token as a single copy-pasteable string.
func (t JoinToken) Encode() (string, error) {
	data, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return joinTokenPrefix + base64.RawURLEncoding.EncodeToString(data), nil
}

// ParseJoinToken decodes a token produced by Encode.
func ParseJoinToken(s string) (JoinToken, error) {
	var t JoinToken
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), joinTokenPrefix)
	if !ok {
		return t, fmt.Errorf("not a govern join token (expected %q prefix)", joinTokenPrefix)
	}
	data, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return t, fmt.Errorf("decode join token: %w", err)
	}
	if err := json.Unmarshal(data, &t); err != nil {
		return t, fmt.Errorf("decode join token: %w", err)
	}
	if t.Cluster == "" || len(t.Operators) == 0 {
		return t, errors.New("join token has no cluster or no operators")
	}
	return t, nil
}

// JoinConfig is what `mesh join` leaves for `mesh start`: the cluster and the
// seeds to use when none are given on the command line.
type JoinConfig struct {
	Cluster string   `json:"cluster"`
	Seeds   []string `json:"seeds,omitempty"`
}

// ReadJoinConfig returns <dataDir>/join.json, or nil if there is none.
func ReadJoinConfig(dataDir string) (*JoinConfig, error) {
	data, err := os.ReadFile(filepath.Join(dataDir, joinFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var jc JoinConfig
	if err := json.Unmarshal(data, &jc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", joinFile, err)
	}
	return &jc, nil
}

// Join applies a token to the node whose data lives in dataDir: it checks the
// token admits this node, adds the token's operators as roots, stores its auth
// records, and records cluster and seeds for `mesh start`. Joining again (e.g.
// with a token carrying new roles) merges into the existing state.
func Join(dataDir string, t JoinToken) (Admission, error) {
	key, err := loadOrCreateIdentity(dataDir)
	if err != nil {
		return Admission{}, err
	}
	self, err := peerIDFromKey(key)
	if err != nil {
		return Admission{}, err
	}

	if existing, err := ReadAuthCluster(dataDir); err != nil {
		return Admission{}, err
	} else if existing != "" && existing != t.Cluster {
		return Admission{}, fmt.Errorf("this node already belongs to cluster %q; the token is for %q", existing, t.Cluster)
	}

	store := NewAuthStore(t.Cluster, dataDir)
	if err := store.Load(); err != nil {
		return Admission{}, err
	}
	if err := store.AddRoots(t.Operators...); err != nil {
		return Admission{}, err
	}
	if _, err := store.Merge(t.Records); err != nil {
		return Admission{}, err
	}
	if !store.Admitted(self) {
		return Admission{}, fmt.Errorf("token does not admit this node (%s); was it made for another peer id?", self)
	}
	if err := store.Save(); err != nil {
		return Admission{}, err
	}

	jc := JoinConfig{Cluster: t.Cluster, Seeds: t.Seeds}
	if old, _ := ReadJoinConfig(dataDir); old != nil && len(jc.Seeds) == 0 {
		jc.Seeds = old.Seeds
	}
	data, err := json.MarshalIndent(jc, "", "  ")
	if err != nil {
		return Admission{}, err
	}
	if err := os.WriteFile(filepath.Join(dataDir, joinFile), data, 0o600); err != nil {
		return Admission{}, err
	}
	for _, ad := range store.State().Admissions {
		if ad.PeerID == self.String() {
			return ad, nil
		}
	}
	return Admission{}, nil
}
