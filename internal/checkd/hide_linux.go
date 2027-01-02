package checkd

import "syscall"

// Hide keeps the memory, the environment and the open files of this process
// from the programs it starts, which run as the same user: once a process is
// not dumpable, only root reads them or attaches to it.
func Hide() error {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, syscall.PR_SET_DUMPABLE, 0, 0); errno != 0 {
		return errno
	}
	return nil
}
