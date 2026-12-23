package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// jobProtocol carries one jobRequest from the dispatching node to a member,
// then a stream of JobEvents back. Closing the stream early never affects the
// job: it keeps running on the member.
const jobProtocol protocol.ID = "/govern/job/1.0.0"

// maxJobStream bounds what a member can make us read on one job stream: the
// output events (maxJobOutput per stream) plus a final result repeating them.
const maxJobStream = 64 << 20

// jobRequest is the first (and only) message sent on a job stream. Exactly one
// of Start and Query is set.
type jobRequest struct {
	// Start asks the member to run a signed command as a new job.
	Start *SignedCommand `json:"start,omitempty"`
	// Query asks about an existing job.
	Query *SignedJobQuery `json:"query,omitempty"`
	// Follow keeps the stream open until the job finishes.
	Follow bool `json:"follow,omitempty"`
	// Output includes output events (all of them, from the start).
	Output bool `json:"output,omitempty"`
}

// ErrJobExists is returned when a command's ID was already dispatched here.
var ErrJobExists = errors.New("a job with this id was already dispatched from this node")

// jobRecord is the dispatching node's record of a job: who it was sent to and
// the last thing each target reported.
type jobRecord struct {
	ID        string       `json:"id"`
	Type      CommandType  `json:"type"`
	Operator  string       `json:"operator"`
	Target    Target       `json:"target"`
	Created   time.Time    `json:"created"`
	Unmatched []string     `json:"unmatched,omitempty"`
	Targets   []*jobTarget `json:"targets"`
	mu        sync.Mutex   // guards Targets' contents
	store     *dispatchStore
}

type jobTarget struct {
	PeerID   string `json:"peer_id"`
	Hostname string `json:"hostname"`
	// Accepted is set once the member confirmed it has the job.
	Accepted bool           `json:"accepted"`
	Result   *CommandResult `json:"result,omitempty"`
	// Error is the last failure talking to the member about this job.
	Error string `json:"error,omitempty"`
}

// status derives the JobStatus from the record.
func (r *jobRecord) status() *JobStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := &JobStatus{
		ID: r.ID, Type: r.Type, Operator: r.Operator, Target: r.Target, Created: r.Created,
		Results: []*CommandResult{}, Unmatched: r.Unmatched,
	}
	for _, t := range r.Targets {
		switch {
		case t.Result != nil:
			st.Results = append(st.Results, t.Result)
		case t.Accepted:
			st.Pending = append(st.Pending, PendingTarget{PeerID: t.PeerID, Hostname: t.Hostname, State: JobRunning, Error: t.Error})
		default:
			st.NoResponse = append(st.NoResponse, NoResponse{PeerID: t.PeerID, Hostname: t.Hostname, Error: t.Error})
		}
	}
	sort.Slice(st.Results, func(i, j int) bool { return st.Results[i].Hostname < st.Results[j].Hostname })
	sort.Slice(st.Pending, func(i, j int) bool { return st.Pending[i].Hostname < st.Pending[j].Hostname })
	sort.Slice(st.NoResponse, func(i, j int) bool { return st.NoResponse[i].Hostname < st.NoResponse[j].Hostname })
	return st
}

func (r *jobRecord) summary() JobSummary {
	st := r.status()
	return JobSummary{
		ID: r.ID, Type: r.Type, Operator: r.Operator, Created: r.Created,
		Targets:  len(st.Results) + len(st.Pending) + len(st.NoResponse),
		Finished: len(st.Results),
		Failed:   st.StartFailed(),
	}
}

// update changes one target under the record's lock and persists the record.
func (r *jobRecord) update(t *jobTarget, f func(t *jobTarget)) {
	r.mu.Lock()
	f(t)
	r.mu.Unlock()
	r.store.save(r)
}

// dispatchStore keeps the records of jobs this node dispatched, in
// <data-dir>/jobs/dispatched/<id>.json. Records are cached once loaded so
// concurrent starts/queries of one job share it.
type dispatchStore struct {
	dir       string // empty: memory only (tests)
	retention time.Duration
	svc       *Service

	mu      sync.Mutex
	records map[string]*jobRecord
	loaded  bool
}

func newDispatchStore(dir string, retention time.Duration, svc *Service) (*dispatchStore, error) {
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create job dir: %w", err)
		}
	}
	d := &dispatchStore{dir: dir, retention: max(retention, minJobRetention), svc: svc, records: map[string]*jobRecord{}}
	if retention <= 0 {
		d.retention = DefaultJobRetention
	}
	d.prune(time.Now())
	return d, nil
}

func (d *dispatchStore) path(id string) string { return filepath.Join(d.dir, id+".json") }

// create adds a new record; it fails if the ID is taken.
func (d *dispatchStore) create(r *jobRecord) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.records[r.ID] != nil {
		return ErrJobExists
	}
	if d.dir != "" {
		if _, err := os.Stat(d.path(r.ID)); err == nil {
			return ErrJobExists
		}
	}
	r.store = d
	d.records[r.ID] = r
	d.saveLocked(r)
	return nil
}

func (d *dispatchStore) get(id string) (*jobRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if r := d.records[id]; r != nil {
		return r, nil
	}
	if d.dir == "" || !validJobID(id) {
		return nil, ErrUnknownJob
	}
	r := &jobRecord{store: d}
	if err := readJSONFile(d.path(id), r); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrUnknownJob
		}
		return nil, err
	}
	d.records[id] = r
	return r, nil
}

// list returns every record, newest first.
func (d *dispatchStore) list() []*jobRecord {
	ids := map[string]bool{}
	d.mu.Lock()
	for id := range d.records {
		ids[id] = true
	}
	d.mu.Unlock()
	if d.dir != "" {
		for _, id := range jobFilesIn(d.dir) {
			ids[id] = true
		}
	}
	var out []*jobRecord
	for id := range ids {
		if r, err := d.get(id); err == nil {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

func (d *dispatchStore) save(r *jobRecord) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.saveLocked(r)
}

func (d *dispatchStore) saveLocked(r *jobRecord) {
	if d.dir == "" {
		return
	}
	r.mu.Lock()
	err := writeJSONFile(d.path(r.ID), r)
	r.mu.Unlock()
	if err != nil {
		d.svc.logger.Error().Err(err).Str("job", r.ID).Msg("failed to persist job record")
	}
}

// prune drops records older than the retention period.
func (d *dispatchStore) prune(now time.Time) {
	if d.dir == "" {
		return
	}
	for _, id := range jobFilesIn(d.dir) {
		var r jobRecord
		if readJSONFile(d.path(id), &r) != nil || now.Sub(r.Created) <= d.retention {
			continue
		}
		_ = os.Remove(d.path(id))
		d.mu.Lock()
		delete(d.records, id)
		d.mu.Unlock()
	}
}

// StartJob verifies a signed command, resolves its Target against the
// membership table and hands it unchanged to every matching member (including
// this node, if it matches), each of which verifies it itself and runs it as a
// job. Without opts.Follow it returns once every member has confirmed it took
// the job (or ctx expires); with it, once every member has finished. Either
// way the jobs keep running on the members; QueryJob reports on them later.
// emit, if set, receives every event as it arrives (output events only with
// opts.Output); it is called from one goroutine at a time.
func (s *Service) StartJob(ctx context.Context, sc *SignedCommand, opts JobOptions, emit func(JobEvent)) (*JobStatus, error) {
	cmd, err := s.cmds.verify(sc)
	if err != nil {
		return nil, err
	}
	if cmd.Target.IsEmpty() {
		return nil, errors.New("no target: select members by hostname, peer id or role, or target all")
	}

	var records []MemberRecord
	for _, ms := range s.table.Members() {
		records = append(records, ms.Record)
	}
	targets, unmatched := resolveTargets(cmd.Target, records, s.rolesOf)

	rec := &jobRecord{
		ID: cmd.ID, Type: cmd.Type, Operator: cmd.Operator, Target: cmd.Target,
		Created: time.Now().UTC(), Unmatched: unmatched,
	}
	for _, m := range targets {
		rec.Targets = append(rec.Targets, &jobTarget{PeerID: m.PeerID, Hostname: m.Hostname, Error: "not contacted"})
	}
	if err := s.dispatched.create(rec); err != nil {
		return nil, err
	}
	s.logger.Info().Str("job", cmd.ID).Str("type", string(cmd.Type)).Int("targets", len(targets)).Msg("dispatching job")

	req := jobRequest{Start: sc, Follow: opts.Follow, Output: opts.Output}
	s.fanOut(ctx, rec, rec.Targets, req, emit)
	return rec.status(), nil
}

// QueryJob reports on a job this node dispatched, asking its members for their
// current state (only those without a final result, unless opts.Output asks
// for everyone's output). opts and emit work as for StartJob.
func (s *Service) QueryJob(ctx context.Context, sq *SignedJobQuery, opts JobOptions, emit func(JobEvent)) (*JobStatus, error) {
	q, err := s.cmds.verifyQuery(sq)
	if err != nil {
		return nil, err
	}
	if q.JobID == "" {
		return nil, errors.New("no job id")
	}
	rec, err := s.dispatched.get(q.JobID)
	if err != nil {
		return nil, fmt.Errorf("%w %s: it was not dispatched from this node", err, q.JobID)
	}

	var ask []*jobTarget
	rec.mu.Lock()
	for _, t := range rec.Targets {
		if t.Result == nil || opts.Output {
			ask = append(ask, t)
		}
	}
	rec.mu.Unlock()

	req := jobRequest{Query: sq, Follow: opts.Follow, Output: opts.Output}
	s.fanOut(ctx, rec, ask, req, emit)
	return rec.status(), nil
}

// ListJobs lists the jobs this node dispatched, newest first, from its own
// records (members aren't asked).
func (s *Service) ListJobs(sq *SignedJobQuery) ([]JobSummary, error) {
	q, err := s.cmds.verifyQuery(sq)
	if err != nil {
		return nil, err
	}
	if q.JobID != "" {
		return nil, errors.New("a list query names no job")
	}
	out := []JobSummary{}
	for _, r := range s.dispatched.list() {
		out = append(out, r.summary())
	}
	return out, nil
}

// fanOut sends req to each target and folds the events they send back into
// rec. Opening streams is bounded by dispatchConcurrency; following them is
// not, so a long job on one member doesn't hold up the others.
func (s *Service) fanOut(ctx context.Context, rec *jobRecord, targets []*jobTarget, req jobRequest, emit func(JobEvent)) {
	var emitMu sync.Mutex
	safeEmit := func(ev JobEvent) {
		if emit == nil {
			return
		}
		emitMu.Lock()
		defer emitMu.Unlock()
		emit(ev)
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, dispatchConcurrency)
	for _, t := range targets {
		wg.Add(1)
		go func(t *jobTarget) {
			defer wg.Done()
			s.collect(ctx, rec, t, req, sem, safeEmit)
		}(t)
	}
	wg.Wait()
}

// collect talks to one target about one job.
func (s *Service) collect(ctx context.Context, rec *jobRecord, t *jobTarget, req jobRequest, sem chan struct{}, emit func(JobEvent)) {
	fail := func(err error) {
		rec.update(t, func(t *jobTarget) { t.Error = describeErr(err) })
	}

	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		fail(ctx.Err())
		return
	}
	released := false
	release := func() {
		if !released {
			released = true
			<-sem
		}
	}
	defer release()

	m, ok := s.memberRecord(t.PeerID)
	if !ok {
		fail(errors.New("no longer a member"))
		return
	}
	next, closeFn, err := s.openJob(ctx, m, req)
	if err != nil {
		fail(err)
		return
	}
	defer closeFn()

	for {
		ev, err := next()
		if err != nil {
			if errors.Is(err, io.EOF) && !req.Follow {
				return // the member said all it had to say
			}
			fail(err)
			return
		}
		release()
		ev.PeerID, ev.Hostname = t.PeerID, t.Hostname
		switch ev.Type {
		case EventState:
			rec.update(t, func(t *jobTarget) { t.Accepted, t.Error = true, "" })
		case EventResult:
			if ev.Result == nil {
				fail(errors.New("result event without a result"))
				return
			}
			// the result's peer must be the one we asked
			ev.Result.PeerID, ev.Result.Hostname = t.PeerID, t.Hostname
			rec.update(t, func(t *jobTarget) {
				t.Result, t.Error = ev.Result, ""
				t.Accepted = t.Accepted || ev.Result.State != JobRefused
			})
		case EventError:
			rec.update(t, func(t *jobTarget) { t.Error = ev.Error })
		}
		emit(ev)
		if ev.Type == EventResult || ev.Type == EventError {
			return
		}
	}
}

func describeErr(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out waiting for a response"
	}
	if errors.Is(err, io.EOF) {
		return "the member closed the stream before the job finished"
	}
	return err.Error()
}

func (s *Service) memberRecord(peerID string) (MemberRecord, bool) {
	pid, err := peer.Decode(peerID)
	if err != nil {
		return MemberRecord{}, false
	}
	ms, ok := s.table.Get(pid)
	return ms.Record, ok
}

// openJob sends req to member m (in-process when m is this node) and returns a
// function reading the events it sends back, and one that closes the stream.
func (s *Service) openJob(ctx context.Context, m MemberRecord, req jobRequest) (func() (JobEvent, error), func(), error) {
	if m.PeerID == s.host.ID().String() {
		pr, pw := io.Pipe()
		sctx, cancel := context.WithCancel(ctx)
		go func() {
			enc := json.NewEncoder(pw)
			pw.CloseWithError(s.serveJob(sctx, req, func(ev JobEvent) error { return enc.Encode(ev) }))
		}()
		dec := json.NewDecoder(pr)
		next := func() (JobEvent, error) {
			var ev JobEvent
			return ev, dec.Decode(&ev)
		}
		return next, func() { cancel(); _ = pr.Close() }, nil
	}

	pid, err := peer.Decode(m.PeerID)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid peer id: %w", err)
	}
	// a member we aren't connected to is probably down: don't let dialing
	// it eat a long timeout
	sctx := network.WithDialPeerTimeout(network.WithAllowLimitedConn(ctx, "govern-job"), rpcDialTimeout)
	stream, err := s.host.Host().NewStream(sctx, pid, jobProtocol)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, fmt.Errorf("open stream: %w", err)
	}
	// make a blocked read return when ctx ends
	stop := context.AfterFunc(ctx, func() { _ = stream.Reset() })
	closeFn := func() { stop(); _ = stream.Reset() }
	if err := json.NewEncoder(stream).Encode(req); err != nil {
		closeFn()
		return nil, nil, fmt.Errorf("send request: %w", err)
	}
	_ = stream.CloseWrite()

	dec := json.NewDecoder(io.LimitReader(stream, maxJobStream))
	next := func() (JobEvent, error) {
		var ev JobEvent
		if err := dec.Decode(&ev); err != nil {
			if ctx.Err() != nil {
				return ev, ctx.Err()
			}
			if errors.Is(err, io.EOF) {
				return ev, io.EOF
			}
			return ev, fmt.Errorf("read response: %w", err)
		}
		return ev, nil
	}
	return next, closeFn, nil
}

// handleJobStream serves a job stream from another member.
func (s *Service) handleJobStream(stream network.Stream) {
	defer stream.Close()
	_ = stream.SetReadDeadline(time.Now().Add(time.Minute))
	var req jobRequest
	if err := json.NewDecoder(io.LimitReader(stream, maxCommandSize)).Decode(&req); err != nil {
		s.logger.Warn().Err(err).Msg("failed to decode job request")
		_ = stream.Reset()
		return
	}
	_ = stream.SetReadDeadline(time.Time{})

	enc := json.NewEncoder(stream)
	send := func(ev JobEvent) error {
		_ = stream.SetWriteDeadline(time.Now().Add(time.Minute))
		return enc.Encode(ev)
	}
	if err := s.serveJob(s.ctx, req, send); err != nil {
		_ = stream.Reset()
	}
}

// serveJob answers one job request on this node: start the job, or report on
// it, sending events through send. An error means the stream should be reset.
func (s *Service) serveJob(ctx context.Context, req jobRequest, send func(JobEvent) error) error {
	var id string
	switch {
	case req.Start != nil:
		if res := s.startLocal(req.Start); res != nil { // refused
			return send(JobEvent{Type: EventResult, State: res.State, Result: res})
		}
		cmd, _ := req.Start.Open()
		id = cmd.ID
	case req.Query != nil:
		q, err := s.cmds.verifyQuery(req.Query)
		if err == nil && q.JobID == "" {
			err = errors.New("no job id")
		}
		if err != nil {
			return send(JobEvent{Type: EventError, Error: "refused: " + err.Error()})
		}
		id = q.JobID
	default:
		return send(JobEvent{Type: EventError, Error: "empty job request"})
	}

	err := s.jobs.follow(ctx, id, req.Output, req.Follow, send)
	if errors.Is(err, ErrUnknownJob) {
		return send(JobEvent{Type: EventError, Error: ErrUnknownJob.Error()})
	}
	return err
}
