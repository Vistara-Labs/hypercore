//go:build !darwin && linux
// +build !darwin,linux

package containerd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"vistara-node/pkg/models"
	"vistara-node/pkg/network"

	log "github.com/sirupsen/logrus"

	"github.com/containerd/containerd"
	"github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types/task"
	"github.com/containerd/containerd/cio"
	"github.com/containerd/containerd/namespaces"
	"github.com/containerd/containerd/oci"
	"github.com/containerd/containerd/pkg/netns"
	"github.com/containerd/errdefs"
	"github.com/containernetworking/cni/libcni"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/distribution/reference"
	"github.com/google/uuid"
	"github.com/hashicorp/go-multierror"
	"github.com/opencontainers/runtime-spec/specs-go"
)

type CreateContainerOpts struct {
	RecordGuestIP bool
	TaskID        string // Optional canonical ID for idempotent, locally owned placements.
	ImageRef      string
	Snapshotter   string
	Runtime       struct {
		Name    string
		Options interface{}
	}
	Limits *struct {
		CPUFraction float64
		MemoryBytes uint64
	}
	Labels     map[string]string
	CioCreator cio.Creator
	Env        []string
	// Egress is this guest's own IPv4 TCP allowlist, on top of the host one.
	// It needs a networked guest; a networkless restore refuses it.
	Egress []network.EgressRule
}

type Repo struct {
	client *containerd.Client
	config *Config
}

type NetNS struct {
	PrimaryInterface int
	Interfaces       []NetInterface
}

type NetInterface struct {
	net.Interface
	Addrs []net.Addr
}

func NewMicroVMRepository(cfg *Config) (*Repo, error) {
	client, err := containerd.New(cfg.SocketPath)
	if err != nil {
		return nil, fmt.Errorf("creating containerd client: %w", err)
	}

	return &Repo{
		client: client,
		config: cfg,
	}, nil
}

func (r *Repo) GetContext(ctx context.Context) context.Context {
	return namespaces.WithNamespace(ctx, r.config.ContainerNamespace)
}

func (r *Repo) Attach(ctx context.Context, containerID string) error {
	namespaceCtx := namespaces.WithNamespace(ctx, r.config.ContainerNamespace)

	container, err := r.client.LoadContainer(namespaceCtx, containerID)
	if err != nil {
		return fmt.Errorf("failed to load container %s: %w", containerID, err)
	}

	task, err := container.Task(namespaceCtx, cio.NewAttach(cio.WithStdio))
	if err != nil {
		return fmt.Errorf("failed to get task for container %s: %w", containerID, err)
	}

	statusC, err := task.Wait(namespaceCtx)
	if err != nil {
		return fmt.Errorf("failed to get status chan for task %s: %w", task.ID(), err)
	}

	// TODO tty, forward signals
	<-statusC

	return nil
}

// Reference: https://github.com/containerd/nerdctl/blob/b6257f3a980b19b0a530ff48b273b527a2c65b34/pkg/containerinspector/containerinspector_linux.go#L30
func (r *Repo) GetTaskNetNsInfo(_ context.Context, task *task.Process) (*NetNS, error) {
	netNs := &NetNS{Interfaces: make([]NetInterface, 0)}
	if err := ns.WithNetNSPath(fmt.Sprintf("/proc/%d/ns/net", task.GetPid()), func(_ ns.NetNS) error {
		interfaces, err := net.Interfaces()
		if err != nil {
			return err
		}

		for _, iface := range interfaces {
			addrs, err := iface.Addrs()
			if err != nil {
				return err
			}
			if iface.Flags&net.FlagLoopback == 0 && iface.Flags&net.FlagUp != 0 && !strings.HasPrefix(iface.Name, "lo") {
				netNs.PrimaryInterface = iface.Index
			}
			netNs.Interfaces = append(netNs.Interfaces, NetInterface{iface, addrs})
		}

		return nil
	}); err != nil {
		return nil, err
	}

	return netNs, nil
}

func (r *Repo) GetContainerPrimaryIP(ctx context.Context, containerID string) (string, error) {
	container, err := r.GetContainer(ctx, containerID)
	if err != nil {
		return "", err
	}
	labels, err := container.Labels(r.GetContext(ctx))
	if err != nil {
		return "", err
	}
	if ip, ok := labels[guestIPLabel]; ok {
		if !validGuestIP(net.ParseIP(ip)) {
			return "", errors.New("invalid allocated guest IP")
		}
		return ip, nil
	}
	task, err := r.GetTask(ctx, containerID)
	if err != nil {
		return "", err
	}

	netNs, err := r.GetTaskNetNsInfo(ctx, task)
	if err != nil {
		return "", err
	}

	if netNs.PrimaryInterface == 0 {
		return "", fmt.Errorf("container %s has no primary interface", containerID)
	}

	for _, iface := range netNs.Interfaces {
		if iface.Index == netNs.PrimaryInterface {
			return strings.Split(iface.Addrs[0].String(), "/")[0], nil
		}
	}

	return "", fmt.Errorf("could not find primary interface with index %d", netNs.PrimaryInterface)
}

func (r *Repo) GetTask(ctx context.Context, containerID string) (*task.Process, error) {
	namespaceCtx := namespaces.WithNamespace(ctx, r.config.ContainerNamespace)

	resp, err := r.client.TaskService().Get(namespaceCtx, &tasks.GetRequest{ContainerID: containerID})
	if err != nil {
		return nil, err
	}

	return resp.GetProcess(), nil
}

func (r *Repo) GetTasks(ctx context.Context) ([]*task.Process, error) {
	namespaceCtx := namespaces.WithNamespace(ctx, r.config.ContainerNamespace)

	resp, err := r.client.TaskService().List(namespaceCtx, &tasks.ListTasksRequest{})
	if err != nil {
		return nil, err
	}

	return resp.GetTasks(), nil
}

func (r *Repo) GetContainer(ctx context.Context, id string) (containerd.Container, error) {
	namespaceCtx := namespaces.WithNamespace(ctx, r.config.ContainerNamespace)

	return r.client.LoadContainer(namespaceCtx, id)
}

const guestIPLabel = "dev.hypercore.placement.guest-ip"

func validGuestIP(ip net.IP) bool { v := ip.To4(); return v != nil && v[0] == 10 && v[1] == 88 }
func allocatedGuestIP(result *current.Result, namespace string) (string, error) {
	var addr string
	for _, cfg := range result.IPs {
		if cfg.Interface == nil || *cfg.Interface < 0 || *cfg.Interface >= len(result.Interfaces) {
			continue
		}
		iface := result.Interfaces[*cfg.Interface]
		if iface == nil || iface.Name != "eth0" || iface.Sandbox != namespace || !validGuestIP(cfg.Address.IP) {
			continue
		}
		if addr != "" {
			return "", errors.New("multiple guest IPs allocated")
		}
		addr = cfg.Address.IP.String()
	}
	if addr == "" {
		return "", errors.New("CNI returned no guest IPv4 on the target eth0")
	}
	return addr, nil
}

const netnsOwnerLabel = "dev.vistara.hypercore.netns"
const networklessRestoreLabel = "dev.vistara.hypercore.networkless-restore"

// egressLinkLabel records the host veth a per-guest allowlist dispatches from,
// so whichever process deletes the guest can remove the rules.
const egressLinkLabel = "dev.hypercore.egress.link"

func isNetworklessRestore(opts CreateContainerOpts) bool {
	spec, ok := opts.Runtime.Options.(*models.MicroVMSpec)
	return opts.Runtime.Name == "hypercore.example" && ok && spec != nil && spec.Provider == "firecracker" && spec.RestorePool != ""
}

func (r *Repo) workloadImage(ctx context.Context, opts CreateContainerOpts, networkless bool) (containerd.Image, error) {
	// An exact manifest digest cannot be retagged. Verify both metadata and
	// the snapshotter before using it without a registry round trip.
	if networkless {
		name, err := reference.ParseNormalizedNamed(opts.ImageRef)
		if digest, ok := name.(reference.Digested); err == nil && ok {
			image, err := r.client.GetImage(ctx, opts.ImageRef)
			if err == nil && image.Target().Digest == digest.Digest() {
				if ready, err := image.IsUnpacked(ctx, opts.Snapshotter); err == nil && ready {
					return image, nil
				}
			}
		}
	}
	return r.client.Pull(ctx, opts.ImageRef, containerd.WithPullUnpack, containerd.WithPullSnapshotter(opts.Snapshotter))
}

func containerNetwork(containerID, path, runtimeName string) (*libcni.CNIConfig, *libcni.NetworkConfigList, *libcni.RuntimeConf) {
	ptpConfig := `
      {
        "type": "ptp",
        "ipMasq": true,
        "ipam": {
          "type": "host-local",
          "subnet": "10.88.0.0/16",
          "resolvConf": "/etc/resolv.conf",
          "routes": [
            { "dst": "0.0.0.0/0" }
          ]
        }
      }
    `
	firewallConfig := `{"type": "firewall"}`
	tapConfig := `{"type": "tc-redirect-tap"}`

	cniPlugins := []*libcni.NetworkConfig{
		{Network: &types.NetConf{Type: "ptp"}, Bytes: []byte(ptpConfig)},
		{Network: &types.NetConf{Type: "firewall"}, Bytes: []byte(firewallConfig)},
	}

	if runtimeName == "hypercore.example" {
		cniPlugins = append(cniPlugins, &libcni.NetworkConfig{Network: &types.NetConf{Type: "tc-redirect-tap"}, Bytes: []byte(tapConfig)})
	}

	cniConfig := libcni.NewCNIConfig([]string{"/opt/hypercore/bin", "/opt/cni/bin"}, nil)
	cniNetworkList := &libcni.NetworkConfigList{
		Name:       "hypercore-cni",
		CNIVersion: "0.4.0",
		Plugins:    cniPlugins,
	}
	cniRuntimeConf := &libcni.RuntimeConf{
		ContainerID: containerID,
		NetNS:       path,
		IfName:      "eth0",
	}

	return cniConfig, cniNetworkList, cniRuntimeConf
}

func (r *Repo) CreateContainer(ctx context.Context, opts CreateContainerOpts) (_ string, retErr error) {
	namespaceCtx := namespaces.WithNamespace(ctx, r.config.ContainerNamespace)

	networkless := isNetworklessRestore(opts)
	if len(opts.Egress) > 0 && (networkless || opts.Runtime.Name != "hypercore.example") {
		return "", errors.New("a per-guest egress allowlist needs a networked microVM")
	}
	image, err := r.workloadImage(namespaceCtx, opts, networkless)
	if err != nil {
		return "", fmt.Errorf("failed to pull image %s: %w", opts.ImageRef, err)
	}

	// We don't want the context stored internally to get cancelled
	// when this request completes
	namespaceCtx = namespaces.WithNamespace(context.Background(), r.config.ContainerNamespace)

	containerID := opts.TaskID
	if containerID == "" {
		containerID = uuid.NewString()
	} else if id, err := uuid.Parse(containerID); err != nil || id.String() != containerID {
		return "", errors.New("invalid task UUID")
	}

	netNs, err := netns.NewNetNS("/run/netns")
	if err != nil {
		return "", fmt.Errorf("failed to create new net ns: %w", err)
	}

	defer func() {
		if retErr != nil {
			if err := netNs.Remove(); err != nil {
				retErr = multierror.Append(retErr, fmt.Errorf("rollback network namespace: %w", err))
			}
		}
	}()
	labels := make(map[string]string, len(opts.Labels)+1)
	maps.Copy(labels, opts.Labels)
	labels[netnsOwnerLabel] = netNs.GetPath()
	delete(labels, networklessRestoreLabel)
	if networkless {
		labels[networklessRestoreLabel] = "true"
	}

	specOpts := []oci.SpecOpts{
		oci.WithImageConfig(image),
		oci.WithHostResolvconf,
		oci.WithLinuxNamespace(specs.LinuxNamespace{Type: "network", Path: netNs.GetPath()}),
		oci.WithEnv(opts.Env),
	}
	if opts.Limits != nil {
		specOpts = append(
			specOpts,
			oci.WithMemoryLimit(opts.Limits.MemoryBytes),
			// Quota is valid for every 100ms
			// https://docs.docker.com/engine/containers/resource_constraints/#configure-the-default-cfs-scheduler
			oci.WithCPUCFS(int64(opts.Limits.CPUFraction*100000), 100000),
		)
	}

	container, err := r.client.NewContainer(
		namespaceCtx,
		containerID,
		containerd.WithImage(image),
		containerd.WithSnapshotter(opts.Snapshotter),
		containerd.WithNewSnapshot(uuid.NewString(), image),
		containerd.WithRuntime(opts.Runtime.Name, opts.Runtime.Options),
		containerd.WithContainerLabels(labels),
		containerd.WithNewSpec(specOpts...),
	)
	if err != nil {
		return "", fmt.Errorf("failed to create new container %s: %w", containerID, err)
	}

	defer func() {
		if retErr != nil {
			if err := container.Delete(namespaceCtx, containerd.WithSnapshotCleanup); err != nil {
				retErr = multierror.Append(retErr, err)
			}
		}
	}()

	if !networkless {
		cniConfig, cniNetworkList, cniRuntimeConf := containerNetwork(containerID, netNs.GetPath(), opts.Runtime.Name)
		// ADD may fail after an earlier plugin already allocated an address.
		defer func() {
			if retErr != nil {
				if err := cniConfig.DelNetworkList(namespaceCtx, cniNetworkList, cniRuntimeConf); err != nil {
					retErr = multierror.Append(retErr, fmt.Errorf("rollback CNI network: %w", err))
				}
			}
		}()
		cniResult, err := cniConfig.AddNetworkList(namespaceCtx, cniNetworkList, cniRuntimeConf)
		if err != nil {
			return "", fmt.Errorf("failed to add CNI network list: %w", err)
		}

		if opts.RecordGuestIP {
			result, err := current.NewResultFromResult(cniResult)
			if err != nil {
				return "", err
			}
			ip, err := allocatedGuestIP(result, netNs.GetPath())
			if err != nil {
				return "", err
			}
			if _, err := container.SetLabels(namespaceCtx, map[string]string{guestIPLabel: ip}); err != nil {
				return "", err
			}
		}
		if opts.Runtime.Name == "hypercore.example" {
			if err := network.IsolateMicroVM(ctx, netNs.GetPath(), cniRuntimeConf.IfName); err != nil {
				return "", err
			}
		}
		if len(opts.Egress) > 0 {
			link, err := network.HostUplink(netNs.GetPath(), cniRuntimeConf.IfName)
			if err != nil {
				return "", err
			}
			if err := network.ApplyVMEgress(ctx, containerID, link, opts.Egress); err != nil {
				return "", err
			}
			defer func() {
				if retErr != nil {
					if err := network.RemoveVMEgress(context.Background(), containerID, link); err != nil {
						retErr = multierror.Append(retErr, fmt.Errorf("rollback egress allowlist: %w", err))
					}
				}
			}()
			if _, err := container.SetLabels(namespaceCtx, map[string]string{egressLinkLabel: link}); err != nil {
				return "", err
			}
		}

	}

	task, err := container.NewTask(namespaceCtx, opts.CioCreator)
	if err != nil {
		return "", fmt.Errorf("failed to start task for container %s: %w", containerID, err)
	}

	defer func() {
		if retErr != nil {
			if _, err := task.Delete(namespaceCtx); err != nil {
				retErr = multierror.Append(retErr, err)
			}
		}
	}()

	err = task.Start(namespaceCtx)
	if err != nil {
		return "", fmt.Errorf("failed to start task for container %s: %w", containerID, err)
	}

	return containerID, nil
}

func stopTask(ctx context.Context, task containerd.Task) (uint32, error) {
	statusC, err := task.Wait(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to get exit status chan for container %s task: %w", task.ID(), err)
	}

	// If the task was not found, we can just stop the container
	if err := task.Kill(ctx, syscall.SIGTERM); err != nil {
		// TODO use github.com/containerd/errdefs
		if !strings.Contains(err.Error(), "not found") {
			return 0, fmt.Errorf("failed to kill task: %w", err)
		}
	}

	var code uint32

	select {
	case status := <-statusC:
		code, _, err = status.Result()
	case <-time.After(time.Second * 5):
		if err := task.Kill(ctx, syscall.SIGKILL); err != nil {
			return 0, fmt.Errorf("failed to kill task: %w", err)
		}

		code, _, err = (<-statusC).Result()
	}

	if err != nil {
		return 0, fmt.Errorf("failed to get exit status: %w", err)
	}

	log.WithContext(ctx).Infof("container %s exited with status %d", task.ID(), code)

	if _, err := task.Delete(ctx); err != nil {
		return 0, fmt.Errorf("failed to delete task: %w", err)
	}

	return code, nil
}

func generatedNamespacePath(path string) bool {
	if filepath.Dir(path) != "/run/netns" || filepath.Clean(path) != path {
		return false
	}
	name := filepath.Base(path)
	id, err := uuid.Parse(strings.TrimPrefix(name, "cni-"))
	return err == nil && name == "cni-"+id.String()
}

func hasLegacyAttachment(attachments []*libcni.NetworkAttachment, id, path string) bool {
	for _, attachment := range attachments {
		if attachment.ContainerID == id && attachment.Network == "hypercore-cni" && attachment.IfName == "eth0" && attachment.NetNS == path {
			return true
		}
	}
	return false
}

func deleteNetwork(ctx context.Context, container containerd.Container, path, owner, runtimeName string, networkless bool) error {
	if !generatedNamespacePath(path) {
		return fmt.Errorf("refusing to release unmanaged namespace %q", path)
	}
	config, list, runtime := containerNetwork(container.ID(), path, runtimeName)
	if networkless && owner == "" {
		return errors.New("missing networkless namespace ownership record")
	}
	if owner == "" {
		// Older containers have no ownership label. Recover it only while a
		// matching CNI attachment proves which namespace belongs to this task.
		attachments, err := config.GetCachedAttachments(container.ID())
		if err != nil {
			return err
		}
		if !hasLegacyAttachment(attachments, container.ID(), path) {
			return fmt.Errorf("missing network ownership record for container %s", container.ID())
		}
		if _, err := container.SetLabels(ctx, map[string]string{netnsOwnerLabel: path}); err != nil {
			return err
		}
	} else if owner != path {
		return fmt.Errorf("namespace ownership record disagrees with container spec")
	}
	stat, err := os.Lstat(path)
	switch {
	case os.IsNotExist(err):
		// The mount may already be gone on retry. CNI still needs the original
		// container ID to reconcile IPAM and cached attachment state.
		runtime.NetNS = ""
	case err != nil:
		return err
	case !stat.Mode().IsRegular():
		return fmt.Errorf("unexpected namespace mount type at %s", path)
	default:
		if err := ns.IsNSorErr(path); err != nil {
			return err
		}
	}
	if !networkless {
		if err := config.DelNetworkList(ctx, list, runtime); err != nil {
			return fmt.Errorf("delete CNI network: %w", err)
		}
	}
	if runtime.NetNS != "" {
		if err := netns.LoadNetNS(path).Remove(); err != nil {
			return fmt.Errorf("remove namespace: %w", err)
		}
	}
	if networkless {
		log.WithContext(ctx).Infof("released networkless namespace for container %s", container.ID())
	} else {
		log.WithContext(ctx).Infof("released CNI network resources for container %s", container.ID())
	}
	return nil
}

func (r *Repo) DeleteContainer(ctx context.Context, containerID string) (uint32, error) {
	ctx = namespaces.WithNamespace(ctx, r.config.ContainerNamespace)
	container, err := r.client.LoadContainer(ctx, containerID)
	if err != nil {
		return 0, fmt.Errorf("load container %s: %w", containerID, err)
	}
	info, err := container.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("read container metadata: %w", err)
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return 0, fmt.Errorf("read container spec: %w", err)
	}
	var code uint32
	task, err := container.Task(ctx, nil)
	switch {
	case err == nil:
		code, err = stopTask(ctx, task)
		if err != nil {
			return 0, err
		}
	case !errdefs.IsNotFound(err):
		return 0, fmt.Errorf("get task: %w", err)
	}

	if link := info.Labels[egressLinkLabel]; link != "" {
		// Never block teardown on this: a leftover entry keyed by a gone veth
		// is cleared when any new guest's veth takes that name.
		if err := network.RemoveVMEgress(ctx, containerID, link); err != nil {
			log.WithContext(ctx).Warnf("container %s: %v", containerID, err)
		}
	}
	if spec.Linux != nil {
		for _, entry := range spec.Linux.Namespaces {
			if entry.Type == "network" && entry.Path != "" {
				if err := deleteNetwork(ctx, container, entry.Path, info.Labels[netnsOwnerLabel], info.Runtime.Name, info.Labels[networklessRestoreLabel] == "true"); err != nil {
					return code, err
				}
				break
			}
		}
	}
	if err := container.Delete(ctx, containerd.WithSnapshotCleanup); err != nil {
		return code, fmt.Errorf("delete container %s: %w", containerID, err)
	}
	return code, nil
}

// SetGuestEgress gives an already running guest, such as a leased warm guest,
// its own egress allowlist. The guest's deleter removes it through the label.
func (r *Repo) SetGuestEgress(ctx context.Context, containerID string, allow []network.EgressRule) error {
	ctx = namespaces.WithNamespace(ctx, r.config.ContainerNamespace)
	container, err := r.client.LoadContainer(ctx, containerID)
	if err != nil {
		return fmt.Errorf("load container %s: %w", containerID, err)
	}
	info, err := container.Info(ctx)
	if err != nil {
		return fmt.Errorf("read container metadata: %w", err)
	}
	if info.Runtime.Name != "hypercore.example" || info.Labels[networklessRestoreLabel] == "true" {
		return errors.New("a per-guest egress allowlist needs a networked microVM")
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return fmt.Errorf("read container spec: %w", err)
	}
	path := ""
	if spec.Linux != nil {
		for _, entry := range spec.Linux.Namespaces {
			if entry.Type == "network" {
				path = entry.Path
			}
		}
	}
	if path == "" || path != info.Labels[netnsOwnerLabel] {
		return errors.New("guest network namespace is not owned by hypercore")
	}
	link, err := network.HostUplink(path, "eth0")
	if err != nil {
		return err
	}
	if _, err := container.SetLabels(ctx, map[string]string{egressLinkLabel: link}); err != nil {
		return err
	}
	return network.ApplyVMEgress(ctx, containerID, link, allow)
}

// GarbageCollectCNI cleans up orphaned CNI IP allocations that don't have running containers.
// This should be called periodically to handle cases where containers crashed without cleanup.
func (r *Repo) GarbageCollectCNI(ctx context.Context) (int, error) {
	cniDataDir := "/var/lib/cni/networks/hypercore-cni"

	// Get all running container IDs
	namespaceCtx := namespaces.WithNamespace(ctx, r.config.ContainerNamespace)
	tasks, err := r.client.TaskService().List(namespaceCtx, &tasks.ListTasksRequest{})
	if err != nil {
		return 0, fmt.Errorf("failed to list tasks: %w", err)
	}

	runningContainers := make(map[string]bool)
	for _, task := range tasks.GetTasks() {
		runningContainers[task.GetID()] = true
	}

	// Scan CNI data directory for IP allocations
	entries, err := os.ReadDir(cniDataDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil // No CNI data, nothing to clean
		}
		return 0, fmt.Errorf("failed to read CNI data dir: %w", err)
	}

	cleaned := 0
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == "last_reserved_ip.0" || entry.Name() == "lock" {
			continue
		}

		// Each file is named by IP and contains the container ID
		ipFile := filepath.Join(cniDataDir, entry.Name())
		data, err := os.ReadFile(ipFile)
		if err != nil {
			continue
		}

		// File format: container_id\nifname\n...
		lines := strings.Split(string(data), "\n")
		if len(lines) == 0 {
			continue
		}
		containerID := strings.TrimSpace(lines[0])

		// If container is not running, remove the allocation
		if !runningContainers[containerID] {
			if err := os.Remove(ipFile); err != nil {
				log.Warnf("failed to remove orphaned CNI allocation %s: %v", entry.Name(), err)
			} else {
				log.Infof("cleaned orphaned CNI IP allocation: %s (container: %s)", entry.Name(), containerID)
				cleaned++
			}
		}
	}

	return cleaned, nil
}
