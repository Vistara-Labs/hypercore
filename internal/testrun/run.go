package testrun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrStaleBundle means a leased guest does not hold the baked revision.
var ErrStaleBundle = errors.New("guest image does not hold this bundle; restart the pool with the baked hac")

// Runner runs a plan with one leased guest per shard.
type Runner struct {
	Guests       Guests
	Pool         string
	Manifest     *Manifest
	Shards       []Shard
	Script       ScriptOptions
	ShardTimeout time.Duration // per attempt
	Retries      int           // extra attempts for a shard that did not complete
	Progress     *Progress
}

// Progress is updated live while a run is in flight.
type Progress struct {
	Passed, Failed, Skipped atomic.Int64
	Running, Done           atomic.Int64
}

// Run executes every shard and merges the results. It never drops a shard:
// each one ends passed, failed (tests failed) or red (did not complete).
func (r *Runner) Run(ctx context.Context) *Result {
	if r.Progress == nil {
		r.Progress = &Progress{}
	}
	outcomes := make([]ShardOutcome, len(r.Shards))
	parsers := make([]*ShardParser, len(r.Shards))
	var wg sync.WaitGroup
	for i := range r.Shards {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outcomes[i], parsers[i] = r.shard(ctx, i)
			r.Progress.Done.Add(1)
		}(i)
	}
	wg.Wait()
	return Merge(r.Manifest, outcomes, parsers)
}

func (r *Runner) shard(ctx context.Context, i int) (ShardOutcome, *ShardParser) {
	out := ShardOutcome{Index: i}
	script, err := Script(r.Manifest, r.Shards[i], r.Script)
	if err != nil {
		out.State, out.Reason = "red", err.Error()
		return out, nil
	}
	var p *ShardParser
	for attempt := 0; attempt <= r.Retries; attempt++ {
		out.Attempts = attempt + 1
		start := time.Now()
		var reason string
		p, reason = r.attempt(ctx, i, script)
		out.Wall = time.Since(start).Seconds()
		if reason == "" {
			out.Units = p.Units
			out.State = "passed"
			for _, t := range p.Tests {
				if t.Status == Fail {
					out.State = "failed"
					break
				}
			}
			for _, u := range p.Units {
				if u.Panicked {
					out.State = "failed"
				}
			}
			return out, p
		}
		out.Reason = reason
		if ctx.Err() != nil || strings.Contains(reason, ErrStaleBundle.Error()) {
			break
		}
	}
	out.State = "red"
	return out, nil
}

// attempt runs the shard once on a fresh guest. Its live counts are rolled
// back when the attempt does not complete, so a retry starts from zero.
func (r *Runner) attempt(ctx context.Context, i int, script string) (*ShardParser, string) {
	p := NewShardParser(r.Manifest, i, r.Shards[i])
	var pass, fail, skip int64
	p.OnTest = func(t TestResult) {
		switch t.Status {
		case Pass:
			pass++
			r.Progress.Passed.Add(1)
		case Fail:
			fail++
			r.Progress.Failed.Add(1)
		case Skip:
			skip++
			r.Progress.Skipped.Add(1)
		}
	}
	rollback := func() {
		r.Progress.Passed.Add(-pass)
		r.Progress.Failed.Add(-fail)
		r.Progress.Skipped.Add(-skip)
	}
	id, err := r.Guests.Create(ctx, r.Pool)
	if err != nil {
		return p, "lease: " + err.Error()
	}
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = r.Guests.Delete(dctx, id)
	}()
	r.Progress.Running.Add(1)
	defer r.Progress.Running.Add(-1)
	actx := ctx
	if r.ShardTimeout > 0 {
		var cancel context.CancelFunc
		actx, cancel = context.WithTimeout(ctx, r.ShardTimeout)
		defer cancel()
	}
	sha, code, err := r.Guests.Exec(actx, id, []string{"cat", GuestRoot + "/SHA"})
	if err != nil {
		return p, "check bundle: " + err.Error()
	}
	if code != 0 || strings.TrimSpace(string(sha)) != r.Manifest.SHA {
		return p, ErrStaleBundle.Error()
	}
	code, err = r.Guests.ExecStream(actx, id, []string{"/bin/sh", "-c", script}, func(line string) { p.Line(line, time.Now()) })
	if err != nil {
		rollback()
		if errors.Is(actx.Err(), context.DeadlineExceeded) {
			return p, fmt.Sprintf("timed out after %s", r.ShardTimeout)
		}
		return p, "exec: " + err.Error()
	}
	if code != 0 {
		rollback()
		return p, fmt.Sprintf("shard script exited %d", code)
	}
	if reason := p.Crash(); reason != "" {
		rollback()
		return p, reason
	}
	return p, ""
}
