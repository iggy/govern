package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"

	"github.com/iggy/govern/pkg/mesh"
)

var meshJobTimeout int // seconds; 0 = no limit

var jobCmd = &cobra.Command{
	Use:   "job",
	Short: "Inspect, follow and cancel mesh jobs",
	Long: `Every command sent through the mesh (exec, facts, apply) runs as a job on each
member it targets. Members run jobs detached and keep their output and result
on disk (30 days by default), so you can start a job with --async, or stop
waiting for it, and come back later.

These commands talk to the local node, which must be the node that dispatched
the job: it holds the record of which members were targeted. Reading a job
needs your operator key, like running one.`,
}

var jobListCmd = &cobra.Command{
	Use:   "list",
	Short: "List jobs dispatched from the local node",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		client := meshClient()
		sq := signQuery(client, "")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		jobs, err := client.ListJobs(ctx, sq)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to list jobs")
		}
		printJSON(jobs)
	},
}

var jobShowCmd = &cobra.Command{
	Use:   "show <job id>",
	Short: "Show a job's current state on each member",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		job := queryJob(args[0], mesh.JobRequestOptions{Timeout: 30 * time.Second}, nil)
		printJSON(job)
		if job.StartFailed() {
			os.Exit(1)
		}
	},
}

var jobWaitCmd = &cobra.Command{
	Use:   "wait <job id>",
	Short: "Wait for a job to finish on every member, then show it",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		job := queryJob(args[0], mesh.JobRequestOptions{Wait: true, Timeout: jobTimeout()}, nil)
		finishJob(job, nil, false)
	},
}

var jobWatchCmd = &cobra.Command{
	Use:   "watch <job id>",
	Short: "Stream a job's output from every member until it finishes",
	Long: `Print a job's output, from the beginning, as each member produces it. Lines
are prefixed with the member's hostname; stderr goes to stderr. Ends when every
member has finished (or --timeout).`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		p := newOutputPrinter()
		job := queryJob(args[0], mesh.JobRequestOptions{Wait: true, Timeout: jobTimeout()}, p.event)
		finishJob(job, p, false)
	},
}

var jobCancelCmd = &cobra.Command{
	Use:   "cancel <job id>",
	Short: "Stop a job on the members still running it",
	Long: `Send a signed cancel command to every member that hasn't reported a result for
the job. Running exec jobs are killed (with their process group). An apply only
stops between law files, and facts can't be interrupted.`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		job := queryJob(args[0], mesh.JobRequestOptions{Timeout: 30 * time.Second}, nil)
		var peers []string
		for _, p := range job.Pending {
			peers = append(peers, p.PeerID)
		}
		// they may have the job even though they never confirmed it
		for _, p := range job.NoResponse {
			peers = append(peers, p.PeerID)
		}
		if len(peers) == 0 {
			fmt.Fprintf(os.Stderr, "job %s is not running on any member\n", job.ID)
			os.Exit(1)
		}

		payload, _ := json.Marshal(mesh.CancelPayload{JobID: job.ID})
		client := meshClient()
		signed, err := mesh.SignCommand(mesh.Command{
			Type: mesh.CommandTypeCancel, Payload: payload,
			Target: mesh.Target{PeerIDs: peers}, Cluster: localStatus(client).Cluster,
		}, loadOperatorKey())
		if err != nil {
			log.Fatal().Err(err).Msg("failed to sign cancel command")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		res, err := client.StartJob(ctx, signed, mesh.JobRequestOptions{Wait: true, Timeout: 30 * time.Second}, nil)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to send cancel command")
		}
		printJSON(res)
		if res.Failed() {
			os.Exit(1)
		}
	},
}

func jobTimeout() time.Duration { return time.Duration(meshJobTimeout) * time.Second }

// signQuery signs a job query (empty jobID: list) for the local node's cluster.
func signQuery(client *mesh.Client, jobID string) *mesh.SignedJobQuery {
	sq, err := mesh.SignJobQuery(mesh.JobQuery{Cluster: localStatus(client).Cluster, JobID: jobID}, loadOperatorKey())
	if err != nil {
		log.Fatal().Err(err).Msg("failed to sign query")
	}
	return sq
}

func queryJob(id string, opts mesh.JobRequestOptions, onEvent func(mesh.JobEvent)) *mesh.JobStatus {
	client := meshClient()
	sq := signQuery(client, id)
	ctx := context.Background()
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout+10*time.Second)
		defer cancel()
	}
	job, err := client.QueryJob(ctx, sq, opts, onEvent)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to query job")
	}
	return job
}

// outputPrinter prints job events as hostname-prefixed lines.
type outputPrinter struct {
	partial map[string]*bytes.Buffer // peer/stream -> incomplete last line
	host    map[string]string        // peer/stream -> hostname
}

func newOutputPrinter() *outputPrinter {
	return &outputPrinter{partial: map[string]*bytes.Buffer{}, host: map[string]string{}}
}

func streamOut(stream string) io.Writer {
	if stream == "stderr" {
		return os.Stderr
	}
	return os.Stdout
}

func (p *outputPrinter) event(ev mesh.JobEvent) {
	switch ev.Type {
	case mesh.EventOutput:
		key := ev.PeerID + "/" + ev.Stream
		buf := p.partial[key]
		if buf == nil {
			buf = &bytes.Buffer{}
			p.partial[key] = buf
			p.host[key] = ev.Hostname
		}
		buf.WriteString(ev.Data)
		for {
			line, err := buf.ReadString('\n')
			if err != nil { // no newline: keep it for later
				rest := []byte(line)
				buf.Reset()
				buf.Write(rest)
				break
			}
			fmt.Fprintf(streamOut(ev.Stream), "%s| %s", ev.Hostname, line)
		}
	case mesh.EventResult:
		p.flush(ev.PeerID)
		fmt.Fprintf(os.Stderr, "%s| [%s]\n", ev.Hostname, describeResult(ev.Result))
	case mesh.EventError:
		fmt.Fprintf(os.Stderr, "%s| [error: %s]\n", ev.Hostname, ev.Error)
	}
}

// flush prints the incomplete last lines of a peer's streams.
func (p *outputPrinter) flush(peerID string) {
	for _, stream := range []string{"stdout", "stderr"} {
		key := peerID + "/" + stream
		if buf := p.partial[key]; buf != nil && buf.Len() > 0 {
			fmt.Fprintf(streamOut(stream), "%s| %s\n", p.host[key], buf.String())
			buf.Reset()
		}
	}
}

// finish prints what the event stream didn't show: members that never
// answered or are still pending, and for anything but exec, the results.
func (p *outputPrinter) finish(job *mesh.JobStatus) {
	peers := make([]string, 0, len(p.partial))
	for key := range p.partial {
		peers = append(peers, key[:len(key)-len("/stdout")])
	}
	sort.Strings(peers)
	for _, pid := range peers {
		p.flush(pid)
	}
	if job.Type != mesh.CommandTypeExec {
		printJSON(job.Results)
	}
	for _, n := range job.NoResponse {
		fmt.Fprintf(os.Stderr, "%s| [no response: %s]\n", n.Hostname, n.Error)
	}
	for _, n := range job.Pending {
		msg := "still running"
		if n.Error != "" {
			msg += ", last error: " + n.Error
		}
		fmt.Fprintf(os.Stderr, "%s| [%s]\n", n.Hostname, msg)
	}
	for _, u := range job.Unmatched {
		fmt.Fprintf(os.Stderr, "selector %q matched no member\n", u)
	}
}

func describeResult(r *mesh.CommandResult) string {
	if r == nil {
		return "no result"
	}
	s := string(r.State)
	var out struct {
		ExitCode  *int `json:"exit_code"` // only exec results have one
		Truncated bool `json:"truncated"`
	}
	if r.Output != nil && json.Unmarshal(r.Output, &out) == nil {
		if out.ExitCode != nil {
			s += fmt.Sprintf(", exit %d", *out.ExitCode)
		}
		if out.Truncated {
			s += ", output truncated"
		}
	}
	if r.Error != "" {
		s += ": " + r.Error
	}
	return s
}

func init() {
	meshCmd.AddCommand(jobCmd)
	for _, c := range []*cobra.Command{jobListCmd, jobShowCmd, jobWaitCmd, jobWatchCmd, jobCancelCmd} {
		jobCmd.AddCommand(c)
		c.Flags().StringVar(&meshControl, "control", "127.0.0.1:8008", "Local node control socket (host:port)")
		addOperatorKeyFlag(c)
	}
	for _, c := range []*cobra.Command{jobWaitCmd, jobWatchCmd} {
		c.Flags().IntVar(&meshJobTimeout, "timeout", 0, "Stop waiting after this many seconds (0: until the job finishes)")
	}
}
