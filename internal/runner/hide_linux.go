package runner

import "syscall"

// HideProcess stops other programs of the same user, such as shell jobs,
// from reading this process's environment and memory in /proc. It also
// turns off core dumps and attaching a debugger. Root with CAP_SYS_PTRACE
// can still read them.
func HideProcess() error {
	const prSetDumpable = 4
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
