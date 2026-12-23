package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/rs/zerolog"

	"github.com/iggy/govern/pkg/facts"
	"github.com/iggy/govern/pkg/laws"
)

const (
	// DefaultCluster is the cluster name used when none is configured.
	DefaultCluster = "govern"

	// dispatchConcurrency bounds how many members a dispatch talks to at once.
	dispatchConcurrency = 16
	// maxCommandSize bounds what a peer can make us read as a Command.
	maxCommandSize = 16 << 20
	// jobPruneInterval is how often finished jobs past retention are deleted.
	jobPruneInterval = time.Hour
	// rpcDialTimeout bounds dialing a member that isn't connected.
	rpcDialTimeout = 10 * time.Second
)

// Config configures the mesh Service.
type Config struct {
	ListenAddrs []string
	// Seeds are multiaddrs of existing members; only a brand-new node needs
	// them, since every persisted member is a seed afterwards.
	Seeds []string
	// Cluster names the mesh. Nodes only accept members of their own cluster.
	// It must match the cluster in <DataDir>/auth.json.
	Cluster string
	DataDir string
	// Private hints the node is behind NAT (enables AutoRelay reservations).
	Private bool
	// DisableMDNS turns off LAN discovery.
	DisableMDNS bool
	// JobRetention is how long finished jobs are kept (default
	// DefaultJobRetention).
	JobRetention time.Duration
}

// Service is a masterless mesh node: a libp2p host, the membership layer that
// keeps every node's table in sync, and the RPC handler that runs commands.
type Service struct {
	host    *Host
	ps      *pubsub.PubSub
	table   *Table
	auth    *AuthStore
	cmds    *commandVerifier
	members *membership
	cluster string
	logger  zerolog.Logger

	hostname string

	// jobs runs the commands this node accepted; dispatched records the
	// jobs it sent out.
	jobs       *jobRunner
	dispatched *dispatchStore

	// lawsSem (capacity 1) serializes applies and fact refreshes on this
	// node. A channel rather than a mutex so a waiting job can be cancelled.
	lawsSem chan struct{}

	// ctx lives until Stop; inbound job streams run under it.
	ctx      context.Context
	stopOnce sync.Once
	cancel   context.CancelFunc
}

// ErrNotJoined is returned by NewService when this node holds no admission
// for itself.
var ErrNotJoined = errors.New("this node is not an admitted member; run `govern mesh join <token>` first")

// NewService loads the trust state and membership table, builds the libp2p
// host, and wires up membership gossip and the RPC handler. The node must have
// joined (hold its own admission record) first.
func NewService(ctx context.Context, cfg Config, logger zerolog.Logger) (*Service, error) {
	logger = logger.With().Str("component", "mesh").Logger()
	if cfg.Cluster == "" {
		cfg.Cluster = DefaultCluster
	}

	auth := NewAuthStore(cfg.Cluster, cfg.DataDir)
	if err := auth.Load(); err != nil {
		return nil, fmt.Errorf("load auth state: %w", err)
	}
	self, err := LoadOrCreateIdentity(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("set up identity: %w", err)
	}
	if !auth.Admitted(self) {
		return nil, fmt.Errorf("%w (peer id %s, cluster %q)", ErrNotJoined, self, cfg.Cluster)
	}

	h, err := NewHost(HostConfig{
		ListenAddrs:              cfg.ListenAddrs,
		Seeds:                    cfg.Seeds,
		Cluster:                  cfg.Cluster,
		DataDir:                  cfg.DataDir,
		ForceReachabilityPrivate: cfg.Private,
		DisableMDNS:              cfg.DisableMDNS,
		Auth:                     auth,
	}, logger)
	if err != nil {
		return nil, err
	}

	table := NewTable(cfg.Cluster, h.ID(), cfg.DataDir)
	table.SetAdmission(auth.Admitted)
	if err := table.Load(); err != nil {
		h.Close()
		return nil, fmt.Errorf("load member table: %w", err)
	}

	// GossipSub carries only membership heartbeats; commands and results use
	// direct streams.
	ps, err := pubsub.NewGossipSub(ctx, h.Host())
	if err != nil {
		h.Close()
		return nil, fmt.Errorf("create gossipsub: %w", err)
	}

	members, err := newMembership(h, ps, table, auth, cfg.Cluster, logger)
	if err != nil {
		h.Close()
		return nil, err
	}

	hostname, _ := os.Hostname()
	s := &Service{
		host:     h,
		ps:       ps,
		table:    table,
		auth:     auth,
		cmds:     newCommandVerifier(cfg.Cluster, auth.Trusts),
		members:  members,
		cluster:  cfg.Cluster,
		logger:   logger,
		hostname: hostname,
		lawsSem:  make(chan struct{}, 1),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())

	runDir, dispatchedDir := "", ""
	if cfg.DataDir != "" {
		runDir = filepath.Join(cfg.DataDir, "jobs", "run")
		dispatchedDir = filepath.Join(cfg.DataDir, "jobs", "dispatched")
	}
	if s.jobs, err = newJobRunner(runDir, cfg.JobRetention, logger); err == nil {
		s.dispatched, err = newDispatchStore(dispatchedDir, cfg.JobRetention, s)
	}
	if err != nil {
		s.cancel()
		h.Close()
		return nil, err
	}

	h.Host().SetStreamHandler(jobProtocol, s.handleJobStream)
	auth.OnChange(s.onAuthChange)
	return s, nil
}

// onAuthChange enforces a membership change: members that are no longer
// admitted leave the table and are disconnected.
func (s *Service) onAuthChange() {
	for _, p := range s.table.Prune(s.auth.Admitted) {
		s.logger.Info().Str("peer", p.String()).Msg("removed member that is no longer admitted")
	}
	s.host.DropUnadmitted()
	if !s.auth.Admitted(s.host.ID()) {
		s.logger.Error().Msg("this node's own admission was revoked; other members will refuse it")
	}
}

// PublishAuth verifies operator-signed auth records, stores them and gossips
// them to the mesh. It returns how many were new. Records from an operator this
// node doesn't trust are refused.
func (s *Service) PublishAuth(ctx context.Context, records []*SignedAuthRecord) (int, error) {
	for _, r := range records {
		rec, err := r.Open(s.cluster)
		if err != nil {
			return 0, err
		}
		if !s.auth.Trusts(rec.Issuer) {
			return 0, fmt.Errorf("%w: %s", ErrUntrustedOperator, rec.Issuer)
		}
	}
	return len(s.members.PublishAuth(ctx, records)), nil
}

// AuthState returns this node's view of operators and admissions.
func (s *Service) AuthState() AuthState { return s.auth.State() }

// Start publishes this node's member record and starts membership sync and
// connection maintenance. It returns immediately; the loops run until Stop or
// ctx cancellation.
func (s *Service) Start(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	context.AfterFunc(s.ctx, cancel)
	if err := s.members.start(ctx); err != nil {
		cancel()
		return err
	}
	go s.pruneJobs(ctx)
	s.logger.Info().
		Str("peer_id", s.host.ID().String()).
		Str("cluster", s.cluster).
		Int("known_members", len(s.table.Members())-1).
		Msg("mesh service started")
	return nil
}

// Stop shuts down the service, interrupts running jobs, saves the member
// table, and closes the host.
func (s *Service) Stop() error {
	s.stopOnce.Do(func() {
		s.cancel()
		s.jobs.stop()
		s.members.stop()
	})
	return s.host.Close()
}

func (s *Service) pruneJobs(ctx context.Context) {
	t := time.NewTicker(jobPruneInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.jobs.prune(now)
			s.dispatched.prune(now)
		}
	}
}

// ID returns this node's PeerID.
func (s *Service) ID() peer.ID { return s.host.ID() }

func (s *Service) rolesOf(peerID string) []string {
	pid, err := peer.Decode(peerID)
	if err != nil {
		return nil
	}
	return s.auth.Roles(pid)
}

// matchesTarget evaluates a Command's Target against this node's identity.
func (s *Service) matchesTarget(t Target) bool {
	if t.All {
		return true
	}
	for _, r := range s.auth.Roles(s.host.ID()) {
		if slices.Contains(t.Roles, r) {
			return true
		}
	}
	for _, h := range t.Hostnames {
		if h == s.hostname {
			return true
		}
	}
	self := s.host.ID().String()
	for _, p := range t.PeerIDs {
		if p == self {
			return true
		}
	}
	return false
}

// startLocal starts an operator-signed command as a job on this node. It
// returns nil once the job runs, or a result saying why it was refused: an
// invalid signature, an untrusted operator, a timestamp outside the allowed
// skew, a command seen before (in this process, or still on disk), or a target
// that doesn't include this node. Every path that runs a command on a node goes
// through here.
func (s *Service) startLocal(sc *SignedCommand) *CommandResult {
	cmd, err := s.cmds.accept(sc)
	if err == nil && s.jobs.exists(cmd.ID) {
		err = ErrCommandReplayed
	}
	if err == nil && !s.matchesTarget(cmd.Target) {
		err = errors.New("command target does not match this node")
	}
	if err == nil {
		_, err = s.jobs.start(cmd, s.host.ID().String(), s.hostname, func(ctx context.Context, j *runningJob) (any, error) {
			return s.runCommand(ctx, cmd, j)
		})
	}
	if err != nil {
		s.logger.Warn().Err(err).Str("id", cmd.ID).Str("operator", cmd.Operator).Msg("refused command")
		now := time.Now().UTC()
		return &CommandResult{
			ID: cmd.ID, PeerID: s.host.ID().String(), Hostname: s.hostname, State: JobRefused,
			Error: "refused: " + err.Error(), Started: now, Timestamp: now,
		}
	}
	s.logger.Info().Str("id", cmd.ID).Str("type", string(cmd.Type)).Str("operator", cmd.Operator).Msg("started job")
	return nil
}

// runCommand does an accepted command's work.
func (s *Service) runCommand(ctx context.Context, cmd Command, j *runningJob) (any, error) {
	switch cmd.Type {
	case CommandTypeExec:
		return s.executeExecCommand(ctx, cmd, j)
	case CommandTypeFacts:
		return s.executeFactsCommand(ctx, cmd)
	case CommandTypeApplyLaws:
		return s.executeApplyLawsCommand(ctx, cmd)
	case CommandTypeCancel:
		var p CancelPayload
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return nil, fmt.Errorf("invalid cancel payload: %w", err)
		}
		if err := s.jobs.cancelJob(p.JobID); err != nil {
			return nil, fmt.Errorf("cannot cancel %s: %w", p.JobID, err)
		}
		return map[string]string{"cancelled": p.JobID}, nil
	default:
		return nil, fmt.Errorf("unknown command type: %s", cmd.Type)
	}
}

func (s *Service) executeExecCommand(ctx context.Context, cmd Command, j *runningJob) (*ExecResult, error) {
	var payload ExecPayload
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
		return nil, fmt.Errorf("invalid exec payload: %w", err)
	}

	execCmd := exec.CommandContext(ctx, payload.Command, payload.Args...)
	if payload.WorkDir != "" {
		execCmd.Dir = payload.WorkDir
	}
	for k, v := range payload.Env {
		execCmd.Env = append(execCmd.Env, fmt.Sprintf("%s=%s", k, v))
	}
	execCmd.Stdout = j.stdout
	execCmd.Stderr = j.stderr
	killProcessGroup(execCmd)
	// don't wait forever on a grandchild that kept stdout open
	execCmd.WaitDelay = 5 * time.Second

	err := execCmd.Run()
	j.stdout.flush()
	j.stderr.flush()
	result := &ExecResult{
		Stdout: j.stdout.String(), Stderr: j.stderr.String(),
		Truncated: j.stdout.Truncated() || j.stderr.Truncated(),
	}
	if ctx.Err() != nil {
		// killed: cancelled or out of time; the runner says which
		result.ExitCode = -1
		return result, ctx.Err()
	}
	if err != nil {
		var exitError *exec.ExitError
		if !errors.As(err, &exitError) {
			return nil, fmt.Errorf("command execution failed: %w", err)
		}
		result.ExitCode = exitError.ExitCode()
	}
	return result, nil
}

// lockLaws takes the apply/facts lock, giving up if ctx ends first.
func (s *Service) lockLaws(ctx context.Context) (func(), error) {
	select {
	case s.lawsSem <- struct{}{}:
		return func() { <-s.lawsSem }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for another apply to finish: %w", ctx.Err())
	}
}

func (s *Service) executeFactsCommand(ctx context.Context, cmd Command) (interface{}, error) {
	var payload FactsPayload
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
		return nil, fmt.Errorf("invalid facts payload: %w", err)
	}
	// facts and applies share one lock: an apply reads facts.Facts while it
	// runs, so it must not be refreshed underneath it
	unlock, err := s.lockLaws(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	facts.Refresh()
	return facts.Facts, nil
}

// executeApplyLawsCommand applies law files. Cancelling (or the max runtime)
// only takes effect between law files: laws.Apply itself can't be stopped
// halfway.
func (s *Service) executeApplyLawsCommand(ctx context.Context, cmd Command) (interface{}, error) {
	var payload ApplyLawsPayload
	if err := json.Unmarshal(cmd.Payload, &payload); err != nil {
		return nil, fmt.Errorf("invalid apply laws payload: %w", err)
	}

	// Only one apply at a time on a node: two concurrent applies would race
	// on the same packages/files/services.
	unlock, err := s.lockLaws(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	facts.Refresh()
	opts := laws.Options{Mesh: s.MeshView()}

	results := make(map[string]interface{})
	failed := false
	for _, lawFile := range payload.LawFiles {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		vertices, err := laws.ParseFiles(lawFile, opts)
		if err != nil {
			results[lawFile] = map[string]interface{}{"success": false, "error": err.Error()}
			failed = true
			continue
		}
		report := laws.Apply(vertices, payload.DryRun)
		results[lawFile] = map[string]interface{}{
			"success": !report.Failed(),
			"summary": report.Summary(),
			"report":  report,
		}
		failed = failed || report.Failed()
	}
	if failed {
		return results, fmt.Errorf("one or more laws failed; see output")
	}
	return results, nil
}

// GetStatus returns this node's current view of the mesh.
func (s *Service) GetStatus() *MeshStatus {
	return &MeshStatus{
		PeerID:    s.host.ID().String(),
		Hostname:  s.hostname,
		Cluster:   s.cluster,
		Addrs:     multiaddrsToStrings(s.host.Addrs()),
		Members:   s.GetNodes(),
		Operators: s.auth.TrustedOperators(),
		Timestamp: time.Now().UTC(),
	}
}

// GetNodes returns every member in the table, including offline ones, with
// how this node is currently connected to each.
func (s *Service) GetNodes() []Node {
	members := s.table.Members()
	nodes := make([]Node, 0, len(members))
	for _, ms := range members {
		r := ms.Record
		pid, _ := peer.Decode(r.PeerID)
		n := Node{
			PeerID:   r.PeerID,
			Hostname: r.Hostname,
			Addrs:    r.Addrs,
			Roles:    s.auth.Roles(pid),
			Version:  r.Version,
			Facts:    r.Facts,
			LastSeen: ms.LastSeen,
		}
		switch {
		case pid == s.host.ID():
			n.Self = true
			n.Connection = "self"
			n.LastSeen = time.Now().UTC()
		case s.host.Connectedness(pid) == network.Connected:
			n.Connection = "direct"
			n.LastSeen = time.Now().UTC()
		case s.host.Connectedness(pid) == network.Limited:
			n.Connection = "relayed"
			n.LastSeen = time.Now().UTC()
		default:
			n.Connection = "none"
		}
		nodes = append(nodes, n)
	}
	return nodes
}
