package warmpool

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

type testBackend struct {
	mu      sync.Mutex
	next    int
	stopped []string
}

func (b *testBackend) Start(context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	return fmt.Sprint("guest-", b.next), nil
}
func (b *testBackend) Stop(_ context.Context, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = append(b.stopped, id)
	return nil
}

func TestCapacityAllowsOneHundredAndRejectsMore(t *testing.T) {
	if _, err := New(new(testBackend), "pool-test", MaxCapacity, time.Minute); err != nil {
		t.Fatalf("100-guest pool rejected: %v", err)
	}
	if _, err := New(new(testBackend), "pool-test", MaxCapacity+1, time.Minute); err == nil {
		t.Fatal("pool above the supported capacity was accepted")
	}
}

func TestConcurrentCheckoutsNeverReuseAGuest(t *testing.T) {
	b := new(testBackend)
	p, err := New(b, "pool-test", 2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := p.fill(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if b.next != 2 {
		t.Fatalf("prepared %d guests", b.next)
	}
	replies := make(chan Lease, 15)
	var wg sync.WaitGroup
	for i := 0; i < cap(replies); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, err := p.Acquire()
			if err == nil {
				replies <- l
			} else if !errors.Is(err, ErrEmpty) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	close(replies)
	seen := make(map[string]bool)
	for l := range replies {
		if seen[l.ID] || l.Token == "" || l.Namespace != "pool-test" {
			t.Fatal("invalid or repeated checkout")
		}
		seen[l.ID] = true
		if err := p.Release(l.Token); err != nil {
			t.Fatal(err)
		}
		if err := p.Release(l.Token); err == nil {
			t.Fatal("lease accepted twice")
		}
	}
	if len(seen) != 2 {
		t.Fatalf("checked out %d", len(seen))
	}
	if err := p.fill(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.next != 2 {
		t.Fatal("stopping guests did not count toward capacity")
	}
	if err := p.reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(b.stopped) != 2 {
		t.Fatalf("destroyed %d guests", len(b.stopped))
	}
	if err := p.fill(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, err := p.Acquire()
	if err != nil || seen[l.ID] {
		t.Fatal("refill reused tenant guest")
	}
}

func TestExpiredLeaseIsDestroyed(t *testing.T) {
	b := new(testBackend)
	p, err := New(b, "pool-test", 1, time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.fill(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, err := p.Acquire()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.reap(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(b.stopped) != 1 || b.stopped[0] != l.ID {
		t.Fatalf("expired guest survived: %v", b.stopped)
	}
	if _, err := p.Acquire(); !errors.Is(err, ErrEmpty) {
		t.Fatalf("expired guest was offered again: %v", err)
	}
}

func TestWorkerCancellation(t *testing.T) {
	p, err := New(new(testBackend), "pool-test", 1, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

type flakyStart struct {
	testBackend
	failures int
	reason   error
}

func (b *flakyStart) Start(ctx context.Context) (string, error) {
	if b.failures > 0 {
		b.failures--
		return "never-issue", b.reason
	}
	return b.testBackend.Start(ctx)
}

func TestRetryOnlyRetiredFailuresAndBoundBackoff(t *testing.T) {
	ctx := context.Background()
	b := &flakyStart{failures: 1, reason: ErrRefillReconciled}
	p, _ := New(b, "test", 1, time.Hour)
	if err := p.fill(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Acquire(); !errors.Is(err, ErrEmpty) {
		t.Fatal("failed slot issued")
	}
	if err := p.fill(ctx); err != nil || p.Status().Ready != 0 || p.Status().RefillFailures != 1 ||
		p.Status().LastRefillError != ErrRefillReconciled.Error() {
		t.Fatalf("backoff or counter incorrect: %+v %v", p.Status(), err)
	}
	p.nextRefill = time.Time{}
	if err := p.fill(ctx); err != nil {
		t.Fatal(err)
	}
	l, err := p.Acquire()
	if err != nil || l.ID != "guest-1" || p.Status().RefillFailures != 1 {
		t.Fatalf("fresh refill missing: %+v %v", l, err)
	}
	for _, tc := range []struct {
		attempts int
		reason   error
	}{{4, ErrRefillReconciled}, {1, errors.New("unreconciled")}} {
		b := &flakyStart{failures: tc.attempts, reason: tc.reason}
		p, _ := New(b, "test", 1, time.Hour)
		for i := 1; i <= tc.attempts; i++ {
			p.nextRefill = time.Time{}
			err := p.fill(ctx)
			if (err != nil) != (i == tc.attempts) {
				t.Fatalf("retry %d error %v", i, err)
			}
		}
		if p.Status().Ready != 0 || p.Status().RefillFailures != uint64(tc.attempts) {
			t.Fatal(p.Status())
		}
	}
}

func TestAcquireGroupIsAllOrNothing(t *testing.T) {
	b := new(testBackend)
	p, err := New(b, "pool-test", 5, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := p.fill(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.AcquireGroup(5); !errors.Is(err, ErrEmpty) {
		t.Fatalf("short pool returned %v", err)
	}
	if s := p.Status(); s.Ready != 4 || s.Leased != 0 {
		t.Fatalf("failed group checkout changed inventory: %+v", s)
	}
	if err := p.fill(context.Background()); err != nil {
		t.Fatal(err)
	}
	leases, err := p.AcquireGroup(5)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	tokens := map[string]bool{}
	for _, l := range leases {
		if seen[l.ID] || tokens[l.Token] || l.Namespace != "pool-test" {
			t.Fatalf("group reused a guest or lease: %+v", leases)
		}
		seen[l.ID], tokens[l.Token] = true, true
	}
	if s := p.Status(); s.Ready != 0 || s.Leased != 5 {
		t.Fatalf("group checkout inventory: %+v", s)
	}
	if _, err := p.AcquireGroup(1); !errors.Is(err, ErrEmpty) {
		t.Fatal("checked-out guests were reissued")
	}
	for _, bad := range []int{0, -1, 6} {
		if _, err := p.AcquireGroup(bad); err == nil || errors.Is(err, ErrEmpty) {
			t.Fatalf("invalid size %d accepted", bad)
		}
	}
}
