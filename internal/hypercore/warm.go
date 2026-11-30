package hypercore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"

	ctr "github.com/containerd/containerd"
	"github.com/containerd/containerd/namespaces"
	"github.com/google/uuid"
	toml "github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"

	"vistara-node/internal/warmpool"
	repository "vistara-node/pkg/containerd"
	"vistara-node/pkg/defaults"
	"vistara-node/pkg/hypervisor/firecracker"
)

var warmName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,40}$`)
var warmTask = regexp.MustCompile(`ID: ([a-f0-9-]{36})`)
var pinnedWorkload = regexp.MustCompile(`.+@sha256:[a-f0-9]{64}$`)

// Discard arbitrary guest output while verifying the bounded expected reply.
type standbyMarker struct {
	remaining string
	invalid   bool
}

func (m *standbyMarker) Write(data []byte) (int, error) {
	if !m.invalid {
		if len(data) > len(m.remaining) || string(data) != m.remaining[:len(data)] {
			m.invalid = true
		} else {
			m.remaining = m.remaining[len(data):]
		}
	}
	return len(data), nil
}

type warmBackend struct {
	exe, namespace, donorPool, hac string
	bootCold                       bool // boot from the image with the hac's network instead of restoring a networkless donor
	size                           int64
	memoryMiB                      int32
	lock                           *os.File
	client                         *ctr.Client
}

func (b *warmBackend) cli(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, b.exe, args...)
	cmd.Args[0] = "hypercore"
	cmd.ExtraFiles = []*os.File{b.lock}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	return cmd
}

// There is exactly one provisioner in this private namespace. Reaping can
// concurrently remove older guests, but only this attempt can add inventory.
func (b *warmBackend) inventory(ctx context.Context) (map[string]bool, map[string]bool, error) {
	ids, err := b.owned(ctx)
	if err != nil {
		return nil, nil, err
	}
	tasks := make(map[string]bool)
	for _, id := range ids {
		tasks[id] = true
	}
	entries, err := os.ReadDir(filepath.Join("/var/lib/hypercore/pools", b.donorPool))
	if err != nil && !os.IsNotExist(err) {
		return nil, nil, err
	}
	slots := make(map[string]bool)
	for _, entry := range entries {
		slots[entry.Name()] = true
	}
	return tasks, slots, nil
}

func (b *warmBackend) retireAttempt(ctx context.Context, oldTasks, oldSlots map[string]bool) error {
	tasks, slots, err := b.inventory(ctx)
	if err != nil {
		return err
	}
	for id := range tasks {
		if !oldTasks[id] {
			if err := b.Stop(ctx, id); err != nil {
				return err
			}
		}
	}
	for name := range slots {
		if oldSlots[name] {
			continue
		}
		if id, ok := strings.CutPrefix(name, "ready-"); ok && canonicalWarmID(id) {
			// A published donor whose spawn failed before claim. The preparing
			// child has exited and another attempt cannot consume this slot.
			if err := os.RemoveAll(filepath.Join("/var/lib/hypercore/pools", b.donorPool, name)); err != nil {
				return err
			}
			continue
		}
		owner, donor, ok := strings.Cut(strings.TrimPrefix(name, "spent-v2-"), "_")
		if !strings.HasPrefix(name, "spent-v2-") || !ok || !canonicalWarmID(owner) || !canonicalWarmID(donor) || oldTasks[owner] {
			return fmt.Errorf("unreconciled donor entry %q", name)
		}
		if err := firecracker.CleanupRestore(ctx, filepath.Join(defaults.StateRootDir, "shim"), owner); err != nil {
			return err
		}
	}
	tasks, slots, err = b.inventory(ctx)
	if err != nil {
		return err
	}
	for id := range tasks {
		if !oldTasks[id] {
			return fmt.Errorf("failed guest %s still present", id)
		}
	}
	for name := range slots {
		if !oldSlots[name] {
			return fmt.Errorf("failed donor %s still present", name)
		}
	}
	return nil
}

func canonicalWarmID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.String() == value
}

func (b *warmBackend) Start(ctx context.Context) (_ string, retErr error) {
	available, err := availableHostMemory()
	if err != nil {
		return "", err
	}
	if err := checkWarmMemoryCapacity(1, b.memoryMiB, available); err != nil {
		return "", fmt.Errorf("host memory reserve reached while refilling pool: %w", err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()
	beforeTasks, beforeSlots, err := b.inventory(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		var exitErr *exec.ExitError
		if retErr == nil || ctx.Err() != nil || (errors.As(retErr, &exitErr) && exitErr.ExitCode() < 0) {
			return
		}
		cleanup, cancel := context.WithTimeout(ctx, 50*time.Second)
		defer cancel()
		if err := b.retireAttempt(cleanup, beforeTasks, beforeSlots); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("reconcile failed standby: %w", err))
			return
		}
		retErr = errors.Join(warmpool.ErrRefillReconciled, retErr)
	}()
	var out []byte
	if b.bootCold {
		out, err = b.cli(ctx, "spawn", "--provider", "firecracker", "--hac", b.hac, "--containerd-ns", b.namespace).CombinedOutput()
	} else {
		out, err = b.cli(ctx, "snapshot", "prepare", "--pool", b.donorPool, "--hac", b.hac, "--drive-bytes", fmt.Sprint(b.size)).CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("prepare standby snapshot: %w: %.1024s", err, out)
		}
		out, err = b.cli(ctx, "spawn", "--provider", "firecracker", "--restore-pool", b.donorPool, "--hac", b.hac, "--containerd-ns", b.namespace).CombinedOutput()
	}
	if err != nil {
		return "", fmt.Errorf("start standby guest: %w: %.1024s", err, out)
	}
	match := warmTask.FindSubmatch(out)
	if match == nil {
		return "", errors.New("standby spawn returned no task ID")
	}
	id, err := uuid.Parse(string(match[1]))
	if err != nil {
		return "", err
	}
	ctxReady, cancelReady := context.WithTimeout(namespaces.WithNamespace(ctx, b.namespace), 15*time.Second)
	defer cancelReady()
	container, err := b.client.LoadContainer(ctxReady, id.String())
	if err != nil {
		return "", err
	}
	token := uuid.NewString()
	stdout := standbyMarker{remaining: "standby:" + token + "\n"}
	code, err := repository.ExecGuest(ctxReady, container, []string{"/bin/sh", "-c", `printf 'standby:%s\n' "$1"`, "warm-ready", token},
		strings.NewReader(""), &stdout, io.Discard)
	if err != nil {
		return "", fmt.Errorf("standby guest readiness exec: %w", err)
	}
	if code != 0 || stdout.invalid || stdout.remaining != "" {
		return "", errors.New("standby readiness exec did not return its challenge")
	}
	return id.String(), nil
}

// Per-guest teardown budget. A guest whose agent never answers the graceful
// stop gets its VMM killed after warmStopGrace and one more stop attempt, so
// one wedged guest costs at most warmStopGrace+warmStopRetry.
const (
	warmStopGrace = 15 * time.Second
	warmStopRetry = 15 * time.Second
)

func (b *warmBackend) Stop(ctx context.Context, id string) error {
	err := b.stopOnce(ctx, id, warmStopGrace)
	if err == nil || ctx.Err() != nil {
		return err
	}
	killed, killErr := killGuestVMM(filepath.Join(defaults.StateRootDir, "shim"), id)
	if !killed {
		return errors.Join(err, killErr)
	}
	fmt.Fprintf(os.Stderr, "warm: guest %s did not stop within %s (%v); killed its VMM\n", id, warmStopGrace, err)
	if err := b.stopOnce(ctx, id, warmStopRetry); err != nil {
		return fmt.Errorf("stop after killing VMM: %w", err)
	}
	return nil
}

func (b *warmBackend) stopOnce(ctx context.Context, id string, timeout time.Duration) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	stopCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := b.cli(stopCtx, "stop", id, "--containerd-ns", b.namespace).CombinedOutput()
	if err == nil {
		return nil
	}
	// Reconcile actual inventory: normal stop returns the workload exit status.
	// Use a fresh deadline: stopCtx may have just expired, and reusing it
	// turned one slow guest into a bare "context deadline exceeded".
	listCtx, cancelList := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelList()
	ids, listErr := b.owned(listCtx)
	if listErr != nil {
		return errors.Join(fmt.Errorf("stop standby guest: %w: %.1024s", err, out), listErr)
	}
	for _, existing := range ids {
		if existing == id {
			return fmt.Errorf("stop standby guest: %w: %.1024s", err, out)
		}
	}
	return nil
}

func (b *warmBackend) owned(ctx context.Context) ([]string, error) {
	containers, err := b.client.Containers(namespaces.WithNamespace(ctx, b.namespace))
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, c := range containers {
		ids = append(ids, c.ID())
	}
	return ids, nil
}

func (b *warmBackend) cleanup(ctx context.Context) error {
	ids, err := b.owned(ctx)
	if err != nil {
		return err
	}
	// Stop every guest in parallel; one failure must not strand the rest.
	if err := warmpool.StopAll(ctx, b, ids, warmpool.StopParallel); err != nil {
		return err
	}
	// The internal snapshot pool belongs exclusively to this named supervisor.
	// Remove unconsumed donor files only after every successor has stopped.
	return firecracker.RetirePrivatePool(filepath.Join("/var/lib/hypercore/pools", b.donorPool))
}

func warmDir(name string) (string, error) {
	if !warmName.MatchString(name) {
		return "", errors.New("invalid warm pool name")
	}
	return filepath.Join(defaults.StateRootDir, "warm", name), nil
}

func serveWarm(ctx context.Context, name, hac string, capacity int, size int64, ttl time.Duration, bootCold bool, admitGuestMiB int) (retErr error) {
	dir, err := warmDir(name)
	if err != nil {
		return err
	}
	var cfg HacConfig
	data, err := os.ReadFile(hac)
	if err != nil {
		return err
	}
	if err := toml.Unmarshal(data, &cfg); err != nil {
		return err
	}
	if !pinnedWorkload.MatchString(cfg.Hardware.Ref) {
		return errors.New("prestarted workloads must be digest-pinned")
	}
	available, err := availableHostMemory()
	if err != nil {
		return err
	}
	admitMiB, err := warmAdmissionMiB(cfg.Hardware.Memory, admitGuestMiB)
	if err != nil {
		return err
	}
	if err := checkWarmMemoryCapacity(capacity, admitMiB, available); err != nil {
		return err
	}
	if admitMiB != cfg.Hardware.Memory {
		fmt.Fprintf(os.Stderr, "warm: admitting %d guests at %d MiB each (measured) instead of the %d MiB guest size; each refill still needs one full guest plus the 4 GiB reserve free\n",
			capacity, admitMiB, cfg.Hardware.Memory)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() || fi.Mode().Perm()&077 != 0 || int(st.Uid) != os.Geteuid() {
		return errors.New("warm socket directory must be private and owned by runtime")
	}
	lock, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("acquiring exclusive supervisor lock: %w", err)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ns := WarmNamespace(name)
	client, err := ctr.New(defaults.ContainerdSocket)
	if err != nil {
		return err
	}
	defer client.Close()
	// Freeze workload configuration for the whole session. Inputs are trusted,
	// operator-provisioned host artifacts.
	configPath := filepath.Join(dir, "workload.toml")
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		return err
	}
	b := &warmBackend{exe: exe, namespace: ns, donorPool: ns, hac: configPath, size: size, bootCold: bootCold,
		memoryMiB: cfg.Hardware.Memory, lock: lock, client: client}
	pool, err := warmpool.New(b, ns, capacity, ttl)
	if err != nil {
		return err
	}
	if err := b.cleanup(ctx); err != nil {
		return fmt.Errorf("recover previous supervisor: %w", err)
	}
	defer func() {
		// Each Stop bounds itself; this is only a backstop for a wedged containerd.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		retErr = errors.Join(retErr, b.cleanup(cleanupCtx))
	}()
	path := filepath.Join(dir, "control.sock")
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return errors.New("warm control path must be a socket")
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(pool.Status()) })
	mux.HandleFunc("POST /acquire", func(w http.ResponseWriter, r *http.Request) {
		l, err := pool.Acquire()
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(l)
	})
	mux.HandleFunc("POST /acquire-group", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		var req struct {
			Count int `json:"count"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid group checkout", 400)
			return
		}
		leases, err := pool.AcquireGroup(req.Count)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		_ = json.NewEncoder(w).Encode(leases)
	})
	mux.HandleFunc("POST /release", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		var lease struct {
			Token string `json:"lease"`
		}
		if err := json.NewDecoder(r.Body).Decode(&lease); err != nil {
			http.Error(w, "invalid lease", 400)
			return
		}
		if err := pool.Release(lease.Token); err != nil {
			http.Error(w, err.Error(), 404)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener); cancel() }()
	err = pool.Run(runCtx)
	_ = server.Close()
	serveErr := <-served
	if !errors.Is(serveErr, http.ErrServerClosed) {
		return serveErr
	}
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// WarmNamespace is the containerd namespace a named supervisor's guests live in.
func WarmNamespace(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "hypercore-warm-" + hex.EncodeToString(sum[:12])
}

// WarmSocket returns the private control socket of a named supervisor.
func WarmSocket(name string) (string, error) {
	dir, err := warmDir(name)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "control.sock"), nil
}

func warmRequest(ctx context.Context, name, method, path, body string) ([]byte, error) {
	dir, err := warmDir(name)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", filepath.Join(dir, "control.sock"))
	}}
	defer transport.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, method, "http://localhost/"+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	resp, err := (&http.Client{Transport: transport, Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("warm %s: %s", path, strings.TrimSpace(string(b)))
	}
	return b, nil
}

func WarmCommand() *cobra.Command {
	var name, hac string
	var capacity int
	var size int64
	var ttl time.Duration
	var bootCold bool
	var admitGuestMiB int
	cmd := &cobra.Command{Use: "warm", Short: "Operate a local pool of single-use prestarted Firecracker guests"}
	cmd.PersistentFlags().StringVar(&name, "pool", "", "Operator-owned warm pool name")
	serve := &cobra.Command{Use: "serve", Short: "Refill, lease and reap local prestarted guests", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return serveWarm(ctx, name, hac, capacity, size, ttl, bootCold, admitGuestMiB)
	}}
	serve.Flags().StringVar(&hac, "hac", "hac.toml", "Pinned hardware and workload configuration")
	serve.Flags().IntVar(&capacity, "capacity", 1, "Maximum prestarted, leased and stopping guests combined")
	serve.Flags().Int64Var(&size, "drive-bytes", 512<<20, "Exact private workload drive size")
	serve.Flags().BoolVar(&bootCold, "boot-cold", false, "Prestart guests by booting the image with the hac's network (for networked guests) instead of restoring a networkless snapshot")
	serve.Flags().IntVar(&admitGuestMiB, "admit-guest-mib", 0, "Per-guest MiB the startup capacity check charges instead of the full guest size, from measured usage (0 = full guest size). Each refill still needs one full guest plus the 4 GiB reserve free; leased guests can still grow to their full size")
	serve.Flags().DurationVar(&ttl, "lease-ttl", 5*time.Minute, "Maximum time a checked-out guest may run")
	cmd.AddCommand(serve)
	for _, op := range []string{"status", "acquire", "release"} {
		sub := &cobra.Command{Use: op, Args: cobra.NoArgs, RunE: func(command *cobra.Command, _ []string) error {
			method := "POST"
			body := ""
			if op == "status" {
				method = "GET"
			}
			if op == "release" {
				b, err := io.ReadAll(io.LimitReader(command.InOrStdin(), 1025))
				if err != nil {
					return err
				}
				if len(b) > 1024 {
					return errors.New("oversized lease record")
				}
				body = string(b)
			}
			b, err := warmRequest(command.Context(), name, method, op, body)
			if err == nil && len(b) > 0 {
				_, err = command.OutOrStdout().Write(b)
			}
			return err
		}}
		cmd.AddCommand(sub)
	}
	return cmd
}
