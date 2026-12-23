//go:build !windows

package runner

import (
	"os/exec"
	"syscall"
)

// killGroup runs the command in its own process group and, on timeout or
// shutdown, kills the whole group: background programs the shell started
// stop with it instead of running on.
func killGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
