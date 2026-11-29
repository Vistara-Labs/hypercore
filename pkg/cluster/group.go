package cluster

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/containerd/typeurl/v2"
	"github.com/distribution/reference"
	"github.com/google/uuid"
	"github.com/hashicorp/serf/serf"
	"vistara-node/internal/group"
	"vistara-node/internal/warmpool"
	repository "vistara-node/pkg/containerd"
	"vistara-node/pkg/defaults"
	"vistara-node/pkg/models"
	pb "vistara-node/pkg/proto/cluster"
)

const firecrackerCapability = "hypercore-firecracker-v1"

type PlacementConfig struct {
	VCPUCapacity uint32
	Image        string
	Template     models.MicroVMSpec
	Token        string
	Ports        map[uint32]uint32
	// Warm, when set, serves group requests from this node's prestarted,
	// networkless guest pool instead of cold-booting networked members.
	Warm WarmGroupSource
}

// WarmGroupSource is the local warm-pool supervisor's checkout interface.
type WarmGroupSource interface {
	AcquireGroup(context.Context, int) ([]warmpool.Lease, error)
	Release(context.Context, string) error
}

// warmGroups remembers lease tokens so only this agent can release members.
type warmGroup struct {
	leases  []warmpool.Lease
	members []peer
}

type warmGroups struct {
	mu     sync.Mutex
	groups map[string]warmGroup
}

func (g *warmGroups) put(id string, group warmGroup) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.groups == nil {
		g.groups = map[string]warmGroup{}
	}
	g.groups[id] = group
}

func (g *warmGroups) get(id string) (warmGroup, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	group, ok := g.groups[id]
	return group, ok
}

func (g *warmGroups) take(id string) (warmGroup, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	group, ok := g.groups[id]
	delete(g.groups, id)
	return group, ok
}

func (cfg *PlacementConfig) Validate() error {
	ref, err := reference.ParseNormalizedNamed(cfg.Image)
	if err != nil {
		return err
	}
	if _, ok := ref.(reference.Digested); !ok {
		return errors.New("pin the cluster image by digest")
	}
	if cfg.Template.Provider != "firecracker" || cfg.Template.VCPU < 1 || cfg.Template.MemoryInMb < 1 || cfg.Template.Kernel == "" || cfg.Template.RootfsPath == "" || cfg.Template.HostNetDev == "" || cfg.Token == "" {
		return errors.New("incomplete Firecracker placement template")
	}
	typeurl.Register(&models.MicroVMSpec{}, "models.MicroVMSpec")
	return nil
}
func (cfg *PlacementConfig) configure(req *pb.VmSpawnRequest, opts *repository.CreateContainerOpts) error {
	switch req.Runtime {
	case "", "runc":
		if cfg != nil {
			return errors.New("private Firecracker node accepts only its configured runtime")
		}
		return nil
	case "firecracker":
	default:
		return errors.New("unsupported cluster workload runtime")
	}
	if cfg == nil {
		return errors.New("Firecracker placement is disabled")
	}
	if req.ImageRef != cfg.Image || req.Cores != uint32(cfg.Template.VCPU) || req.Memory != uint32(cfg.Template.MemoryInMb) || len(req.Env) != 0 {
		return errors.New("request does not match the trusted Firecracker template")
	}
	for port, target := range req.Ports {
		if target == 0 || cfg.Ports[port] != target {
			return errors.New("port is outside the operator template")
		}
	}
	spec := cfg.Template
	opts.CioCreator = guestIO(workloadLogDir, defaults.StateRootDir+"/fifo")
	opts.RecordGuestIP = true
	opts.Runtime.Name = "hypercore.example"
	opts.Runtime.Options = &spec
	opts.Snapshotter = "devmapper"
	opts.Limits = nil
	return nil
}
func capable(members []serf.Member) []serf.Member {
	eligible := make([]serf.Member, 0, len(members))
	for _, m := range members {
		if m.Status == serf.StatusAlive && m.Tags[firecrackerCapability] == "1" {
			eligible = append(eligible, m)
		}
	}
	return eligible
}

// Group request fields are operator template inputs only.
type groupRequest struct {
	Count int      `json:"count"`
	Roles []string `json:"roles,omitempty"`
}
type peer struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	URL  string `json:"url"`
	// Namespace is set for warm members, which run in the pool's namespace.
	Namespace string `json:"namespace,omitempty"`
}
type placedGroup struct {
	GroupID string `json:"group_id"`
	Members []peer `json:"members"`
}

func (a *Agent) placeGroup(ctx context.Context, r groupRequest) (*placedGroup, error) {
	if r.Count < 1 || r.Count > group.MaxSize || len(r.Roles) != 0 && len(r.Roles) != r.Count {
		return nil, errors.New("expected 1 through 5 roles matching count")
	}
	for _, role := range r.Roles {
		if role == "" || len(role) > 48 || strings.Trim(role, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") != "" {
			return nil, errors.New("invalid role")
		}
	}
	cfg := a.placement
	id := uuid.NewString()
	if cfg.Warm != nil {
		return a.placeWarmGroup(ctx, id, r)
	}
	members, err := group.Create(ctx, r.Count, func(ctx context.Context, i int) (peer, error) {
		if err := ctx.Err(); err != nil {
			return peer{}, err
		}
		role := roleAt(r, i)
		vm, err := a.SpawnRequest(&pb.VmSpawnRequest{Runtime: "firecracker", ImageRef: cfg.Image, Cores: uint32(cfg.Template.VCPU), Memory: uint32(cfg.Template.MemoryInMb), Ports: cfg.Ports, GroupId: id, Role: role})
		if err != nil {
			return peer{}, err
		}
		return peer{ID: vm.Id, Role: role, URL: vm.Url}, nil
	}, func(_ context.Context, p peer) error {
		_, err := a.StopRequest(&pb.VmStopRequest{Id: p.ID})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &placedGroup{GroupID: id, Members: members}, nil
}
func roleAt(r groupRequest, i int) string {
	if len(r.Roles) > 0 {
		return r.Roles[i]
	}
	return "worker"
}

// placeWarmGroup leases every member in one atomic checkout. The guests were
// already booted and verified with a fresh exec challenge by the supervisor.
func (a *Agent) placeWarmGroup(ctx context.Context, id string, r groupRequest) (*placedGroup, error) {
	leases, err := a.placement.Warm.AcquireGroup(ctx, r.Count)
	if err != nil {
		return nil, fmt.Errorf("warm group checkout: %w", err)
	}
	members := make([]peer, len(leases))
	for i, l := range leases {
		members[i] = peer{ID: l.ID, Role: roleAt(r, i), Namespace: l.Namespace}
	}
	a.warm.put(id, warmGroup{leases: leases, members: members})
	return &placedGroup{GroupID: id, Members: members}, nil
}

func (a *Agent) releaseGroup(ctx context.Context, id string) (bool, error) {
	if a.placement.Warm != nil {
		g, ok := a.warm.take(id)
		if !ok {
			return false, nil
		}
		var errs []error
		for _, l := range g.leases {
			errs = append(errs, a.placement.Warm.Release(ctx, l.Token))
		}
		return true, errors.Join(errs...)
	}
	members := peers(a.nodeStates(), id, a.baseURL)
	var errs []error
	for _, m := range members {
		_, err := a.StopRequest(&pb.VmStopRequest{Id: m.ID})
		errs = append(errs, err)
	}
	return len(members) > 0, errors.Join(errs...)
}

func peers(states *pb.NodesStateResponse, groupID, baseURL string) []peer {
	result := []peer{}
	seen := map[string]bool{}
	for _, s := range states.GetStates() {
		for _, w := range s.GetWorkloads() {
			if w.GetSwarmId() == groupID && !seen[w.GetId()] {
				seen[w.GetId()] = true
				result = append(result, peer{ID: w.Id, Role: w.Role, URL: w.Id + "." + baseURL})
			}
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}
func (a *Agent) registerGroups(mux *http.ServeMux) {
	if a.placement == nil {
		return
	}
	mux.HandleFunc("POST /groups", func(w http.ResponseWriter, r *http.Request) {
		var in groupRequest
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&in) != nil || decoder.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "invalid group request", 400)
			return
		}
		out, err := a.placeGroup(r.Context(), in)
		if err != nil {
			a.logger.WithError(err).Warn("group placement failed")
			http.Error(w, "group placement failed", 409)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /groups/{group}/peers", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("group")
		if _, err := uuid.Parse(id); err != nil {
			http.Error(w, "invalid group", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if g, ok := a.warm.get(id); ok {
			_ = json.NewEncoder(w).Encode(g.members)
			return
		}
		_ = json.NewEncoder(w).Encode(peers(a.nodeStates(), id, a.baseURL))
	})
	mux.HandleFunc("DELETE /groups/{group}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("group")
		if _, err := uuid.Parse(id); err != nil {
			http.Error(w, "invalid group", 400)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		found, err := a.releaseGroup(ctx, id)
		if !found {
			http.Error(w, "unknown group", 404)
			return
		}
		if err != nil {
			a.logger.WithError(err).Warn("group release failed")
			http.Error(w, "group release failed", 500)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
}
func localAddress(addr string) bool {
	h, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(h)
	return err == nil && ip != nil && ip.IsLoopback()
}
func (cfg *PlacementConfig) CheckBindings(addrs ...string) error {
	for _, a := range addrs {
		if !localAddress(a) {
			return fmt.Errorf("group control requires explicit loopback bindings")
		}
	}
	return nil
}
func (cfg *PlacementConfig) allowed(bearer string) bool {
	return subtle.ConstantTimeCompare([]byte("Bearer "+cfg.Token), []byte(bearer)) == 1
}
