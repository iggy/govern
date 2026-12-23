package mesh

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/rs/zerolog"
)

// These tests run real libp2p nodes on loopback with mDNS off, so nodes only
// find each other through seeds and the membership table — the situation of
// nodes on separate subnets that ADR 0002 was written about.

type testNode struct {
	*Service
	dataDir string
	cancel  context.CancelFunc
	stopped context.Context
}

// testCluster is an operator with the nodes it has admitted. Every node it
// starts joins with a token holding every admission issued so far, and new
// admissions are also handed to running nodes, as `mesh admit` does.
type testCluster struct {
	t       *testing.T
	op      ed25519.PrivateKey
	records []*SignedAuthRecord
	running []*testNode
}

func newCluster(t *testing.T) *testCluster {
	return &testCluster{t: t, op: newOperator(t)}
}

// publish hands auth records to every running node.
func (c *testCluster) publish(recs ...*SignedAuthRecord) {
	c.t.Helper()
	c.records = append(c.records, recs...)
	for _, n := range c.running {
		if n.ctx().Err() == nil {
			if _, err := n.PublishAuth(context.Background(), recs); err != nil {
				c.t.Fatal(err)
			}
		}
	}
}

func (c *testCluster) sign(kind AuthKind, subject string, roles ...string) *SignedAuthRecord {
	c.t.Helper()
	s, err := SignAuthRecord(AuthRecord{Kind: kind, Cluster: "test", Subject: subject, Roles: roles}, c.op)
	if err != nil {
		c.t.Fatal(err)
	}
	return s
}

// admit creates dataDir's identity (if needed) and admits it.
func (c *testCluster) admit(dataDir string, roles ...string) peer.ID {
	c.t.Helper()
	pid, err := LoadOrCreateIdentity(dataDir)
	if err != nil {
		c.t.Fatal(err)
	}
	c.publish(c.sign(AuthAdmit, pid.String(), roles...))
	return pid
}

// start admits dataDir if it isn't yet, joins it, and starts a node.
func (c *testCluster) start(dataDir string, listen []string, seeds ...string) *testNode {
	c.t.Helper()
	pid, err := LoadOrCreateIdentity(dataDir)
	if err != nil {
		c.t.Fatal(err)
	}
	st := NewAuthStore("test", "")
	_ = st.AddRoots(OperatorIDOf(c.op))
	_, _ = st.Merge(c.records)
	if !st.Admitted(pid) && !st.Revoked(pid) {
		c.admit(dataDir)
	}
	if _, err := Join(dataDir, JoinToken{Cluster: "test", Operators: []string{OperatorIDOf(c.op)}, Records: c.records}); err != nil {
		c.t.Fatal(err)
	}
	n := startNode(c.t, dataDir, listen, seeds...)
	c.running = append(c.running, n)
	return n
}

// node starts a new node in a fresh data dir.
func (c *testCluster) node(seeds ...string) *testNode {
	c.t.Helper()
	return c.start(c.t.TempDir(), nil, seeds...)
}

// command signs a command as this cluster's operator.
func (c *testCluster) command(cmd Command) *SignedCommand {
	c.t.Helper()
	return signCmd(c.t, c.op, cmd)
}

func startNode(t *testing.T, dataDir string, listen []string, seeds ...string) *testNode {
	t.Helper()
	if listen == nil {
		listen = []string{"/ip4/127.0.0.1/tcp/0", "/ip4/127.0.0.1/udp/0/quic-v1"}
	}
	ctx, cancel := context.WithCancel(context.Background())
	svc, err := NewService(ctx, Config{
		ListenAddrs: listen,
		Seeds:       seeds,
		Cluster:     "test",
		DataDir:     dataDir,
		DisableMDNS: true,
	}, zerolog.Nop())
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if err := svc.Start(ctx); err != nil {
		cancel()
		t.Fatal(err)
	}
	n := &testNode{Service: svc, dataDir: dataDir, cancel: cancel}
	n.stopped = ctx
	t.Cleanup(n.stop)
	return n
}

func (n *testNode) ctx() context.Context { return n.stopped }

func (n *testNode) stop() {
	n.cancel()
	_ = n.Stop()
}

// seedAddr returns a dialable multiaddr for n.
func (n *testNode) seedAddr() string {
	return fmt.Sprintf("%s/p2p/%s", n.host.Addrs()[0], n.ID())
}

func (n *testNode) connectedTo(o *testNode) bool {
	c := n.host.Connectedness(o.ID())
	return c == network.Connected || c == network.Limited
}

func (n *testNode) knows(o *testNode) bool {
	_, ok := n.table.Get(o.ID())
	return ok
}

// fullMesh reports whether every node knows and is connected to every other.
func fullMesh(nodes ...*testNode) bool {
	for _, a := range nodes {
		for _, b := range nodes {
			if a != b && (!a.knows(b) || !a.connectedTo(b)) {
				return false
			}
		}
	}
	return true
}

func eventually(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", within, what)
}

func execCmd(target Target) Command {
	p, _ := json.Marshal(ExecPayload{Command: "echo", Args: []string{"hi"}})
	return Command{Type: CommandTypeExec, Payload: p, Target: target}
}

func TestMeshFormsThroughOneSeed(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	d := c.node(a.seedAddr())

	// b and d only know a, yet must find and connect to each other
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b, d) })

	if got := len(a.GetNodes()); got != 3 {
		t.Fatalf("seed lists %d members, want 3", got)
	}

	// targeted RPC between the two joiners works
	resp, err := dispatch(t, b, c.command(execCmd(Target{PeerIDs: []string{d.ID().String()}})), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 || resp.Results[0].PeerID != d.ID().String() || !resp.Results[0].Success {
		t.Fatalf("unexpected response %+v", resp)
	}
	var out ExecResult
	_ = json.Unmarshal(resp.Results[0].Output, &out)
	if out.Stdout != "hi\n" {
		t.Fatalf("stdout %q", out.Stdout)
	}
}

func TestDispatchAllFinishesWhenEveryoneAnswers(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	d := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b, d) })

	start := time.Now()
	resp, err := dispatch(t, d, c.command(execCmd(Target{All: true})), 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("dispatch took %s; it should not wait out the 30s timeout", elapsed)
	}
	if len(resp.Results) != 3 || len(resp.NoResponse) != 0 || resp.Failed() {
		t.Fatalf("unexpected response %+v", resp)
	}
}

func TestDispatchReportsNonRespondersAndUnmatched(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b) })
	b.stop()

	cmd := execCmd(Target{PeerIDs: []string{a.ID().String(), b.ID().String(), "not-a-member"}})
	resp, err := dispatch(t, a, c.command(cmd), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 || resp.Results[0].PeerID != a.ID().String() {
		t.Fatalf("results %+v", resp.Results)
	}
	if len(resp.NoResponse) != 1 || resp.NoResponse[0].PeerID != b.ID().String() {
		t.Fatalf("no_response %+v", resp.NoResponse)
	}
	if len(resp.Unmatched) != 1 || resp.Unmatched[0] != "not-a-member" {
		t.Fatalf("unmatched %+v", resp.Unmatched)
	}
	if !resp.Failed() {
		t.Fatal("response should count as failed")
	}

	// offline members stay in the table
	if !a.knows(b) {
		t.Fatal("offline member dropped from the table")
	}
}

func TestDispatchRequiresTarget(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	if _, err := a.StartJob(context.Background(), c.command(execCmd(Target{})), JobOptions{}, nil); err == nil {
		t.Fatal("empty target should be rejected, not treated as everyone")
	}
}

func TestReceiverRejectsCommandNotTargetedAtIt(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b) })

	// bypass target resolution: send b a command addressed to someone else
	r := sendStart(t, a, b, c.command(execCmd(Target{Hostnames: []string{"someone-else"}})))
	if r.Success || r.Output != nil || r.State != JobRefused {
		t.Fatalf("receiver ran a command not addressed to it: %+v", r)
	}
}

// A command must be signed by a trusted operator, wherever it enters: the
// dispatching node, the receiving node, or the local control path.
func TestCommandsNeedTrustedOperatorSignature(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b) })

	stranger := signCmd(t, newOperator(t), execCmd(Target{All: true}))
	if _, err := a.StartJob(context.Background(), stranger, JobOptions{Follow: true}, nil); !errors.Is(err, ErrUntrustedOperator) {
		t.Fatalf("dispatch of a stranger's command: %v", err)
	}
	if r := a.startLocal(stranger); r == nil || r.Success {
		t.Fatalf("local execution of a stranger's command: %+v", r)
	}
	// a malicious member forwarding it directly is refused by the receiver
	if r := sendStart(t, a, b, stranger); r.Success || r.Output != nil {
		t.Fatalf("receiver ran a stranger's command: %+v", r)
	}

	// a replayed command runs once
	sc := c.command(execCmd(Target{All: true}))
	if r := sendStart(t, b, b, sc); !r.Success {
		t.Fatalf("first run: %+v", r)
	}
	if r := sendStart(t, a, b, sc); r.Success || r.State != JobRefused {
		t.Fatal("replayed command ran again")
	}
}

// A node without an admission record can't connect to members, even with a
// valid identity, a member as its seed, and the right cluster name.
func TestStrangerCannotJoin(t *testing.T) {
	c := newCluster(t)
	a := c.node()

	other := newCluster(t) // a different operator admits the stranger
	s := other.node(a.seedAddr())

	time.Sleep(3 * time.Second)
	if a.connectedTo(s) || s.connectedTo(a) || a.knows(s) {
		t.Fatal("stranger got into the mesh")
	}
	resp, err := dispatch(t, s, other.command(execCmd(Target{PeerIDs: []string{a.ID().String()}})), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 0 {
		t.Fatalf("stranger reached a member: %+v", resp)
	}
}

// A node that isn't admitted can't even start.
func TestStartRequiresJoin(t *testing.T) {
	dir := t.TempDir()
	_, err := NewService(context.Background(), Config{Cluster: "test", DataDir: dir, DisableMDNS: true,
		ListenAddrs: []string{"/ip4/127.0.0.1/tcp/0"}}, zerolog.Nop())
	if !errors.Is(err, ErrNotJoined) {
		t.Fatalf("got %v, want ErrNotJoined", err)
	}
}

// A node admitted while the mesh runs (mesh admit → gossip) can join through
// any member, and everyone accepts it.
func TestAdmissionWhileRunning(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b) })

	dir := t.TempDir()
	pid := c.admit(dir, "mon") // published to a and b
	eventually(t, 5*time.Second, "admission to spread", func() bool {
		return a.auth.Admitted(pid) && b.auth.Admitted(pid)
	})
	d := c.start(dir, nil, b.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b, d) })

	resp, err := dispatch(t, a, c.command(execCmd(Target{Roles: []string{"mon"}})), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Results) != 1 || resp.Results[0].PeerID != d.ID().String() || !resp.Results[0].Success {
		t.Fatalf("role dispatch %+v", resp)
	}
}

func TestRevocationEvictsMember(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	d := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b, d) })

	// revoke d, issued at a only; b learns it by gossip
	c.records = append(c.records, c.sign(AuthRevoke, d.ID().String()))
	if _, err := a.PublishAuth(context.Background(), c.records[len(c.records)-1:]); err != nil {
		t.Fatal(err)
	}
	eventually(t, 10*time.Second, "revoked member to be dropped", func() bool {
		return !a.knows(d) && !b.knows(d) && !a.connectedTo(d) && !b.connectedTo(d)
	})
	// and it stays out
	time.Sleep(3 * time.Second)
	if a.connectedTo(d) || b.connectedTo(d) {
		t.Fatal("revoked member reconnected")
	}
	if !fullMesh(a, b) {
		t.Fatal("remaining members lost each other")
	}
}

// A restarted seed used to leave it alone forever. Now it comes back on new
// ports and the persisted table lets it reconnect to everyone.
func TestSeedRestartRejoins(t *testing.T) {
	c := newCluster(t)
	seedDir := t.TempDir()
	a := c.start(seedDir, nil)
	b := c.node(a.seedAddr())
	d := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b, d) })

	a.stop()
	a2 := startNode(t, seedDir, nil) // no seeds: members.json only, new random ports
	if a2.ID() != a.ID() {
		t.Fatal("identity not persisted")
	}
	eventually(t, 20*time.Second, "mesh to re-form after seed restart", func() bool { return fullMesh(a2, b, d) })
}

// A node started while its only seed was down used to stay alone forever. Now
// it keeps retrying.
func TestNodeStartedBeforeSeedJoinsLater(t *testing.T) {
	c := newCluster(t)
	seedDir := t.TempDir()
	seedID := c.admit(seedDir) // fix the seed's PeerID in advance
	port := freeTCPPort(t)
	seedListen := fmt.Sprintf("/ip4/127.0.0.1/tcp/%d", port)

	b := c.node(fmt.Sprintf("%s/p2p/%s", seedListen, seedID))
	time.Sleep(3 * time.Second) // let a few dials fail

	a := c.start(seedDir, []string{seedListen})
	eventually(t, 30*time.Second, "late seed to be found", func() bool { return fullMesh(a, b) })
}

// dispatch starts a job and waits for it to finish everywhere.
func dispatch(t *testing.T, n *testNode, sc *SignedCommand, timeout time.Duration) (*JobStatus, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return n.StartJob(ctx, sc, JobOptions{Follow: true}, nil)
}

// sendStart hands a signed command straight to member to (bypassing target
// resolution, as a malicious member could) and waits for its result.
func sendStart(t *testing.T, from, to *testNode, sc *SignedCommand) *CommandResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rec, ok := from.table.Get(to.ID())
	if !ok {
		t.Fatalf("%s doesn't know %s", from.ID(), to.ID())
	}
	next, closeFn, err := from.openJob(ctx, rec.Record, jobRequest{Start: sc, Follow: true})
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	for {
		ev, err := next()
		if err != nil {
			t.Fatal(err)
		}
		if ev.Type == EventResult {
			return ev.Result
		}
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
