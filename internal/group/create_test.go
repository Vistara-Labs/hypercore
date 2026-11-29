package group

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestConcurrentGroupKeepsRequestOrder(t *testing.T) {
	arrived := make(chan int, MaxSize)
	proceed := make(chan struct{})
	go func() {
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		defer close(proceed)
		for range MaxSize {
			select {
			case <-arrived:
			case <-timer.C:
				t.Error("group launches did not overlap")
				return
			}
		}
	}()
	got, err := Create(context.Background(), MaxSize, func(_ context.Context, i int) (int, error) {
		arrived <- i
		<-proceed
		return i, nil
	}, func(context.Context, int) error { return errors.New("unexpected rollback") })
	if err != nil || !slices.Equal(got, []int{0, 1, 2, 3, 4}) {
		t.Fatalf("ordered group = %v, %v", got, err)
	}
}

func TestGroupRollsBackEvenAfterCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startError := errors.New("placement failed")
	stopError := errors.New("cleanup failed")
	var mu sync.Mutex
	var removed []int
	got, err := Create(ctx, MaxSize, func(_ context.Context, i int) (int, error) {
		if i == 2 {
			cancel()
			return 0, startError
		}
		return i, nil
	}, func(ctx context.Context, id int) error {
		if ctx.Err() != nil {
			t.Error("cleanup inherited the canceled caller context")
		}
		mu.Lock()
		removed = append(removed, id)
		mu.Unlock()
		if id == 0 {
			return stopError
		}
		return nil
	})
	slices.Sort(removed)
	if got != nil || !errors.Is(err, startError) || !errors.Is(err, stopError) ||
		!errors.Is(err, context.Canceled) || !slices.Equal(removed, []int{0, 1, 3, 4}) {
		t.Fatalf("group=%v removed=%v err=%v", got, removed, err)
	}
}
