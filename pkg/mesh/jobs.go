package mesh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"
)

// Jobs (ADR 0002 phase 3). Every command a node accepts runs as a job: it is
// detached from the stream that delivered it, its output and final result are
// persisted under <data-dir>/jobs/run/, and anyone holding an operator-signed
// query can read them later or follow them live. The node that dispatched the
// job keeps its own record of who was targeted (dispatch.go).

// JobState is where a job is in its life.
type JobState string

const (
	JobRunning     JobState = "running"
	JobSucceeded   JobState = "succeeded"
	JobFailed      JobState = "failed"
	JobCancelled   JobState = "cancelled"
	JobInterrupted JobState = "interrupted" // the node stopped while it ran
	JobRefused     JobState = "refused"     // never ran (signature, trust, target, replay); not persisted
)

const (
	// DefaultMaxRuntime caps a job whose command doesn't set MaxRuntime.
	DefaultMaxRuntime = time.Hour
	// DefaultJobRetention is how long finished jobs are kept on disk.
	DefaultJobRetention = 30 * 24 * time.Hour
	// minJobRetention keeps job records (which also block replays) well past
	// the command clock window.
	minJobRetention = time.Hour
	// maxJobOutput caps the captured output per stream (stdout, stderr).
	maxJobOutput = 8 << 20
	// jobStopGrace is how long Stop waits for cancelled jobs to record their
	// end before the daemon exits; the rest are marked interrupted on the
	// next start.
	jobStopGrace = 5 * time.Second
)

// runRecord is a job as the node running it persists it.
type runRecord struct {
	ID       string         `json:"id"`
	Type     CommandType    `json:"type"`
	Operator string         `json:"operator"`
	State    JobState       `json:"state"`
	Started  time.Time      `json:"started"`
	Result   *CommandResult `json:"result,omitempty"`
}

// jobRunner runs and remembers the jobs this node accepted.
type jobRunner struct {
	dir       string // empty: nothing persisted (tests)
	retention time.Duration
	logger    zerolog.Logger

	ctx    context.Context // cancelled by stop: running jobs are interrupted
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	running map[string]*runningJob
	known   map[string]bool // finished job IDs, when not persisted
}

func newJobRunner(dir string, retention time.Duration, logger zerolog.Logger) (*jobRunner, error) {
	if retention <= 0 {
		retention = DefaultJobRetention
	}
	retention = max(retention, minJobRetention)
	ctx, cancel := context.WithCancel(context.Background())
	r := &jobRunner{
		dir: dir, retention: retention, logger: logger,
		ctx: ctx, cancel: cancel,
		running: map[string]*runningJob{}, known: map[string]bool{},
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			cancel()
			return nil, fmt.Errorf("create job dir: %w", err)
		}
		if err := r.recover(); err != nil {
			cancel()
			return nil, err
		}
		r.prune(time.Now())
	}
	return r, nil
}

func (r *jobRunner) recordPath(id string) string { return jobFile(r.dir, id, ".json") }
func (r *jobRunner) logPath(id string) string    { return jobFile(r.dir, id, ".log") }

// recover marks jobs that were running when the node last stopped as
// interrupted.
func (r *jobRunner) recover() error {
	paths, err := filepath.Glob(filepath.Join(r.dir, "*.json"))
	if err != nil {
		return err
	}
	for _, p := range paths {
		var rec runRecord
		if err := readJSONFile(p, &rec); err != nil {
			r.logger.Warn().Err(err).Str("file", p).Msg("skipping unreadable job record")
			continue
		}
		if rec.State != JobRunning {
			continue
		}
		rec.State = JobInterrupted
		rec.Result = &CommandResult{
			ID: rec.ID, State: JobInterrupted, Started: rec.Started, Timestamp: time.Now().UTC(),
			Error: "interrupted: the node stopped while the job was running",
		}
		if err := writeJSONFile(p, rec); err != nil {
			return err
		}
	}
	return nil
}

// prune deletes finished jobs older than the retention period.
func (r *jobRunner) prune(now time.Time) {
	if r.dir == "" {
		return
	}
	paths, _ := filepath.Glob(filepath.Join(r.dir, "*.json"))
	for _, p := range paths {
		var rec runRecord
		if err := readJSONFile(p, &rec); err != nil || rec.State == JobRunning || rec.Result == nil {
			continue
		}
		if now.Sub(rec.Result.Timestamp) > r.retention {
			_ = os.Remove(p)
			_ = os.Remove(r.logPath(rec.ID))
		}
	}
}

// exists reports whether this node has (or had, within retention) a job with
// this ID. It backs the replay cache across restarts.
func (r *jobRunner) exists(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running[id] != nil || r.known[id] {
		return true
	}
	if r.dir == "" {
		return false
	}
	_, err := os.Stat(r.recordPath(id))
	return err == nil
}

// jobFunc does a job's work. It writes output through j.stdout/j.stderr and
// returns the result's output and error.
type jobFunc func(ctx context.Context, j *runningJob) (any, error)

// start runs a verified command as a new job and returns at once. The job ID
// must not exist yet (see exists).
func (r *jobRunner) start(cmd Command, self, hostname string, run jobFunc) (*runningJob, error) {
	j := &runningJob{
		id: cmd.ID, changed: make(chan struct{}),
		rec: runRecord{ID: cmd.ID, Type: cmd.Type, Operator: cmd.Operator, State: JobRunning, Started: time.Now().UTC()},
	}
	j.stdout = &outputWriter{j: j, stream: "stdout"}
	j.stderr = &outputWriter{j: j, stream: "stderr"}

	r.mu.Lock()
	if r.running[cmd.ID] != nil {
		r.mu.Unlock()
		return nil, ErrCommandReplayed
	}
	r.running[cmd.ID] = j
	r.mu.Unlock()

	if r.dir != "" {
		var err error
		if err = writeJSONFile(r.recordPath(j.id), j.rec); err == nil {
			j.log, err = os.OpenFile(r.logPath(j.id), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		}
		if err != nil {
			r.mu.Lock()
			delete(r.running, cmd.ID)
			r.mu.Unlock()
			return nil, fmt.Errorf("persist job: %w", err)
		}
	}

	ctx, cancel := context.WithTimeout(r.ctx, cmd.maxRuntime())
	j.cancel = cancel
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		defer cancel()
		out, err := r.safeRun(ctx, j, run)
		j.stdout.flush()
		j.stderr.flush()

		res := &CommandResult{
			ID: j.id, PeerID: self, Hostname: hostname,
			Started: j.rec.Started, Timestamp: time.Now().UTC(),
		}
		if out != nil {
			// keep partial output (e.g. a per-law apply report) even on failure
			res.Output, _ = json.Marshal(out)
		}
		switch {
		case j.wasCancelled():
			res.State, res.Error = JobCancelled, "cancelled by an operator"
		case r.ctx.Err() != nil:
			res.State, res.Error = JobInterrupted, "interrupted: the node is shutting down"
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			res.State, res.Error = JobFailed, fmt.Sprintf("exceeded max runtime of %s", cmd.maxRuntime())
		case err != nil:
			res.State, res.Error = JobFailed, err.Error()
		default:
			res.State, res.Success = JobSucceeded, true
		}
		r.finish(j, res)
	}()
	return j, nil
}

// safeRun keeps a panicking job from taking the node down.
func (r *jobRunner) safeRun(ctx context.Context, j *runningJob, run jobFunc) (out any, err error) {
	defer func() {
		if p := recover(); p != nil {
			r.logger.Error().Interface("panic", p).Str("job", j.id).Msg("job panicked")
			err = fmt.Errorf("job panicked: %v", p)
		}
	}()
	return run(ctx, j)
}

// finish records a job's result, persists it and wakes its followers.
func (r *jobRunner) finish(j *runningJob, res *CommandResult) {
	j.mu.Lock()
	j.rec.State = res.State
	j.rec.Result = res
	rec := j.rec
	if j.log != nil {
		_ = j.log.Close()
	}
	j.mu.Unlock()

	if r.dir != "" {
		if err := writeJSONFile(r.recordPath(j.id), rec); err != nil {
			r.logger.Error().Err(err).Str("job", j.id).Msg("failed to persist job result")
		}
	}
	j.notify()

	r.mu.Lock()
	delete(r.running, j.id)
	if r.dir == "" {
		r.known[j.id] = true
	}
	r.mu.Unlock()
	r.logger.Info().Str("job", j.id).Str("state", string(res.State)).Msg("job finished")
}

// cancelJob stops a running job.
func (r *jobRunner) cancelJob(id string) error {
	r.mu.Lock()
	j := r.running[id]
	r.mu.Unlock()
	if j == nil {
		rec, err := r.load(id)
		if err != nil {
			return err
		}
		return fmt.Errorf("job already %s", rec.State)
	}
	j.mu.Lock()
	j.cancelled = true
	j.mu.Unlock()
	j.cancel()
	return nil
}

// load reads a finished job's record from disk.
func (r *jobRunner) load(id string) (runRecord, error) {
	var rec runRecord
	if r.dir == "" || !validJobID(id) {
		return rec, ErrUnknownJob
	}
	if err := readJSONFile(r.recordPath(id), &rec); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return rec, ErrUnknownJob
		}
		return rec, err
	}
	return rec, nil
}

// follow sends a job's events: its output so far (if output), then either its
// final result, or — while it runs — its state, followed (if follow) by every
// new event until it finishes. The state event comes first so the asker knows
// the job is running even if it stops waiting before the end. send's errors
// end it.
func (r *jobRunner) follow(ctx context.Context, id string, output, follow bool, send func(JobEvent) error) error {
	r.mu.Lock()
	j := r.running[id]
	r.mu.Unlock()
	if j == nil {
		return r.replay(id, output, send)
	}

	next, sentState := 0, false
	for {
		evs, res, changed := j.snapshot(next)
		next += len(evs)
		if output {
			for _, ev := range evs {
				if err := send(ev); err != nil {
					return err
				}
			}
		}
		if res != nil {
			return send(JobEvent{Type: EventResult, State: res.State, Result: res})
		}
		if !sentState {
			if err := send(JobEvent{Type: EventState, State: JobRunning}); err != nil {
				return err
			}
			sentState = true
		}
		if !follow {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// replay sends a finished job's persisted output and result.
func (r *jobRunner) replay(id string, output bool, send func(JobEvent) error) error {
	rec, err := r.load(id)
	if err != nil {
		return err
	}
	if output {
		if f, err := os.Open(r.logPath(id)); err == nil {
			dec := json.NewDecoder(bufio.NewReader(f))
			for {
				var ev JobEvent
				if dec.Decode(&ev) != nil {
					break
				}
				if err := send(ev); err != nil {
					f.Close()
					return err
				}
			}
			f.Close()
		}
	}
	if rec.Result == nil {
		// a running record on disk but not in memory can only be a job that
		// is just starting or finishing; report what we know
		return send(JobEvent{Type: EventState, State: rec.State})
	}
	return send(JobEvent{Type: EventResult, State: rec.State, Result: rec.Result})
}

// stop interrupts running jobs and waits briefly for them to record it.
func (r *jobRunner) stop() {
	r.cancel()
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(jobStopGrace):
		r.logger.Warn().Msg("some jobs did not stop in time; they will show as interrupted")
	}
}

// runningJob is a job in progress.
type runningJob struct {
	id     string
	cancel context.CancelFunc
	stdout *outputWriter
	stderr *outputWriter

	mu        sync.Mutex
	rec       runRecord
	cancelled bool
	events    []JobEvent    // output events so far
	changed   chan struct{} // closed and replaced on every new event
	log       *os.File      // persisted output events, one JSON object per line
}

func (j *runningJob) wasCancelled() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cancelled
}

// snapshot returns the events after index from, the result if the job has
// finished, and a channel that is closed when anything changes.
func (j *runningJob) snapshot(from int) ([]JobEvent, *CommandResult, <-chan struct{}) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.events[from:]), j.rec.Result, j.changed
}

// emit records an output event. Caller must not hold j.mu.
func (j *runningJob) emit(ev JobEvent) {
	j.mu.Lock()
	j.events = append(j.events, ev)
	if j.log != nil {
		line, _ := json.Marshal(ev)
		_, _ = j.log.Write(append(line, '\n'))
	}
	close(j.changed)
	j.changed = make(chan struct{})
	j.mu.Unlock()
}

// notify wakes followers after the result was set.
func (j *runningJob) notify() {
	j.mu.Lock()
	close(j.changed)
	j.changed = make(chan struct{})
	j.mu.Unlock()
}

// outputWriter captures one output stream of a job: it emits output events
// (never splitting a UTF-8 sequence across events) and keeps up to
// maxJobOutput bytes for the final result.
type outputWriter struct {
	j      *runningJob
	stream string

	mu        sync.Mutex
	buf       bytes.Buffer
	pending   []byte // an incomplete UTF-8 sequence held for the next write
	truncated bool
}

func (w *outputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	data := append(w.pending, p...)
	cut := utf8Boundary(data)
	w.pending = slices.Clone(data[cut:])
	w.write(data[:cut])
	return len(p), nil
}

// flush emits whatever is held back.
func (w *outputWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.write(w.pending)
	w.pending = nil
}

func (w *outputWriter) write(data []byte) {
	if len(data) == 0 || w.truncated {
		return
	}
	if room := maxJobOutput - w.buf.Len(); len(data) > room {
		data = data[:room]
		w.truncated = true
	}
	w.buf.Write(data)
	w.j.emit(JobEvent{Type: EventOutput, Stream: w.stream, Data: string(data)})
}

func (w *outputWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *outputWriter) Truncated() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.truncated
}

// utf8Boundary returns the length of data without a trailing incomplete UTF-8
// sequence.
func utf8Boundary(data []byte) int {
	for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if utf8.FullRune(data[i:]) {
				return len(data)
			}
			return i
		}
	}
	return len(data)
}

// jobFile is the path of a job's file in dir. IDs are checked by validJobID
// before they get here; cleaning them as a rooted path means one that wasn't
// still can't escape dir.
func jobFile(dir, id, ext string) string {
	return filepath.Join(dir, filepath.Clean("/"+id)+ext)
}

// writeJSONFile writes v atomically (temp file + rename).
func writeJSONFile(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSONFile(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// jobFilesIn lists the job IDs with a record in dir.
func jobFilesIn(dir string) []string {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	ids := make([]string, 0, len(paths))
	for _, p := range paths {
		ids = append(ids, strings.TrimSuffix(filepath.Base(p), ".json"))
	}
	return ids
}
