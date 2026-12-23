package cmd

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"

	"github.com/iggy/govern/pkg/mesh"
	"github.com/iggy/govern/pkg/meshdata"
)

// Admission and operator-key commands (ADR 0002 phase 2). Commands that sign
// something read the operator key on this machine; the daemon never holds it.

var (
	meshOperatorKeyPath string
	meshAdmitRoles      []string
	meshAdmitSeeds      []string
	meshAdmitCluster    string
)

// defaultDataDir is the node data dir used when --data-dir is not given.
func defaultDataDir() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		log.Fatal().Err(err).Msg("failed to get home directory")
	}
	return filepath.Join(homeDir, ".govern", "mesh-data")
}

func defaultOperatorKeyPath() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".govern", "operator.key")
	}
	return filepath.Join(homeDir, ".govern", "operator.key")
}

func addOperatorKeyFlag(c *cobra.Command) {
	c.Flags().StringVar(&meshOperatorKeyPath, "operator-key", defaultOperatorKeyPath(), "Operator private key used to sign")
}

func loadOperatorKey() ed25519.PrivateKey {
	key, err := mesh.LoadOperatorKey(meshOperatorKeyPath)
	if err != nil {
		log.Fatal().Err(err).Msg("cannot load operator key")
	}
	return key
}

func dataDirOrDefault() string {
	if meshDataDir == "" {
		return defaultDataDir()
	}
	return meshDataDir
}

var meshInitCmd = &cobra.Command{
	Use:   "init",
	Short: "Create this node's identity and print its peer id",
	Long: `Create this node's identity key (if it doesn't exist yet) and print its
peer id. Give the peer id to an operator, who runs "govern mesh admit <peer id>"
and hands you back a join token for "govern mesh join".`,
	Args: cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		pid, err := mesh.LoadOrCreateIdentity(dataDirOrDefault())
		if err != nil {
			log.Fatal().Err(err).Msg("failed to set up node identity")
		}
		fmt.Println(pid)
	},
}

var meshJoinCmd = &cobra.Command{
	Use:   "join <token>",
	Short: "Join a mesh with a token from `govern mesh admit`",
	Long: `Store the join token's operators, admission records, cluster and seeds in this
node's data dir. Afterwards "govern mesh start" needs no --seed or --cluster.

The operators in the token become the operators this node trusts to run
commands, so only use a token you got from an operator directly.`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		tok, err := mesh.ParseJoinToken(args[0])
		if err != nil {
			log.Fatal().Err(err).Msg("invalid join token")
		}
		ad, err := mesh.Join(dataDirOrDefault(), tok)
		if err != nil {
			log.Fatal().Err(err).Msg("join failed")
		}
		fmt.Printf("joined cluster %q as %s", tok.Cluster, ad.PeerID)
		if len(ad.Roles) > 0 {
			fmt.Printf(" with roles %s", strings.Join(ad.Roles, ","))
		}
		fmt.Printf("\ntrusted operators: %s\n", strings.Join(tok.Operators, ", "))
		if len(tok.Seeds) == 0 {
			fmt.Println("the token has no seeds: start with --seed unless this is the first node")
		}
		fmt.Println("now run: govern mesh start")
	},
}

var meshAdmitCmd = &cobra.Command{
	Use:   "admit <peer id>",
	Short: "Admit a node to the mesh and print its join token",
	Long: `Sign an admission record for a node (operator machines only), hand it to the
local node so every member accepts the new node before it connects, and print a
join token for "govern mesh join" on the new node.

Running admit again for an existing member replaces its roles.

If no local node is running (e.g. when creating the very first node), the
admission is only in the token; pass --cluster if it isn't "govern".

First node of a new mesh:
  govern mesh operator init          # once per operator machine
  govern mesh init                   # prints the node's peer id
  govern mesh admit <peer id>        # prints a token
  govern mesh join <token>
  govern mesh start --listen=...`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		for _, r := range meshAdmitRoles {
			// roles reach law templates (.mesh), so they must be safe there
			if err := meshdata.ValidRole(r); err != nil {
				log.Fatal().Err(err).Msg("cannot admit")
			}
		}
		key := loadOperatorKey()
		self := mesh.OperatorIDOf(key)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		client := meshClient()
		status, statusErr := client.GetStatus(ctx)

		cluster := meshAdmitCluster
		switch {
		case statusErr == nil && cluster != "" && cluster != status.Cluster:
			log.Fatal().Str("local_node", status.Cluster).Str("flag", cluster).Msg("--cluster differs from the local node's cluster")
		case statusErr == nil:
			cluster = status.Cluster
		case cluster == "":
			cluster = mesh.DefaultCluster
		}

		rec, err := mesh.SignAuthRecord(mesh.AuthRecord{
			Kind: mesh.AuthAdmit, Cluster: cluster, Subject: args[0], Roles: meshAdmitRoles,
		}, key)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to sign admission")
		}

		tok := mesh.JoinToken{Cluster: cluster, Operators: []string{self}, Seeds: meshAdmitSeeds}
		records := []*mesh.SignedAuthRecord{rec}
		if statusErr == nil {
			if _, err := client.PublishAuth(ctx, records); err != nil {
				log.Fatal().Err(err).Msg("local node refused the admission")
			}
			for _, op := range status.Operators {
				if op != self {
					tok.Operators = append(tok.Operators, op)
				}
			}
			// other members' admissions aren't in the token: the new node
			// gets them in its first sync with the seed, which keeps the
			// token short
			tok.Seeds = append(tok.Seeds, seedAddrs(status)...)
		} else {
			fmt.Fprintf(os.Stderr, "note: no local node at %s (%v)\n", meshControl, statusErr)
			fmt.Fprintln(os.Stderr, "note: the admission is only in the token. Fine for the first node; otherwise publish it from a running member.")
		}
		tok.Records = records

		enc, err := tok.Encode()
		if err != nil {
			log.Fatal().Err(err).Msg("failed to encode token")
		}
		fmt.Println(enc)
	},
}

// seedAddrs turns the local node's addresses into dialable seed multiaddrs.
// Loopback addresses are left out unless there is nothing else (a single-host
// test mesh).
func seedAddrs(st *mesh.MeshStatus) []string {
	var all, nonLoopback []string
	for _, a := range st.Addrs {
		full := a + "/p2p/" + st.PeerID
		all = append(all, full)
		if ma, err := multiaddr.NewMultiaddr(a); err == nil && !manet.IsIPLoopback(ma) {
			nonLoopback = append(nonLoopback, full)
		}
	}
	if len(nonLoopback) > 0 {
		return nonLoopback
	}
	return all
}

// publishAuth signs one auth record and hands it to the local node.
func publishAuth(kind mesh.AuthKind, subject string) {
	key := loadOperatorKey()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client := meshClient()
	status, err := client.GetStatus(ctx)
	if err != nil {
		log.Fatal().Err(err).Msg("no local node to publish through (is `govern mesh start` running?)")
	}
	rec, err := mesh.SignAuthRecord(mesh.AuthRecord{Kind: kind, Cluster: status.Cluster, Subject: subject}, key)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to sign")
	}
	n, err := client.PublishAuth(ctx, []*mesh.SignedAuthRecord{rec})
	if err != nil {
		log.Fatal().Err(err).Msg("local node refused the record")
	}
	if n == 0 {
		fmt.Println("no change (already recorded)")
		return
	}
	fmt.Printf("%s %s: published to the mesh\n", kind, subject)
}

var meshRevokeCmd = &cobra.Command{
	Use:   "revoke <peer id>",
	Short: "Permanently remove a node from the mesh",
	Long: `Sign a revocation for a node and publish it through the local node. Every
member drops and disconnects the node, and refuses it from then on. Revocation
is permanent: to bring the machine back, give it a new identity (delete
identity.key, auth.json and members.json from its data dir, then init/admit/join).`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		publishAuth(mesh.AuthRevoke, args[0])
	},
}

var meshAuthCmd = &cobra.Command{
	Use:   "auth",
	Short: "Show trusted operators and admitted members",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		st, err := meshClient().GetAuth(ctx)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to get auth state")
		}
		printJSON(st)
	},
}

var meshOperatorCmd = &cobra.Command{
	Use:   "operator",
	Short: "Manage operator keys",
	Long: `Operators sign commands and admissions. Each operator machine has its own
operator key (separate from any node identity); nodes trust the operators in
their join token plus any an already-trusted operator adds.`,
}

var meshOperatorInitCmd = &cobra.Command{
	Use:   "init",
	Short: "Create this machine's operator key and print its id",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		key, err := mesh.LoadOperatorKey(meshOperatorKeyPath)
		if errors.Is(err, mesh.ErrNoOperatorKey) {
			key, err = mesh.CreateOperatorKey(meshOperatorKeyPath)
			if err == nil {
				fmt.Fprintf(os.Stderr, "created %s\n", meshOperatorKeyPath)
			}
		}
		if err != nil {
			log.Fatal().Err(err).Msg("operator key")
		}
		fmt.Println(mesh.OperatorIDOf(key))
	},
}

var meshOperatorIDCmd = &cobra.Command{
	Use:   "id",
	Short: "Print this machine's operator id",
	Args:  cobra.NoArgs,
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Println(mesh.OperatorIDOf(loadOperatorKey()))
	},
}

var meshOperatorAddCmd = &cobra.Command{
	Use:   "add <operator id>",
	Short: "Trust another operator mesh-wide",
	Args:  cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		publishAuth(mesh.AuthOperatorAdd, args[0])
	},
}

var meshOperatorRevokeCmd = &cobra.Command{
	Use:   "revoke <operator id>",
	Short: "Permanently stop trusting an operator mesh-wide",
	Long: `Revoke an operator. Commands it signs are refused, and operators it added and
nodes it admitted lose their standing (unless also vouched for by another
operator). Revocation is permanent.`,
	Args: cobra.ExactArgs(1),
	Run: func(cmd *cobra.Command, args []string) {
		publishAuth(mesh.AuthOperatorRevoke, args[0])
	},
}

func init() {
	meshCmd.AddCommand(meshInitCmd, meshJoinCmd, meshAdmitCmd, meshRevokeCmd, meshAuthCmd, meshOperatorCmd)
	meshOperatorCmd.AddCommand(meshOperatorInitCmd, meshOperatorIDCmd, meshOperatorAddCmd, meshOperatorRevokeCmd)

	for _, c := range []*cobra.Command{meshInitCmd, meshJoinCmd} {
		c.Flags().StringVar(&meshDataDir, "data-dir", "", "Node data directory (default: ~/.govern/mesh-data)")
	}
	for _, c := range []*cobra.Command{meshAdmitCmd, meshRevokeCmd, meshAuthCmd, meshOperatorAddCmd, meshOperatorRevokeCmd} {
		c.Flags().StringVar(&meshControl, "control", "127.0.0.1:8008", "Local node control socket (host:port)")
	}
	for _, c := range []*cobra.Command{meshAdmitCmd, meshRevokeCmd, meshOperatorInitCmd, meshOperatorIDCmd, meshOperatorAddCmd, meshOperatorRevokeCmd} {
		addOperatorKeyFlag(c)
	}
	meshAdmitCmd.Flags().StringSliceVar(&meshAdmitRoles, "roles", nil, "Roles to assign (e.g. ceph-mon,ceph-osd)")
	meshAdmitCmd.Flags().StringSliceVar(&meshAdmitSeeds, "seed", nil, "Extra seed multiaddrs to put in the token (the local node's addresses are added automatically)")
	meshAdmitCmd.Flags().StringVar(&meshAdmitCluster, "cluster", "", "Cluster name when no local node is running (default \"govern\")")
}
