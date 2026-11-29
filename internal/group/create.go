// Package group starts bounded groups and rolls back acknowledged placements on failure.
package group

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const MaxSize = 5

func Create[T any](ctx context.Context, count int, start func(context.Context, int) (T, error), stop func(context.Context, T) error) ([]T, error) {
	if count < 1 || count > MaxSize {
		return nil, fmt.Errorf("group count must be 1 through %d", MaxSize)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	members := make([]T, count)
	failures := make([]error, count)
	var work sync.WaitGroup
	for i := range members {
		work.Add(1)
		go func() {
			defer work.Done()
			members[i], failures[i] = start(ctx, i)
		}()
	}
	work.Wait()

	cause := errors.Join(ctx.Err(), errors.Join(failures...))
	if cause == nil {
		return members, nil
	}

	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
	defer cancel()
	cleanupErrors := make([]error, count)
	for i, failure := range failures {
		if failure != nil {
			continue
		}
		work.Add(1)
		go func() {
			defer work.Done()
			cleanupErrors[i] = stop(cleanup, members[i])
		}()
	}
	work.Wait()
	return nil, errors.Join(cause, errors.Join(cleanupErrors...))
}
