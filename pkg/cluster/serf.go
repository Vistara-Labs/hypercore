package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"vistara-node/pkg/beacon"
	vcontainerd "vistara-node/pkg/containerd"
	"vistara-node/pkg/policy"
	pb "vistara-node/pkg/proto/cluster"

	ctask "github.com/containerd/containerd/api/types/task"
	"github.com/containerd/containerd/cio"
	"github.com/containerd/containerd/errdefs"
	"github.com/google/uuid"
	"github.com/hashicorp/serf/serf"
	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

var (
	QueryName               = "hypercore_query"
	SpawnRequestLabel       = "hypercore-request-payload"
	StateBroadcastEvent     = "hypercore_state_broadcast"
	WorkloadBroadcastPeriod = time.Second * 5 // Keep fast for service registration
	MaxQueueDepth           = 5000
)

type SavedStatusUpdate struct {
	update     *pb.NodeStateResponse
	receivedAt time.Time
}

type NodeWorkload struct {
	ID       string `json:"id"`
	ImageRef string `json:"imageRef"`
}

type Agent struct {
	placement         *PlacementConfig
	placementCapacity placementCapacity
	warm              warmGroups
	recovery          *recoveryTable
	lastHeartbeat     time.Time
	eventCh           chan serf.Event
	serviceProxy      *ServiceProxy
	ctrRepo           *vcontainerd.Repo
	cfg               *serf.Config
	serf              *serf.Serf
	baseURL           string
	logger            *log.Logger
	lastStateMu       sync.Mutex
	lastStateSelf     *pb.NodeStateResponse
	lastStateUpdate   map[string]SavedStatusUpdate
	tmpStateUpdates   map[string]*pb.NodeStateResponse
	lastStateHash     string // Track state hash to detect changes
	stateMu           sync.Mutex

	// IBRL components
	beaconClient   *beacon.Client
	beaconRegistry *beacon.Registry
	policyEngine   *policy.Engine

	// Latency tracking for jitter calculation
	latencyHistory   []float64
	latencyHistoryMu sync.Mutex

	// Prometheus metrics
	serfQueueDepth   prometheus.Gauge
	workloadCount    prometheus.Gauge
	broadcastSkipped prometheus.Counter
	stateChanges     prometheus.Counter

	// IBRL metrics
	ibrlBeaconConnected prometheus.Gauge
}

// hashWorkloadState creates a consistent hash of the workload state
func (a *Agent) hashWorkloadState(state *pb.NodeStateResponse) string {
	// Create a deterministic string representation
	workloadIDs := make([]string, 0, len(state.GetWorkloads()))
	for _, workload := range state.GetWorkloads() {
		workloadIDs = append(workloadIDs, workload.GetId())
	}

	// Sort for consistency
	sort.Strings(workloadIDs)

	// Create hash
	hash := sha256.New()
	hash.Write([]byte(fmt.Sprintf("%d:%s", len(workloadIDs), strings.Join(workloadIDs, ","))))
	return hex.EncodeToString(hash.Sum(nil))
}

func NewAgent(logger *log.Logger, baseURL, bindAddr string, respawn bool, repo *vcontainerd.Repo, tlsConfig *TLSConfig, policyFilePath string, beaconEndpoint string, beaconPrice float64, beaconReputation string, placement ...*PlacementConfig) (*Agent, error) {
	var fc *PlacementConfig
	if len(placement) > 0 {
		fc = placement[0]
	}
	eventCh := make(chan serf.Event, 64)

	serviceProxy, err := NewServiceProxy(logger, tlsConfig)
	if err != nil {
		return nil, err
	}

	if fc != nil {
		serviceProxy.bindHost = "127.0.0.1"
	}
	addr, port, err := net.SplitHostPort(bindAddr)
	if err != nil {
		return nil, err
	}

	bindPort, err := strconv.Atoi(port)
	if err != nil {
		return nil, err
	}

	cfg := serf.DefaultConfig()
	if fc != nil {
		if err := fc.Validate(); err != nil {
			return nil, err
		}
		cfg.Tags = map[string]string{firecrackerCapability: "1"}
	}
	cfg.EventCh = eventCh
	cfg.NodeName = uuid.NewString()
	cfg.MemberlistConfig.BindAddr = addr
	cfg.MemberlistConfig.BindPort = bindPort
	cfg.MemberlistConfig.AdvertisePort = bindPort
	cfg.UserEventSizeLimit = 2048 // Increased event size limit

	// Conservative Serf configuration to reduce queue buildup
	cfg.MemberlistConfig.GossipInterval = time.Second * 2 // Conservative gossip interval
	cfg.MemberlistConfig.ProbeInterval = time.Second * 5  // Conservative probe interval
	cfg.MemberlistConfig.SuspicionMult = 6                // Increased suspicion multiplier for stability
	cfg.MemberlistConfig.GossipNodes = 2                  // Reduce gossip nodes to decrease load

	cfg.Init()

	serf, err := serf.Create(cfg)
	if err != nil {
		return nil, err
	}

	// Initialize Prometheus metrics
	serfQueueDepth := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "hypercore_serf_queue_depth",
		Help: "Current Serf event queue depth",
	})
	workloadCount := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "hypercore_workload_count",
		Help: "Number of running workloads on this node",
	})
	broadcastSkipped := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "hypercore_broadcast_skipped_total",
		Help: "Total number of broadcasts skipped due to queue depth",
	})
	stateChanges := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "hypercore_state_changes_total",
		Help: "Total number of state changes detected",
	})

	ibrlBeaconConnected := prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "hypercore_ibrl_beacon_connected",
		Help: "IBRL beacon connection status (1=connected, 0=disconnected)",
	})

	// Register metrics
	prometheus.MustRegister(serfQueueDepth, workloadCount, broadcastSkipped, stateChanges, ibrlBeaconConnected)

	// Initialize IBRL beacon client
	beaconClient, err := beacon.NewClient(logger, beaconEndpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize beacon client: %w", err)
	}

	// Set price and reputation if provided
	if beaconPrice > 0 {
		beaconClient.SetPrice(beaconPrice)
	}
	if beaconReputation != "" {
		beaconClient.SetReputationScore(beaconReputation)
	}

	// Initialize beacon registry
	beaconRegistry := beacon.NewRegistry(logger)

	// Initialize policy engine
	policyEngine := policy.NewEngine(logger)

	// Load policy file if specified
	if policyFilePath != "" {
		if err := policyEngine.LoadPolicy(policyFilePath); err != nil {
			return nil, fmt.Errorf("failed to load policy file: %w", err)
		}
	}

	agent := &Agent{
		eventCh:             eventCh,
		cfg:                 cfg,
		baseURL:             baseURL,
		serviceProxy:        serviceProxy,
		serf:                serf,
		logger:              logger,
		ctrRepo:             repo,
		lastStateUpdate:     make(map[string]SavedStatusUpdate),
		tmpStateUpdates:     make(map[string]*pb.NodeStateResponse),
		serfQueueDepth:      serfQueueDepth,
		workloadCount:       workloadCount,
		broadcastSkipped:    broadcastSkipped,
		stateChanges:        stateChanges,
		placement:           fc,
		beaconClient:        beaconClient,
		beaconRegistry:      beaconRegistry,
		policyEngine:        policyEngine,
		ibrlBeaconConnected: ibrlBeaconConnected,
		latencyHistory:      make([]float64, 0, 10), // Keep last 10 measurements
	}

	// Update beacon connection metric
	if beaconClient.IsConnected() {
		agent.ibrlBeaconConnected.Set(1)
	} else {
		agent.ibrlBeaconConnected.Set(0)
	}

	if respawn {
		agent.recovery = &recoveryTable{}
	}

	// Start monitoring workloads and state updates
	go agent.monitorWorkloads()
	go agent.monitorStateUpdates(respawn)
	go agent.Handler()

	return agent, nil
}

func (a *Agent) handleSpawnRequest(payload *pb.VmSpawnRequest) (ret []byte, retErr error) {
	return a.spawnBacking(payload, "", "")
}

func (a *Agent) reserveFirecracker(ctx context.Context, payload *pb.VmSpawnRequest) (func(), error) {
	tasks, err := a.ctrRepo.GetTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get existing tasks to check capacity: %w", err)
	}
	usedVCPU, usedMemoryMiB := 0, 0
	for _, task := range tasks {
		container, err := a.ctrRepo.GetContainer(ctx, task.GetID())
		if err != nil {
			return nil, fmt.Errorf("failed to get container %s: %w", task.GetID(), err)
		}
		labels, err := container.Labels(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get labels for container %s: %w", task.GetID(), err)
		}
		var request pb.VmSpawnRequest
		if err := json.Unmarshal([]byte(labels[SpawnRequestLabel]), &request); err != nil {
			return nil, err
		}
		usedVCPU += int(request.GetCores())
		usedMemoryMiB += int(request.GetMemory())
	}
	availableMemoryMiB, err := getAvailableMem()
	if err != nil {
		return nil, err
	}
	cpuLimit := runtime.NumCPU()
	if a.placement.VCPUCapacity > 0 {
		cpuLimit = int(a.placement.VCPUCapacity)
	}
	return a.placementCapacity.reserve(usedVCPU, usedMemoryMiB, int(payload.GetCores()),
		int(payload.GetMemory()), cpuLimit, int(availableMemoryMiB/1024))
}

func (a *Agent) spawnBacking(payload *pb.VmSpawnRequest, taskID, owner string) (ret []byte, retErr error) {
	ctx := a.ctrRepo.GetContext(context.Background())

	for _, port := range payload.GetPorts() {
		if port > 0xffff {
			return nil, fmt.Errorf("got invalid port %d greater than %d", port, 0xffff)
		}
	}

	if err := a.placement.configure(payload, &vcontainerd.CreateContainerOpts{}); err != nil {
		return wrapClusterErrorMessage(err.Error())
	}
	if payload.Runtime == "firecracker" {
		if allowed, _ := a.policyEngine.CanSpawn(payload); !allowed {
			return wrapClusterErrorMessage("local placement policy denied")
		}
	}
	if payload.GetDryRun() {
		response, err := wrapClusterMessage(pb.ClusterEvent_SPAWN, &pb.VmSpawnResponse{})
		if err != nil {
			return nil, fmt.Errorf("failed to wrap cluster message: %w", err)
		}

		return response, nil
	}

	defer func() {
		if retErr != nil {
			a.logger.WithError(retErr).Error("handleSpawnRequest failed")
			ret, retErr = wrapClusterErrorMessage(retErr.Error())
		}
	}()

	if payload.Runtime == "firecracker" {
		releaseReservation, err := a.reserveFirecracker(ctx, payload)
		if err != nil {
			return nil, err
		}
		defer releaseReservation()
	} else {
		tasks, err := a.ctrRepo.GetTasks(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get existing tasks to check capacity: %w", err)
		}
		vcpuUsed, memUsed := 0, 0
		for _, task := range tasks {
			container, err := a.ctrRepo.GetContainer(ctx, task.GetID())
			if err != nil {
				return nil, fmt.Errorf("failed to get container %s: %w", task.GetID(), err)
			}
			labels, err := container.Labels(ctx)
			if err != nil {
				return nil, fmt.Errorf("failed to get labels for container %s: %w", task.GetID(), err)
			}
			var labelPayload pb.VmSpawnRequest
			if err := json.Unmarshal([]byte(labels[SpawnRequestLabel]), &labelPayload); err != nil {
				return nil, err
			}
			vcpuUsed += int(labelPayload.GetCores())
			memUsed += int(labelPayload.GetMemory())
		}
		limit := max(runtime.NumCPU(), 225)
		if vcpuUsed+int(payload.GetCores()) > limit {
			return nil, fmt.Errorf("cannot spawn container: have capacity for %d vCPUs, already in use: %d, requested: %d", runtime.NumCPU(), vcpuUsed, payload.GetCores())
		}
		availableMem, err := getAvailableMem()
		if err != nil {
			return nil, err
		}
		availableMem /= 1024
		if memUsed+int(payload.GetMemory()) > int(availableMem) {
			a.logger.Warnf("have capacity for %d MB, already in use: %d MB, requested: %d MB", availableMem, memUsed, payload.GetMemory())
		}
	}

	// We store the request payload as part of the container labels
	// so we can later check whether we have spare vCPUs left
	encodedPayload, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	labels := map[string]string{SpawnRequestLabel: string(encodedPayload)}
	if owner != "" {
		labels[recoveryOwnerLabel] = owner
	}
	opts := vcontainerd.CreateContainerOpts{
		TaskID:      taskID,
		ImageRef:    payload.GetImageRef(),
		Snapshotter: "",
		Runtime: struct {
			Name    string
			Options interface{}
		}{
			Name: "io.containerd.runc.v2",
		},
		Limits: &struct {
			CPUFraction float64
			MemoryBytes uint64
		}{
			CPUFraction: float64(payload.GetCores()) / float64(runtime.NumCPU()),
			MemoryBytes: uint64(payload.GetMemory()) * 1024 * 1024,
		},
		CioCreator: func(id string) (cio.IO, error) {
			path, err := prepareLogPath(workloadLogDir, id)
			if err != nil {
				return nil, err
			}
			uri, err := cio.LogURIGenerator("file", path, nil)
			if err != nil {
				return nil, err
			}

			return cio.LogURI(uri)("")
		},
		Labels: labels,
		Env:    payload.GetEnv(),
	}
	if err := a.placement.configure(payload, &opts); err != nil {
		return nil, err
	}
	id, err := a.ctrRepo.CreateContainer(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("failed to spawn container: %w", err)
	}

	response, err := wrapClusterMessage(pb.ClusterEvent_SPAWN, &pb.VmSpawnResponse{Id: id, Url: id + "." + a.baseURL})
	if err != nil {
		return nil, fmt.Errorf("failed to wrap cluster message: %w", err)
	}

	return response, nil
}

func (a *Agent) handleStopRequest(payload *pb.VmStopRequest) (ret []byte, retErr error) {
	ctx := a.ctrRepo.GetContext(context.Background())

	defer func() {
		if retErr != nil {
			a.logger.WithError(retErr).Error("handleStopRequest failed")
			ret, retErr = wrapClusterErrorMessage(retErr.Error())
		}
	}()

	tasks, err := a.ctrRepo.GetTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get existing tasks to check capacity: %w", err)
	}

	for _, task := range tasks {
		if task.GetID() == payload.GetId() {
			_, err := a.ctrRepo.DeleteContainer(ctx, task.GetID())
			if err != nil {
				return nil, fmt.Errorf("delete selected task: %w", err)
			}
			a.logger.Infof("Deleted task: %s", task.GetID())

			response, err := wrapClusterMessage(pb.ClusterEvent_STOP, &pb.Node{
				Id: a.serf.LocalMember().Name,
			})
			if err != nil {
				return nil, fmt.Errorf("failed to wrap cluster message: %w", err)
			}

			return response, nil
		}
	}

	return nil, errors.New("workload not found")
}

//nolint:gocognit
func (a *Agent) Handler() {
	dispatchClusterEvents(a.eventCh, a.cfg.NodeName, a.recovery, a.handleEvent)
}

func (a *Agent) handleEvent(event serf.Event) {
	switch event.EventType() {
	case serf.EventMemberJoin:
		join := event.(serf.MemberEvent)
		a.logger.Infof("Join event: %v", join)
	case serf.EventQuery:
		query := event.(*serf.Query)
		a.logger.Debug("Received cluster query")

		if false && query.SourceNode() == a.cfg.NodeName {
			a.logger.Warn("Received event from self node, ignoring")

			return
		}

		var baseMessage pb.ClusterMessage
		if err := proto.Unmarshal(query.Payload, &baseMessage); err != nil {
			a.logger.WithError(err).Error("failed to unmarshal base payload")

			return
		}

		var response []byte
		var err error

		switch baseMessage.GetEvent() {
		case pb.ClusterEvent_SPAWN:
			var payload pb.VmSpawnRequest
			if err := baseMessage.GetWrappedMessage().UnmarshalTo(&payload); err != nil {
				a.logger.WithError(err).Error("failed to unmarshal payload")

				return
			}

			response, err = a.handleSpawnRequest(&payload)
		case pb.ClusterEvent_STOP:
			var payload pb.VmStopRequest
			if err := baseMessage.GetWrappedMessage().UnmarshalTo(&payload); err != nil {
				a.logger.WithError(err).Error("failed to unmarshal payload")

				return
			}

			response, err = a.handleStopRequest(&payload)
		case pb.ClusterEvent_ERROR:
			fallthrough
		default:
			a.logger.Errorf("got invalid event: %d", baseMessage.GetEvent())

			return
		}

		if err != nil {
			a.logger.WithError(err).Errorf("failed to handle event: %d", baseMessage.GetEvent())

			return
		}

		if err := query.Respond(response); err != nil {
			a.logger.WithError(err).Error("failed to respond to query")
		}
	case serf.EventUser:
		userEvent := event.(serf.UserEvent)
		if userEvent.Name != StateBroadcastEvent {
			return
		}

		var workloads pb.NodeStateResponse

		if err := proto.Unmarshal(userEvent.Payload, &workloads); err != nil {
			a.logger.WithError(err).Error("failed to unmarshal")

			return
		}

		if workloads.GetNode().GetId() == a.serf.LocalMember().Name {
			return
		}

		member := a.findMember(workloads.GetNode().GetId())
		if member == nil {
			a.logger.Warnf("member for node %s not found", workloads.GetNode().GetId())

			return
		}

		a.logger.Infof("Got partial workloads of node %s IP %v %s", workloads.GetNode().GetId(), member.Addr, workloads.GetNode().GetIp())

		splitID := strings.Split(workloads.GetNode().GetIp(), "_")
		if len(splitID) != 2 || splitID[0] == "" {
			return
		}
		splitID[0] = member.Name + "/" + splitID[0]
		id, kind := splitID[0], splitID[1]

		switch kind {
		case "complete":
			a.tmpStateUpdates[id] = &workloads
		case "finish":
			partialWorkloads, ok := a.tmpStateUpdates[id]
			if !ok {
				a.logger.Infof("Unknown part for node %s", workloads.GetNode().GetId())

				return
			}

			if len(partialWorkloads.Workloads)+len(workloads.GetWorkloads()) > 4096 {
				delete(a.tmpStateUpdates, id)
				return
			}
			partialWorkloads.Workloads = append(partialWorkloads.Workloads, workloads.GetWorkloads()...)
			// Preserve beacon metadata from the finish message (should be same as begin)
			if workloads.GetBeacon() != nil {
				partialWorkloads.Beacon = workloads.GetBeacon()
			}
		case "begin":
			if len(a.tmpStateUpdates) >= 256 {
				return
			}
			a.tmpStateUpdates[id] = &workloads

			return
		case "part":
			partialWorkloads, ok := a.tmpStateUpdates[id]
			if !ok {
				a.logger.Infof("Unknown part for node %s", workloads.GetNode().GetId())

				return
			}

			if len(partialWorkloads.Workloads)+len(workloads.GetWorkloads()) > 4096 {
				delete(a.tmpStateUpdates, id)
				return
			}
			partialWorkloads.Workloads = append(partialWorkloads.Workloads, workloads.GetWorkloads()...)
			// Preserve beacon metadata from begin message (only set if not already set)
			if partialWorkloads.GetBeacon() == nil && workloads.GetBeacon() != nil {
				partialWorkloads.Beacon = workloads.GetBeacon()
			}

			return
		}

		if a.tmpStateUpdates[id] == nil {
			return
		}
		a.logger.Infof("Got workloads of node %s IP %v", workloads.GetNode().GetId(), member.Addr)
		a.lastStateMu.Lock()
		a.lastStateUpdate[member.Name] = SavedStatusUpdate{
			update:     a.tmpStateUpdates[id],
			receivedAt: time.Now(),
		}
		delete(a.tmpStateUpdates, id)
		a.lastStateMu.Unlock()
		if a.recovery != nil {
			a.recovery.member(member.Name, time.Now(), false)
		}

		// On an opted-in ingress only locally admitted placements may publish
		// listener ports or change upstreams. Peer inventories remain discovery data.
		if a.recovery != nil {
			return
		}
		for _, service := range workloads.GetWorkloads() {
			a.logger.Infof("Registering service %s", service.GetId())
			for hostPort, containerPort := range service.GetSourceRequest().GetPorts() {
				a.logger.Infof("Registering service %s on port %d", service.GetId(), hostPort)
				addr := fmt.Sprintf("%s:%d", member.Addr.String(), containerPort)
				a.logger.Infof("Registering service %s on port %d", service.GetId(), hostPort)
				if err := a.serviceProxy.Register(hostPort, service.GetId(), addr); err != nil {
					a.logger.WithError(err).Errorf("failed to register node %s service %s addr %s with proxy", member.Name, service.GetId(), addr)

					continue
				}
			}
		}
	case serf.EventMemberUpdate:
		fallthrough
	case serf.EventMemberReap:
		fallthrough
	default:
		a.logger.Infof("Received event: %v", event)
	}
}

func wrapClusterMessage(event pb.ClusterEvent, message proto.Message) ([]byte, error) {
	var anyPayload anypb.Any
	if err := anypb.MarshalFrom(&anyPayload, message, proto.MarshalOptions{}); err != nil {
		return nil, err
	}

	payload, err := proto.Marshal(&pb.ClusterMessage{
		Event:          event,
		WrappedMessage: &anyPayload,
	})
	if err != nil {
		return nil, err
	}

	return payload, nil
}

func wrapClusterErrorMessage(errorMessage string) ([]byte, error) {
	return wrapClusterMessage(pb.ClusterEvent_ERROR, &pb.ErrorResponse{
		Error: errorMessage,
	})
}

// Request another node to spawn a VM
func (a *Agent) SpawnRequest(req *pb.VmSpawnRequest) (*pb.VmSpawnResponse, error) {
	// Check if policy allows this spawn
	if allowed, reason := a.policyEngine.CanSpawn(req); !allowed {
		return nil, fmt.Errorf("policy violation: %s", reason)
	}

	// Get current cluster state for policy evaluation
	a.lastStateMu.Lock()
	stateMap := make(map[string]*pb.NodeStateResponse)
	for nodeName, savedUpdate := range a.lastStateUpdate {
		stateMap[nodeName] = savedUpdate.update
	}
	// Include self state if available (for single-node clusters)
	if a.lastStateSelf != nil {
		stateMap[a.serf.LocalMember().Name] = a.lastStateSelf
	}
	a.lastStateMu.Unlock()

	// Use policy engine to select best nodes in priority order
	members := a.serf.Members()
	if req.Runtime == "firecracker" {
		members = capable(members)
		if len(members) == 0 {
			return nil, errors.New("no eligible Firecracker node")
		}
	}
	selectedNodes, err := a.policyEngine.SelectNodes(req, members, stateMap)
	if req.Runtime == "firecracker" && (err != nil || len(selectedNodes) == 0) {
		return nil, errors.New("no policy-approved Firecracker node")
	}
	if err != nil {
		a.logger.WithError(err).Warn("policy-based node selection failed, falling back to broadcast")
		// Fall back to original broadcast behavior
		return a.spawnRequestBroadcast(req)
	}

	a.logger.WithFields(log.Fields{
		"policy":   a.policyEngine.GetPolicy().Name,
		"selected": len(selectedNodes),
		"top_node": selectedNodes[0],
	}).Info("policy-based node selection completed")

	// Try nodes in priority order
	req.DryRun = false
	payload, err := wrapClusterMessage(pb.ClusterEvent_SPAWN, req)
	if err != nil {
		return nil, err
	}

	if req.Runtime == "firecracker" {
		node := selectedNodes[0]
		vm, err := placeFirecracker(node, a.cfg.NodeName, func() ([]byte, error) { return a.handleSpawnRequest(req) }, func(target string) ([]byte, error) { return a.remoteFirecracker(target, payload) })
		if err != nil {
			return nil, err
		}
		a.logger.WithField("node", node).Info("successfully spawned VM on policy-selected node")
		return a.rememberPlacement(req, vm, node)
	}
	for i, nodeName := range selectedNodes {
		a.logger.WithFields(log.Fields{
			"node":     nodeName,
			"priority": i + 1,
			"total":    len(selectedNodes),
		}).Info("attempting to spawn on policy-selected node")

		params := a.serf.DefaultQueryParams()
		params.Timeout = time.Second * 90
		params.FilterNodes = []string{nodeName}

		query, err := a.serf.Query(QueryName, payload, params)
		if err != nil {
			a.logger.WithError(err).WithField("node", nodeName).Warn("query failed, trying next node")
			continue
		}

		for response := range query.ResponseCh() {
			var resp pb.ClusterMessage
			if err := proto.Unmarshal(response.Payload, &resp); err != nil {
				a.logger.WithError(err).Error("failed to unmarshal response")
				continue
			}

			if resp.GetEvent() == pb.ClusterEvent_ERROR {
				var errorResp pb.ErrorResponse
				if err := resp.GetWrappedMessage().UnmarshalTo(&errorResp); err != nil {
					a.logger.WithError(err).Error("failed to unmarshal error response")
					continue
				}

				a.logger.WithField("error", errorResp.GetError()).Warn("node returned error, trying next node")
				continue
			}

			var wrappedResp pb.VmSpawnResponse
			if err := resp.GetWrappedMessage().UnmarshalTo(&wrappedResp); err != nil {
				return nil, err
			}

			if response.From != nodeName || resp.GetEvent() != pb.ClusterEvent_SPAWN {
				return nil, errors.New("unexpected placement response")
			}
			a.logger.WithField("node", response.From).Info("successfully spawned VM on policy-selected node")
			return a.rememberPlacement(req, &wrappedResp, response.From)
		}
		if a.recovery != nil {
			return nil, errors.New("placement outcome unknown; no additional launch attempted")
		}
	}

	return nil, errors.New("no suitable node found after trying all policy-selected candidates")
}

// spawnRequestBroadcast is the original broadcast-based spawn (fallback)
func (a *Agent) spawnRequestBroadcast(req *pb.VmSpawnRequest) (*pb.VmSpawnResponse, error) {
	req.DryRun = true
	payload, err := wrapClusterMessage(pb.ClusterEvent_SPAWN, req)
	if err != nil {
		return nil, err
	}

	query, err := a.serf.Query(QueryName, payload, a.serf.DefaultQueryParams())
	if err != nil {
		return nil, err
	}

	req.DryRun = false
	payload, err = wrapClusterMessage(pb.ClusterEvent_SPAWN, req)
	if err != nil {
		return nil, err
	}

	for response := range query.ResponseCh() {
		a.logger.Infof("Successful response from node: %s", response.From)

		params := a.serf.DefaultQueryParams()
		params.Timeout = time.Second * 90
		params.FilterNodes = []string{response.From}

		query, err = a.serf.Query(QueryName, payload, params)
		if err != nil {
			return nil, err
		}

		for response := range query.ResponseCh() {
			a.logger.Infof("Successfully spawned VM on node: %s", response.From)

			var resp pb.ClusterMessage
			if err := proto.Unmarshal(response.Payload, &resp); err != nil {
				return nil, err
			}

			if response.From != params.FilterNodes[0] {
				return nil, errors.New("unexpected placement responder")
			}
			if resp.GetEvent() == pb.ClusterEvent_ERROR {
				var errorResp pb.ErrorResponse
				if err := resp.GetWrappedMessage().UnmarshalTo(&errorResp); err != nil {
					return nil, err
				}

				return nil, fmt.Errorf("node returned failure response: %s", errorResp.GetError())
			}

			var wrappedResp pb.VmSpawnResponse
			if err := resp.GetWrappedMessage().UnmarshalTo(&wrappedResp); err != nil {
				return nil, err
			}

			if resp.GetEvent() != pb.ClusterEvent_SPAWN {
				return nil, errors.New("unexpected placement response")
			}
			return a.rememberPlacement(req, &wrappedResp, response.From)
		}
		if a.recovery != nil {
			return nil, errors.New("placement outcome unknown; no additional launch attempted")
		}
	}

	return nil, errors.New("no response received from nodes")
}

func (a *Agent) StopRequest(req *pb.VmStopRequest) (*pb.Node, error) {
	if a.recovery != nil {
		var node *pb.Node
		handled, err := a.recovery.stop(req.GetId(), func(backing string) error {
			var err error
			if backing == "" {
				node, err = a.stopOriginal(req)
			} else {
				_, err = a.ctrRepo.DeleteContainer(a.ctrRepo.GetContext(context.Background()), backing)
				node = &pb.Node{Id: a.cfg.NodeName}
			}
			if err == nil {
				a.serviceProxy.forgetOwned(req.GetId())
			}
			return err
		})
		if handled {
			return node, err
		}
	}
	return a.stopOriginal(req)
}

func (a *Agent) stopOriginal(req *pb.VmStopRequest) (*pb.Node, error) {
	var remote []string
	if a.placement != nil {
		if !validLogID(req.Id) {
			return nil, errors.New("invalid workload ID")
		}
		ctx := a.ctrRepo.GetContext(context.Background())
		c, err := a.ctrRepo.GetContainer(ctx, req.Id)
		if err == nil {
			info, err := c.Info(ctx)
			if err != nil {
				return nil, err
			}
			if info.Runtime.Name != "hypercore.example" || info.Labels[SpawnRequestLabel] == "" {
				return nil, errors.New("task is not a Firecracker cluster placement")
			}
			if _, err := a.ctrRepo.DeleteContainer(ctx, req.Id); err != nil {
				return nil, err
			}
			return &pb.Node{Id: a.cfg.NodeName}, nil
		}
		if !errdefs.IsNotFound(err) {
			return nil, err
		}
		for _, member := range capable(a.serf.Members()) {
			if member.Name != a.cfg.NodeName {
				remote = append(remote, member.Name)
			}
		}
		if len(remote) == 0 {
			return nil, errors.New("workload not found")
		}
	}

	payload, err := wrapClusterMessage(pb.ClusterEvent_STOP, req)
	if err != nil {
		return nil, err
	}

	params := a.serf.DefaultQueryParams()
	// Give 90 seconds to the node to stop the VM
	params.Timeout = time.Second * 90
	params.FilterNodes = remote
	query, err := a.serf.Query(QueryName, payload, params)
	if err != nil {
		return nil, err
	}

	for response := range query.ResponseCh() {
		a.logger.Infof("Successful response from node: %s", response.From)

		var resp pb.ClusterMessage
		if err := proto.Unmarshal(response.Payload, &resp); err != nil {
			return nil, err
		}

		// ignore failures
		if resp.GetEvent() == pb.ClusterEvent_ERROR {
			continue
		}

		var wrappedResp pb.Node
		if resp.GetEvent() != pb.ClusterEvent_STOP || resp.GetWrappedMessage() == nil {
			return nil, errors.New("unexpected stop response")
		}
		if err := resp.GetWrappedMessage().UnmarshalTo(&wrappedResp); err != nil {
			return nil, err
		}

		return &wrappedResp, nil
	}

	return nil, errors.New("no success response received from nodes")
}

var memberLogClient = &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}

func (a *Agent) LogsRequest(id string) (*pb.VmLogsResponse, error) {
	return a.logsRequest(context.Background(), id)
}

func (a *Agent) logsRequest(ctx context.Context, id string) (*pb.VmLogsResponse, error) {
	if a.placement != nil {
		data, err := readWorkloadLog(workloadLogDir, id)
		if err != nil {
			return nil, err
		}
		return &pb.VmLogsResponse{Logs: string(data)}, nil
	}
	if !validLogID(id) {
		return nil, errLogID
	}
	var member string
	findWorkload := func(workloads []*pb.WorkloadState) bool {
		for _, workload := range workloads {
			if workload.GetId() == id {
				return true
			}
		}

		return false
	}

	a.lastStateMu.Lock()
	if findWorkload(a.lastStateSelf.GetWorkloads()) {
		member = a.lastStateSelf.GetNode().GetId()
	} else {
		for node, update := range a.lastStateUpdate {
			if findWorkload(update.update.GetWorkloads()) {
				member = node

				break
			}
		}
	}
	a.lastStateMu.Unlock()

	if member == "" {
		return nil, errors.New("workload does not exist")
	}

	serfMember := a.findMember(member)
	if serfMember == nil {
		return nil, errors.New("workload member unavailable")
	}

	url := fmt.Sprintf("http://%s/logs?id=%s", net.JoinHostPort(serfMember.Addr.String(), "8001"), id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, errLogUnavailable
	}
	resp, err := memberLogClient.Do(req)
	if err != nil {
		return nil, errLogUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errLogUnavailable
	}
	logs, err := boundedLog(resp.Body, maxLogEnvelope)
	if err != nil {
		return nil, err
	}

	return &pb.VmLogsResponse{Logs: string(logs)}, nil
}

// broadcast the workloads running on the node every 30 seconds
// so existing nodes can update their state and new nodes can
// sync up with the current state of the cluster
// also cleanup and re-spawn dead containers
//
//nolint:gocognit
func (a *Agent) monitorWorkloads() {
	ticker := time.NewTicker(WorkloadBroadcastPeriod)
	gcCounter := 0
	for range ticker.C {
		ctx := a.ctrRepo.GetContext(context.Background())

		// Run CNI garbage collection every 10 iterations (~5 minutes with 30s period)
		gcCounter++
		if gcCounter >= 10 {
			gcCounter = 0
			if cleaned, err := a.ctrRepo.GarbageCollectCNI(ctx); err != nil {
				a.logger.WithError(err).Warn("CNI garbage collection failed")
			} else if cleaned > 0 {
				a.logger.Infof("CNI garbage collection cleaned %d orphaned IP allocations", cleaned)
			}
		}

		tasks, err := a.ctrRepo.GetTasks(ctx)
		if err != nil {
			a.logger.WithError(err).Error("failed to get tasks")

			continue
		}

		resp := pb.NodeStateResponse{
			Node: &pb.Node{
				Id: a.serf.LocalMember().Name,
			},
		}

		// Update metrics from Serf stats before getting beacon metadata
		if a.beaconClient != nil {
			// Get queue depth from Serf stats
			stats := a.serf.Stats()
			var queueDepth uint32
			if queueDepthStr, ok := stats["event_queue_depth"]; ok {
				if qd, err := strconv.Atoi(queueDepthStr); err == nil {
					queueDepth = uint32(qd)
					a.logger.WithField("queue_depth", queueDepth).Debug("read queue depth from Serf stats")
				} else {
					a.logger.WithError(err).WithField("queue_depth_str", queueDepthStr).Debug("failed to parse queue depth")
				}
			} else {
				a.logger.Debug("queue_depth not found in Serf stats")
			}

			// Measure average latency to other cluster members
			latencyMs := a.measureClusterLatency()
			if latencyMs > 0 {
				a.logger.WithField("latency_ms", latencyMs).Debug("measured cluster latency")
			} else {
				a.logger.Debug("latency measurement returned 0 (no other members or measurement failed)")
			}

			// Calculate jitter (variance in latency measurements)
			jitterMs := a.calculateJitter()

			// Update beacon metrics with real measurements
			a.beaconClient.UpdateMetrics(latencyMs, jitterMs, 0.0, queueDepth)

			beaconMetadata := a.beaconClient.GetBeaconMetadata()
			resp.Beacon = beaconMetadata
			a.logger.WithFields(log.Fields{
				"beacon_node_id": beaconMetadata.BeaconNodeId,
				"latency_ms":     beaconMetadata.LatencyMs,
				"jitter_ms":      beaconMetadata.JitterMs,
				"queue_depth":    beaconMetadata.QueueDepth,
				"price_per_gb":   beaconMetadata.PricePerGb,
			}).Debug("added beacon metadata to state response")
		}

		for _, task := range tasks {
			a.logger.Infof("Got task %s, state: %s", task.GetID(), task.GetStatus())

			container, err := a.ctrRepo.GetContainer(ctx, task.GetID())
			if err != nil {
				a.logger.WithError(err).Errorf("failed to get container for task %s", task.GetID())

				continue
			}

			labels, err := container.Labels(ctx)
			if err != nil {
				a.logger.WithError(err).Errorf("failed to get labels for container %s: %s", task.GetID(), err)

				continue
			}

			var labelPayload pb.VmSpawnRequest
			if err := json.Unmarshal([]byte(labels[SpawnRequestLabel]), &labelPayload); err != nil {
				a.logger.Errorf("failed to unmarshal request from label: %s", err)

				continue
			}

			if task.GetStatus() == ctask.Status_STOPPED {
				if labels[recoveryOwnerLabel] != "" {
					continue
				}
				a.logger.Infof("task %s is stopped, deleting container and respawning", task.GetID())

				if _, err := a.ctrRepo.DeleteContainer(ctx, task.GetID()); err != nil {
					a.logger.Errorf("failed to stop task %s: %s", task.GetID(), err)
				}

				go func() {
					if _, err := a.handleSpawnRequest(&labelPayload); err != nil {
						a.logger.Errorf("failed to respawn container %s: %s", task.GetID(), err)
					}
				}()

				continue
			}

			ip, err := a.ctrRepo.GetContainerPrimaryIP(ctx, container.ID())
			if err != nil {
				a.logger.Errorf("failed to get IP for container %s: %s", container.ID(), err)

				continue
			}

			for hostPort, containerPort := range labelPayload.GetPorts() {
				addr := fmt.Sprintf("%s:%d", ip, containerPort)
				if err := a.serviceProxy.Register(hostPort, container.ID(), addr); err != nil {
					a.logger.Errorf("failed to register container %s addr %s with proxy: %s", container.ID(), addr, err)
				}
			}

			resp.Workloads = append(resp.Workloads, &pb.WorkloadState{Id: container.ID(), SourceRequest: &labelPayload, SwarmId: labelPayload.GroupId, Role: labelPayload.Role, Ip: ip})
		}

		a.lastStateMu.Lock()
		a.lastStateSelf = &resp
		a.lastStateMu.Unlock()

		// Check if state has actually changed
		currentHash := a.hashWorkloadState(&resp)
		a.stateMu.Lock()
		stateChanged := currentHash != a.lastStateHash
		if stateChanged {
			a.lastStateHash = currentHash
		}
		a.stateMu.Unlock()

		// Idle members still emit periodic heartbeats for ingress-owned workloads.
		if !stateChanged && time.Since(a.lastHeartbeat) < WorkloadBroadcastPeriod {
			a.logger.Debug("State unchanged, skipping broadcast")
			continue
		}

		a.logger.Infof("State changed, broadcasting %d workloads", len(resp.GetWorkloads()))

		// Check queue depth before broadcasting
		stats := a.serf.Stats()
		if queueDepthStr, ok := stats["event_queue_depth"]; ok {
			if queueDepth, err := strconv.Atoi(queueDepthStr); err == nil {
				// Update Prometheus metric
				a.serfQueueDepth.Set(float64(queueDepth))

				// Log queue depth for monitoring
				if queueDepth > 1000 {
					a.logger.Infof("Queue depth: %d (monitoring)", queueDepth)
				}

				// Critical state updates must always be broadcast for service registration
				// Only skip if queue depth is extremely high to prevent system overload
				if queueDepth > MaxQueueDepth*2 {
					a.logger.Warnf("Queue depth %d exceeds limit %d, skipping broadcast to prevent system overload", queueDepth, MaxQueueDepth*2)
					a.broadcastSkipped.Inc()
					continue
				}
			}
		}

		a.lastHeartbeat = time.Now()
		a.logger.Infof("Broadcasting state update with %d workloads", len(resp.GetWorkloads()))

		// Update workload count metric
		a.workloadCount.Set(float64(len(resp.GetWorkloads())))

		// Increment state changes counter
		if stateChanged {
			a.stateChanges.Inc()
		}

		// batch size of 10
		wire := proto.Clone(&resp).(*pb.NodeStateResponse)
		for _, work := range wire.GetWorkloads() {
			if request := work.GetSourceRequest(); request != nil {
				request.Env = nil
			}
		}
		parts := max(1, int(math.Ceil(float64(len(wire.GetWorkloads()))/10)))

		id := uuid.NewString()

		for part := range parts {
			partResp := pb.NodeStateResponse{
				Node:      wire.GetNode(),
				Workloads: wire.GetWorkloads()[(part * 10):min((part+1)*10, len(wire.GetWorkloads()))],
				Beacon:    resp.GetBeacon(), // Include beacon metadata in all parts
			}

			if parts == 1 {
				partResp.Node.Ip = id + "_complete"
			} else if (part + 1) == parts {
				partResp.Node.Ip = id + "_finish"
			} else if part == 0 {
				partResp.Node.Ip = id + "_begin"
			} else {
				partResp.Node.Ip = id + "_part"
			}

			marshaled, err := proto.Marshal(&partResp)
			if err != nil {
				a.logger.WithError(err).Error("failed to marshal")

				continue
			}

			if err := a.serf.UserEvent(StateBroadcastEvent, marshaled, true); err != nil {
				a.logger.WithError(err).Error("failed to broadcast workload state")
			} else {
				a.logger.Infof("Successfully broadcast state update part %d/%d", part+1, parts)
			}
		}
	}
}

func (a *Agent) monitorStateUpdates(_ bool) {
	ticker := time.NewTicker(WorkloadBroadcastPeriod)
	defer ticker.Stop()
	for now := range ticker.C {
		stale := 3 * WorkloadBroadcastPeriod
		a.lastStateMu.Lock()
		for node, update := range a.lastStateUpdate {
			if now.Sub(update.receivedAt) >= stale {
				delete(a.lastStateUpdate, node)
			}
		}
		a.lastStateMu.Unlock()
		if a.recovery != nil {
			if err := a.recovery.reconcile(now, stale); err != nil {
				a.logger.WithError(err).Warn("retrying ingress-owned placement")
			}
		}
	}
}

func (a *Agent) nodeStates() *pb.NodesStateResponse {
	a.lastStateMu.Lock()
	defer a.lastStateMu.Unlock()

	workloadStates := []*pb.NodeStateResponse{a.lastStateSelf}

	for _, update := range a.lastStateUpdate {
		workloadStates = append(workloadStates, update.update)
	}

	return &pb.NodesStateResponse{States: workloadStates}
}

func (a *Agent) findMember(name string) *serf.Member {
	for _, member := range a.serf.Members() {
		if member.Name == name {
			return &member
		}
	}

	return nil
}

// measureClusterLatency measures average latency to other cluster members
// Uses Serf's member RTT if available, otherwise falls back to TCP connection test
func (a *Agent) measureClusterLatency() float64 {
	members := a.serf.Members()
	if len(members) <= 1 {
		return 0.0 // No other members to measure
	}

	var totalLatency time.Duration
	var measuredCount int

	for _, member := range members {
		if member.Status != serf.StatusAlive || member.Name == a.serf.LocalMember().Name {
			continue
		}

		// Try to use Serf's internal RTT measurement if available
		// Serf tracks RTT for each member in its memberlist
		// For now, measure latency by attempting TCP connection to gRPC port
		// (more reliable than UDP port 7946)
		start := time.Now()
		// Try gRPC port (8000) instead of Serf port (7946 UDP)
		addr := fmt.Sprintf("%s:8000", member.Addr.String())
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			latency := time.Since(start)
			totalLatency += latency
			measuredCount++
			conn.Close()
			a.logger.WithFields(log.Fields{
				"member":     member.Name,
				"addr":       addr,
				"latency_ms": float64(latency.Nanoseconds()) / 1e6,
			}).Debug("measured latency to cluster member")
		} else {
			a.logger.WithFields(log.Fields{
				"member": member.Name,
				"addr":   addr,
				"error":  err,
			}).Debug("failed to measure latency to cluster member")
		}
	}

	if measuredCount == 0 {
		return 0.0
	}

	avgLatency := totalLatency / time.Duration(measuredCount)
	latencyMs := float64(avgLatency.Nanoseconds()) / 1e6 // Convert to milliseconds

	// Store in history for jitter calculation
	a.latencyHistoryMu.Lock()
	a.latencyHistory = append(a.latencyHistory, latencyMs)
	if len(a.latencyHistory) > 10 {
		a.latencyHistory = a.latencyHistory[1:] // Keep last 10
	}
	a.latencyHistoryMu.Unlock()

	return latencyMs
}

// calculateJitter calculates jitter (variance) from latency history
func (a *Agent) calculateJitter() float64 {
	a.latencyHistoryMu.Lock()
	defer a.latencyHistoryMu.Unlock()

	if len(a.latencyHistory) < 2 {
		return 0.0 // Need at least 2 measurements for variance
	}

	// Calculate mean
	var sum float64
	for _, l := range a.latencyHistory {
		sum += l
	}
	mean := sum / float64(len(a.latencyHistory))

	// Calculate variance (jitter)
	var variance float64
	for _, l := range a.latencyHistory {
		diff := l - mean
		variance += diff * diff
	}
	variance /= float64(len(a.latencyHistory))

	// Jitter is standard deviation (square root of variance)
	jitter := math.Sqrt(variance)
	return jitter
}

func (a *Agent) Join(addr string) error {
	_, err := a.serf.Join([]string{addr}, true)

	return err
}
