//go:build unix

package mesh

import (
	"os/exec"
	"syscall"
)

// killProcessGroup runs cmd in its own process group and makes cancelling it
// kill the whole group, so a cancelled or timed-out job doesn't leave its
// children running.
func killProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
