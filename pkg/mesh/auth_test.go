package mesh

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func newOperator(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func authRec(t *testing.T, key ed25519.PrivateKey, kind AuthKind, subject string, ts time.Time, roles ...string) *SignedAuthRecord {
	t.Helper()
	s, err := SignAuthRecord(AuthRecord{Kind: kind, Cluster: "test", Subject: subject, Roles: roles, Timestamp: ts}, key)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func merge(t *testing.T, a *AuthStore, recs ...*SignedAuthRecord) []*SignedAuthRecord {
	t.Helper()
	added, err := a.Merge(recs)
	if err != nil {
		t.Fatal(err)
	}
	return added
}

func TestOperatorKeyFileRoundTrip(t *testing.T) {
	path := t.TempDir() + "/op.key"
	if _, err := LoadOperatorKey(path); !errors.Is(err, ErrNoOperatorKey) {
		t.Fatalf("missing key: %v", err)
	}
	k, err := CreateOperatorKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreateOperatorKey(path); err == nil {
		t.Fatal("overwrote an existing operator key")
	}
	k2, err := LoadOperatorKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if !k.Equal(k2) {
		t.Fatal("loaded key differs")
	}
	pub, err := ParseOperatorID(OperatorIDOf(k))
	if err != nil || !pub.Equal(k.Public()) {
		t.Fatalf("operator id round trip: %v", err)
	}
}

func TestAuthRecordRejectsTampering(t *testing.T) {
	op := newOperator(t)
	_, pid := newKey(t)
	s := authRec(t, op, AuthAdmit, pid.String(), time.Now(), "mon")
	if _, err := s.Open("test"); err != nil {
		t.Fatal(err)
	}
	s.Record = []byte(strings.Replace(string(s.Record), `"mon"`, `"osd"`, 1))
	if _, err := s.Open("test"); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered record: %v", err)
	}
}

func TestAuthStoreAdmitsOnlyFromTrustedOperators(t *testing.T) {
	root, stranger := newOperator(t), newOperator(t)
	_, p1 := newKey(t)
	_, p2 := newKey(t)
	a := NewAuthStore("test", "")
	if err := a.AddRoots(OperatorIDOf(root)); err != nil {
		t.Fatal(err)
	}

	added := merge(t, a,
		authRec(t, root, AuthAdmit, p1.String(), time.Now()),
		authRec(t, stranger, AuthAdmit, p2.String(), time.Now()),
	)
	if len(added) != 1 {
		t.Fatalf("stored %d records, want 1 (stranger's dropped)", len(added))
	}
	if !a.Admitted(p1) || a.Admitted(p2) {
		t.Fatalf("admitted p1=%v p2=%v", a.Admitted(p1), a.Admitted(p2))
	}
}

func TestAuthStoreNewestAdmissionWins(t *testing.T) {
	root := newOperator(t)
	_, p := newKey(t)
	a := NewAuthStore("test", "")
	_ = a.AddRoots(OperatorIDOf(root))
	now := time.Now()
	merge(t, a,
		authRec(t, root, AuthAdmit, p.String(), now, "mon", "osd"),
		authRec(t, root, AuthAdmit, p.String(), now.Add(-time.Hour), "old"),
	)
	if got := a.Roles(p); !reflect.DeepEqual(got, []string{"mon", "osd"}) {
		t.Fatalf("roles %v", got)
	}
}

func TestAuthStoreRevocationIsPermanent(t *testing.T) {
	root := newOperator(t)
	_, p := newKey(t)
	a := NewAuthStore("test", "")
	_ = a.AddRoots(OperatorIDOf(root))
	now := time.Now()
	merge(t, a,
		authRec(t, root, AuthAdmit, p.String(), now),
		authRec(t, root, AuthRevoke, p.String(), now.Add(time.Minute)),
		// a later admission does not undo a revocation
		authRec(t, root, AuthAdmit, p.String(), now.Add(time.Hour)),
	)
	if a.Admitted(p) || !a.Revoked(p) {
		t.Fatal("revoked peer still admitted")
	}
}

// An operator added out of order (its admissions arrive before the record
// that adds it) is still honoured.
func TestAuthStoreOrderIndependent(t *testing.T) {
	root, second := newOperator(t), newOperator(t)
	_, p := newKey(t)
	a := NewAuthStore("test", "")
	_ = a.AddRoots(OperatorIDOf(root))
	merge(t, a,
		authRec(t, second, AuthAdmit, p.String(), time.Now()),
		authRec(t, root, AuthOperatorAdd, OperatorIDOf(second), time.Now()),
	)
	if !a.Trusts(OperatorIDOf(second)) || !a.Admitted(p) {
		t.Fatal("operator added later in the batch not honoured")
	}
}

// Revoking an operator drops everything that rests on it: operators it added
// and members it admitted. Its own revocations still count (fail-safe).
func TestAuthStoreRevokedOperatorLosesItsAdditions(t *testing.T) {
	root, bad, accomplice := newOperator(t), newOperator(t), newOperator(t)
	_, byBad := newKey(t)
	_, byAccomplice := newKey(t)
	_, byRoot := newKey(t)
	a := NewAuthStore("test", "")
	_ = a.AddRoots(OperatorIDOf(root))
	now := time.Now()
	merge(t, a,
		authRec(t, root, AuthOperatorAdd, OperatorIDOf(bad), now),
		authRec(t, bad, AuthOperatorAdd, OperatorIDOf(accomplice), now),
		authRec(t, bad, AuthAdmit, byBad.String(), now),
		authRec(t, accomplice, AuthAdmit, byAccomplice.String(), now),
		authRec(t, root, AuthAdmit, byRoot.String(), now),
	)
	if !a.Admitted(byBad) || !a.Admitted(byAccomplice) {
		t.Fatal("setup: expected both admitted before the revocation")
	}

	changed := 0
	a.OnChange(func() { changed++ })
	merge(t, a,
		authRec(t, bad, AuthRevoke, byRoot.String(), now), // the bad key's own revocation stands
		authRec(t, root, AuthOperatorRevoke, OperatorIDOf(bad), now),
	)
	if changed == 0 {
		t.Fatal("OnChange not called")
	}
	if a.Trusts(OperatorIDOf(bad)) || a.Trusts(OperatorIDOf(accomplice)) {
		t.Fatal("revoked operator (or one it added) still trusted")
	}
	if a.Admitted(byBad) || a.Admitted(byAccomplice) {
		t.Fatal("members admitted by a revoked operator still admitted")
	}
	if a.Admitted(byRoot) {
		t.Fatal("revocation by a since-revoked operator should still count")
	}
	if !a.Trusts(OperatorIDOf(root)) {
		t.Fatal("root lost trust")
	}
}

func TestAuthStorePersistence(t *testing.T) {
	dir := t.TempDir()
	root := newOperator(t)
	_, p := newKey(t)
	a := NewAuthStore("test", dir)
	_ = a.AddRoots(OperatorIDOf(root))
	merge(t, a, authRec(t, root, AuthAdmit, p.String(), time.Now(), "mon"))

	b := NewAuthStore("test", dir)
	if err := b.Load(); err != nil {
		t.Fatal(err)
	}
	if !b.Admitted(p) || !reflect.DeepEqual(b.Roles(p), []string{"mon"}) || !b.Trusts(OperatorIDOf(root)) {
		t.Fatalf("reloaded state %+v", b.State())
	}
	if err := NewAuthStore("other", dir).Load(); err == nil {
		t.Fatal("loaded another cluster's auth state")
	}
}

func TestJoinTokenAndJoin(t *testing.T) {
	root := newOperator(t)
	dir := t.TempDir()
	self, err := LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, other := newKey(t)

	tok := JoinToken{Cluster: "test", Seeds: []string{"/ip4/127.0.0.1/tcp/1/p2p/" + other.String()}, Operators: []string{OperatorIDOf(root)}}

	// a token for someone else is refused
	tok.Records = []*SignedAuthRecord{authRec(t, root, AuthAdmit, other.String(), time.Now())}
	if _, err := Join(dir, tok); err == nil {
		t.Fatal("joined with a token admitting another peer")
	}

	tok.Records = append(tok.Records, authRec(t, root, AuthAdmit, self.String(), time.Now(), "mon"))
	enc, err := tok.Encode()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseJoinToken(enc)
	if err != nil {
		t.Fatal(err)
	}
	ad, err := Join(dir, parsed)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ad.Roles, []string{"mon"}) {
		t.Fatalf("admission %+v", ad)
	}
	jc, err := ReadJoinConfig(dir)
	if err != nil || jc == nil || jc.Cluster != "test" || len(jc.Seeds) != 1 {
		t.Fatalf("join config %+v %v", jc, err)
	}

	parsed.Cluster = "other"
	if _, err := Join(dir, parsed); err == nil {
		t.Fatal("joined a second cluster")
	}
}

func signCmd(t *testing.T, key ed25519.PrivateKey, cmd Command) *SignedCommand {
	t.Helper()
	if cmd.Cluster == "" {
		cmd.Cluster = "test"
	}
	sc, err := SignCommand(cmd, key)
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

func TestCommandVerifier(t *testing.T) {
	op, stranger := newOperator(t), newOperator(t)
	v := newCommandVerifier("test", func(id string) bool { return id == OperatorIDOf(op) })
	payload, _ := json.Marshal(ExecPayload{Command: "true"})
	base := Command{Type: CommandTypeExec, Payload: payload, Target: Target{All: true}}

	sc := signCmd(t, op, base)
	if _, err := v.accept(sc); err != nil {
		t.Fatal(err)
	}
	if _, err := v.accept(sc); !errors.Is(err, ErrCommandReplayed) {
		t.Fatalf("replay: %v", err)
	}
	// verify alone doesn't consume the command
	sc2 := signCmd(t, op, base)
	if _, err := v.verify(sc2); err != nil {
		t.Fatal(err)
	}
	if _, err := v.accept(sc2); err != nil {
		t.Fatalf("verify consumed the command: %v", err)
	}

	if _, err := v.verify(signCmd(t, stranger, base)); !errors.Is(err, ErrUntrustedOperator) {
		t.Fatalf("untrusted operator: %v", err)
	}

	other := base
	other.Cluster = "other"
	if _, err := v.verify(signCmd(t, op, other)); !errors.Is(err, ErrWrongCluster) {
		t.Fatalf("other cluster: %v", err)
	}

	old := base
	old.Timestamp = time.Now().Add(-2 * commandMaxSkew)
	if _, err := v.verify(signCmd(t, op, old)); !errors.Is(err, ErrCommandExpired) {
		t.Fatalf("old command: %v", err)
	}

	// retargeting a signed command breaks the signature
	tampered := signCmd(t, op, Command{Type: CommandTypeExec, Payload: payload, Target: Target{Hostnames: []string{"a"}}})
	tampered.Command = []byte(strings.Replace(string(tampered.Command), `"hostnames":["a"]`, `"all":true`, 1))
	if _, err := v.verify(tampered); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("tampered command: %v", err)
	}

	// an auth record signature can't be passed off as a command signature
	_, pid := newKey(t)
	ar := authRec(t, op, AuthAdmit, pid.String(), time.Now())
	if _, err := v.verify(&SignedCommand{Command: ar.Record, Signature: ar.Signature}); err == nil {
		t.Fatal("auth record accepted as a command")
	}
}
