package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func shCmd(target Target, script string) Command {
	p, _ := json.Marshal(ExecPayload{Command: "sh", Args: []string{"-c", script}})
	return Command{Type: CommandTypeExec, Payload: p, Target: target}
}

func (c *testCluster) query(jobID string) *SignedJobQuery {
	c.t.Helper()
	sq, err := SignJobQuery(JobQuery{Cluster: "test", JobID: jobID}, c.op)
	if err != nil {
		c.t.Fatal(err)
	}
	return sq
}

func jobID(t *testing.T, sc *SignedCommand) string {
	t.Helper()
	cmd, err := sc.Open()
	if err != nil {
		t.Fatal(err)
	}
	return cmd.ID
}

func queryJob(t *testing.T, n *testNode, sq *SignedJobQuery, opts JobOptions, timeout time.Duration) *JobStatus {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	st, err := n.QueryJob(ctx, sq, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// An async start returns once members have the job; a query later collects
// the results, and a following query streams output as it is produced.
func TestAsyncJobThenQuery(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b) })

	sc := c.command(shCmd(Target{All: true}, "echo out; echo err >&2; sleep 1; echo done"))
	id := jobID(t, sc)
	start := time.Now()
	st, err := a.StartJob(context.Background(), sc, JobOptions{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 900*time.Millisecond {
		t.Fatalf("async start waited for the job (%s)", time.Since(start))
	}
	if len(st.Pending) != 2 || st.Done() || st.StartFailed() {
		t.Fatalf("after async start: %+v", st)
	}

	// follow with output: every member's stdout and stderr, then results
	var mu sync.Mutex
	got := map[string]string{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err = a.QueryJob(ctx, c.query(id), JobOptions{Follow: true, Output: true}, func(ev JobEvent) {
		mu.Lock()
		defer mu.Unlock()
		if ev.Type == EventOutput {
			got[ev.Hostname+"/"+ev.PeerID+"/"+ev.Stream] += ev.Data
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if !st.Done() || st.Failed() || len(st.Results) != 2 {
		t.Fatalf("after waiting: %+v", st)
	}
	for _, n := range []*testNode{a, b} {
		key := n.hostname + "/" + n.ID().String()
		if got[key+"/stdout"] != "out\ndone\n" || got[key+"/stderr"] != "err\n" {
			t.Fatalf("output from %s: %q", key, got)
		}
	}
	var out ExecResult
	_ = json.Unmarshal(st.Results[0].Output, &out)
	if out.Stdout != "out\ndone\n" || out.Stderr != "err\n" || st.Results[0].State != JobSucceeded {
		t.Fatalf("result %+v / %+v", st.Results[0], out)
	}

	// a finished job's output is replayed from disk
	got = map[string]string{}
	if _, err := a.QueryJob(ctx, c.query(id), JobOptions{Output: true}, func(ev JobEvent) {
		if ev.Type == EventOutput {
			got[ev.PeerID+ev.Stream] += ev.Data
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got[b.ID().String()+"stdout"] != "out\ndone\n" {
		t.Fatalf("replayed output %q", got)
	}

	list, err := a.ListJobs(c.query(""))
	if err != nil || len(list) != 1 || list[0].ID != id || list[0].Finished != 2 {
		t.Fatalf("list %+v, %v", list, err)
	}
}

// Reading jobs needs a trusted operator's signature, at the dispatching node
// and at each member.
func TestJobQueriesNeedTrustedOperator(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b) })

	sc := c.command(execCmd(Target{All: true}))
	if _, err := dispatch(t, a, sc, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	stranger, _ := SignJobQuery(JobQuery{Cluster: "test", JobID: jobID(t, sc)}, newOperator(t))
	if _, err := a.QueryJob(context.Background(), stranger, JobOptions{}, nil); !errors.Is(err, ErrUntrustedOperator) {
		t.Fatalf("query by a stranger: %v", err)
	}
	if _, err := a.ListJobs(stranger); err == nil {
		t.Fatal("list by a stranger allowed")
	}
	// a member forwarding a stranger's query straight to b gets nothing
	rec, _ := a.table.Get(b.ID())
	next, closeFn, err := a.openJob(context.Background(), rec.Record, jobRequest{Query: stranger, Output: true})
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	ev, err := next()
	if err != nil || ev.Type != EventError || !strings.Contains(ev.Error, "refused") {
		t.Fatalf("stranger query at member: %+v, %v", ev, err)
	}
}

func TestCancelJob(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b) })

	sc := c.command(shCmd(Target{All: true}, "sleep 30 & wait"))
	id := jobID(t, sc)
	if _, err := a.StartJob(context.Background(), sc, JobOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(CancelPayload{JobID: id})
	cancelCmd := c.command(Command{Type: CommandTypeCancel, Payload: payload, Target: Target{All: true}})
	res, err := dispatch(t, a, cancelCmd, 10*time.Second)
	if err != nil || res.Failed() {
		t.Fatalf("cancel: %+v, %v", res, err)
	}

	start := time.Now()
	st := queryJob(t, a, c.query(id), JobOptions{Follow: true}, 10*time.Second)
	if !st.Done() || len(st.Results) != 2 || time.Since(start) > 5*time.Second {
		t.Fatalf("cancelled job: %+v", st)
	}
	for _, r := range st.Results {
		if r.State != JobCancelled || r.Success {
			t.Fatalf("result %+v", r)
		}
	}

	// cancelling a finished job fails
	cancelCmd = c.command(Command{Type: CommandTypeCancel, Payload: payload, Target: Target{All: true}})
	if res, _ := dispatch(t, a, cancelCmd, 10*time.Second); !res.Failed() {
		t.Fatal("cancel of a finished job succeeded")
	}
}

// A member that is still running a job when the dispatcher stops waiting is
// pending, not a non-responder.
func TestWaitTimeoutLeavesJobPending(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	b := c.node(a.seedAddr())
	eventually(t, 15*time.Second, "full mesh", func() bool { return fullMesh(a, b) })

	st, err := dispatch(t, a, c.command(shCmd(Target{All: true}, "sleep 3")), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Pending) != 2 || len(st.NoResponse) != 0 || st.Done() {
		t.Fatalf("%+v", st)
	}
}

func TestJobMaxRuntime(t *testing.T) {
	c := newCluster(t)
	a := c.node()
	cmd := shCmd(Target{All: true}, "sleep 30")
	cmd.MaxRuntime = 1
	st, err := dispatch(t, a, c.command(cmd), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Results) != 1 || st.Results[0].State != JobFailed || !strings.Contains(st.Results[0].Error, "max runtime") {
		t.Fatalf("%+v", st.Results)
	}
}

// Jobs and their records survive a restart: running ones become interrupted,
// finished ones keep their results, and their IDs still can't be replayed.
func TestJobsSurviveRestart(t *testing.T) {
	c := newCluster(t)
	dir := t.TempDir()
	a := c.start(dir, nil)

	done := c.command(execCmd(Target{All: true}))
	if st, err := dispatch(t, a, done, 10*time.Second); err != nil || st.Failed() {
		t.Fatalf("%+v, %v", st, err)
	}
	running := c.command(shCmd(Target{All: true}, "sleep 30"))
	if _, err := a.StartJob(context.Background(), running, JobOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	a.stop()

	a2 := startNode(t, dir, nil)
	st := queryJob(t, a2, c.query(jobID(t, running)), JobOptions{Follow: true}, 10*time.Second)
	if len(st.Results) != 1 || st.Results[0].State != JobInterrupted {
		t.Fatalf("running job after restart: %+v", st)
	}
	st = queryJob(t, a2, c.query(jobID(t, done)), JobOptions{}, 10*time.Second)
	if len(st.Results) != 1 || st.Results[0].State != JobSucceeded {
		t.Fatalf("finished job after restart: %+v", st)
	}
	// the in-memory replay cache is gone, but the job record still refuses it
	if r := a2.startLocal(done); r == nil || r.State != JobRefused {
		t.Fatalf("replay after restart: %+v", r)
	}
}

func TestUTF8Boundary(t *testing.T) {
	euro := []byte("€") // 3 bytes
	for _, tc := range []struct {
		in   []byte
		want int
	}{
		{[]byte("abc"), 3},
		{append([]byte("a"), euro...), 4},
		{append([]byte("a"), euro[:1]...), 1},
		{append([]byte("a"), euro[:2]...), 1},
		{[]byte{}, 0},
		{[]byte{0xff}, 1}, // invalid, not a partial rune: pass through
	} {
		if got := utf8Boundary(tc.in); got != tc.want {
			t.Errorf("utf8Boundary(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestOutputWriterKeepsRunesAndCaps(t *testing.T) {
	j := &runningJob{changed: make(chan struct{})}
	w := &outputWriter{j: j, stream: "stdout"}
	euro := []byte("€")
	_, _ = w.Write(append([]byte("a"), euro[:1]...))
	_, _ = w.Write(euro[1:])
	w.flush()
	var joined string
	for _, ev := range j.events {
		joined += ev.Data
		if !strings.HasPrefix(ev.Data, "a") && !strings.HasPrefix(ev.Data, "€") {
			t.Fatalf("event split a rune: %q", ev.Data)
		}
	}
	if joined != "a€" || w.String() != "a€" {
		t.Fatalf("got %q / %q", joined, w.String())
	}

	_, _ = w.Write(make([]byte, maxJobOutput))
	if !w.Truncated() || len(w.String()) != maxJobOutput {
		t.Fatalf("truncated=%v len=%d", w.Truncated(), len(w.String()))
	}
}

func TestJobRunnerPrunesOldJobs(t *testing.T) {
	dir := t.TempDir()
	r, err := newJobRunner(dir, time.Hour, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	old := runRecord{ID: "old", State: JobSucceeded, Result: &CommandResult{ID: "old", Timestamp: time.Now().Add(-2 * time.Hour)}}
	fresh := runRecord{ID: "fresh", State: JobSucceeded, Result: &CommandResult{ID: "fresh", Timestamp: time.Now()}}
	running := runRecord{ID: "running", State: JobRunning, Started: time.Now().Add(-48 * time.Hour)}
	for _, rec := range []runRecord{old, fresh, running} {
		if err := writeJSONFile(r.recordPath(rec.ID), rec); err != nil {
			t.Fatal(err)
		}
	}
	r.prune(time.Now())
	if r.exists("old") || !r.exists("fresh") || !r.exists("running") {
		t.Fatalf("old=%v fresh=%v running=%v", r.exists("old"), r.exists("fresh"), r.exists("running"))
	}
}

func TestJobFileStaysInDir(t *testing.T) {
	for id, want := range map[string]string{
		"job.1_x-y":     "/data/jobs/job.1_x-y.json",
		"../../etc/foo": "/data/jobs/etc/foo.json",
	} {
		if got := jobFile("/data/jobs", id, ".json"); got != want {
			t.Errorf("%q: got %s, want %s", id, got, want)
		}
	}
}

func TestJobIDsMustBeFileSafe(t *testing.T) {
	for _, id := range []string{"", "../x", ".hidden", "a/b", strings.Repeat("a", 129)} {
		if validJobID(id) {
			t.Errorf("%q accepted", id)
		}
	}
	for _, id := range []string{"0b7c1e9a-2f4d-4c1b-9b0e-1d2c3b4a5f60", "job.1_x-y"} {
		if !validJobID(id) {
			t.Errorf("%q refused", id)
		}
	}
}
