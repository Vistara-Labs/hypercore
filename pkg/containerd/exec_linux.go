package containerd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	ctr "github.com/containerd/containerd"
	"github.com/containerd/containerd/cio"
	"github.com/containerd/containerd/errdefs"
	"github.com/google/uuid"

	"vistara-node/pkg/defaults"
)

// ExecGuest runs an independent process in an already-authorized container.
// ctx must include its containerd namespace. No primary-task FIFOs are opened.
func ExecGuest(ctx context.Context, container ctr.Container, args []string, stdin io.Reader, stdout, stderr io.Writer) (_ uint32, retErr error) {
	task, err := container.Task(ctx, nil)
	if err != nil {
		return 0, err
	}
	spec, err := container.Spec(ctx)
	if err != nil {
		return 0, err
	}
	if spec.Process == nil {
		return 0, errors.New("guest is missing its OCI process specification")
	}
	process := *spec.Process
	process.Args = args
	process.Terminal = false
	streams := cio.NewCreator(cio.WithFIFODir(defaults.StateRootDir+"/fifo"), cio.WithStreams(stdin, stdout, stderr))
	proc, err := task.Exec(ctx, uuid.NewString(), &process, streams)
	if err != nil {
		return 0, err
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		var opts []ctr.ProcessDeleteOpts
		if retErr != nil {
			proc.IO().Cancel()
			opts = append(opts, ctr.WithProcessKill)
		}
		if _, err := proc.Delete(cleanup, opts...); err != nil && !errdefs.IsNotFound(err) {
			retErr = errors.Join(retErr, fmt.Errorf("remove guest exec: %w", err))
		}
	}()
	exited, err := proc.Wait(ctx)
	if err != nil {
		return 0, err
	}
	if err := proc.Start(ctx); err != nil {
		return 0, err
	}
	var result ctr.ExitStatus
	select {
	case result = <-exited:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	code, _, err := result.Result()
	if err != nil {
		return 0, err
	}
	drained := make(chan struct{})
	go func() { proc.IO().Wait(); close(drained) }()
	select {
	case <-drained:
		return code, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}
