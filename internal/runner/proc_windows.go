//go:build windows

package runner

import "os/exec"

// killGroup does nothing on Windows: only cmd itself is killed.
func killGroup(cmd *exec.Cmd) {}
