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
	"vistara-node/pkg/network"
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

func (s *innerStub) Create(context.Context, CreateOptions) (string, error) {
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
	if _, err := w.Create(context.Background(), CreateOptions{Pool: "warm"}); status.Code(err) != codes.Internal {
		t.Fatalf("got %v", err)
	}
	if len(leaser.released) != 1 {
		t.Fatal(fmt.Sprint("invalid lease must be handed back, released:", leaser.released))
	}
}

type egressInner struct {
	innerStub
	got []CreateOptions
}

func (s *egressInner) Create(_ context.Context, req CreateOptions) (string, error) {
	s.got = append(s.got, req)
	return "11111111-1111-1111-1111-111111111111", nil
}

func TestCreateEgressIsParsedAndForwarded(t *testing.T) {
	ctx := context.Background()
	inner := &egressInner{}
	svc := &Service{Backend: inner, RestorePool: "swarm"}
	if _, err := svc.Create(ctx, &pb.CreateRequest{Egress: []string{"203.0.113.10:443", "203.0.113.10:443", "198.51.100.0/24:80"}}); err != nil {
		t.Fatal(err)
	}
	if len(inner.got) != 1 || len(inner.got[0].Egress) != 2 || inner.got[0].Egress[0].String() != "198.51.100.0/24:80" {
		t.Fatalf("forwarded %+v", inner.got)
	}
	for _, bad := range []string{"169.254.169.254:80", "127.0.0.1:8002", "example.com:443", "10.0.0.0/4:443"} {
		if _, err := svc.Create(ctx, &pb.CreateRequest{Egress: []string{bad}}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: got %v, want InvalidArgument", bad, err)
		}
	}
	if _, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "swarm", Egress: []string{"203.0.113.10:443"}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("restored guest with egress: got %v", err)
	}
	if len(inner.got) != 1 {
		t.Fatalf("rejected requests reached the backend: %+v", inner.got)
	}
}

func TestWarmEgressAppliedBeforeHandOut(t *testing.T) {
	ctx := context.Background()
	leaser := &fakeLeaser{ready: 3}
	var applied []string
	fail := false
	w := &WarmBackend{Inner: &innerStub{}, Pool: "warm", Leaser: leaser,
		Exec_: func(context.Context, string, []string, []byte) (*pb.CommandResult, error) {
			return &pb.CommandResult{}, nil
		},
		Egress_: func(_ context.Context, id string, allow []network.EgressRule) error {
			if fail {
				return errors.New("guest has no network")
			}
			applied = append(applied, fmt.Sprintf("%s %v", id, allow))
			return nil
		}}
	svc := &Service{Backend: w, WarmPool: "warm"}
	vm, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "warm", Egress: []string{"203.0.113.10:443"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != 1 || applied[0] != vm.Id+" [203.0.113.10/32:443]" {
		t.Fatalf("applied %v", applied)
	}
	// No egress requested: nothing applied.
	if _, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "warm"}); err != nil || len(applied) != 1 {
		t.Fatalf("%v %v", err, applied)
	}
	// A failed apply releases the lease and hands out nothing.
	fail = true
	if _, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "warm", Egress: []string{"203.0.113.10:443"}}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("got %v", err)
	}
	if len(leaser.released) != 1 {
		t.Fatalf("lease not released: %v", leaser.released)
	}
	ids, _ := w.List(ctx)
	if len(ids) != 3 { // inner's one guest plus the two handed out
		t.Fatalf("failed guest still listed: %v", ids)
	}
	// A warm backend that cannot apply egress refuses before leasing.
	w.Egress_ = nil
	leaser.ready = 1
	if _, err := svc.Create(ctx, &pb.CreateRequest{RestorePool: "warm", Egress: []string{"203.0.113.10:443"}}); status.Code(err) != codes.FailedPrecondition || leaser.ready != 1 {
		t.Fatalf("got %v, ready %d", err, leaser.ready)
	}
}
