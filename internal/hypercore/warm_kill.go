package hypercore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"vistara-node/internal/warmpool"
)

// killGuestVMM SIGKILLs the Firecracker process of guest id, restored or
// cold-booted. warmpool.FindGuestVMM only returns a pid it can prove is that
// guest's VMM, so a stale or recycled pid is never touched. The shim exits
// with its VMM and containerd then reaps the task, which lets a retried stop
// delete the container.
func killGuestVMM(stateRoot, id string) (bool, error) {
	pid, err := warmpool.FindGuestVMM(stateRoot, id, warmpool.HostProc{})
	if err != nil {
		return false, err
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return false, fmt.Errorf("kill guest VMM %d: %w", pid, err)
	}
	// Give the shim a moment to observe the exit before the retried stop.
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	for i := 0; i < 20; i++ {
		if _, err := os.Stat(proc); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true, nil
}
