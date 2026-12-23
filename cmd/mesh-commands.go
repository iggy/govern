package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"

	"github.com/iggy/govern/pkg/mesh"
)

// Shared targeting flags. A govern CLI invocation always connects to the LOCAL
// node's control socket; the local node then fans the request out across the
// mesh according to the selected target.
var (
	meshControl string // local control socket address

	meshTargetAll   bool     // every member
	meshTargetHosts []string // members with these hostnames
	meshTargetPeers []string // members with these peer IDs
	meshTargetRoles []string // members admitted with these roles
	meshTimeout     int      // seconds to wait for results

	meshAsync      bool          // start the job and return its ID
	meshWatch      bool          // stream output while waiting
	meshMaxRuntime time.Duration // signed cap on how long targets run the job
)

// addTargetFlags wires the common targeting flags onto a command.
func addTargetFlags(c *cobra.Command) {
	c.Flags().StringVar(&meshControl, "control", "127.0.0.1:8008", "Local node control socket (host:port)")
	c.Flags().BoolVar(&meshTargetAll, "all", false, "Run on every member of the mesh")
	c.Flags().StringSliceVar(&meshTargetHosts, "target", nil, "Run on members with these hostnames")
	c.Flags().StringSliceVar(&meshTargetPeers, "peer", nil, "Run on members with these peer IDs")
	c.Flags().StringSliceVar(&meshTargetRoles, "role", nil, "Run on members admitted with these roles")
	addOperatorKeyFlag(c)
	c.Flags().IntVar(&meshTimeout, "timeout", 30, "Seconds to wait for results (the job keeps running after that; see `mesh job wait`)")
	c.Flags().BoolVar(&meshAsync, "async", false, "Start the job and print its ID without waiting for results")
	c.Flags().BoolVar(&meshWatch, "watch", false, "Print output live, prefixed with each member's hostname, while waiting")
	c.Flags().DurationVar(&meshMaxRuntime, "max-runtime", mesh.DefaultMaxRuntime, "Members stop the job after this long")
	c.MarkFlagsMutuallyExclusive("async", "watch")
}

func meshClient() *mesh.Client {
	return mesh.NewClient(fmt.Sprintf("http://%s", meshControl), log.Logger)
}

func printJSON(v interface{}) {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		log.Fatal().Err(err).Msg("failed to marshal output")
	}
	fmt.Println(string(out))
}

// runCommand signs a Command with the operator key and starts it as a job
// according to the targeting flags. --all, --target, --peer and --role combine
// (a member matching any of them is selected) and are resolved by the local
// node against its membership table. With none of them the command runs on the
// local node only. Unless --async, it waits up to --timeout for results. Exits
// non-zero if any member failed, didn't answer or is still running, or a
// selector matched no member.
func runCommand(cmdType mesh.CommandType, payload interface{}) {
	payloadData, err := json.Marshal(payload)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to marshal payload")
	}
	key := loadOperatorKey()
	client := meshClient()
	status := localStatus(client)

	target := mesh.Target{All: meshTargetAll, Hostnames: meshTargetHosts, PeerIDs: meshTargetPeers, Roles: meshTargetRoles}
	if target.IsEmpty() {
		target = mesh.Target{PeerIDs: []string{status.PeerID}}
	}
	signed, err := mesh.SignCommand(mesh.Command{
		Type: cmdType, Payload: payloadData, Target: target, Cluster: status.Cluster,
		MaxRuntime: int64(meshMaxRuntime.Seconds()),
	}, key)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to sign command")
	}

	timeout := time.Duration(meshTimeout) * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), timeout+10*time.Second)
	defer cancel()
	opts := mesh.JobRequestOptions{Wait: !meshAsync, Timeout: timeout}

	var p *outputPrinter
	var onEvent func(mesh.JobEvent)
	if meshWatch {
		p = newOutputPrinter()
		onEvent = p.event
	}
	job, err := client.StartJob(ctx, signed, opts, onEvent)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to start job")
	}
	finishJob(job, p, meshAsync)
}

// finishJob prints a job's status and exits non-zero if it failed. started
// means the caller only waited for the job to start.
func finishJob(job *mesh.JobStatus, p *outputPrinter, started bool) {
	if p != nil {
		p.finish(job)
	} else {
		printJSON(job)
	}
	switch {
	case started:
		fmt.Fprintf(os.Stderr, "job %s started; follow it with: govern mesh job watch %s\n", job.ID, job.ID)
		if job.StartFailed() {
			os.Exit(1)
		}
	case !job.Done():
		fmt.Fprintf(os.Stderr, "job %s is still running on %d member(s); wait for it with: govern mesh job wait %s\n",
			job.ID, len(job.Pending), job.ID)
		os.Exit(1)
	case job.Failed():
		os.Exit(1)
	}
}

// localStatus fetches the local node's status (for its PeerID and cluster).
func localStatus(client *mesh.Client) *mesh.MeshStatus {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	status, err := client.GetStatus(ctx)
	if err != nil {
		log.Fatal().Err(err).Msg("cannot reach the local node")
	}
	return status
}

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Get mesh status",
	Long: `Show the local node's view of the mesh: its identity, addresses, and every
member in its membership table. There is no leader – this is simply what this
node currently knows.`,
	Run: func(cmd *cobra.Command, args []string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		status, err := meshClient().GetStatus(ctx)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to get mesh status")
		}
		printJSON(status)
	},
}

var nodesCmd = &cobra.Command{
	Use:   "nodes",
	Short: "List mesh members",
	Long: `List every member in the local node's membership table, including members
that are currently offline (connection "none", with when they were last seen).`,
	Run: func(cmd *cobra.Command, args []string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		nodes, err := meshClient().GetNodes(ctx)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to get mesh nodes")
		}
		printJSON(nodes)
	},
}

var (
	meshExecCommand string
	meshExecArgs    []string
	meshExecWorkDir string
	meshExecEnv     []string
)

var execCmd = &cobra.Command{
	Use:   "exec",
	Short: "Execute a command across the mesh",
	Long: `Execute a shell command. By default it runs on the local node only.
Use --all, --target=<hostname>, --peer=<peer id> and/or --role=<role> to run
it on members of the mesh instead. The command is signed with your operator key
(--operator-key); members refuse anything not signed by a trusted operator.`,
	Run: func(cmd *cobra.Command, args []string) {
		if meshExecCommand == "" {
			log.Fatal().Msg("command is required (use --command)")
		}
		env := make(map[string]string)
		for _, e := range meshExecEnv {
			if k, v, ok := strings.Cut(e, "="); ok {
				env[k] = v
			}
		}
		runCommand(mesh.CommandTypeExec, mesh.ExecPayload{
			Command: meshExecCommand,
			Args:    meshExecArgs,
			Env:     env,
			WorkDir: meshExecWorkDir,
		})
	},
}

var meshFactsCategories []string

var meshFactsCmd = &cobra.Command{
	Use:   "facts",
	Short: "Query facts across the mesh",
	Long: `Query system facts. By default it queries the local node only. Use --all,
--target, --peer and/or --role to query members of the mesh.`,
	Run: func(cmd *cobra.Command, args []string) {
		runCommand(mesh.CommandTypeFacts, mesh.FactsPayload{Categories: meshFactsCategories})
	},
}

var (
	meshApplyFiles  []string
	meshApplyDryRun bool
)

var meshApplyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Apply laws across the mesh",
	Long: `Apply governance laws. By default it applies on the local node only. Use
--all, --target, --peer and/or --role to apply on members of the mesh.`,
	Run: func(cmd *cobra.Command, args []string) {
		if len(meshApplyFiles) == 0 {
			log.Fatal().Msg("at least one law file is required (use --files)")
		}
		runCommand(mesh.CommandTypeApplyLaws, mesh.ApplyLawsPayload{
			LawFiles: meshApplyFiles,
			DryRun:   meshApplyDryRun,
		})
	},
}

func init() {
	meshCmd.AddCommand(statusCmd)
	meshCmd.AddCommand(nodesCmd)
	meshCmd.AddCommand(execCmd)
	meshCmd.AddCommand(meshFactsCmd)
	meshCmd.AddCommand(meshApplyCmd)

	// status / nodes only need to reach the local control socket.
	statusCmd.Flags().StringVar(&meshControl, "control", "127.0.0.1:8008", "Local node control socket (host:port)")
	nodesCmd.Flags().StringVar(&meshControl, "control", "127.0.0.1:8008", "Local node control socket (host:port)")

	// exec
	addTargetFlags(execCmd)
	execCmd.Flags().StringVar(&meshExecCommand, "command", "", "Command to execute")
	execCmd.Flags().StringSliceVar(&meshExecArgs, "args", nil, "Command arguments")
	execCmd.Flags().StringVar(&meshExecWorkDir, "workdir", "", "Working directory")
	execCmd.Flags().StringSliceVar(&meshExecEnv, "env", nil, "Environment variables (KEY=VALUE)")
	execCmd.MarkFlagRequired("command")

	// facts
	addTargetFlags(meshFactsCmd)
	meshFactsCmd.Flags().StringSliceVar(&meshFactsCategories, "categories", nil, "Fact categories to retrieve")

	// apply
	addTargetFlags(meshApplyCmd)
	meshApplyCmd.Flags().StringSliceVar(&meshApplyFiles, "files", nil, "Law files to apply")
	meshApplyCmd.Flags().BoolVar(&meshApplyDryRun, "dry-run", false, "Perform dry run without applying changes")
	meshApplyCmd.MarkFlagRequired("files")
}
