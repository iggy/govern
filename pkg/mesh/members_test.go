package mesh

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
)

func newKey(t *testing.T) (crypto.PrivKey, peer.ID) {
	t.Helper()
	k, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := peer.IDFromPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return k, pid
}

func signed(t *testing.T, k crypto.PrivKey, rec MemberRecord) *SignedMemberRecord {
	t.Helper()
	pid, _ := peer.IDFromPrivateKey(k)
	rec.PeerID = pid.String()
	if rec.Cluster == "" {
		rec.Cluster = "test"
	}
	s, err := SignMemberRecord(rec, k)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSignedRecordRoundTrip(t *testing.T) {
	k, pid := newKey(t)
	s := signed(t, k, MemberRecord{Hostname: "a", Seq: 1})
	rec, err := s.Open("test")
	if err != nil {
		t.Fatal(err)
	}
	if rec.PeerID != pid.String() || rec.Hostname != "a" {
		t.Fatalf("unexpected record %+v", rec)
	}
}

func TestSignedRecordRejectsTampering(t *testing.T) {
	k, _ := newKey(t)
	s := signed(t, k, MemberRecord{Hostname: "a", Seq: 1})
	s.Record = []byte(strings.Replace(string(s.Record), `"hostname":"a"`, `"hostname":"b"`, 1))
	if _, err := s.Open("test"); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("want ErrBadSignature, got %v", err)
	}
}

func TestSignedRecordRejectsClaimingAnotherPeer(t *testing.T) {
	k, _ := newKey(t)
	_, other := newKey(t)
	// signing a record that names someone else's PeerID is refused...
	if _, err := SignMemberRecord(MemberRecord{PeerID: other.String(), Cluster: "test"}, k); !errors.Is(err, ErrPeerIDMismatch) {
		t.Fatalf("want ErrPeerIDMismatch, got %v", err)
	}
	// ...and a hand-rolled one fails verification against the named peer's key
	s := signed(t, k, MemberRecord{Hostname: "a"})
	s.Record = []byte(strings.Replace(string(s.Record), mustPeerOf(t, k).String(), other.String(), 1))
	if _, err := s.Open("test"); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("want ErrBadSignature, got %v", err)
	}
}

func TestSignedRecordRejectsOtherCluster(t *testing.T) {
	k, _ := newKey(t)
	s := signed(t, k, MemberRecord{Cluster: "other"})
	if _, err := s.Open("test"); !errors.Is(err, ErrWrongCluster) {
		t.Fatalf("want ErrWrongCluster, got %v", err)
	}
}

func TestTableMergeKeepsNewest(t *testing.T) {
	_, self := newKey(t)
	k, pid := newKey(t)
	tbl := NewTable("test", self, "")

	if _, changed, err := tbl.Merge(signed(t, k, MemberRecord{Hostname: "v2", Seq: 2})); err != nil || !changed {
		t.Fatalf("first merge: changed=%v err=%v", changed, err)
	}
	if _, changed, _ := tbl.Merge(signed(t, k, MemberRecord{Hostname: "v1", Seq: 1})); changed {
		t.Fatal("older record replaced a newer one")
	}
	if _, changed, _ := tbl.Merge(signed(t, k, MemberRecord{Hostname: "v2again", Seq: 2})); changed {
		t.Fatal("equal seq replaced the stored record")
	}
	ms, _ := tbl.Get(pid)
	if ms.Record.Hostname != "v2" {
		t.Fatalf("got %q", ms.Record.Hostname)
	}
	if _, changed, _ := tbl.Merge(signed(t, k, MemberRecord{Hostname: "v3", Seq: 3})); !changed {
		t.Fatal("newer record not stored")
	}
}

func TestTableNeverAcceptsOwnRecordFromOutside(t *testing.T) {
	k, self := newKey(t)
	tbl := NewTable("test", self, "")
	now := time.Now()
	if err := tbl.SetSelf(signed(t, k, MemberRecord{Hostname: "current", Seq: 10})); err != nil {
		t.Fatal(err)
	}
	// a copy from a previous run with a higher seq (e.g. clock went back)
	if _, changed, _ := tbl.Merge(signed(t, k, MemberRecord{Hostname: "stale", Seq: uint64(now.UnixNano()) + 1e12})); changed {
		t.Fatal("own record accepted from outside")
	}
	ms, _ := tbl.Get(self)
	if ms.Record.Hostname != "current" {
		t.Fatalf("self record overwritten: %q", ms.Record.Hostname)
	}
	if seq := tbl.NextSelfSeq(now); seq <= uint64(now.UnixNano())+1e12 {
		t.Fatalf("next self seq %d does not outrank the stale copy", seq)
	}
}

func TestTablePersistence(t *testing.T) {
	dir := t.TempDir()
	_, self := newKey(t)
	k, pid := newKey(t)
	tbl := NewTable("test", self, dir)
	if _, _, err := tbl.Merge(signed(t, k, MemberRecord{Hostname: "b", Addrs: []string{"/ip4/192.0.2.1/tcp/1"}, Seq: 5})); err != nil {
		t.Fatal(err)
	}
	seen := time.Now().UTC().Truncate(time.Second)
	tbl.Touch(pid, seen)
	if err := tbl.Save(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(dir, membersFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("members.json: %v %v", fi, err)
	}

	loaded := NewTable("test", self, dir)
	if err := loaded.Load(); err != nil {
		t.Fatal(err)
	}
	ms, ok := loaded.Get(pid)
	if !ok || ms.Record.Hostname != "b" || ms.Record.Seq != 5 || !ms.LastSeen.Equal(seen) {
		t.Fatalf("loaded %+v ok=%v", ms, ok)
	}

	if err := NewTable("other", self, dir).Load(); err == nil {
		t.Fatal("loading another cluster's table should fail")
	}
}

func TestResolveTargets(t *testing.T) {
	members := []MemberRecord{
		{PeerID: "p1", Hostname: "alpha"},
		{PeerID: "p2", Hostname: "beta"},
		{PeerID: "p3", Hostname: "gamma"},
	}
	ids := func(ms []MemberRecord) []string {
		var out []string
		for _, m := range ms {
			out = append(out, m.PeerID)
		}
		return out
	}

	got, unmatched := resolveTargets(Target{All: true}, members, nil)
	if len(got) != 3 || unmatched != nil {
		t.Fatalf("all: %v %v", ids(got), unmatched)
	}

	got, unmatched = resolveTargets(Target{Hostnames: []string{"beta", "nope"}, PeerIDs: []string{"p2", "p3", "p9"}}, members, nil)
	if !reflect.DeepEqual(ids(got), []string{"p2", "p3"}) {
		t.Fatalf("matched %v", ids(got))
	}
	if !reflect.DeepEqual(unmatched, []string{"nope", "p9"}) {
		t.Fatalf("unmatched %v", unmatched)
	}

	got, unmatched = resolveTargets(Target{All: true, Hostnames: []string{"typo"}}, members, nil)
	if len(got) != 3 || !reflect.DeepEqual(unmatched, []string{"typo"}) {
		t.Fatalf("all+typo: %v %v", ids(got), unmatched)
	}

	if got, _ := resolveTargets(Target{}, members, nil); len(got) != 0 {
		t.Fatalf("empty target matched %v", ids(got))
	}

	roles := func(p string) []string {
		return map[string][]string{"p1": {"mon"}, "p3": {"mon", "osd"}}[p]
	}
	got, unmatched = resolveTargets(Target{Roles: []string{"mon", "mgr"}}, members, roles)
	if !reflect.DeepEqual(ids(got), []string{"p1", "p3"}) || !reflect.DeepEqual(unmatched, []string{"role:mgr"}) {
		t.Fatalf("roles: %v %v", ids(got), unmatched)
	}
}

func TestParseOSRelease(t *testing.T) {
	kv := parseOSRelease("# comment\nID=debian\nVERSION_ID=\"13\"\nPRETTY_NAME='Debian'\n")
	if kv["ID"] != "debian" || kv["VERSION_ID"] != "13" || kv["PRETTY_NAME"] != "Debian" {
		t.Fatalf("%v", kv)
	}
}

func mustPeerOf(t *testing.T, k crypto.PrivKey) peer.ID {
	t.Helper()
	pid, err := peer.IDFromPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pid
}
