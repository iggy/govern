//go:build !unix

package mesh

import "os/exec"

// killProcessGroup is a no-op where process groups aren't available; only
// the direct child is killed on cancel.
func killProcessGroup(*exec.Cmd) {}
