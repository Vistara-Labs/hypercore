package api

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"vistara-node/internal/warmpool"
	pb "vistara-node/pkg/api/runtimepb"
)

type fakeLeaser struct {
	mu       sync.Mutex
	ready    int
	released []string
	bad      bool
}

func (f *fakeLeaser) AcquireGroup(_ context.Context, n int) ([]warmpool.Lease, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ready < n {
		return nil, errors.New("warm acquire-group: no prestarted guest ready")
	}
	f.ready -= n
	out := make([]warmpool.Lease, n)
	for i := range out {
		id := uuid.NewString()
		if f.bad {
			id = "not-a-uuid"
		}
		out[i] = warmpool.Lease{ID: id, Token: "tok-" + id}
	}
	return out, nil
}

func (f *fakeLeaser) Release(_ context.Context, t string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, t)
	return nil
}

type innerStub struct{ creates, execs, deletes int }

func (s *innerStub) Create(context.Context, string) (string, error) {
	s.creates++
	return "11111111-1111-1111-1111-111111111111", nil
}
func (s *innerStub) List(context.Context) ([]string, error) {
	return []string{"11111111-1111-1111-1111-111111111111"}, nil
}
func (s *innerStub) Exec(context.Context, string, []string, []byte) (*pb.CommandResult, error) {
	s.execs++
	return &pb.CommandResult{}, nil
}
func (s *innerStub) Delete(context.Context, string) error { s.deletes++; return nil }

func TestWarmBackendLeasesOnlyItsPool(t *testing.T) {
	ctx := context.Background()
	inner, leaser := &innerStub{}, &fakeLeaser{ready: 20}
	leasedExecs := 0
	w := &WarmBackend{Inner: inner, Pool: "warm", Leaser: leaser,
		Exec_: func(context.Context, string, []string, []byte) (*pb.CommandResult, error) {
			leasedExecs++
			return &pb.CommandResult{Stdout: []byte("ok")}, nil
		}}
	svc := &Service{Backend: w, RestorePool: "swarm", WarmPool: "warm"}

	var wg sync.WaitGroup
	ids := make([]string, 20)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			vm, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "warm"})
			if err != nil {
				t.Errorf("create %d: %v", i, err)
				return
			}
			ids[i] = vm.Id
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			t.Fatalf("guest %s leased twice", id)
		}
		seen[id] = true
	}
	if inner.creates != 0 {
		t.Fatalf("warm creates reached the restore backend %d times", inner.creates)
	}
	if _, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "warm"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("empty pool: got %v, want ResourceExhausted", err)
	}
	if _, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "swarm"}); err != nil || inner.creates != 1 {
		t.Fatalf("restore create should use the inner backend: %v", err)
	}
	if _, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "other"}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("unknown pool: got %v", err)
	}
	list, _ := w.List(ctx)
	if len(list) != 21 {
		t.Fatalf("list has %d guests, want 21", len(list))
	}
	if _, err := svc.Exec(ctx, &pb.Command{Id: ids[0], Argv: []string{"true"}}); err != nil || leasedExecs != 1 || inner.execs != 0 {
		t.Fatalf("leased exec routing: err=%v leased=%d inner=%d", err, leasedExecs, inner.execs)
	}
	if _, err := svc.Delete(ctx, &pb.VM{Id: ids[0]}); err != nil || len(leaser.released) != 1 || inner.deletes != 0 {
		t.Fatalf("delete should release the lease: err=%v released=%v", err, leaser.released)
	}
	if _, err := svc.Exec(ctx, &pb.Command{Id: ids[0], Argv: []string{"true"}}); err != nil || inner.execs != 1 {
		t.Fatalf("released guest must no longer route to the warm namespace")
	}
	w.ReleaseAll(ctx)
	if len(leaser.released) != 20 {
		t.Fatalf("shutdown released %d leases, want 20", len(leaser.released))
	}
}

func TestWarmBackendRejectsInvalidLease(t *testing.T) {
	leaser := &fakeLeaser{ready: 1, bad: true}
	w := &WarmBackend{Inner: &innerStub{}, Pool: "warm", Leaser: leaser}
	if _, err := w.Create(context.Background(), "warm"); status.Code(err) != codes.Internal {
		t.Fatalf("got %v", err)
	}
	if len(leaser.released) != 1 {
		t.Fatal(fmt.Sprint("invalid lease must be handed back, released:", leaser.released))
	}
}

// With --warm-pool set, a create that names no pool leases a warm guest
// instead of cold-booting (#36). It never falls back to a cold boot when the
// pool is empty, and a named restore pool still reaches the inner backend.
func TestPlainCreateLeasesFromWarmPool(t *testing.T) {
	ctx := context.Background()
	inner, leaser := &innerStub{}, &fakeLeaser{ready: 2}
	w := &WarmBackend{Inner: inner, Pool: "warm", Leaser: leaser,
		Exec_: func(context.Context, string, []string, []byte) (*pb.CommandResult, error) {
			return &pb.CommandResult{}, nil
		}}
	svc := &Service{Backend: w, RestorePool: "swarm", WarmPool: "warm"}
	vm, err := svc.Create(ctx, &pb.CreateRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if _, leased := w.token(vm.Id); !leased || inner.creates != 0 || leaser.ready != 1 {
		t.Fatalf("plain create did not lease: leased=%v inner=%d ready=%d", leased, inner.creates, leaser.ready)
	}
	group, err := svc.CreateGroup(ctx, &pb.GroupRequest{Count: 1})
	if err != nil || len(group.Ids) != 1 || inner.creates != 0 {
		t.Fatalf("plain group create did not lease: %v %v inner=%d", group, err, inner.creates)
	}
	if _, err := svc.Create(ctx, &pb.CreateRequest{}); status.Code(err) != codes.ResourceExhausted || inner.creates != 0 {
		t.Fatalf("empty warm pool: got %v, inner=%d; want ResourceExhausted and no cold boot", err, inner.creates)
	}
	if _, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "swarm"}); err != nil || inner.creates != 1 {
		t.Fatalf("named restore pool must still use the inner backend: %v", err)
	}
}

// Without --warm-pool nothing changes: a plain create cold-boots.
func TestPlainCreateWithoutWarmPoolColdBoots(t *testing.T) {
	inner := &innerStub{}
	svc := &Service{Backend: inner}
	if _, err := svc.Create(context.Background(), &pb.CreateRequest{}); err != nil || inner.creates != 1 {
		t.Fatalf("got %v, creates %d", err, inner.creates)
	}
}
