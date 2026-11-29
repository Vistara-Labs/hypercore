package cluster

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hashicorp/serf/serf"
	repository "vistara-node/pkg/containerd"
	"vistara-node/pkg/models"
	pb "vistara-node/pkg/proto/cluster"
)

func TestExplicitFirecrackerPlacement(t *testing.T) {
	cfg := &PlacementConfig{Image: "fixture", Template: models.MicroVMSpec{Provider: "firecracker", Kernel: "/kernel", RootfsPath: "/root", HostNetDev: "eth0", VCPU: 1, MemoryInMb: 256}}
	req := &pb.VmSpawnRequest{ImageRef: "fixture", Runtime: "firecracker", Cores: 1, Memory: 256}
	var opts repository.CreateContainerOpts
	if err := cfg.configure(req, &opts); err != nil {
		t.Fatal(err)
	}
	if !opts.RecordGuestIP || opts.Snapshotter != "devmapper" || opts.Runtime.Name != "hypercore.example" || opts.Runtime.Options.(*models.MicroVMSpec).Kernel != "/kernel" {
		t.Fatal("wrong runtime")
	}
	for _, r := range []*pb.VmSpawnRequest{{Runtime: "unknown"}, {Runtime: "runc"}, {Runtime: "firecracker", ImageRef: "other"}, {Runtime: "firecracker", ImageRef: "fixture", Cores: 1, Memory: 256, Env: []string{"test"}}, {Runtime: "firecracker", ImageRef: "fixture", Cores: 1, Memory: 256, Ports: map[uint32]uint32{8080: 8080}}} {
		if cfg.configure(r, &opts) == nil {
			t.Fatal("unauthorized template accepted")
		}
	}
}
func TestEligibleNodesAndPrivatePeers(t *testing.T) {
	nodes := capable([]serf.Member{{Name: "capable", Status: serf.StatusAlive, Tags: map[string]string{firecrackerCapability: "1"}}, {Name: "legacy", Status: serf.StatusAlive}, {Name: "failed", Status: serf.StatusFailed, Tags: map[string]string{firecrackerCapability: "1"}}})
	if len(nodes) != 1 || nodes[0].Name != "capable" {
		t.Fatal("wrong candidate")
	}
	states := &pb.NodesStateResponse{States: []*pb.NodeStateResponse{{Workloads: []*pb.WorkloadState{{Id: "vm", SwarmId: "test", Role: "worker", SourceRequest: &pb.VmSpawnRequest{Env: []string{"fixture-private-value"}}}, {Id: "other", SwarmId: "foreign"}}}}}
	out, err := json.Marshal(peers(states, "test", "cluster.test"))
	if err != nil || !strings.Contains(string(out), "vm.cluster.test") || strings.Contains(string(out), "private") || strings.Contains(string(out), "other") {
		t.Fatalf("unsafe peer projection %s", out)
	}
	if (&PlacementConfig{}).CheckBindings("0.0.0.0:8001") == nil {
		t.Fatal("public bind accepted")
	}
}
