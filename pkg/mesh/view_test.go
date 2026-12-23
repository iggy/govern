package mesh

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/iggy/govern/pkg/meshdata"
)

func peersWithRole(t *testing.T, v *meshdata.Mesh, role string) []string {
	t.Helper()
	ms, err := v.WithRole(role)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range ms {
		out = append(out, m.PeerID)
	}
	return out
}

func TestMeshView(t *testing.T) {
	c := newCluster(t)
	aDir, bDir := t.TempDir(), t.TempDir()
	c.admit(aDir, "ceph-mon")
	c.admit(bDir, "ceph-osd")
	a := c.start(aDir, nil)
	b := c.start(bDir, nil, a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b) })

	v := a.MeshView()
	all, err := v.Members()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("view has %d members, want 2", len(all))
	}
	if got := peersWithRole(t, v, "ceph-mon"); !slices.Equal(got, []string{a.ID().String()}) {
		t.Errorf("ceph-mon = %v, want a", got)
	}
	self, err := v.Self()
	if err != nil || self.PeerID != a.ID().String() {
		t.Fatalf("Self() = %+v, %v", self, err)
	}
	if self.Facts.CPUs < 1 || self.Facts.OS == "" {
		t.Errorf("self facts look empty: %+v", self.Facts)
	}
	peerB, err := v.Member(b.ID().String())
	if err != nil || peerB.Facts.CPUs < 1 || peerB.Self {
		t.Errorf("b as seen by a: %+v, %v", peerB, err)
	}

	// an apply on a renders its templates with that view
	lawsDir := t.TempDir()
	check := `{{ if ne (len (.mesh.WithRole "ceph-mon")) 1 }}{{ fail "want one mon" }}{{ end }}` +
		`{{ if not (.mesh.Self.HasRole "ceph-mon") }}{{ fail "self should be a mon" }}{{ end }}` +
		"packages:\n  installed: []\n"
	if err := os.WriteFile(filepath.Join(lawsDir, "check.yaml"), []byte(check), 0o644); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(ApplyLawsPayload{LawFiles: []string{lawsDir}, DryRun: true})
	resp, err := dispatch(t, a, c.command(Command{
		Type: CommandTypeApplyLaws, Payload: payload, Target: Target{PeerIDs: []string{a.ID().String()}},
	}), 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 || !resp.Results[0].Success {
		t.Fatalf("apply with mesh templates failed: %+v", resp)
	}

	// with both nodes stopped, a's data dir still gives the same membership
	a.stop()
	b.stop()
	v, err = LoadView(context.Background(), aDir)
	if err != nil {
		t.Fatal(err)
	}
	if all, _ := v.Members(); len(all) != 2 {
		t.Fatalf("view from disk has %d members, want 2", len(all))
	}
	if got := peersWithRole(t, v, "ceph-osd"); !slices.Equal(got, []string{b.ID().String()}) {
		t.Errorf("ceph-osd from disk = %v, want b", got)
	}
	if self, err := v.Self(); err != nil || self.PeerID != a.ID().String() || !self.HasRole("ceph-mon") {
		t.Errorf("Self() from disk = %+v, %v", self, err)
	}
}

func TestLoadViewWithoutMesh(t *testing.T) {
	// an empty data dir (or `mesh init` without a join) has no mesh data
	dir := t.TempDir()
	if v, err := LoadView(context.Background(), dir); v != nil || err != nil {
		t.Fatalf("empty dir: %v, %v", v, err)
	}
	if _, err := LoadOrCreateIdentity(dir); err != nil {
		t.Fatal(err)
	}
	if v, err := LoadView(context.Background(), dir); v != nil || err != nil {
		t.Fatalf("not joined: %v, %v", v, err)
	}
	// and reading never creates an identity
	if _, err := ReadIdentity(t.TempDir()); err == nil {
		t.Error("ReadIdentity on an empty dir: want error")
	}
}

func TestLocalFactSummary(t *testing.T) {
	fs := localFactSummary("host.example.com")
	if fs.OS == "" || fs.Arch == "" || fs.CPUs < 1 || fs.FQDN != "host.example.com" {
		t.Errorf("summary %+v", fs)
	}
	if fs.Kernel == "" || fs.MemoryTotal == 0 {
		t.Errorf("kernel/memory missing: %+v", fs)
	}
	for _, ip := range fs.IPs {
		if ip == "127.0.0.1" || ip == "::1" {
			t.Errorf("loopback in IPs: %v", fs.IPs)
		}
	}
	// a host without a default route has no primary IP; with one, it is one
	// of the interface addresses
	if fs.PrimaryIP != "" && !slices.Contains(fs.IPs, fs.PrimaryIP) {
		t.Errorf("primary ip %q not among %v", fs.PrimaryIP, fs.IPs)
	}
	if got := lookupFQDN(context.Background(), "already.qualified"); got != "already.qualified" {
		t.Errorf("lookupFQDN(dotted) = %q", got)
	}
}
