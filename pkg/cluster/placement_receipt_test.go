package cluster

import (
	"errors"
	"github.com/google/uuid"
	"testing"
	pb "vistara-node/pkg/proto/cluster"
)

func TestFirecrackerDirectPlacement(t *testing.T) {
	id := uuid.NewString()
	raw, _ := wrapClusterMessage(pb.ClusterEvent_SPAWN, &pb.VmSpawnResponse{Id: id, Url: id + ".test"})
	local, remote := 0, 0
	run := func() ([]byte, error) { local++; return raw, nil }
	send := func(string) ([]byte, error) { remote++; return nil, errors.New("unknown outcome") }
	for i := 0; i < 5; i++ {
		vm, err := placeFirecracker("self", "self", run, send)
		if err != nil || vm.Id != id {
			t.Fatal(vm, err)
		}
	}
	if local != 5 || remote != 0 {
		t.Fatalf("local=%d remote=%d", local, remote)
	}
	if _, err := placeFirecracker("peer", "self", run, send); err == nil || remote != 1 || local != 5 {
		t.Fatal("ambiguous remote retried")
	}
	rejected, _ := wrapClusterErrorMessage("capacity")
	malformed, _ := wrapClusterMessage(pb.ClusterEvent_STOP, &pb.Node{Id: "self"})
	missing, _ := wrapClusterMessage(pb.ClusterEvent_SPAWN, &pb.VmSpawnResponse{})
	for _, data := range [][]byte{nil, rejected, malformed, missing} {
		if _, err := placeFirecracker("self", "self", func() ([]byte, error) { return data, nil }, send); err == nil {
			t.Fatal("accepted invalid receipt")
		}
	}
}
