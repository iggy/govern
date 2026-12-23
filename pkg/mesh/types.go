package mesh

import (
	"context"
	"encoding/json"
	"time"
)

type CommandType string

const (
	CommandTypeExec      CommandType = "exec"
	CommandTypeFacts     CommandType = "facts"
	CommandTypeApplyLaws CommandType = "apply_laws"
	// CommandTypeCancel stops a running job (CancelPayload) on its targets.
	CommandTypeCancel CommandType = "cancel"
)

// Command is the unit of work dispatched across the mesh. An operator signs it
// (see SignCommand); the node it is handed to resolves Target against its
// membership table and forwards the SignedCommand to each matching member over
// a direct stream. Every receiver verifies the signature itself, so the
// forwarding node needs no authority and cannot alter the command. Each
// receiver runs it as a job named by ID (see jobs.go).
type Command struct {
	ID       string            `json:"id"`
	Type     CommandType       `json:"type"`
	Payload  json.RawMessage   `json:"payload"`
	Metadata map[string]string `json:"metadata,omitempty"`
	Target   Target            `json:"target,omitempty"`
	// Cluster binds the command to one mesh.
	Cluster string `json:"cluster"`
	// Operator is the operator ID that signed the command.
	Operator  string    `json:"operator"`
	Timestamp time.Time `json:"timestamp"`
	// MaxRuntime caps how long each target works on the command, in seconds
	// (0 = DefaultMaxRuntime). It is signed, so a forwarding node can't
	// change it.
	MaxRuntime int64 `json:"max_runtime_seconds,omitempty"`
}

// maxRuntime returns the runtime cap a target enforces for this command.
func (c Command) maxRuntime() time.Duration {
	if c.MaxRuntime <= 0 {
		return DefaultMaxRuntime
	}
	return time.Duration(c.MaxRuntime) * time.Second
}

// Target selects members. Selectors are a union: a member matches if it
// matches any of them. An empty Target matches nothing; use All for the whole
// mesh.
type Target struct {
	// Hostnames selects members by hostname.
	Hostnames []string `json:"hostnames,omitempty"`
	// PeerIDs selects members by peer identity.
	PeerIDs []string `json:"peer_ids,omitempty"`
	// Roles selects members admitted with any of these roles.
	Roles []string `json:"roles,omitempty"`
	// All selects every member.
	All bool `json:"all,omitempty"`
}

// IsEmpty reports whether the target selects nothing.
func (t Target) IsEmpty() bool {
	return !t.All && len(t.Hostnames) == 0 && len(t.PeerIDs) == 0 && len(t.Roles) == 0
}

type ExecPayload struct {
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	WorkDir string            `json:"work_dir,omitempty"`
}

type FactsPayload struct {
	Categories []string `json:"categories,omitempty"`
}

type ApplyLawsPayload struct {
	LawFiles []string `json:"law_files"`
	DryRun   bool     `json:"dry_run,omitempty"`
}

// CancelPayload names the job a cancel command stops.
type CancelPayload struct {
	JobID string `json:"job_id"`
}

// CommandResult is what a node reports once it has finished (or refused) a
// command.
type CommandResult struct {
	ID       string `json:"id"`       // matches Command.ID (the job ID)
	PeerID   string `json:"peer_id"`  // which node produced this result
	Hostname string `json:"hostname"` // human-friendly node identity
	// State is the job's final state: succeeded, failed, cancelled,
	// interrupted or refused.
	State   JobState        `json:"state"`
	Success bool            `json:"success"`
	Output  json.RawMessage `json:"output,omitempty"`
	Error   string          `json:"error,omitempty"`
	Started time.Time       `json:"started,omitzero"`
	// Timestamp is when the job finished.
	Timestamp time.Time `json:"timestamp"`
}

type ExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	// Truncated is set when output beyond maxJobOutput per stream was dropped.
	Truncated bool `json:"truncated,omitempty"`
}

// JobStatus is the dispatching node's view of a job across its targets. Every
// member the target resolved to appears in exactly one of Results, Pending or
// NoResponse.
type JobStatus struct {
	ID       string      `json:"id"`
	Type     CommandType `json:"type"`
	Operator string      `json:"operator"`
	Target   Target      `json:"target"`
	Created  time.Time   `json:"created"`
	// Results holds the final result of every member that finished (or
	// refused) the job.
	Results []*CommandResult `json:"results"`
	// Pending lists members that accepted the job and haven't reported a
	// final result yet (still running, or unreachable since).
	Pending []PendingTarget `json:"pending,omitempty"`
	// NoResponse lists members that were targeted but never confirmed they
	// had the job (unreachable, timed out, or the stream failed).
	NoResponse []NoResponse `json:"no_response,omitempty"`
	// Unmatched lists hostname/PeerID/role selectors that matched no member.
	Unmatched []string `json:"unmatched,omitempty"`
}

// Done reports whether no target is still pending.
func (j *JobStatus) Done() bool { return len(j.Pending) == 0 }

// StartFailed reports whether the job failed to start somewhere: a member
// didn't take it, a selector matched nothing, or a member already reported
// failure (e.g. refused it).
func (j *JobStatus) StartFailed() bool {
	if len(j.NoResponse) > 0 || len(j.Unmatched) > 0 {
		return true
	}
	for _, res := range j.Results {
		if !res.Success {
			return true
		}
	}
	return false
}

// Failed reports whether the job did not succeed everywhere: StartFailed, or
// a member is still pending.
func (j *JobStatus) Failed() bool { return j.StartFailed() || !j.Done() }

// PendingTarget is a member that accepted a job but hasn't reported a final
// result.
type PendingTarget struct {
	PeerID   string   `json:"peer_id"`
	Hostname string   `json:"hostname"`
	State    JobState `json:"state"`
	// Error is set when the member couldn't be asked for the job's state.
	Error string `json:"error,omitempty"`
}

// NoResponse describes a targeted member that did not answer.
type NoResponse struct {
	PeerID   string `json:"peer_id"`
	Hostname string `json:"hostname"`
	Error    string `json:"error"`
}

// JobSummary is one line of a job listing.
type JobSummary struct {
	ID       string      `json:"id"`
	Type     CommandType `json:"type"`
	Operator string      `json:"operator"`
	Created  time.Time   `json:"created"`
	Targets  int         `json:"targets"`
	Finished int         `json:"finished"`
	Failed   bool        `json:"failed"`
}

// JobEventType says what a JobEvent carries.
type JobEventType string

const (
	// EventState reports a job's state without a final result (e.g. it was
	// accepted and is running).
	EventState JobEventType = "state"
	// EventOutput carries a chunk of a job's stdout or stderr.
	EventOutput JobEventType = "output"
	// EventResult carries a target's final result; it is the last event
	// from that target.
	EventResult JobEventType = "result"
	// EventError reports that a target couldn't serve the request (e.g. it
	// doesn't know the job).
	EventError JobEventType = "error"
	// EventStatus carries the aggregate JobStatus; it ends a stream on the
	// control socket.
	EventStatus JobEventType = "status"
)

// JobEvent is one message in a job's event stream, both between nodes and on
// the control socket.
type JobEvent struct {
	Type     JobEventType `json:"type"`
	PeerID   string       `json:"peer_id,omitempty"`
	Hostname string       `json:"hostname,omitempty"`
	State    JobState     `json:"state,omitempty"`
	// Stream is "stdout" or "stderr" for EventOutput.
	Stream string         `json:"stream,omitempty"`
	Data   string         `json:"data,omitempty"`
	Result *CommandResult `json:"result,omitempty"`
	Status *JobStatus     `json:"status,omitempty"`
	Error  string         `json:"error,omitempty"`
}

// Node is a mesh member as reported by status/nodes queries.
type Node struct {
	PeerID   string   `json:"peer_id"`
	Hostname string   `json:"hostname"`
	Addrs    []string `json:"addrs,omitempty"`
	// Roles are assigned by operators in the member's admission record.
	Roles   []string    `json:"roles,omitempty"`
	Version string      `json:"version,omitempty"`
	Facts   FactSummary `json:"facts"`
	Self    bool        `json:"self,omitempty"`
	// Connection is "self", "direct", "relayed", or "none".
	Connection string    `json:"connection"`
	LastSeen   time.Time `json:"last_seen"`
}

// MeshStatus summarizes the local node's view of the mesh. There is no leader;
// this is what this node's membership table currently says.
type MeshStatus struct {
	PeerID   string   `json:"peer_id"`
	Hostname string   `json:"hostname"`
	Cluster  string   `json:"cluster"`
	Addrs    []string `json:"addrs"`
	Members  []Node   `json:"members"`
	// Operators lists the operator IDs this node currently trusts.
	Operators []string  `json:"operators"`
	Timestamp time.Time `json:"timestamp"`
}

// JobOptions controls how much of a job a start or query waits for.
type JobOptions struct {
	// Follow waits until every target has a final result (or ctx ends).
	Follow bool
	// Output asks for the jobs' output events (only useful with an emit
	// callback).
	Output bool
}

// MeshService is the transport-agnostic contract the CLI/HTTP layers depend on.
type MeshService interface {
	Start(ctx context.Context) error
	Stop() error
	// StartJob verifies a signed command, resolves its Target against the
	// membership table, and starts it as a job on every matching member.
	StartJob(ctx context.Context, sc *SignedCommand, opts JobOptions, emit func(JobEvent)) (*JobStatus, error)
	// QueryJob reports on a job this node dispatched.
	QueryJob(ctx context.Context, sq *SignedJobQuery, opts JobOptions, emit func(JobEvent)) (*JobStatus, error)
	// ListJobs lists the jobs this node dispatched.
	ListJobs(sq *SignedJobQuery) ([]JobSummary, error)
	GetStatus() *MeshStatus
	GetNodes() []Node
}
