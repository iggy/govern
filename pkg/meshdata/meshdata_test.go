package meshdata

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/rs/zerolog"
)

func TestMain(m *testing.M) {
	zerolog.SetGlobalLevel(zerolog.Disabled)
	os.Exit(m.Run())
}

const (
	peerA = "12D3KooWAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	peerB = "12D3KooWBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	peerC = "12D3KooWCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC"
)

func testMesh() *Mesh {
	return New("home", []Member{
		{PeerID: peerB, Hostname: "mon2", Roles: []string{"ceph-mon"}, Facts: FactSummary{IPs: []string{"192.168.1.12", "10.0.0.12"}, PrimaryIP: "192.168.1.12"}},
		{PeerID: peerA, Hostname: "mon1", Roles: []string{"ceph-mon", "web"}, Self: true, Facts: FactSummary{IPs: []string{"10.0.0.11"}}},
		{PeerID: peerC, Hostname: "osd1", Roles: []string{"ceph-osd"}},
	})
}

func hostnames(ms []Member) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Hostname)
	}
	return out
}

func TestViewAccessors(t *testing.T) {
	m := testMesh()
	all, err := m.Members()
	if err != nil {
		t.Fatal(err)
	}
	if got := hostnames(all); !slices.Equal(got, []string{"mon1", "mon2", "osd1"}) {
		t.Errorf("members %v, want sorted by hostname", got)
	}
	mons, _ := m.WithRole("ceph-mon")
	if got := hostnames(mons); !slices.Equal(got, []string{"mon1", "mon2"}) {
		t.Errorf("WithRole(ceph-mon) = %v", got)
	}
	if none, err := m.WithRole("nope"); err != nil || len(none) != 0 {
		t.Errorf("WithRole(nope) = %v, %v; want empty, no error", none, err)
	}
	self, err := m.Self()
	if err != nil || self.Hostname != "mon1" || !self.HasRole("web") {
		t.Errorf("Self() = %+v, %v", self, err)
	}
	if got, err := m.Member(peerC); err != nil || got.Hostname != "osd1" {
		t.Errorf("Member(peer id) = %+v, %v", got, err)
	}
	if _, err := m.Member("ghost"); err == nil {
		t.Error("Member(ghost): want error")
	}
	if c, _ := m.Cluster(); c != "home" {
		t.Errorf("cluster %q", c)
	}

	// callers get copies
	all[0].Roles[0] = "mutated"
	again, _ := m.Members()
	if again[0].Roles[0] != "ceph-mon" {
		t.Error("Members() exposes internal slices")
	}
}

func TestNilViewFails(t *testing.T) {
	var m *Mesh
	if _, err := m.Members(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Members on nil: %v", err)
	}
	if _, err := m.WithRole("x"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("WithRole on nil: %v", err)
	}
	if _, err := m.Self(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Self on nil: %v", err)
	}
	if _, err := m.Member("x"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Member on nil: %v", err)
	}
	if _, err := m.Cluster(); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Cluster on nil: %v", err)
	}
	if _, err := New("x", nil).Self(); err == nil {
		t.Error("Self without a self entry: want error")
	}
}

func TestIPIn(t *testing.T) {
	m, _ := testMesh().Member("mon2")
	if ip, err := m.IPIn("10.0.0.0/24"); err != nil || ip != "10.0.0.12" {
		t.Errorf("IPIn = %q, %v", ip, err)
	}
	if _, err := m.IPIn("172.16.0.0/12"); err == nil {
		t.Error("IPIn with no match: want error")
	}
	if _, err := m.IPIn("not-a-cidr"); err == nil {
		t.Error("IPIn with bad CIDR: want error")
	}
	if ips, err := m.IPsIn("0.0.0.0/0"); err != nil || !slices.Equal(ips, []string{"10.0.0.12", "192.168.1.12"}) {
		t.Errorf("IPsIn = %v, %v", ips, err)
	}
}

func TestPrimaryIP(t *testing.T) {
	mesh := testMesh()
	mon2, _ := mesh.Member("mon2")
	if ip, err := mon2.PrimaryIP(); err != nil || ip != "192.168.1.12" {
		t.Errorf("PrimaryIP = %q, %v", ip, err)
	}
	osd1, _ := mesh.Member("osd1")
	if _, err := osd1.PrimaryIP(); err == nil {
		t.Error("PrimaryIP without one: want error")
	}
}

// Values from members' own records reach templates that are rendered before
// YAML parsing (and into scripts), so anything unsafe must not get through.
func TestSanitizeDropsUnsafeValues(t *testing.T) {
	m := New("home", []Member{
		{PeerID: peerA, Hostname: "evil\nscripts:\n  run:", Roles: []string{"x"}},
		{PeerID: "not base58 0OIl", Hostname: "fine"},
		{PeerID: peerB, Hostname: "good", Roles: []string{"ok", "bad role", "{{x}}"}, Version: "$(reboot)",
			Facts: FactSummary{
				OS: "linux", Arch: "amd64", Distro: "debian", DistroVersion: "13", Kernel: "6.12.1-amd64+x",
				FQDN: "good.example.com", CPUs: -1, MemoryTotal: 42,
				IPs:       []string{"fe80::1%eth0", "10.0.0.2", "garbage", "::ffff:10.0.0.1", "10.0.0.2", "2001:db8::1"},
				PrimaryIP: "::ffff:10.0.0.2",
			}},
		{PeerID: peerC, Hostname: "other", Facts: FactSummary{Distro: "x; rm -rf /", FQDN: "a b", Kernel: "`id`", PrimaryIP: "10.0.0.3\nx: y"}},
	})
	all, _ := m.Members()
	if got := hostnames(all); !slices.Equal(got, []string{"good", "other"}) {
		t.Fatalf("members %v, want the unsafe hostname and bad peer id dropped", got)
	}
	good, other := all[0], all[1]
	if !slices.Equal(good.Roles, []string{"ok"}) {
		t.Errorf("roles %v", good.Roles)
	}
	if good.Version != "" {
		t.Errorf("version %q should have been dropped", good.Version)
	}
	f := good.Facts
	if f.OS != "linux" || f.Distro != "debian" || f.Kernel != "6.12.1-amd64+x" || f.FQDN != "good.example.com" || f.MemoryTotal != 42 {
		t.Errorf("safe facts lost: %+v", f)
	}
	if f.PrimaryIP != "10.0.0.2" {
		t.Errorf("primary ip %q, want it canonicalized", f.PrimaryIP)
	}
	if f.CPUs != 0 {
		t.Errorf("cpus %d", f.CPUs)
	}
	if want := []string{"10.0.0.1", "10.0.0.2", "2001:db8::1"}; !slices.Equal(f.IPs, want) {
		t.Errorf("ips %v, want %v", f.IPs, want)
	}
	if o := other.Facts; o.Distro != "" || o.FQDN != "" || o.Kernel != "" || o.PrimaryIP != "" {
		t.Errorf("unsafe facts kept: %+v", o)
	}
}

func TestValidRole(t *testing.T) {
	for _, ok := range []string{"ceph-mon", "web", "k8s.control_plane", "a1"} {
		if err := ValidRole(ok); err != nil {
			t.Errorf("ValidRole(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{"", "-x", "a b", "a:b", "{{", "x\ny"} {
		if err := ValidRole(bad); err == nil {
			t.Errorf("ValidRole(%q): want error", bad)
		}
	}
}
