//go:build !darwin && linux
// +build !darwin,linux

package shim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v2"
	"github.com/containerd/containerd/api/types/task"
	"github.com/containerd/containerd/cio"
	"github.com/containerd/containerd/events/exchange"
	"github.com/containerd/containerd/oci"
	"github.com/containerd/containerd/protobuf"
	"github.com/containerd/containerd/protobuf/types"
	"github.com/containerd/containerd/runtime/v2/shim"
	"github.com/containerd/log"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl/v2"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/firecracker-microvm/firecracker-go-sdk/vsock"
	"github.com/google/uuid"
	"github.com/spf13/afero"
	"github.com/vistara-labs/firecracker-containerd/proto"
	ioproxy "github.com/vistara-labs/firecracker-containerd/proto/service/ioproxy/ttrpc"
	"github.com/vistara-labs/firecracker-containerd/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	emptypb "google.golang.org/protobuf/types/known/emptypb"

	"vistara-node/pkg/defaults"
	"vistara-node/pkg/hypervisor/cloudhypervisor"
	"vistara-node/pkg/hypervisor/firecracker"
	"vistara-node/pkg/models"
	"vistara-node/pkg/ports"
)

const ShimID = "hypercore.example"
const VSockPort = 10789

type HypervisorState struct {
	fsSvc         afero.Fs
	vmSvc         ports.MicroVMService
	vm            *models.MicroVM
	agentClient   taskAPI.TaskService
	ioProxyClient ioproxy.IOProxyService
	vmStopped     chan struct{}
}

type HyperShim struct {
	id        string
	stateRoot string
	//nolint:containedctx
	shimCtx         context.Context
	remotePublisher shim.Publisher
	eventExchange   *exchange.Exchange
	taskManager     utils.TaskManager
	createMutex     sync.Mutex
	vmState         atomic.Pointer[HypervisorState]
	fifos           map[string]map[string]cio.Config
	fifosMutex      sync.Mutex
	portCountMutex  sync.Mutex
	portCount       uint32
	shimCancel      func()
}

func parseOpts(options *types.Any) (models.MicroVMSpec, error) {
	var metadata models.MicroVMSpec
	err := json.Unmarshal(options.GetValue(), &metadata)

	return metadata, err
}

func generateExtraData(baseVSockPort uint32, jsonBytes []byte, options *types.Any) *proto.ExtraData {
	var opts *types.Any
	if options != nil {
		valCopy := make([]byte, len(options.GetValue()))
		copy(valCopy, options.GetValue())
		opts = &types.Any{
			TypeUrl: options.GetTypeUrl(),
			Value:   valCopy,
		}
	}

	return &proto.ExtraData{
		JsonSpec:    jsonBytes,
		RuncOptions: opts,
		StdinPort:   baseVSockPort + 1,
		StdoutPort:  baseVSockPort + 2,
		StderrPort:  baseVSockPort + 3,
	}
}

func hypervisorStateForSpec(spec models.MicroVMSpec, stateRoot string) (*HypervisorState, error) {
	fsSvc := afero.NewOsFs()

	switch spec.Provider {
	case "firecracker":
		vmSvc := firecracker.New(&firecracker.Config{
			FirecrackerBin: "/usr/bin/firecracker",
			StateRoot:      stateRoot,
		}, fsSvc)

		return &HypervisorState{
			fsSvc:     fsSvc,
			vmSvc:     vmSvc,
			vmStopped: make(chan struct{}),
		}, nil
	case "cloudhypervisor":
		vmSvc := cloudhypervisor.New(&cloudhypervisor.Config{
			CloudHypervisorBin: "/usr/bin/cloud-hypervisor",
			StateRoot:          stateRoot,
		}, fsSvc)

		return &HypervisorState{
			fsSvc:     fsSvc,
			vmSvc:     vmSvc,
			vmStopped: make(chan struct{}),
		}, nil
	}

	return nil, fmt.Errorf("unrecognized provider: %s", spec.Provider)
}

func (s *HyperShim) getAndIncrementPortCount() uint32 {
	s.portCountMutex.Lock()
	defer s.portCountMutex.Unlock()

	portCount := s.portCount
	s.portCount += 3

	return VSockPort + portCount
}

func (s *HyperShim) addFIFOs(taskID string, execID string, config cio.Config) error {
	s.fifosMutex.Lock()
	defer s.fifosMutex.Unlock()

	_, exists := s.fifos[taskID]
	if !exists {
		s.fifos[taskID] = make(map[string]cio.Config)
	}

	value, exists := s.fifos[taskID][execID]
	if exists {
		return fmt.Errorf("failed to add FIFO files for task %q (exec=%q), got %+v", taskID, execID, value)
	}

	s.fifos[taskID][execID] = config

	return nil
}

func (s *HyperShim) removeFIFOs(taskID, execID string) {
	s.fifosMutex.Lock()
	defer s.fifosMutex.Unlock()
	records := s.fifos[taskID]
	delete(records, execID)
	if len(records) == 0 {
		delete(s.fifos, taskID)
	}
}

// readyVM is published only after the guest task and its I/O are ready.
func (s *HyperShim) readyVM() (*HypervisorState, error) {
	if state := s.vmState.Load(); state != nil {
		return state, nil
	}
	return nil, status.Error(codes.NotFound, "guest task has not been created")
}

func (s *HyperShim) State(ctx context.Context, req *taskAPI.StateRequest) (*taskAPI.StateResponse, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	resp, err := vm.agentClient.State(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("request to agent failed: %w", err)
	}

	s.fifosMutex.Lock()
	defer s.fifosMutex.Unlock()

	host := s.fifos[req.GetID()][req.GetExecID()]

	if resp.GetStatus() != task.Status_RUNNING {
		return resp, nil
	}

	resp.Stdin = host.Stdin
	resp.Stdout = host.Stdout
	resp.Stderr = host.Stderr

	state, err := vm.ioProxyClient.State(ctx, &ioproxy.StateRequest{
		ID:     req.GetID(),
		ExecID: req.GetExecID(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to check proxy status: %w", err)
	}

	if state.GetIsOpen() {
		return resp, nil
	}

	extraData := generateExtraData(s.getAndIncrementPortCount(), nil, nil)
	attach := ioproxy.AttachRequest{
		ID:         req.GetID(),
		ExecID:     req.GetExecID(),
		StdinPort:  extraData.GetStdinPort(),
		StdoutPort: extraData.GetStdoutPort(),
		StderrPort: extraData.GetStderrPort(),
	}

	_, err = vm.ioProxyClient.Attach(ctx, &attach)
	if err != nil {
		return nil, fmt.Errorf("failed to attach IO Proxy: %w", err)
	}

	ioConnectorSet, err := utils.NewIOProxy(log.G(ctx), host.Stdin, host.Stdout, host.Stderr, vm.vmSvc.VSockPath(vm.vm), extraData)
	if err != nil {
		return nil, fmt.Errorf("failed to create IO Proxy: %w", err)
	}

	if err := s.taskManager.AttachIO(ctx, req.GetID(), req.GetExecID(), ioConnectorSet); err != nil {
		return nil, fmt.Errorf("failed to attach IO Proxy: %w", err)
	}

	return resp, nil
}

// Startup observations live beside the VMM logs and disappear at teardown.
func (s *HyperShim) recordStartup(ctx context.Context, vmID, taskID, event string) {
	if os.Getenv("HYPERCORE_MEASURE_STARTUP") != "1" {
		return
	}
	var stamp unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &stamp); err != nil {
		log.G(ctx).WithError(err).Warn("reading startup clock")
		return
	}
	path := filepath.Join(s.stateRoot, vmID, event)
	data := []byte(fmt.Sprintf("%s %d\n", taskID, stamp.Nano()))
	if err := os.WriteFile(path, data, 0600); err != nil {
		log.G(ctx).WithError(err).Warn("recording startup phase")
	}
}

func (s *HyperShim) vmCompletion(vm *HypervisorState, waitErr error) {
	if waitErr != nil {
		log.G(s.shimCtx).WithError(waitErr).Error("failed to wait for process")
	}

	close(vm.vmStopped)
	s.shimCancel()
}

func (s *HyperShim) Create(ctx context.Context, req *taskAPI.CreateTaskRequest) (_ *taskAPI.CreateTaskResponse, retErr error) {
	s.createMutex.Lock()
	defer s.createMutex.Unlock()

	ociSpec, err := oci.ReadSpec(req.GetBundle() + "/config.json")
	if err != nil {
		return nil, fmt.Errorf("failed to read spec at %s", req.GetBundle())
	}

	networkNs := ""
	filteredNs := make([]specs.LinuxNamespace, 0)
	for _, ns := range ociSpec.Linux.Namespaces {
		if ns.Type == "network" {
			networkNs = ns.Path
			// This OCI config is also passed to the agent inside the VM, so remove
			// our custom network namespace from the spec
			continue
		}
		filteredNs = append(filteredNs, ns)
	}
	ociSpec.Linux.Namespaces = filteredNs
	if networkNs == "" {
		return nil, errors.New("no network namespace specified")
	}

	if s.vmState.Load() != nil {
		return nil, errors.New("create called multiple times")
	}

	if len(req.GetRootfs()) != 1 {
		return nil, errors.New("got multiple entries in rootfs")
	}

	rootfs := req.GetRootfs()[0]
	if rootfs.GetType() != "ext4" {
		return nil, fmt.Errorf("got non-ext4 rootfs: %s", rootfs.GetType())
	}

	spec, err := parseOpts(req.GetOptions())
	if err != nil {
		return nil, fmt.Errorf("failed to parse options: %w", err)
	}

	spec.ImagePath = rootfs.GetSource()
	spec.GuestMAC = "06:00:AC:10:00:02"

	hypervisorState, err := hypervisorStateForSpec(spec, s.stateRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to create hypervisor state: %w", err)
	}

	hypervisorState.vm = &models.MicroVM{
		TaskID: req.GetID(),
		ID:     uuid.NewString(),
		Spec:   spec,
	}

	if spec.RestorePool != "" {
		id, err := uuid.Parse(req.GetID())
		if err != nil || id.String() != req.GetID() {
			return nil, errors.New("restore requires a canonical task UUID")
		}
		hypervisorState.vm.ID = "restore-" + req.GetID()
	}

	if err := ns.WithNetNSPath(networkNs, func(_ ns.NetNS) error {
		return hypervisorState.vmSvc.Start(ctx, hypervisorState.vm, func(err error) { s.vmCompletion(hypervisorState, err) })
	}); err != nil {
		return nil, fmt.Errorf("failed to exec under ns %s: %w", networkNs, err)
	}

	s.recordStartup(ctx, hypervisorState.vm.ID, req.GetID(), "vmm-started")

	defer func() {
		if retErr != nil {
			if spec.RestorePool != "" && os.Getenv("HYPERCORE_DIAGNOSE_RESTORE") == "1" {
				signals := firecracker.RestoreFailureSignals(s.stateRoot, hypervisorState.vm.ID)
				retErr = fmt.Errorf("%w (restore signals: %s)", retErr, signals)
			}
			log.G(ctx).WithError(retErr).Error("Create failed, cleaning up VM and cancelling shim")

			if err := hypervisorState.vmSvc.Stop(ctx, hypervisorState.vm); err != nil {
				log.G(ctx).WithError(err).Error("failed to stop VM")
			}

			s.shimCancel()
		}
	}()

	// Set the dial timeout to 1 second to give enough time to firecracker or
	// cloud-hypervisor to create the VSOCK file
	dialOpts := []vsock.DialOption{vsock.WithDialTimeout(time.Second), vsock.WithLogger(log.G(ctx))}
	if spec.RestorePool != "" {
		// The SDK always waits one retry interval before its very first dial.
		// A restored guest already has a listening agent.
		dialOpts = append(dialOpts, vsock.WithRetryInterval(2*time.Millisecond))
	}
	conn, err := vsock.DialContext(ctx, hypervisorState.vmSvc.VSockPath(hypervisorState.vm), VSockPort, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to dial vsock connection: %w", err)
	}

	s.recordStartup(ctx, hypervisorState.vm.ID, req.GetID(), "agent-connected")

	rpcClient := ttrpc.NewClient(conn, ttrpc.WithOnClose(func() { _ = conn.Close() }))

	hypervisorState.agentClient = taskAPI.NewTaskClient(rpcClient)
	hypervisorState.ioProxyClient = ioproxy.NewIOProxyClient(rpcClient)
	if spec.RestorePool != "" {
		if err := firecracker.VerifySnapshotAgent(ctx, hypervisorState.agentClient); err != nil {
			_ = rpcClient.Close()
			return nil, fmt.Errorf("restored guest agent readiness RPC: %w", err)
		}
		s.recordStartup(ctx, hypervisorState.vm.ID, req.GetID(), "agent-rpc-ready")
	}

	// The image will be exposed as an unmounted block device
	// in the guest, /dev/vdb (/dev/vda is the rootfs)
	req.Rootfs[0].Source = "/dev/vdb"

	ociConfig, err := json.Marshal(ociSpec)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal OCI spec: %w", err)
	}

	extraData := generateExtraData(s.getAndIncrementPortCount(), ociConfig, nil)

	req.Options, err = protobuf.MarshalAnyToProto(extraData)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal options: %w", err)
	}

	ioConnectorSet, err := utils.NewIOProxy(log.G(ctx), req.GetStdin(), req.GetStdout(), req.GetStderr(), hypervisorState.vmSvc.VSockPath(hypervisorState.vm), extraData)
	if err != nil {
		return nil, fmt.Errorf("failed to create IO Proxy: %w", err)
	}

	res, err := s.taskManager.CreateTask(ctx, req, hypervisorState.agentClient, ioConnectorSet)

	if err != nil {
		return nil, fmt.Errorf("failed to create task: %w", err)
	}

	if err := s.addFIFOs(req.GetID(), "", cio.Config{
		Terminal: req.GetTerminal(),
		Stdin:    req.GetStdin(),
		Stdout:   req.GetStdout(),
		Stderr:   req.GetStderr(),
	}); err != nil {
		return nil, fmt.Errorf("failed to add FIFOs: %w", err)
	}

	s.vmState.Store(hypervisorState)
	return res, nil
}

func (s *HyperShim) Start(ctx context.Context, req *taskAPI.StartRequest) (*taskAPI.StartResponse, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Start(ctx, req)
}

func (s *HyperShim) Delete(ctx context.Context, req *taskAPI.DeleteRequest) (*taskAPI.DeleteResponse, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	resp, err := s.taskManager.DeleteProcess(ctx, req, vm.agentClient)
	if err == nil {
		s.removeFIFOs(req.GetID(), req.GetExecID())
	}
	return resp, err
}

func (s *HyperShim) Pids(ctx context.Context, req *taskAPI.PidsRequest) (*taskAPI.PidsResponse, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Pids(ctx, req)
}

func (s *HyperShim) Pause(ctx context.Context, req *taskAPI.PauseRequest) (*emptypb.Empty, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Pause(ctx, req)
}

func (s *HyperShim) Resume(ctx context.Context, req *taskAPI.ResumeRequest) (*emptypb.Empty, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Resume(ctx, req)
}

func (s *HyperShim) Checkpoint(ctx context.Context, req *taskAPI.CheckpointTaskRequest) (*emptypb.Empty, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Checkpoint(ctx, req)
}

func (s *HyperShim) Kill(ctx context.Context, req *taskAPI.KillRequest) (*emptypb.Empty, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Kill(ctx, req)
}

func (s *HyperShim) Exec(ctx context.Context, req *taskAPI.ExecProcessRequest) (*emptypb.Empty, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	extraData := generateExtraData(s.getAndIncrementPortCount(), nil, req.GetSpec())

	req.Spec, err = protobuf.MarshalAnyToProto(extraData)

	if err != nil {
		return nil, fmt.Errorf("failed to create Any: %w", err)
	}

	ioConnectorSet, err := utils.NewIOProxy(log.G(ctx), req.GetStdin(), req.GetStdout(), req.GetStderr(),
		vm.vmSvc.VSockPath(vm.vm), extraData)
	if err != nil {
		return nil, fmt.Errorf("failed to create IO Proxy: %w", err)
	}

	if err := s.addFIFOs(req.GetID(), req.GetExecID(), cio.Config{
		Terminal: req.GetTerminal(),
		Stdin:    req.GetStdin(),
		Stdout:   req.GetStdout(),
		Stderr:   req.GetStderr(),
	}); err != nil {
		return nil, fmt.Errorf("failed to add FIFOs: %w", err)
	}

	res, err := s.taskManager.ExecProcess(ctx, req, vm.agentClient, ioConnectorSet)
	if err != nil {
		s.removeFIFOs(req.GetID(), req.GetExecID())
	}
	return res, err
}

func (s *HyperShim) ResizePty(ctx context.Context, req *taskAPI.ResizePtyRequest) (*emptypb.Empty, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.ResizePty(ctx, req)
}

func (s *HyperShim) CloseIO(ctx context.Context, req *taskAPI.CloseIORequest) (*emptypb.Empty, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.CloseIO(ctx, req)
}

func (s *HyperShim) Update(ctx context.Context, req *taskAPI.UpdateTaskRequest) (*emptypb.Empty, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Update(ctx, req)
}

func (s *HyperShim) Wait(ctx context.Context, req *taskAPI.WaitRequest) (*taskAPI.WaitResponse, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Wait(ctx, req)
}

func (s *HyperShim) Stats(ctx context.Context, req *taskAPI.StatsRequest) (*taskAPI.StatsResponse, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Stats(ctx, req)
}

func (s *HyperShim) Connect(ctx context.Context, req *taskAPI.ConnectRequest) (*taskAPI.ConnectResponse, error) {
	vm, err := s.readyVM()
	if err != nil {
		return nil, err
	}
	return vm.agentClient.Connect(ctx, req)
}

func (s *HyperShim) Shutdown(ctx context.Context, req *taskAPI.ShutdownRequest) (*emptypb.Empty, error) {
	// Serialize with Create so shutdown cannot retire an in-flight task.
	s.createMutex.Lock()
	defer s.createMutex.Unlock()
	vm := s.vmState.Load()
	//nolint:nestif
	if s.taskManager.ShutdownIfEmpty() && vm != nil {
		// A restored guest has no reusable state once its last task is
		// deleted. Reap its owned VMM without waiting for a guest reboot.
		if vm.vm.Spec.RestorePool != "" {
			stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			if err := vm.vmSvc.Stop(stopCtx, vm.vm); err != nil {
				return nil, err
			}
			select {
			case <-vm.vmStopped:
				return &types.Empty{}, nil
			case <-stopCtx.Done():
				return nil, stopCtx.Err()
			}
		}
		if vm.agentClient != nil {
			_, err := vm.agentClient.Shutdown(ctx, req)

			if err != nil {
				log.G(ctx).WithError(err).Error("failed to shutdown via agent, force killing VM")
			} else {
				<-vm.vmStopped
			}
		}

		if err := vm.vmSvc.Stop(ctx, vm.vm); err != nil {
			log.G(ctx).WithError(err).Error("failed to stop VM")
		}

		// Wait again since we might have killed the vm in the error case
		<-vm.vmStopped
	}

	return &types.Empty{}, nil
}

func (s *HyperShim) Cleanup(ctx context.Context) (*taskAPI.DeleteResponse, error) {
	if err := firecracker.CleanupRestore(ctx, s.stateRoot, s.id); err != nil {
		return nil, err
	}
	return &taskAPI.DeleteResponse{
		ExitedAt:   protobuf.ToTimestamp(time.Now()),
		ExitStatus: 128 + uint32(unix.SIGKILL),
	}, nil
}

func (s *HyperShim) StartShim(ctx context.Context, opts shim.StartOpts) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("failed to get self exe: %w", err)
	}

	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get cwd: %w", err)
	}

	cmd, err := shim.Command(ctx, &shim.CommandConfig{
		Runtime:      exe,
		Address:      opts.Address,
		TTRPCAddress: opts.TTRPCAddress,
		Path:         cwd,
		SchedCore:    false,
		Args:         []string{},
	})
	if err != nil {
		return "", fmt.Errorf("creating shim command: %w", err)
	}

	sockAddr, err := shim.SocketAddress(ctx, opts.Address, s.id)
	if err != nil {
		return "", fmt.Errorf("getting socket address: %w", err)
	}

	socket, err := shim.NewSocket(sockAddr)
	if err != nil {
		return "", fmt.Errorf("creating shim socket: %w", err)
	}

	if err := shim.WriteAddress("address", sockAddr); err != nil {
		return "", fmt.Errorf("writing socket address file: %w", err)
	}

	sockF, err := socket.File()
	if err != nil {
		sockF.Close()

		return "", fmt.Errorf("getting shim socket: %w", err)
	}

	cmd.ExtraFiles = append(cmd.ExtraFiles, sockF)

	if err = cmd.Start(); err != nil {
		return "", fmt.Errorf("starting shim command: %w", err)
	}

	if err = shim.AdjustOOMScore(cmd.Process.Pid); err != nil {
		return "", fmt.Errorf("adjusting shim process OOM score: %w", err)
	}

	return sockAddr, nil
}

func Run() {
	typeurl.Register(&models.MicroVMSpec{})

	shim.Run(
		ShimID,
		func(ctx context.Context, id string, remotePublisher shim.Publisher, shimCancel func()) (shim.Shim, error) {
			hyperShim := &HyperShim{
				id:              id,
				stateRoot:       defaults.StateRootDir + "/shim",
				shimCtx:         ctx,
				remotePublisher: remotePublisher,
				eventExchange:   exchange.NewExchange(),
				taskManager:     utils.NewTaskManager(ctx, log.G(ctx)),
				fifos:           make(map[string]map[string]cio.Config),
				shimCancel:      shimCancel,
			}

			return hyperShim, nil
		},
	)
}
