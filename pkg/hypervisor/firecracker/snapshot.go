package firecracker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"syscall"
	"time"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v2"
	"github.com/containerd/ttrpc"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/firecracker-microvm/firecracker-go-sdk/vsock"
	"golang.org/x/sys/unix"

	"vistara-node/internal/restoreinit"
	"vistara-node/pkg/models"
)

const (
	poolRoot  = "/var/lib/hypercore/pools"
	agentPort = 10789
)

var poolName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

func poolDirectory(name string) (string, error) {
	if !poolName.MatchString(name) {
		return "", errors.New("invalid snapshot pool name")
	}
	return filepath.Join(poolRoot, name), nil
}

type snapshotSpec struct {
	Format            int
	VCPUs             int32
	MemoryMiB         int32
	DriveBytes        int64
	KernelSHA256      string
	RootfsSHA256      string
	FirecrackerSHA256 string
}

func fileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func snapshotInputs(bin string, spec models.MicroVMSpec, size int64) (snapshotSpec, error) {
	if size <= 0 || size%512 != 0 || spec.VCPU < 1 || spec.MemoryInMb < 1 {
		return snapshotSpec{}, errors.New("invalid snapshot hardware")
	}
	m := snapshotSpec{Format: 4, VCPUs: spec.VCPU, MemoryMiB: spec.MemoryInMb, DriveBytes: size}
	var err error
	if m.KernelSHA256, err = fileHash(spec.Kernel); err != nil {
		return m, err
	}
	if m.RootfsSHA256, err = fileHash(spec.RootfsPath); err != nil {
		return m, err
	}
	m.FirecrackerSHA256, err = fileHash(bin)
	return m, err
}

// FC 1.8 persists backing paths and the vsock UDS in the saved device state.
// The identical relative names resolve in a different, private VMM working
// directory for every launch. Workload disks never belong to the warm pool.
func snapshotFiles(dir, rootfs, image string) error {
	rootfs, err := filepath.Abs(rootfs)
	if err != nil {
		return err
	}
	if err := os.Symlink(rootfs, filepath.Join(dir, "root-drive")); err != nil {
		return err
	}
	if image != "" {
		image, err = filepath.Abs(image)
		if err != nil {
			return err
		}
		return os.Symlink(image, filepath.Join(dir, "work-drive"))
	}
	return nil
}

type snapshotVMM struct {
	cmd  *exec.Cmd
	done chan struct{}
	api  *http.Client
}

func startSnapshotVMM(ctx context.Context, bin, work string, lease *os.File, args ...string) (*snapshotVMM, error) {
	stdout, err := os.OpenFile(filepath.Join(work, "firecracker.stdout"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	stderr, err := os.OpenFile(filepath.Join(work, "firecracker.stderr"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	defer stderr.Close()
	cmd := exec.Command(bin, append([]string{"--api-sock", "api.sock"}, args...)...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = work, stdout, stderr
	// Keep the spawning thread alive until Wait returns. Linux Pdeathsig
	// refers to that thread. A shim crash then also kills its restored VMM.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if lease != nil {
		cmd.ExtraFiles = []*os.File{lease}
	}
	target, err := ns.GetCurrentNS()
	if err != nil {
		return nil, err
	}
	started := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		// Returning with the thread locked discards the thread in target netns.
		defer close(done)
		defer target.Close()
		if err := target.Set(); err != nil {
			started <- err
			return
		}
		err := cmd.Start()
		started <- err
		if err == nil {
			_ = cmd.Wait()
		}
	}()
	if err := <-started; err != nil {
		return nil, err
	}
	// procfs keeps the dial path within sockaddr_un even for a deeply nested pool.
	socket := fmt.Sprintf("/proc/%d/cwd/api.sock", cmd.Process.Pid)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	v := &snapshotVMM{cmd: cmd, done: done, api: &http.Client{Transport: transport}}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(socket); err == nil {
			return v, nil
		}
		select {
		case <-ctx.Done():
			v.kill()
			return nil, ctx.Err()
		case <-v.done:
			return nil, fmt.Errorf("Firecracker exited before API readiness: %s", cmd.ProcessState)
		case <-ticker.C:
		}
	}
}

func (v *snapshotVMM) kill() {
	_ = v.cmd.Process.Kill()
	<-v.done
	v.api.CloseIdleConnections()
}

func (v *snapshotVMM) request(ctx context.Context, method, path string, body any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := v.api.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("Firecracker %s %s: %s: %s", method, path, resp.Status, b)
	}
	return nil
}

// PrepareSnapshot independently cold-boots one donor. It never starts a
// workload or resumes the donor after capturing its initialized agent.
func PrepareSnapshot(ctx context.Context, bin, name string, spec models.MicroVMSpec, driveBytes int64) error {
	dir, err := poolDirectory(name)
	if err != nil {
		return err
	}
	// systemd fills an explicitly empty machine-id on first boot. Never
	// snapshot a rootfs with an already provisioned, shared machine identity.
	check := exec.CommandContext(ctx, "unsquashfs", "-cat", spec.RootfsPath, "etc/machine-id")
	identity, err := check.Output()
	if err != nil || len(identity) != 0 {
		return errors.New("snapshot donor requires an empty /etc/machine-id in its squashfs; use scripts/prepare-snapshot-rootfs.sh")
	}
	manifest, err := snapshotInputs(bin, spec, driveBytes)
	if err != nil {
		return err
	}
	return buildPoolSlot(ctx, dir, func(slot string, lease *os.File) error {
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		// Keep all donor scratch files in its leased reservation. After an
		// abrupt CLI exit the next pool operation can reclaim them together.
		work := filepath.Join(slot, "donor-work")
		if err := os.Mkdir(work, 0700); err != nil {
			return err
		}
		defer os.RemoveAll(work)
		if err := snapshotFiles(work, spec.RootfsPath, ""); err != nil {
			return err
		}
		drive, err := os.OpenFile(filepath.Join(work, "work-drive"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		err = drive.Truncate(driveBytes)
		closeErr := drive.Close()
		if err != nil || closeErr != nil {
			return errors.Join(err, closeErr)
		}
		kernel, err := filepath.Abs(spec.Kernel)
		if err != nil {
			return err
		}
		kernelLine := DefaultKernelCmdLine()
		args := kernelLine.String()
		cfg := VmmConfig{
			MachineConfig: MachineConfig{VcpuCount: int64(spec.VCPU), MemSizeMib: int64(spec.MemoryInMb)},
			BootSource:    BootSourceConfig{KernelImagePage: kernel, BootArgs: &args},
			BlockDevices: []BlockDeviceConfig{
				{ID: "rootfs", PathOnHost: "root-drive", IsRootDevice: true, IsReadOnly: true, CacheType: CacheTypeUnsafe},
				{ID: "image", PathOnHost: "work-drive", CacheType: CacheTypeUnsafe},
			},
			NetDevices:  []NetworkInterfaceConfig{},
			VsockDevice: &VsockDeviceConfig{GuestCID: 3, UDSPath: "firecracker.vsock"},
		}
		data, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(work, "config.json"), data, 0600); err != nil {
			return err
		}
		v, err := startSnapshotVMM(ctx, bin, work, lease, "--config-file", "config.json")
		if err != nil {
			return err
		}
		defer v.kill()
		conn, err := vsock.DialContext(ctx, fmt.Sprintf("/proc/%d/cwd/firecracker.vsock", v.cmd.Process.Pid), agentPort, vsock.WithDialTimeout(time.Second))
		if err != nil {
			return fmt.Errorf("wait for donor guest agent: %w", err)
		}
		rpc := ttrpc.NewClient(conn)
		err = VerifySnapshotAgent(ctx, taskAPI.NewTaskClient(rpc))
		closeErr = rpc.Close()
		if err != nil || closeErr != nil {
			return fmt.Errorf("donor agent readiness: %w", errors.Join(err, closeErr))
		}
		probe, err := vsock.DialContext(ctx, fmt.Sprintf("/proc/%d/cwd/firecracker.vsock", v.cmd.Process.Pid), restoreinit.Port)
		if err != nil {
			return fmt.Errorf("dial donor guest bootstrap readiness: %w", err)
		}
		err = restoreinit.ProbeDonor(ctx, probe)
		closeErr = probe.Close()
		if err != nil || closeErr != nil {
			return fmt.Errorf("donor guest bootstrap readiness: %w", errors.Join(err, closeErr))
		}
		if err := v.request(ctx, "PATCH", "/vm", map[string]string{"state": "Paused"}); err != nil {
			return err
		}
		if err := v.request(ctx, "PUT", "/snapshot/create", map[string]string{
			"snapshot_type": "Full", "snapshot_path": filepath.Join(slot, "state"), "mem_file_path": filepath.Join(slot, "mem"),
		}); err != nil {
			return err
		}
		data, err = json.Marshal(manifest)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(slot, "manifest.json"), data, 0600)
	})
}

// VerifySnapshotAgent uses a read-only task RPC before any workload is created.
func VerifySnapshotAgent(ctx context.Context, client taskAPI.TaskService) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	result, err := client.Connect(ctx, &taskAPI.ConnectRequest{})
	if err != nil {
		return err
	}
	if result.GetShimPid() == 0 || result.GetTaskPid() != 0 {
		return errors.New("unexpected pre-task guest agent identity")
	}
	return nil
}

func markPhase(dir, taskID, event string) error {
	if os.Getenv("HYPERCORE_MEASURE_STARTUP") != "1" {
		return nil
	}
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, event), []byte(fmt.Sprintf("%s %d\n", taskID, ts.Nano())), 0600)
}

func (f *Service) restore(ctx context.Context, vm *models.MicroVM, complete func(error)) (err error) {
	pool, err := poolDirectory(vm.Spec.RestorePool)
	if err != nil {
		return err
	}
	drive, err := os.Open(vm.Spec.ImagePath)
	if err != nil {
		return err
	}
	size, err := drive.Seek(0, io.SeekEnd)
	drive.Close()
	if err != nil {
		return err
	}
	inputs, err := snapshotInputs(f.config.FirecrackerBin, vm.Spec, size)
	if err != nil {
		return err
	}
	state := NewState(vm.ID, f.config.StateRoot, f.fs)
	if err := os.MkdirAll(f.config.StateRoot, 0755); err != nil {
		return err
	}
	if err := os.Mkdir(state.Root(), 0700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(state.Root())
		}
	}()
	if err := os.WriteFile(filepath.Join(state.Root(), "restore-pool"), []byte(vm.Spec.RestorePool), 0600); err != nil {
		return err
	}
	slot, lease, err := claimPoolSlot(pool, vm.TaskID)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(slot)
			lease.Close()
		}
	}()
	data, err := os.ReadFile(filepath.Join(slot, "manifest.json"))
	if err != nil {
		return err
	}
	var saved snapshotSpec
	if err := json.Unmarshal(data, &saved); err != nil {
		return err
	}
	if inputs != saved {
		return fmt.Errorf("snapshot inputs disagree: current %+v, donor %+v", inputs, saved)
	}
	if err := snapshotFiles(state.Root(), vm.Spec.RootfsPath, vm.Spec.ImagePath); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	v, err := startSnapshotVMM(ctx, f.config.FirecrackerBin, state.Root(), lease)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if os.Getenv("HYPERCORE_DIAGNOSE_RESTORE") == "1" {
				err = fmt.Errorf("%w (restore signals: %s)", err, RestoreFailureSignals(f.config.StateRoot, vm.ID))
			}
			v.kill()
		}
	}()
	if err := state.SetPid(v.cmd.Process.Pid); err != nil {
		return err
	}
	if err := markPhase(state.Root(), vm.TaskID, "snapshot-load-begin"); err != nil {
		return err
	}
	if err := v.request(ctx, "PUT", "/snapshot/load", map[string]any{
		"snapshot_path": filepath.Join(slot, "state"),
		"mem_backend":   map[string]string{"backend_type": "File", "backend_path": filepath.Join(slot, "mem")},
		"resume_vm":     false,
	}); err != nil {
		return err
	}
	if err := markPhase(state.Root(), vm.TaskID, "snapshot-loaded"); err != nil {
		return err
	}
	if err := v.request(ctx, "PATCH", "/vm", map[string]string{"state": "Resumed"}); err != nil {
		return err
	}
	if err := markPhase(state.Root(), vm.TaskID, "snapshot-resumed"); err != nil {
		return err
	}
	// The helper exits after one exchange with the host. No workload or
	// workload capabilities exist until this preflight succeeds.
	preflight, cancelPreflight := context.WithTimeout(ctx, 10*time.Second)
	defer cancelPreflight()
	bootstrap, err := vsock.DialContext(preflight, state.VSockPath(), restoreinit.Port, vsock.WithRetryInterval(2*time.Millisecond))
	if err != nil {
		return fmt.Errorf("dial snapshot guest bootstrap: %w", err)
	}
	err = restoreinit.Host(preflight, bootstrap)
	bootstrap.Close()
	if err != nil {
		return fmt.Errorf("snapshot guest bootstrap: %w", err)
	}
	if err := markPhase(state.Root(), vm.TaskID, "guest-bootstrap-ready"); err != nil {
		return err
	}
	f.restored = v
	go func() {
		<-v.done
		v.api.CloseIdleConnections()
		cleanupErr := os.RemoveAll(slot)
		lease.Close()
		if err := cleanupErr; err != nil {
			complete(fmt.Errorf("remove spent snapshot: %w", err))
			return
		}
		if !v.cmd.ProcessState.Success() {
			complete(fmt.Errorf("restored VMM exited: %s", v.cmd.ProcessState))
			return
		}
		complete(nil)
	}()
	return nil
}

// CleanupRestore is called by containerd's shim delete action after a
// disconnect. It also works in a fresh process without the old VM object.
func CleanupRestore(ctx context.Context, stateRoot, taskID string) error {
	if !canonicalUUID(taskID) {
		return nil
	}
	dir := filepath.Join(stateRoot, "restore-"+taskID)
	data, err := os.ReadFile(filepath.Join(dir, "restore-pool"))
	if errors.Is(err, os.ErrNotExist) {
		// The directory is created before a slot can be claimed.
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err != nil {
		return err
	}
	pool, err := poolDirectory(string(data))
	if err != nil {
		return err
	}
	if err := checkPool(pool); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		err := withPoolLockMode(pool, syscall.LOCK_EX|syscall.LOCK_NB, func(*os.File) error { return reapUnusedSlots(pool, taskID) })
		if err == nil || errors.Is(err, os.ErrNotExist) {
			return os.RemoveAll(dir)
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("snapshot lease still active: %w", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}
