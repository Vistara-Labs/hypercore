package warmpool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// slowBackend models issue #25: teardowns are slow, and some fail the first
// time they are attempted (a guest that never acknowledges graceful stop).
type slowBackend struct {
	mu       sync.Mutex
	next     int
	delay    time.Duration
	failOnce map[string]bool
	stopped  map[string]bool
	attempts map[string]int
	active   int32
	peak     int32
	canceled int32
}

func newSlowBackend(delay time.Duration) *slowBackend {
	return &slowBackend{delay: delay, failOnce: map[string]bool{}, stopped: map[string]bool{}, attempts: map[string]int{}}
}

func (b *slowBackend) Start(context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.next++
	return fmt.Sprint("guest-", b.next), nil
}

func (b *slowBackend) Stop(ctx context.Context, id string) error {
	n := atomic.AddInt32(&b.active, 1)
	defer atomic.AddInt32(&b.active, -1)
	for {
		p := atomic.LoadInt32(&b.peak)
		if n <= p || atomic.CompareAndSwapInt32(&b.peak, p, n) {
			break
		}
	}
	select {
	case <-time.After(b.delay):
	case <-ctx.Done():
		atomic.AddInt32(&b.canceled, 1)
		return ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.attempts[id]++
	if b.failOnce[id] && b.attempts[id] == 1 {
		return context.DeadlineExceeded
	}
	b.stopped[id] = true
	return nil
}

func (b *slowBackend) stoppedCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.stopped)
}

// 100 leases released at once while some teardowns fail must not end the
// supervisor; failed guests are retried until every one is destroyed.
func TestMassReleaseWithFailingStopsKeepsSupervisorRunning(t *testing.T) {
	b := newSlowBackend(50 * time.Millisecond)
	p, err := New(b, "pool-test", MaxCapacity, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	p.stopRetry = 10 * time.Millisecond
	for i := 0; i < MaxCapacity; i++ {
		if err := p.fill(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	leases, err := p.AcquireGroup(MaxCapacity)
	if err != nil {
		t.Fatal(err)
	}
	for i, l := range leases {
		if i%7 == 0 {
			b.failOnce[l.ID] = true
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ran := make(chan error, 1)
	go func() { ran <- p.Run(ctx) }()
	var wg sync.WaitGroup
	for _, l := range leases {
		wg.Add(1)
		go func(token string) {
			defer wg.Done()
			if err := p.Release(token); err != nil {
				t.Error(err)
			}
		}(l.Token)
	}
	wg.Wait()
	deadline := time.After(10 * time.Second)
	for b.stoppedCount() < MaxCapacity {
		select {
		case err := <-ran:
			t.Fatalf("supervisor exited during mass release with %d/%d guests stopped: %v", b.stoppedCount(), MaxCapacity, err)
		case <-deadline:
			t.Fatalf("only %d/%d released guests destroyed: %+v", b.stoppedCount(), MaxCapacity, p.Status())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if s := p.Status(); s.StopFailures == 0 || !strings.Contains(s.LastStopError, "deadline") {
		t.Fatalf("stop failures not reported: %+v", s)
	}
	if peak := atomic.LoadInt32(&b.peak); peak > StopParallel || peak < 2 {
		t.Fatalf("teardown parallelism %d, want 2..%d", peak, StopParallel)
	}
	cancel()
	if err := <-ran; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// Shutdown must not cancel a teardown that is already running.
func TestRunWaitsForInFlightStopsOnShutdown(t *testing.T) {
	b := newSlowBackend(200 * time.Millisecond)
	p, _ := New(b, "pool-test", 1, time.Hour)
	if err := p.fill(context.Background()); err != nil {
		t.Fatal(err)
	}
	l, _ := p.Acquire()
	ctx, cancel := context.WithCancel(context.Background())
	ran := make(chan error, 1)
	go func() { ran <- p.Run(ctx) }()
	_ = p.Release(l.Token)
	for atomic.LoadInt32(&b.active) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-ran
	if atomic.LoadInt32(&b.canceled) != 0 || b.stoppedCount() != 1 {
		t.Fatalf("in-flight stop was cut short: canceled=%d stopped=%d", atomic.LoadInt32(&b.canceled), b.stoppedCount())
	}
}

// Retiring 100 slow guests must run in parallel, continue past failures and
// name every failure, instead of aborting on the first one.
func TestStopAllOneHundredSlowGuestsIsBoundedAndKeepsGoing(t *testing.T) {
	b := newSlowBackend(200 * time.Millisecond)
	ids := make([]string, MaxCapacity)
	for i := range ids {
		ids[i] = fmt.Sprint("guest-", i)
		if i%10 == 3 {
			b.failOnce[ids[i]] = true
		}
	}
	start := time.Now()
	err := StopAll(context.Background(), b, ids, StopParallel)
	elapsed := time.Since(start)
	// Serially this is 100 x 200ms = 20s; with 32 workers it is 4 rounds.
	if elapsed > 3*time.Second {
		t.Fatalf("stopping 100 guests took %s", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "10 of 100") {
		t.Fatalf("failures not reported: %v", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.attempts) != MaxCapacity || len(b.stopped) != MaxCapacity-10 {
		t.Fatalf("attempted %d, stopped %d of %d", len(b.attempts), len(b.stopped), MaxCapacity)
	}
	if b.peak > StopParallel {
		t.Fatalf("parallelism %d exceeds %d", b.peak, StopParallel)
	}
}
