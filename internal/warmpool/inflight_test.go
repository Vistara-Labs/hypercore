package warmpool

import (
	"context"
	"sync"
	"testing"
	"time"
)

// inflightBackend models a refill that is half done when the supervisor
// stops: its VMM is already running, but the guest only becomes visible to
// the pool (and so to teardown) once Start returns its ID. A Start that gives
// up on cancellation leaves that VMM behind, as a killed `snapshot prepare` or
// `spawn` did on a real host (#25).
type inflightBackend struct {
	mu      sync.Mutex
	vmms    map[string]bool // running VMMs
	started chan struct{}
	finish  chan struct{}
}

func (b *inflightBackend) Start(ctx context.Context) (string, error) {
	b.mu.Lock()
	b.vmms["guest-1"] = true
	b.mu.Unlock()
	close(b.started)
	select {
	case <-b.finish:
		return "guest-1", nil
	case <-ctx.Done():
		return "", ctx.Err() // the VMM keeps running, unknown to the pool
	}
}

func (b *inflightBackend) Stop(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.vmms, id)
	return nil
}

func TestStopDuringInflightRefillLeavesNoOrphanVMM(t *testing.T) {
	b := &inflightBackend{vmms: map[string]bool{}, started: make(chan struct{}), finish: make(chan struct{})}
	p, err := New(b, "pool-test", 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	<-b.started
	cancel() // the supervisor is told to stop while the refill is in flight
	returned := false
	select {
	case <-done:
		returned = true
		t.Log("Run returned before the in-flight refill finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(b.finish) // the refill completes on its own bound
	if !returned {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after the refill finished")
		}
	}
	// What a supervisor's cleanup does after Run: stop every guest it knows.
	if err := StopAll(context.Background(), b, p.Guests(), StopParallel); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.vmms) != 0 {
		t.Fatalf("orphaned VMMs after stop: %v", b.vmms)
	}
}
