package shim

import (
	"context"
	"sync"
	"testing"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v2"
	"github.com/containerd/containerd/api/types/task"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// This fixture models the guest agent's response after Create has finished.
type createdTask struct{ taskAPI.TaskService }

func (createdTask) State(_ context.Context, req *taskAPI.StateRequest) (*taskAPI.StateResponse, error) {
	return &taskAPI.StateResponse{ID: req.GetID(), Status: task.Status_CREATED}, nil
}

func TestStatePublication(t *testing.T) {
	shim := &HyperShim{}
	ctx := context.Background()
	req := &taskAPI.StateRequest{ID: "test-task"}
	if _, err := shim.State(ctx, req); status.Code(err) != codes.NotFound {
		t.Fatalf("before publication: got %v, want not found", err)
	}
	shim.vmState.Store(&HypervisorState{agentClient: createdTask{}})
	got, err := shim.State(ctx, req)
	if err != nil || got.GetStatus() != task.Status_CREATED || got.GetID() != req.GetID() {
		t.Fatalf("after publication: state=%v err=%v", got, err)
	}
}

func TestReadersDuringPublication(t *testing.T) {
	for trial := 0; trial < 20; trial++ {
		shim := &HyperShim{}
		var readers sync.WaitGroup
		begin := make(chan struct{})
		for i := 0; i < 4; i++ {
			readers.Add(1)
			go func() {
				defer readers.Done()
				<-begin
				got, err := shim.State(context.Background(), &taskAPI.StateRequest{ID: "test-task"})
				if err != nil {
					if status.Code(err) != codes.NotFound {
						t.Errorf("unexpected startup result: %v", err)
					}
					return
				}
				if got.GetStatus() != task.Status_CREATED || got.GetID() != "test-task" {
					t.Errorf("incomplete state: %v", got)
				}
			}()
		}
		close(begin)
		shim.vmState.Store(&HypervisorState{agentClient: createdTask{}})
		readers.Wait()
	}
}
