package testrun

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// LiveLine renders the in-flight status.
func LiveLine(p *Progress, listed, shards int, elapsed time.Duration) string {
	running := p.Running.Load()
	line := fmt.Sprintf("%d/%d passed", p.Passed.Load(), listed)
	if f := p.Failed.Load(); f > 0 {
		line += fmt.Sprintf(" · %d failed", f)
	}
	return fmt.Sprintf("%s · %d shards running · %d/%d done · %.1f s", line, running, p.Done.Load(), shards, elapsed.Seconds())
}

// WriteSummary prints the human summary of a finished run.
func WriteSummary(w io.Writer, r *Result) {
	fmt.Fprintf(w, "%d passed, %d failed, %d skipped of %d listed top-level tests (subtests are not counted)\n",
		r.Passed, r.Failed, r.Skipped, r.Listed)
	if len(r.NotRun) > 0 {
		fmt.Fprintf(w, "%d listed tests reported no result:\n", len(r.NotRun))
		for _, n := range limit(r.NotRun, 20) {
			fmt.Fprintf(w, "  %s\n", n)
		}
	}
	if len(r.Extra) > 0 {
		fmt.Fprintf(w, "%d results for tests the listing did not name (counted):\n", len(r.Extra))
		for _, n := range limit(r.Extra, 20) {
			fmt.Fprintf(w, "  %s\n", n)
		}
	}
	for _, t := range r.Tests {
		if t.Status != Fail {
			continue
		}
		fmt.Fprintf(w, "\nFAIL %s %s (%.2fs, shard %d)\n", t.Package, t.Name, t.Seconds, t.Shard)
		if t.Output != "" {
			for _, l := range strings.Split(t.Output, "\n") {
				fmt.Fprintf(w, "    %s\n", l)
			}
		}
	}
	for _, p := range r.Problems {
		fmt.Fprintf(w, "\nPROBLEM %s\n", p)
	}
	slow := append([]ShardOutcome(nil), r.Shards...)
	sort.SliceStable(slow, func(i, j int) bool { return slow[i].Wall > slow[j].Wall })
	fmt.Fprintf(w, "\nslowest shards:")
	for _, s := range limit(slow, 3) {
		fmt.Fprintf(w, " #%d %.1f s (%d units, %s)", s.Index, s.Wall, len(s.Units), s.State)
	}
	fmt.Fprintf(w, "\n%d shards · wall %.1f s\n", len(r.Shards), r.Wall)
}

// OK reports whether the run completed with no failures or problems.
func (r *Result) OK() bool { return r.Failed == 0 && len(r.Problems) == 0 }

func limit[T any](s []T, n int) []T {
	if len(s) > n {
		return s[:n]
	}
	return s
}
