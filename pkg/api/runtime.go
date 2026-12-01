package api

import (
	"bytes"
	"context"
	"io"
	"log"
	"sort"

	"github.com/containerd/containerd"
	"github.com/containerd/containerd/cio"
	"github.com/containerd/containerd/errdefs"
	"github.com/containerd/typeurl/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	pb "vistara-node/pkg/api/runtimepb"
	repository "vistara-node/pkg/containerd"
	"vistara-node/pkg/defaults"
	"vistara-node/pkg/models"
	"vistara-node/pkg/network"
)

const managedLabel = "dev.hypercore.runtime.managed"

type Runtime struct {
	repo     *repository.Repo
	image    string
	template models.MicroVMSpec
}

func NewRuntime(repo *repository.Repo, image string, template models.MicroVMSpec) *Runtime {
	typeurl.Register(&models.MicroVMSpec{}, "models.MicroVMSpec")
	return &Runtime{repo: repo, image: image, template: template}
}

func (r *Runtime) Create(ctx context.Context, req CreateOptions) (string, error) {
	spec := r.template
	spec.RestorePool = req.Pool
	opts := repository.CreateContainerOpts{ImageRef: r.image, Snapshotter: "devmapper", Labels: map[string]string{managedLabel: "1"}, Egress: req.Egress, CioCreator: cio.NewCreator(cio.WithFIFODir(defaults.StateRootDir+"/fifo"), cio.WithStreams(bytes.NewReader(nil), io.Discard, io.Discard))}
	opts.Runtime.Name = "hypercore.example"
	opts.Runtime.Options = &spec
	id, err := r.repo.CreateContainer(ctx, opts)
	if err != nil {
		// Preserve host diagnostics locally while exposing a generic API error.
		log.Printf("Firecracker create failed: %v", err)
		return "", status.Error(codes.Internal, "Firecracker create failed; inspect the local API log")
	}
	return id, nil
}

func (r *Runtime) managed(ctx context.Context, id string) (containerd.Container, error) {
	c, err := r.repo.GetContainer(ctx, id)
	if errdefs.IsNotFound(err) {
		return nil, status.Error(codes.NotFound, "VM not found")
	}
	if err != nil {
		return nil, err
	}
	info, err := c.Info(r.repo.GetContext(ctx))
	if err != nil {
		return nil, err
	}
	if info.Runtime.Name != "hypercore.example" || info.Labels[managedLabel] != "1" {
		return nil, status.Error(codes.NotFound, "VM not found")
	}
	return c, nil
}

func (r *Runtime) List(ctx context.Context) ([]string, error) {
	tasks, err := r.repo.GetTasks(ctx)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, t := range tasks {
		_, err := r.managed(ctx, t.ID)
		if status.Code(err) == codes.NotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		ids = append(ids, t.ID)
	}
	sort.Strings(ids)
	return ids, nil
}

func (r *Runtime) Delete(ctx context.Context, id string) error {
	if _, err := r.managed(ctx, id); err != nil {
		return err
	}
	_, err := r.repo.DeleteContainer(ctx, id)
	return err
}

type boundedOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > maxBytes-b.buf.Len() {
		p = p[:maxBytes-b.buf.Len()]
		b.overflow = true
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (r *Runtime) Exec(ctx context.Context, id string, args []string, input []byte) (*pb.CommandResult, error) {
	ctx = r.repo.GetContext(ctx)
	c, err := r.managed(ctx, id)
	if err != nil {
		return nil, err
	}
	return execIn(ctx, c, args, input)
}

// SetEgressLeased gives a guest this API holds a warm lease for its own egress allowlist.
func (r *Runtime) SetEgressLeased(ctx context.Context, id string, allow []network.EgressRule) error {
	return r.repo.SetGuestEgress(ctx, id, allow)
}

// ExecLeased runs a command in a guest this API holds a warm lease for. Warm
// guests carry no runtime label; WarmBackend only routes leased IDs here.
func (r *Runtime) ExecLeased(ctx context.Context, id string, args []string, input []byte) (*pb.CommandResult, error) {
	ctx = r.repo.GetContext(ctx)
	c, err := r.repo.GetContainer(ctx, id)
	if errdefs.IsNotFound(err) {
		return nil, status.Error(codes.NotFound, "VM not found")
	}
	if err != nil {
		return nil, err
	}
	return execIn(ctx, c, args, input)
}

// ExecStream runs a command in a managed guest and writes its stdout to w as it arrives.
func (r *Runtime) ExecStream(ctx context.Context, id string, args []string, w io.Writer) (uint32, []byte, error) {
	ctx = r.repo.GetContext(ctx)
	c, err := r.managed(ctx, id)
	if err != nil {
		return 0, nil, err
	}
	return execStreamIn(ctx, c, args, w)
}

// ExecLeasedStream is ExecStream for a guest this API holds a warm lease for.
func (r *Runtime) ExecLeasedStream(ctx context.Context, id string, args []string, w io.Writer) (uint32, []byte, error) {
	ctx = r.repo.GetContext(ctx)
	c, err := r.repo.GetContainer(ctx, id)
	if errdefs.IsNotFound(err) {
		return 0, nil, status.Error(codes.NotFound, "VM not found")
	}
	if err != nil {
		return 0, nil, err
	}
	return execStreamIn(ctx, c, args, w)
}

func execStreamIn(ctx context.Context, c containerd.Container, args []string, w io.Writer) (uint32, []byte, error) {
	stderr := &boundedOutput{}
	code, err := repository.ExecGuest(ctx, c, args, bytes.NewReader(nil), w, stderr)
	if err != nil {
		return 0, nil, err
	}
	if stderr.overflow {
		return 0, nil, status.Error(codes.ResourceExhausted, "guest stderr exceeds 1 MiB")
	}
	return code, stderr.buf.Bytes(), nil
}

func execIn(ctx context.Context, c containerd.Container, args []string, input []byte) (*pb.CommandResult, error) {
	stdout, stderr := &boundedOutput{}, &boundedOutput{}
	code, err := repository.ExecGuest(ctx, c, args, bytes.NewReader(input), stdout, stderr)
	if err != nil {
		return nil, err
	}
	if stdout.overflow || stderr.overflow {
		return nil, status.Error(codes.ResourceExhausted, "guest output exceeds 1 MiB")
	}
	return &pb.CommandResult{Stdout: stdout.buf.Bytes(), Stderr: stderr.buf.Bytes(), ExitCode: code}, nil
}
