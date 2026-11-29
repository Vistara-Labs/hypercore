package cluster

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	pb "vistara-node/pkg/proto/cluster"
)

func checkedReceipt(raw []byte, event pb.ClusterEvent, out proto.Message) error {
	var message pb.ClusterMessage
	if err := proto.Unmarshal(raw, &message); err != nil {
		return err
	}
	if message.GetWrappedMessage() == nil {
		return errors.New("missing cluster receipt")
	}
	if message.GetEvent() == pb.ClusterEvent_ERROR {
		var rejected pb.ErrorResponse
		if err := message.WrappedMessage.UnmarshalTo(&rejected); err != nil {
			return err
		}
		return fmt.Errorf("cluster operation failed: %s", rejected.Error)
	}
	if message.GetEvent() != event {
		return errors.New("unexpected cluster receipt type")
	}
	return message.WrappedMessage.UnmarshalTo(out)
}

// Dispatch to exactly one policy-selected node. A missing response cannot
// distinguish a failed launch from a running guest whose receipt was lost.
func placeFirecracker(node, self string, local func() ([]byte, error), remote func(string) ([]byte, error)) (*pb.VmSpawnResponse, error) {
	var raw []byte
	var err error
	if node == self {
		raw, err = local()
	} else {
		raw, err = remote(node)
	}
	if err != nil {
		return nil, err
	}
	var vm pb.VmSpawnResponse
	if err := checkedReceipt(raw, pb.ClusterEvent_SPAWN, &vm); err != nil {
		return nil, err
	}
	u, err := uuid.Parse(vm.Id)
	if err != nil || u.String() != vm.Id || vm.Url == "" {
		return nil, errors.New("invalid Firecracker placement receipt")
	}
	return &vm, nil
}
func (a *Agent) remoteFirecracker(node string, payload []byte) ([]byte, error) {
	params := a.serf.DefaultQueryParams()
	params.FilterNodes = []string{node}
	params.Timeout = 90 * time.Second
	query, err := a.serf.Query(QueryName, payload, params)
	if err != nil {
		return nil, fmt.Errorf("Firecracker placement outcome unknown on %s: %w", node, err)
	}
	defer query.Close()
	r, ok := <-query.ResponseCh()
	if !ok {
		return nil, fmt.Errorf("Firecracker placement outcome unknown on %s; no additional launch attempted", node)
	}
	if r.From != node {
		return nil, errors.New("unexpected Firecracker placement responder")
	}
	return r.Payload, nil
}
