package api

import (
	"context"
	"io"
	"log"
	"sort"
	"sync"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"vistara-node/internal/warmpool"
	pb "vistara-node/pkg/api/runtimepb"
)

// Leaser checks guests out of a `hypercore warm serve` supervisor.
type Leaser interface {
	AcquireGroup(ctx context.Context, count int) ([]warmpool.Lease, error)
	Release(ctx context.Context, token string) error
}

// LeasedExec runs a command in a leased warm guest. The lease, not a runtime
// label, proves the API owns that guest.
type LeasedExec func(ctx context.Context, id string, args []string, input []byte) (*pb.CommandResult, error)

// LeasedExecStream is LeasedExec with stdout streamed to w.
type LeasedExecStream func(ctx context.Context, id string, args []string, w io.Writer) (uint32, []byte, error)

// WarmBackend serves creates for one warm pool by leasing an already restored,
// already running guest, so a create costs a checkout instead of a restore.
// A create that names no pool leases from this one too (#36), so the simplest
// call is the fast one; an empty pool is reported, never silently replaced by
// a cold boot. A create naming another pool goes to Inner. Deleting a leased guest releases the lease;
// the supervisor then destroys the guest and never reissues it.
type WarmBackend struct {
	Inner  Backend
	Pool   string
	Leaser Leaser
	Exec_  LeasedExec
	// ExecStream_ streams a leased guest's stdout; nil disables streaming for leased guests.
	ExecStream_ LeasedExecStream

	mu     sync.Mutex
	leases map[string]string // guest ID -> lease token
}

func (w *WarmBackend) token(id string) (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	t, ok := w.leases[id]
	return t, ok
}

func (w *WarmBackend) Create(ctx context.Context, pool string) (string, error) {
	if pool == "" {
		pool = w.Pool
	}
	if pool != w.Pool {
		return w.Inner.Create(ctx, pool)
	}
	leases, err := w.Leaser.AcquireGroup(ctx, 1)
	if err != nil {
		log.Printf("warm checkout failed: %v", err)
		return "", status.Error(codes.ResourceExhausted, "warm pool has no ready guest")
	}
	l := leases[0]
	if u, err := uuid.Parse(l.ID); err != nil || u.String() != l.ID || l.Token == "" {
		_ = w.Leaser.Release(context.WithoutCancel(ctx), l.Token)
		return "", status.Error(codes.Internal, "warm pool returned an invalid lease")
	}
	w.mu.Lock()
	if w.leases == nil {
		w.leases = map[string]string{}
	}
	w.leases[l.ID] = l.Token
	w.mu.Unlock()
	return l.ID, nil
}

func (w *WarmBackend) List(ctx context.Context) ([]string, error) {
	ids, err := w.Inner.List(ctx)
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	for id := range w.leases {
		ids = append(ids, id)
	}
	w.mu.Unlock()
	sort.Strings(ids)
	return ids, nil
}

func (w *WarmBackend) Exec(ctx context.Context, id string, args []string, input []byte) (*pb.CommandResult, error) {
	if _, ok := w.token(id); ok {
		return w.Exec_(ctx, id, args, input)
	}
	return w.Inner.Exec(ctx, id, args, input)
}

func (w *WarmBackend) ExecStream(ctx context.Context, id string, args []string, out io.Writer) (uint32, []byte, error) {
	if _, ok := w.token(id); ok {
		if w.ExecStream_ == nil {
			return 0, nil, status.Error(codes.Unimplemented, "streaming exec is not supported for warm guests")
		}
		return w.ExecStream_(ctx, id, args, out)
	}
	if sb, ok := w.Inner.(StreamBackend); ok {
		return sb.ExecStream(ctx, id, args, out)
	}
	return 0, nil, status.Error(codes.Unimplemented, "streaming exec is not supported by this backend")
}

func (w *WarmBackend) Delete(ctx context.Context, id string) error {
	t, ok := w.token(id)
	if !ok {
		return w.Inner.Delete(ctx, id)
	}
	if err := w.Leaser.Release(ctx, t); err != nil {
		log.Printf("warm release %s failed: %v", id, err)
		return status.Error(codes.Internal, "warm release failed; inspect the local API log")
	}
	w.mu.Lock()
	delete(w.leases, id)
	w.mu.Unlock()
	return nil
}

// ReleaseAll hands back every outstanding lease, for API shutdown.
func (w *WarmBackend) ReleaseAll(ctx context.Context) {
	w.mu.Lock()
	ids := make([]string, 0, len(w.leases))
	for id := range w.leases {
		ids = append(ids, id)
	}
	w.mu.Unlock()
	for _, id := range ids {
		if err := w.Delete(ctx, id); err != nil {
			log.Printf("warm release on shutdown %s: %v", id, err)
		}
	}
}
