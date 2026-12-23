// Copyright © 2026 Iggy <iggy@theiggy.com>
// All rights reserved.
//
// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are met:
//
// 1. Redistributions of source code must retain the above copyright notice,
//    this list of conditions and the following disclaimer.
//
// 2. Redistributions in binary form must reproduce the above copyright notice,
//    this list of conditions and the following disclaimer in the documentation
//    and/or other materials provided with the distribution.
//
// 3. Neither the name of the copyright holder nor the names of its contributors
//    may be used to endorse or promote products derived from this software
//    without specific prior written permission.
//
// THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
// AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
// IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
// ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE
// LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR
// CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF
// SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS
// INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN
// CONTRACT, STRICT LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE)
// ARISING IN ANY WAY OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE
// POSSIBILITY OF SUCH DAMAGE.

package cmd

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/iggy/govern/pkg/mesh"
)

var (
	meshListenAddrs []string
	meshSeeds       []string
	meshCluster     string
	meshControlAddr string
	meshDataDir     string
	meshPrivate     bool
	meshNoMDNS      bool
	meshJobRetain   time.Duration
)

// startCmd represents the start command
var startCmd = &cobra.Command{
	Use:   "start",
	Short: "Start the mesh node",
	Long: `Start a govern mesh node.

The mesh is masterless: there is no leader, no quorum, and no shared cluster
state beyond a membership table every node keeps a full copy of. Each node
publishes a record about itself, signed with its identity key; records are
exchanged whenever two nodes connect and refreshed by heartbeat. The table is
persisted in the data dir, so after the first start every known member acts as
a seed and start order does not matter. Every node stays connected to every
member, retrying unreachable ones forever. Public members relay for NAT'd ones.

The mesh is closed: only nodes an operator admitted can connect, and every
command must be signed by a trusted operator key. A node must join before it
can start (see "govern mesh admit --help" for the first node):

  govern mesh init               # on the new node: prints its peer id
  govern mesh admit <peer id>    # on an operator machine: prints a join token
  govern mesh join <token>       # on the new node
  govern mesh start

The token records the cluster and seeds, so --cluster and --seed are only
needed to override them. mDNS finds members of the same cluster on the LAN.

Examples:
  # A node with fixed ports (e.g. a public VPS that relays for NAT'd nodes)
  govern mesh start --listen=/ip4/0.0.0.0/tcp/63001 --listen=/ip4/0.0.0.0/udp/63001/quic-v1

  # A NAT'd node that should reserve relay slots on public members
  govern mesh start --private`,
	Run: func(cmd *cobra.Command, args []string) {
		meshDataDir = dataDirOrDefault()
		if err := os.MkdirAll(meshDataDir, 0o700); err != nil {
			log.Fatal().Err(err).Str("dir", meshDataDir).Msg("failed to create data directory")
		}
		jc, err := mesh.ReadJoinConfig(meshDataDir)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to read join config")
		}
		if jc != nil {
			if !cmd.Flags().Changed("cluster") {
				meshCluster = jc.Cluster
			}
			if !cmd.Flags().Changed("seed") {
				meshSeeds = jc.Seeds
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cfg := mesh.Config{
			ListenAddrs:  meshListenAddrs,
			Seeds:        meshSeeds,
			Cluster:      meshCluster,
			DataDir:      meshDataDir,
			Private:      meshPrivate,
			DisableMDNS:  meshNoMDNS,
			JobRetention: meshJobRetain,
		}

		service, err := mesh.NewService(ctx, cfg, log.Logger)
		if err != nil {
			log.Fatal().Err(err).Msg("failed to create mesh service")
		}

		if err := service.Start(ctx); err != nil {
			log.Fatal().Err(err).Msg("failed to start mesh service")
		}

		// Local control socket: the CLI talks to this node over loopback, and
		// the node fans requests out across the mesh. Bind to localhost.
		httpServer := mesh.NewHTTPServer(service, meshControlAddr, log.Logger)
		go func() {
			if err := httpServer.Start(); err != nil && err != http.ErrServerClosed {
				log.Error().Err(err).Msg("control socket error")
			}
		}()

		log.Info().
			Str("control", meshControlAddr).
			Str("data_dir", meshDataDir).
			Str("cluster", meshCluster).
			Bool("private", meshPrivate).
			Msg("mesh node started")

		sigChan := make(chan os.Signal, 1)
		signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
		<-sigChan

		log.Info().Msg("shutting down mesh node")
		cancel()

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer shutdownCancel()

		if err := httpServer.Stop(shutdownCtx); err != nil {
			log.Error().Err(err).Msg("failed to stop control socket")
		}
		if err := service.Stop(); err != nil {
			log.Error().Err(err).Msg("failed to stop mesh service")
		}
	},
}

func init() {
	meshCmd.AddCommand(startCmd)

	startCmd.Flags().StringSliceVar(&meshListenAddrs, "listen", nil, "libp2p listen multiaddrs (default: TCP+QUIC on all interfaces, random port)")
	startCmd.Flags().StringSliceVar(&meshSeeds, "seed", nil, "Multiaddr of an existing member to join through (default: seeds from the join token)")
	startCmd.Flags().StringVar(&meshCluster, "cluster", mesh.DefaultCluster, "Cluster name (default: from the join token, else \"govern\")")
	startCmd.Flags().StringVar(&meshControlAddr, "control", "127.0.0.1:8008", "Local control socket address for the CLI")
	startCmd.Flags().StringVar(&meshDataDir, "data-dir", "", "Data directory (node identity and members.json) (default: ~/.govern/mesh-data)")
	startCmd.Flags().BoolVar(&meshPrivate, "private", false, "Hint that this node is behind NAT (reserve relay slots)")
	startCmd.Flags().BoolVar(&meshNoMDNS, "no-mdns", false, "Disable mDNS discovery on the LAN")
	startCmd.Flags().DurationVar(&meshJobRetain, "job-retention", mesh.DefaultJobRetention, "How long finished jobs (output and results) are kept in the data dir")

	viper.BindPFlag("mesh.listen", startCmd.Flags().Lookup("listen"))
	viper.BindPFlag("mesh.seed", startCmd.Flags().Lookup("seed"))
	viper.BindPFlag("mesh.cluster", startCmd.Flags().Lookup("cluster"))
	viper.BindPFlag("mesh.control", startCmd.Flags().Lookup("control"))
	viper.BindPFlag("mesh.data-dir", startCmd.Flags().Lookup("data-dir"))
	viper.BindPFlag("mesh.private", startCmd.Flags().Lookup("private"))
	viper.BindPFlag("mesh.no-mdns", startCmd.Flags().Lookup("no-mdns"))
	viper.BindPFlag("mesh.job-retention", startCmd.Flags().Lookup("job-retention"))
}
