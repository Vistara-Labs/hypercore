package testrun

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Status of one top-level test.
type Status string

const (
	Pass Status = "pass"
	Fail Status = "fail"
	Skip Status = "skip"
)

// TestResult is one top-level test's outcome.
type TestResult struct {
	Package string  `json:"package"`
	Name    string  `json:"name"`
	Status  Status  `json:"status"`
	Seconds float64 `json:"seconds"`
	Shard   int     `json:"shard"`
	Output  string  `json:"output,omitempty"` // tail for failures
}

// UnitResult is what one unit reported.
type UnitResult struct {
	Exited      bool    `json:"exited"`
	ExitCode    int     `json:"exit_code"`
	Panicked    bool    `json:"panicked"`
	Wall        float64 `json:"wall_s"` // host-observed, start marker to exit marker
	TestSeconds float64 `json:"test_s"` // sum of reported top-level durations
	Tail        string  `json:"-"`
}

// ShardParser consumes one shard's filtered output, line by line.
type ShardParser struct {
	m       *Manifest
	shard   Shard
	idx     int
	Units   []UnitResult
	Tests   []TestResult
	started []time.Time
	cur     int // unit receiving result lines, -1 before the first start marker
	tail    int // unit whose tail is being collected, -1 when none
	tailBuf strings.Builder
	OnTest  func(TestResult)
}

var resultLine = regexp.MustCompile(`^--- (PASS|FAIL|SKIP): (\S+) \(([0-9.]+)s\)$`)

// NewShardParser prepares a parser for shard idx of the plan.
func NewShardParser(m *Manifest, idx int, s Shard) *ShardParser {
	return &ShardParser{m: m, shard: s, idx: idx, Units: make([]UnitResult, len(s.Units)),
		started: make([]time.Time, len(s.Units)), cur: -1, tail: -1}
}

// Line handles one output line received at time now.
func (p *ShardParser) Line(line string, now time.Time) {
	line = strings.TrimRight(line, "\r")
	if p.tail >= 0 {
		if line == fmt.Sprintf("=hct-endtail %d", p.tail) {
			p.Units[p.tail].Tail = strings.TrimRight(p.tailBuf.String(), "\n")
			p.tail = -1
			p.tailBuf.Reset()
			return
		}
		p.tailBuf.WriteString(line)
		p.tailBuf.WriteByte('\n')
		return
	}
	if rest, ok := strings.CutPrefix(line, "=hct-start "); ok {
		if i, err := strconv.Atoi(rest); err == nil && i >= 0 && i < len(p.Units) {
			p.cur = i
			p.started[i] = now
		}
		return
	}
	if rest, ok := strings.CutPrefix(line, "=hct-exit "); ok {
		f := strings.Fields(rest)
		if len(f) == 2 {
			i, err1 := strconv.Atoi(f[0])
			rc, err2 := strconv.Atoi(f[1])
			if err1 == nil && err2 == nil && i >= 0 && i < len(p.Units) {
				u := &p.Units[i]
				u.Exited, u.ExitCode = true, rc
				if !p.started[i].IsZero() {
					u.Wall = now.Sub(p.started[i]).Seconds()
				}
			}
		}
		return
	}
	if rest, ok := strings.CutPrefix(line, "=hct-tail "); ok {
		if i, err := strconv.Atoi(rest); err == nil && i >= 0 && i < len(p.Units) {
			p.tail = i
		}
		return
	}
	if p.cur < 0 {
		return
	}
	if strings.HasPrefix(line, "panic: ") {
		p.Units[p.cur].Panicked = true
		return
	}
	mt := resultLine.FindStringSubmatch(line)
	if mt == nil {
		return
	}
	secs, _ := strconv.ParseFloat(mt[3], 64)
	st := map[string]Status{"PASS": Pass, "FAIL": Fail, "SKIP": Skip}[mt[1]]
	tr := TestResult{Package: p.m.Packages[p.shard.Units[p.cur].Pkg].ImportPath, Name: mt[2], Status: st, Seconds: secs, Shard: p.idx}
	p.Units[p.cur].TestSeconds += secs
	p.Tests = append(p.Tests, tr)
	if p.OnTest != nil {
		p.OnTest(tr)
	}
}

// Crash reports why the shard's run cannot be trusted, or "" if every unit
// finished and any non-zero exit is explained by a failing or panicking test.
func (p *ShardParser) Crash() string {
	for i, u := range p.Units {
		name := p.m.Packages[p.shard.Units[i].Pkg].ImportPath
		if !u.Exited {
			return fmt.Sprintf("%s did not finish", name)
		}
		if u.ExitCode == 0 || u.Panicked {
			continue
		}
		failed := false
		for _, t := range p.Tests {
			if t.Package == name && t.Status == Fail {
				failed = true
				break
			}
		}
		if !failed {
			return fmt.Sprintf("%s exited %d with no failing test", name, u.ExitCode)
		}
	}
	return ""
}

// ShardOutcome is the final state of one shard after any retry.
type ShardOutcome struct {
	Index    int          `json:"index"`
	Attempts int          `json:"attempts"`
	State    string       `json:"state"` // passed, failed (tests failed), red (did not complete)
	Reason   string       `json:"reason,omitempty"`
	Wall     float64      `json:"wall_s"`
	Units    []UnitResult `json:"units"`
}

// Result is the merged outcome of a run.
type Result struct {
	SHA      string         `json:"sha"`
	Shards   []ShardOutcome `json:"shards"`
	Tests    []TestResult   `json:"tests"`
	Passed   int            `json:"passed"`
	Failed   int            `json:"failed"`
	Skipped  int            `json:"skipped"`
	Listed   int            `json:"listed"`
	NotRun   []string       `json:"not_run,omitempty"` // listed tests with no result
	Extra    []string       `json:"extra,omitempty"`   // results for tests the listing did not name
	Problems []string       `json:"problems,omitempty"`
	Wall     float64        `json:"wall_s"`
}

// Merge combines the final parser of every shard. A test reported twice is a
// problem; a listed test with no result is counted as not run.
func Merge(m *Manifest, outcomes []ShardOutcome, parsers []*ShardParser) *Result {
	r := &Result{SHA: m.SHA, Shards: outcomes, Listed: m.TotalTests()}
	listed := map[string]bool{}
	for _, p := range m.Packages {
		for _, t := range p.Tests {
			listed[p.ImportPath+"\x00"+t] = true
		}
	}
	seen := map[string]bool{}
	for _, p := range parsers {
		if p == nil {
			continue
		}
		for _, t := range p.Tests {
			key := t.Package + "\x00" + t.Name
			if seen[key] {
				r.Problems = append(r.Problems, fmt.Sprintf("%s %s reported more than once", t.Package, t.Name))
				continue
			}
			seen[key] = true
			if !listed[key] {
				r.Extra = append(r.Extra, t.Package+" "+t.Name)
			}
			if t.Status == Fail {
				t.Output = failureOutput(p, t)
			}
			r.Tests = append(r.Tests, t)
			switch t.Status {
			case Pass:
				r.Passed++
			case Fail:
				r.Failed++
			case Skip:
				r.Skipped++
			}
		}
	}
	for _, p := range m.Packages {
		for _, t := range p.Tests {
			if !seen[p.ImportPath+"\x00"+t] {
				r.NotRun = append(r.NotRun, p.ImportPath+" "+t)
			}
		}
	}
	for _, o := range outcomes {
		if o.State == "red" {
			r.Problems = append(r.Problems, fmt.Sprintf("shard %d did not complete after %d attempts: %s", o.Index, o.Attempts, o.Reason))
		}
	}
	sort.SliceStable(r.Tests, func(i, j int) bool {
		if r.Tests[i].Package != r.Tests[j].Package {
			return r.Tests[i].Package < r.Tests[j].Package
		}
		return r.Tests[i].Name < r.Tests[j].Name
	})
	return r
}

// failureOutput returns the failing test's own block from its unit's tail,
// or the last lines of the tail when the block is not there.
func failureOutput(p *ShardParser, t TestResult) string {
	for i, u := range p.shard.Units {
		if p.m.Packages[u.Pkg].ImportPath != t.Package || p.Units[i].Tail == "" {
			continue
		}
		lines := strings.Split(p.Units[i].Tail, "\n")
		start, end := -1, -1
		for j, l := range lines {
			if l == "=== RUN   "+t.Name {
				start = j
			}
			if start >= 0 && strings.HasPrefix(l, "--- FAIL: "+t.Name+" ") {
				end = j
				break
			}
		}
		if start >= 0 && end >= start {
			lines = lines[start : end+1]
		}
		if len(lines) > 40 {
			lines = lines[len(lines)-40:]
		}
		return strings.Join(lines, "\n")
	}
	return ""
}
