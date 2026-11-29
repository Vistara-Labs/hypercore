package cluster

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/containerd/containerd/errdefs"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	pb "vistara-node/pkg/proto/cluster"
)

const recoveryOwnerLabel = "hypercore.private.recovery-owner"

func (a *Agent) rememberPlacement(request *pb.VmSpawnRequest, r *pb.VmSpawnResponse, node string) (*pb.VmSpawnResponse, error) {
	if a.recovery == nil || node == a.cfg.NodeName {
		return r, nil
	}
	original := r.GetId()
	u, err := uuid.Parse(original)
	if err != nil || u.String() != original {
		return nil, errors.New("invalid remote workload UUID")
	}
	member := a.findMember(node)
	if member == nil {
		return nil, errors.New("placement member unavailable")
	}
	spec := proto.Clone(request).(*pb.VmSpawnRequest)
	// Keep request, nonce and chosen containerd ID local to the ingress.
	backing, owner := uuid.NewString(), uuid.NewString()
	ensure := func() (string, error) {
		ctx := a.ctrRepo.GetContext(context.Background())
		c, err := a.ctrRepo.GetContainer(ctx, backing)
		if err == nil {
			labels, e := c.Labels(ctx)
			if e != nil {
				return "", e
			}
			if labels[recoveryOwnerLabel] != owner {
				return "", errors.New("replacement ownership mismatch")
			}
			task, e := c.Task(ctx, nil)
			if e != nil {
				return "", e
			}
			status, e := task.Status(ctx)
			if e != nil {
				return "", e
			}
			if status.Status != "running" {
				return "", errors.New("replacement task is not running")
			}
			return backing, nil
		}
		if !errdefs.IsNotFound(err) {
			return "", err
		}
		raw, err := a.spawnBacking(spec, backing, owner)
		if err != nil {
			return "", err
		}
		var message pb.ClusterMessage
		if err := proto.Unmarshal(raw, &message); err != nil {
			return "", err
		}
		if message.GetEvent() != pb.ClusterEvent_SPAWN {
			return "", errors.New("replacement create unsuccessful")
		}
		var result pb.VmSpawnResponse
		if err := message.GetWrappedMessage().UnmarshalTo(&result); err != nil {
			return "", err
		}
		if result.GetId() != backing {
			return "", errors.New("unexpected replacement identity")
		}
		return backing, nil
	}
	publish := func(id string) error {
		ports := map[uint32]string{}
		if len(spec.GetPorts()) > 0 {
			ip, err := a.ctrRepo.GetContainerPrimaryIP(a.ctrRepo.GetContext(context.Background()), id)
			if err != nil {
				return err
			}
			if net.ParseIP(ip) == nil {
				return errors.New("invalid local workload IP")
			}
			for host, guest := range spec.GetPorts() {
				ports[host] = net.JoinHostPort(ip, strconv.Itoa(int(guest)))
			}
		}
		return a.serviceProxy.publishOwned(original, ports)
	}
	remotePorts := map[uint32]string{}
	for host := range spec.GetPorts() {
		remotePorts[host] = net.JoinHostPort(member.Addr.String(), strconv.Itoa(int(host)))
	}
	tlsName := ""
	if a.serviceProxy.tlsConfig != nil {
		tlsName = original + "." + a.baseURL
		if host, _, err := net.SplitHostPort(tlsName); err == nil {
			tlsName = host
		}
	}
	if err := a.recovery.admit(original, node, time.Now(), ensure, publish, func() error { return a.serviceProxy.publishRoute(original, remotePorts, tlsName) }); err != nil {
		return nil, fmt.Errorf("created remote workload %s on %s but ingress registration failed: %w", original, node, err)
	}
	r.Url = original + "." + a.baseURL
	return r, nil
}
