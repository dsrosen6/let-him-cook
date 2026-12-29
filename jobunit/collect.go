package jobunit

import (
	"errors"
	"unsafe"

	"golang.org/x/sys/unix"
)

// childInfo is the start of what the kernel tells of a child that ended, as it lies in
// a unix.Siginfo on a 64-bit machine. That type doesn't name the process.
type childInfo struct {
	_   [4]int32
	pid int32
}

// collectOrphans collects the processes that end as children of this one, until the
// command does. The helper is the first process in the job unit, so every process there
// that loses its parent becomes its child, and stays as a zombie until it is collected.
//
// The command's exit code can be read only once and belongs to exec.Cmd. So this looks
// at who ended without collecting it, and then collects that one process, unless it is
// the command. It may run only while nothing else starts or waits for other children.
func collectOrphans(command int) {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_ALL, 0, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return // no children are left
		}
		pid := int((*childInfo)(unsafe.Pointer(&info)).pid)
		// The unit ends with the command, and the kernel clears up what is left in it.
		if pid == command {
			return
		}
		// It has ended, so this doesn't block.
		for {
			if _, err := unix.Wait4(pid, nil, 0, nil); !errors.Is(err, unix.EINTR) {
				break
			}
		}
	}
}
