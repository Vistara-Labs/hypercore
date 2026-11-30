package hypercore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// killGuestVMM SIGKILLs the Firecracker process of restored guest id, found
// through the pid file its shim wrote in stateRoot/restore-<id>. It only
// signals a process named firecracker whose working directory is that state
// directory, so a stale or recycled pid is never touched. The shim exits with
// its VMM and containerd then reaps the task, which lets a retried stop delete
// the container. Cold-booted guests keep their VMM state under a random
// directory and are not handled here.
func killGuestVMM(stateRoot, id string) (bool, error) {
	if !canonicalWarmID(id) {
		return false, fmt.Errorf("refusing to kill VMM of invalid guest id %q", id)
	}
	dir := filepath.Join(stateRoot, "restore-"+id)
	data, err := os.ReadFile(filepath.Join(dir, "firecracker.pid"))
	if err != nil {
		return false, fmt.Errorf("find guest VMM: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return false, fmt.Errorf("invalid guest VMM pid %q", data)
	}
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	comm, err := os.ReadFile(filepath.Join(proc, "comm"))
	if err != nil {
		return false, fmt.Errorf("inspect guest VMM %d: %w", pid, err)
	}
	cwd, err := os.Readlink(filepath.Join(proc, "cwd"))
	if err != nil {
		return false, fmt.Errorf("inspect guest VMM %d: %w", pid, err)
	}
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(comm)) != "firecracker" || cwd != want {
		return false, fmt.Errorf("pid %d is not the VMM of guest %s", pid, id)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return false, fmt.Errorf("kill guest VMM %d: %w", pid, err)
	}
	// Give the shim a moment to observe the exit before the retried stop.
	for i := 0; i < 20; i++ {
		if _, err := os.Stat(proc); errors.Is(err, os.ErrNotExist) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true, nil
}
