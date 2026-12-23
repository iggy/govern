package mesh

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/iggy/govern/pkg/meshdata"
)

// MeshView returns the membership as law templates see it (.mesh): every
// member in the table, online or not, with its operator-assigned roles.
func (s *Service) MeshView() *meshdata.Mesh {
	return buildView(s.cluster, s.host.ID(), s.table.Members(), s.auth.Roles)
}

func buildView(cluster string, self peer.ID, members []MemberState, roles func(peer.ID) []string) *meshdata.Mesh {
	out := make([]meshdata.Member, 0, len(members))
	for _, ms := range members {
		r := ms.Record
		pid, err := peer.Decode(r.PeerID)
		if err != nil {
			continue
		}
		out = append(out, meshdata.Member{
			PeerID:   r.PeerID,
			Hostname: r.Hostname,
			Roles:    roles(pid),
			Facts:    r.Facts,
			Version:  r.Version,
			Self:     pid == self,
			LastSeen: ms.LastSeen,
		})
	}
	return meshdata.New(cluster, out)
}

// LoadView builds the template view from a node's data dir, without a running
// node: the persisted member table and auth state, with every signature
// checked again. This node's own entry is described afresh from the local
// machine rather than read back from disk. It returns nil and no error if
// dataDir holds no joined node, and ErrNotJoined if this node's admission was
// revoked. Nothing is written.
func LoadView(ctx context.Context, dataDir string) (*meshdata.Mesh, error) {
	cluster, err := ReadAuthCluster(dataDir)
	if err != nil {
		return nil, err
	}
	if cluster == "" {
		return nil, nil
	}
	self, err := ReadIdentity(dataDir)
	if err != nil {
		return nil, err
	}
	auth := NewAuthStore(cluster, dataDir)
	if err := auth.Load(); err != nil {
		return nil, fmt.Errorf("load auth state: %w", err)
	}
	if !auth.Admitted(self) {
		return nil, fmt.Errorf("%w (peer id %s, cluster %q)", ErrNotJoined, self, cluster)
	}
	table := NewTable(cluster, self, dataDir)
	table.SetAdmission(auth.Admitted)
	if err := table.Load(); err != nil {
		return nil, fmt.Errorf("load member table: %w", err)
	}

	// The table never holds a stored copy of our own record (see
	// Table.Merge), and the local machine is the better source anyway.
	hostname, _ := os.Hostname()
	now := time.Now().UTC()
	members := append(table.Members(), MemberState{
		Record: MemberRecord{
			PeerID:   self.String(),
			Cluster:  cluster,
			Hostname: hostname,
			Facts:    localFactSummary(lookupFQDN(ctx, hostname)),
			Version:  Version,
		},
		LastSeen: now,
	})
	return buildView(cluster, self, members, auth.Roles), nil
}

// ViewFromStatus builds the template view from a running node's status, as
// returned by its control socket.
func ViewFromStatus(st *MeshStatus) *meshdata.Mesh {
	out := make([]meshdata.Member, 0, len(st.Members))
	for _, n := range st.Members {
		out = append(out, meshdata.Member{
			PeerID:   n.PeerID,
			Hostname: n.Hostname,
			Roles:    n.Roles,
			Facts:    n.Facts,
			Version:  n.Version,
			Self:     n.Self,
			LastSeen: n.LastSeen,
		})
	}
	return meshdata.New(st.Cluster, out)
}

// ReadIdentity returns the PeerID of the identity key in dataDir. Unlike
// LoadOrCreateIdentity it never creates one.
func ReadIdentity(dataDir string) (peer.ID, error) {
	data, err := os.ReadFile(filepath.Join(dataDir, identityFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no node identity in %s; run `govern mesh init`", dataDir)
	}
	if err != nil {
		return "", err
	}
	priv, err := crypto.UnmarshalPrivateKey(data)
	if err != nil {
		return "", fmt.Errorf("unmarshal identity key: %w", err)
	}
	return peer.IDFromPrivateKey(priv)
}
