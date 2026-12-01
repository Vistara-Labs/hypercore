package warmpool

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// File names inside a Firecracker VMM state directory. They match
// pkg/hypervisor/firecracker State: PIDPath, ConfigPath and TaskIDPath.
const (
	vmmPIDFile    = "firecracker.pid"
	vmmConfigFile = "firecracker.cfg"
	vmmTaskIDFile = "task-id"
)

// ProcFS reads the /proc facts FindGuestVMM trusts. HostProc reads the real one.
type ProcFS interface {
	Comm(pid int) (string, error)
	Cwd(pid int) (string, error)
	Cmdline(pid int) ([]string, error)
}

// HostProc is ProcFS over the host's /proc.
type HostProc struct{}

func (HostProc) Comm(pid int) (string, error) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
	return strings.TrimSpace(string(b)), err
}

func (HostProc) Cwd(pid int) (string, error) {
	return os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
}

func (HostProc) Cmdline(pid int) ([]string, error) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	return strings.Split(strings.TrimRight(string(b), "\x00"), "\x00"), err
}

// FindGuestVMM returns the pid of the Firecracker VMM that runs task id,
// looking in the shim state root. It only returns a pid it can prove belongs
// to that guest, so a stale or recycled pid is never reported:
//
//   - A restored guest's VMM runs in stateRoot/restore-<id> as its working
//     directory.
//   - A cold-booted guest's state directory has a random name. The shim
//     records the task ID in it, and its VMM's command line names the config
//     file in that directory.
//
// The process must also be named firecracker.
func FindGuestVMM(stateRoot, id string, proc ProcFS) (int, error) {
	if u, err := uuid.Parse(id); err != nil || u.String() != id {
		return 0, fmt.Errorf("refusing to find VMM of invalid guest id %q", id)
	}
	restored := filepath.Join(stateRoot, "restore-"+id)
	if _, err := os.Stat(restored); err == nil {
		pid, err := readVMMPID(restored)
		if err != nil {
			return 0, err
		}
		if err := checkComm(proc, pid); err != nil {
			return 0, err
		}
		cwd, err := proc.Cwd(pid)
		if err != nil {
			return 0, fmt.Errorf("inspect guest VMM %d: %w", pid, err)
		}
		want, err := filepath.EvalSymlinks(restored)
		if err != nil {
			return 0, err
		}
		if cwd != want {
			return 0, fmt.Errorf("pid %d is not the VMM of guest %s", pid, id)
		}
		return pid, nil
	}

	entries, err := os.ReadDir(stateRoot)
	if err != nil {
		return 0, fmt.Errorf("find guest VMM: %w", err)
	}
	var dirs []string
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), "restore-") {
			continue
		}
		dir := filepath.Join(stateRoot, e.Name())
		b, err := os.ReadFile(filepath.Join(dir, vmmTaskIDFile))
		if err == nil && strings.TrimSpace(string(b)) == id {
			dirs = append(dirs, dir)
		}
	}
	switch len(dirs) {
	case 0:
		return 0, fmt.Errorf("find guest VMM: no state directory records guest %s", id)
	case 1:
	default:
		return 0, fmt.Errorf("find guest VMM: %d state directories claim guest %s", len(dirs), id)
	}
	dir, err := filepath.EvalSymlinks(dirs[0])
	if err != nil {
		return 0, err
	}
	pid, err := readVMMPID(dir)
	if err != nil {
		return 0, err
	}
	if err := checkComm(proc, pid); err != nil {
		return 0, err
	}
	args, err := proc.Cmdline(pid)
	if err != nil {
		return 0, fmt.Errorf("inspect guest VMM %d: %w", pid, err)
	}
	want := filepath.Join(dir, vmmConfigFile)
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--config-file" && filepath.Clean(args[i+1]) == want {
			return pid, nil
		}
	}
	return 0, fmt.Errorf("pid %d is not the VMM of guest %s", pid, id)
}

func readVMMPID(dir string) (int, error) {
	data, err := os.ReadFile(filepath.Join(dir, vmmPIDFile))
	if err != nil {
		return 0, fmt.Errorf("find guest VMM: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return 0, fmt.Errorf("invalid guest VMM pid %q", data)
	}
	return pid, nil
}

func checkComm(proc ProcFS, pid int) error {
	comm, err := proc.Comm(pid)
	if err != nil {
		return fmt.Errorf("inspect guest VMM %d: %w", pid, err)
	}
	if comm != "firecracker" {
		return errors.New("pid " + strconv.Itoa(pid) + " is not a firecracker process")
	}
	return nil
}
