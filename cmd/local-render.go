// Copyright © 2024 Iggy <iggy@theiggy.com>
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
	"fmt"

	"github.com/goccy/go-yaml"
	"github.com/iggy/govern/pkg/laws"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

// renderCmd represents the render command
var renderCmd = &cobra.Command{
	Use:   "render",
	Short: "output the rendered laws yaml",
	Long: `Render the laws yaml templates and print the resulting merged
configuration to stdout.

This runs the same templating (text/template + sprig, with facts, shared
variables from _variables.yaml and mesh data) and template_path resolution
that apply uses,
then prints the merged Laws as yaml. Useful for debugging templates without
making any changes to the system.
`,
	Run: func(cmd *cobra.Command, args []string) {
		log.Trace().Msg("render called")
		file, _ := cmd.Flags().GetString("file")
		directory, _ := cmd.Flags().GetString("directory")
		var toParse string

		if file != "" {
			toParse = file
		}
		if directory != "" {
			toParse = directory
		}
		if toParse == "" {
			log.Fatal().Msg("render: must specify either --file or --directory")
		}

		merged, err := laws.MergeLaws(toParse, localLawsOptions())
		if err != nil {
			log.Fatal().Msgf("render: failed to process (%s): %v\n", toParse, err)
		}

		out, err := yaml.Marshal(merged)
		if err != nil {
			log.Fatal().Err(err).Msg("render: failed to marshal rendered laws to yaml")
		}
		fmt.Print(string(out))
	},
}

func init() {
	localCmd.AddCommand(renderCmd)

	renderCmd.Flags().StringP("file", "f", "", "local Laws yaml file")
	renderCmd.Flags().StringP("directory", "d", "", "directory with Laws yaml files")
}
