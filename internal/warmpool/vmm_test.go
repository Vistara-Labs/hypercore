package warmpool

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/google/uuid"
)

type fakeProc map[int]struct {
	comm, cwd string
	args      []string
}

func (f fakeProc) get(pid int) (struct {
	comm, cwd string
	args      []string
}, error) {
	p, ok := f[pid]
	if !ok {
		return p, errors.New("no such process")
	}
	return p, nil
}
func (f fakeProc) Comm(pid int) (string, error)      { p, err := f.get(pid); return p.comm, err }
func (f fakeProc) Cwd(pid int) (string, error)       { p, err := f.get(pid); return p.cwd, err }
func (f fakeProc) Cmdline(pid int) ([]string, error) { p, err := f.get(pid); return p.args, err }

func vmmDir(t *testing.T, root, name, taskID string, pid int) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, vmmPIDFile), []byte(strconv.Itoa(pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if taskID != "" {
		if err := os.WriteFile(filepath.Join(dir, vmmTaskIDFile), []byte(taskID), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// A --boot-cold guest keeps its VMM state under a random directory name. The
// force-kill fallback must find it through the recorded task ID; before this,
// only restored guests (restore-<id>) could be found, so a wedged boot-cold
// guest was never killed and stayed running after warm serve exited (#25).
func TestFindGuestVMMCoversBootColdGuests(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	id := uuid.NewString()
	dir := vmmDir(t, root, uuid.NewString(), id, 4242)
	vmmDir(t, root, uuid.NewString(), uuid.NewString(), 4343) // another guest
	proc := fakeProc{
		4242: {comm: "firecracker", cwd: "/", args: []string{"/opt/hypercore/bin/firecracker", "--boot-timer", "--no-api", "--config-file", filepath.Join(dir, vmmConfigFile)}},
		4343: {comm: "firecracker", cwd: "/", args: []string{"firecracker", "--config-file", "/elsewhere/firecracker.cfg"}},
	}
	pid, err := FindGuestVMM(root, id, proc)
	if err != nil || pid != 4242 {
		t.Fatalf("got %d, %v; want 4242", pid, err)
	}
}

func TestFindGuestVMMRestoredGuest(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	id := uuid.NewString()
	dir := vmmDir(t, root, "restore-"+id, "", 5151)
	pid, err := FindGuestVMM(root, id, fakeProc{5151: {comm: "firecracker", cwd: dir}})
	if err != nil || pid != 5151 {
		t.Fatalf("got %d, %v", pid, err)
	}
	if _, err := FindGuestVMM(root, id, fakeProc{5151: {comm: "firecracker", cwd: "/tmp"}}); err == nil {
		t.Fatal("accepted a restored VMM pid whose cwd is elsewhere")
	}
}

// The fallback SIGKILLs what this returns, so every unproven pid is refused.
func TestFindGuestVMMRefusesUnprovenPIDs(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	id := uuid.NewString()
	dir := vmmDir(t, root, uuid.NewString(), id, 7070)
	good := []string{"firecracker", "--config-file", filepath.Join(dir, vmmConfigFile)}
	cases := map[string]fakeProc{
		"recycled pid, other program": {7070: {comm: "sleep", args: good}},
		"other guest's VMM":           {7070: {comm: "firecracker", args: []string{"firecracker", "--config-file", "/var/lib/x/firecracker.cfg"}}},
		"no config flag":              {7070: {comm: "firecracker", args: []string{"firecracker", filepath.Join(dir, vmmConfigFile)}}},
		"process gone":                {},
	}
	for name, proc := range cases {
		if pid, err := FindGuestVMM(root, id, proc); err == nil {
			t.Errorf("%s: returned pid %d", name, pid)
		}
	}
	if _, err := FindGuestVMM(root, "../"+id, fakeProc{7070: {comm: "firecracker", args: good}}); err == nil {
		t.Error("accepted a non-canonical id")
	}
	if _, err := FindGuestVMM(root, uuid.NewString(), fakeProc{7070: {comm: "firecracker", args: good}}); err == nil {
		t.Error("found a VMM for a guest no directory records")
	}
	// Two directories claiming one guest is never resolved by guessing.
	vmmDir(t, root, uuid.NewString(), id, 7070)
	if _, err := FindGuestVMM(root, id, fakeProc{7070: {comm: "firecracker", args: good}}); err == nil {
		t.Error("picked one of two directories claiming the same guest")
	}
}
