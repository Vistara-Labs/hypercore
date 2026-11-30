package hypercore

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/google/uuid"
)

// The force-kill fallback must never signal a process that is not the
// guest's own Firecracker VMM, even if the pid file points at it.
func TestKillGuestVMMRefusesForeignProcesses(t *testing.T) {
	root := t.TempDir()
	id := uuid.NewString()
	if killed, err := killGuestVMM(root, "../"+id); killed || err == nil {
		t.Fatal("accepted a non-canonical guest id")
	}
	if killed, err := killGuestVMM(root, id); killed || err == nil {
		t.Fatal("killed without a pid file")
	}
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }()
	dir := filepath.Join(root, "restore-"+id)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "firecracker.pid"), []byte(strconv.Itoa(sleeper.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	if killed, err := killGuestVMM(root, id); killed || err == nil {
		t.Fatal("killed a process that is not the guest VMM")
	}
	if sleeper.ProcessState != nil {
		t.Fatal("foreign process was signalled")
	}
	if err := sleeper.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("foreign process gone: %v", err)
	}
}
