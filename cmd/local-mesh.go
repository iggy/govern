package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"

	"github.com/iggy/govern/pkg/laws"
	"github.com/iggy/govern/pkg/mesh"
	"github.com/iggy/govern/pkg/meshdata"
)

var (
	localMeshDataDir string
	localMeshControl string
	localNoMesh      bool
)

// localLawsOptions returns the render options for the local commands, with
// the mesh data templates see as .mesh.
func localLawsOptions() laws.Options {
	return laws.Options{Mesh: localMeshView()}
}

// localMeshView reads mesh membership for templates: from the node's data dir
// by default, or from a running node with --mesh-control. When there is none
// (or it can't be read) templates get a nil .mesh, which fails any template
// that uses it without an `if .mesh` guard.
func localMeshView() *meshdata.Mesh {
	if localNoMesh {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if localMeshControl != "" {
		st, err := mesh.NewClient(fmt.Sprintf("http://%s", localMeshControl), log.Logger).GetStatus(ctx)
		if err != nil {
			log.Warn().Err(err).Str("control", localMeshControl).Msg("cannot read mesh data from the node; templates get no .mesh")
			return nil
		}
		return mesh.ViewFromStatus(st)
	}

	dir := localMeshDataDir
	if dir == "" {
		dir = defaultDataDir()
	}
	view, err := mesh.LoadView(ctx, dir)
	if err != nil {
		log.Warn().Err(err).Str("data_dir", dir).Msg("cannot read mesh data; templates get no .mesh")
		return nil
	}
	if view == nil {
		log.Debug().Str("data_dir", dir).Msg("no mesh membership in data dir; templates get no .mesh")
	}
	return view
}

func init() {
	// every local command that renders laws templates
	for _, c := range []*cobra.Command{applyCmd, pretendCmd, renderCmd, lintCmd} {
		c.Flags().StringVar(&localMeshDataDir, "mesh-data-dir", "",
			"Mesh node data dir that .mesh in templates is read from (default: ~/.govern/mesh-data)")
		c.Flags().StringVar(&localMeshControl, "mesh-control", "",
			"Read .mesh from the running mesh node at this control socket (host:port) instead of the data dir")
		c.Flags().BoolVar(&localNoMesh, "no-mesh", false,
			"Render templates without mesh data (.mesh is nil)")
	}
}
