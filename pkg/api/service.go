// Package api provides the single-node Firecracker workload API.
package api

import (
	"context"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
	"vistara-node/internal/group"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	pb "vistara-node/pkg/api/runtimepb"
	"vistara-node/pkg/network"
)

const maxBytes = 1 << 20

// Backend runs every guest command through the owning microVM task.
// CreateOptions describes the guest a client asked for.
type CreateOptions struct {
	Pool string
	// Egress is the guest's own IPv4 TCP allowlist on top of the host one.
	// Cloud metadata, loopback and host addresses stay unreachable.
	Egress []network.EgressRule
}

type Backend interface {
	Create(context.Context, CreateOptions) (string, error)
	List(context.Context) ([]string, error)
	Exec(context.Context, string, []string, []byte) (*pb.CommandResult, error)
	Delete(context.Context, string) error
}

type Service struct {
	pb.UnimplementedRuntimeServer
	Backend     Backend
	RestorePool string
	WarmPool    string // served by a WarmBackend; empty disables
}

func (s *Service) Create(ctx context.Context, req *pb.CreateRequest) (*pb.VM, error) {
	pool := req.GetRestorePool()
	if pool != "" && pool != s.RestorePool && (s.WarmPool == "" || pool != s.WarmPool) {
		return nil, status.Error(codes.PermissionDenied, "restore pool is not available")
	}
	egress, err := network.ParseEgressList(req.GetEgress())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(egress) > 0 && pool != "" && pool == s.RestorePool {
		return nil, status.Error(codes.FailedPrecondition, "restored guests have no network; egress needs a cold or boot-cold guest")
	}
	id, err := s.Backend.Create(ctx, CreateOptions{Pool: pool, Egress: egress})
	if err != nil {
		return nil, err
	}
	return &pb.VM{Id: id}, nil
}

func (s *Service) CreateGroup(ctx context.Context, req *pb.GroupRequest) (*pb.VMList, error) {
	if req.GetCount() < 1 || req.GetCount() > group.MaxSize {
		return nil, status.Error(codes.InvalidArgument, "count must be 1 through 5")
	}
	ids, err := group.Create(ctx, int(req.Count), func(ctx context.Context, _ int) (string, error) {
		vm, err := s.Create(ctx, &pb.CreateRequest{RestorePool: req.RestorePool, Egress: req.Egress})
		if err != nil {
			return "", err
		}
		return vm.Id, nil
	}, s.Backend.Delete)
	if err != nil {
		return nil, err
	}
	return &pb.VMList{Ids: ids}, nil
}

func (s *Service) List(ctx context.Context, _ *pb.Empty) (*pb.VMList, error) {
	ids, err := s.Backend.List(ctx)
	if err != nil {
		return nil, err
	}
	return &pb.VMList{Ids: ids}, nil
}

func checkID(id string) error {
	u, err := uuid.Parse(id)
	if err != nil || u.String() != id {
		return status.Error(codes.InvalidArgument, "invalid VM ID")
	}
	return nil
}

func (s *Service) Delete(ctx context.Context, req *pb.VM) (*pb.Empty, error) {
	if err := checkID(req.Id); err != nil {
		return nil, err
	}
	if err := s.Backend.Delete(ctx, req.Id); err != nil {
		return nil, err
	}
	return &pb.Empty{}, nil
}

func checkCommand(req *pb.Command) error {
	if err := checkID(req.Id); err != nil {
		return err
	}
	if len(req.Argv) == 0 || len(req.Argv) > 256 || req.Argv[0] == "" {
		return status.Error(codes.InvalidArgument, "provide a nonempty command vector")
	}
	size := 0
	for _, arg := range req.Argv {
		size += len(arg) + 1
		if strings.IndexByte(arg, 0) >= 0 || size > 128*1024 {
			return status.Error(codes.InvalidArgument, "invalid command argument or size")
		}
	}
	return nil
}

func (s *Service) Exec(ctx context.Context, req *pb.Command) (*pb.CommandResult, error) {
	if err := checkCommand(req); err != nil {
		return nil, err
	}
	return s.Backend.Exec(ctx, req.Id, req.Argv, nil)
}

// StreamBackend is implemented by backends that can hand a command's stdout
// to the caller while the command still runs.
type StreamBackend interface {
	ExecStream(ctx context.Context, id string, args []string, stdout io.Writer) (code uint32, stderr []byte, err error)
}

// ExecStream runs a command like Exec but writes its stdout to w as the guest
// produces it. Stdout is capped at maxStreamBytes; stderr is returned whole.
func (s *Service) ExecStream(ctx context.Context, req *pb.Command, w io.Writer) (uint32, []byte, error) {
	if err := checkCommand(req); err != nil {
		return 0, nil, err
	}
	sb, ok := s.Backend.(StreamBackend)
	if !ok {
		return 0, nil, status.Error(codes.Unimplemented, "streaming exec is not supported by this backend")
	}
	return sb.ExecStream(ctx, req.Id, req.Argv, &cappedWriter{w: w, left: maxStreamBytes})
}

const maxStreamBytes = 16 << 20

// cappedWriter fails the command's output once it passes the cap instead of
// buffering or silently truncating it.
type cappedWriter struct {
	w    io.Writer
	left int
}

func (c *cappedWriter) Write(p []byte) (int, error) {
	if len(p) > c.left {
		return 0, status.Error(codes.ResourceExhausted, "guest output exceeds the streaming cap")
	}
	c.left -= len(p)
	return c.w.Write(p)
}

func fileArgs(id, name string) error {
	if err := checkID(id); err != nil {
		return err
	}
	if !path.IsAbs(name) || path.Clean(name) != name || name == "/" || len(name) > 4096 || strings.IndexByte(name, 0) >= 0 {
		return status.Error(codes.InvalidArgument, "provide a clean absolute guest file path")
	}
	return nil
}

func (s *Service) ReadFile(ctx context.Context, req *pb.FilePath) (*pb.FileData, error) {
	if err := fileArgs(req.Id, req.Path); err != nil {
		return nil, err
	}
	out, err := s.Backend.Exec(ctx, req.Id, []string{"/bin/sh", "-c", `[ -f "$1" ] || exit 2; exec cat -- "$1"`, "read-file", req.Path}, nil)
	if err != nil {
		return nil, err
	}
	if out.ExitCode == 2 {
		return nil, status.Error(codes.NotFound, "guest file missing or not regular")
	}
	if out.ExitCode != 0 {
		return nil, status.Error(codes.FailedPrecondition, "guest file read failed")
	}
	return &pb.FileData{Data: out.Stdout}, nil
}

func (s *Service) WriteFile(ctx context.Context, req *pb.FileWrite) (*pb.Empty, error) {
	if err := fileArgs(req.Id, req.Path); err != nil {
		return nil, err
	}
	if len(req.Data) > maxBytes {
		return nil, status.Error(codes.ResourceExhausted, "file exceeds 1 MiB")
	}
	// Stage the data in the same guest directory. A mismatched byte count or a
	// failed rename leaves the previous file intact, including on short input.
	const write = `set -eu; tmp=$(mktemp "${1}.XXXXXX"); trap 'rm -f -- "$tmp"' EXIT; head -c "$2" >"$tmp"; [ "$(wc -c <"$tmp")" -eq "$2" ]; mv -fT -- "$tmp" "$1"`
	out, err := s.Backend.Exec(ctx, req.Id, []string{"/bin/sh", "-c", write, "write-file", req.Path, strconv.Itoa(len(req.Data))}, req.Data)
	if err != nil {
		return nil, err
	}
	if out.ExitCode != 0 {
		return nil, status.Error(codes.FailedPrecondition, "guest file write failed")
	}
	return &pb.Empty{}, nil
}

func publicError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return status.FromContextError(err).Err()
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	return status.Error(codes.Internal, "runtime operation failed")
}
