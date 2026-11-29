package testrun

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureTest = `package fx

import (
	"fmt"
	"os"
	"testing"
	"time"
)

func TestA(t *testing.T) {
	for _, n := range []string{"one", "two"} {
		t.Run(n, func(t *testing.T) {})
	}
}
func TestB(t *testing.T) {
	if os.Getenv("FX_SLEEP") != "" {
		time.Sleep(20 * time.Second)
	}
}
func TestC(t *testing.T)    { t.Parallel() }
func TestD(t *testing.T)    { t.Parallel() }
func TestData(t *testing.T) {
	if _, err := os.Stat("testdata/x.txt"); err != nil {
		t.Fatal(err)
	}
}
func TestSkipped(t *testing.T) { t.Skip("not here") }
func TestFails(t *testing.T) {
	if os.Getenv("FX_FAIL") == "" {
		return
	}
	t.Log("about to fail")
	t.Fatal("boom")
}
func Example() {
	fmt.Println("hello")
	// Output: hello
}
func BenchmarkX(b *testing.B) {}
`

// fixture compiles a small real test package and lays it out as a bundle.
func fixture(t *testing.T) (*Manifest, string) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available")
	}
	src := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":            "module example.com/fx\n\ngo 1.21\n",
		"fx/fx_test.go":     fixtureTest,
		"fx/testdata/x.txt": "x",
		"two/two_test.go":   "package two\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {}\nfunc TestTwo(t *testing.T) {}\n",
	} {
		p := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	m := &Manifest{Version: 1, SHA: "deadbeef", Module: "example.com/fx"}
	for _, dir := range []string{"fx", "two"} {
		bin := filepath.Join(root, "bin", dir+".test")
		cmd := exec.Command("go", "test", "-c", "-o", bin, "./"+dir)
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("compile fixture: %v\n%s", err, out)
		}
		list := exec.Command(bin, "-test.list", ".*")
		out, err := list.Output()
		if err != nil {
			t.Fatal(err)
		}
		m.Packages = append(m.Packages, Package{ImportPath: "example.com/fx/" + dir, Dir: dir, Binary: dir + ".test", Tests: parseList(out)})
		if err := os.CopyFS(filepath.Join(root, "repo", dir), os.DirFS(filepath.Join(src, dir))); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "SHA"), []byte(m.SHA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return m, root
}

// localGuests runs exec requests with the local shell, standing in for the
// /v1 API. Faults injects a failure into chosen attempts.
type localGuests struct {
	root    string
	tmp     string // scratch base in scripts; each exec gets its own copy, like a guest's /tmp
	env     []string
	n       atomic.Int64
	mu      sync.Mutex
	live    map[string]bool
	streams int
	faults  func(stream int, script string) error
}

func (g *localGuests) Create(_ context.Context, pool string) (string, error) {
	if pool != "suite" {
		return "", errors.New("wrong pool")
	}
	id := fmt.Sprintf("vm-%d", g.n.Add(1))
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.live == nil {
		g.live = map[string]bool{}
	}
	g.live[id] = true
	return id, nil
}

func (g *localGuests) Exec(_ context.Context, _ string, argv []string) ([]byte, int, error) {
	if len(argv) == 2 && argv[0] == "cat" {
		b, err := os.ReadFile(filepath.Join(g.root, "SHA"))
		if err != nil {
			return nil, 1, nil
		}
		return b, 0, nil
	}
	return nil, 127, nil
}

func (g *localGuests) ExecStream(ctx context.Context, _ string, argv []string, line func(string)) (int, error) {
	g.mu.Lock()
	g.streams++
	k := g.streams
	g.mu.Unlock()
	if g.faults != nil {
		if err := g.faults(k, argv[2]); err != nil {
			return 0, err
		}
	}
	script := argv[2]
	if g.tmp != "" {
		script = strings.ReplaceAll(script, g.tmp, fmt.Sprintf("%s/exec-%d", g.tmp, k))
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1], script)
	cmd.WaitDelay = time.Second // a killed shell's children may still hold stdout
	cmd.Env = append(os.Environ(), g.env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return 0, err
		}
		return ee.ExitCode(), nil
	}
	// Deliver through the real NDJSON reader in odd-sized chunks.
	var nd bytes.Buffer
	data := out.Bytes()
	for len(data) > 0 {
		n := min(7, len(data))
		fmt.Fprintf(&nd, "{\"stdout\":%q}\n", base64.StdEncoding.EncodeToString(data[:n]))
		data = data[n:]
	}
	nd.WriteString("{\"exit_code\":0,\"stderr\":\"\"}\n")
	return readStream(&nd, line)
}

func (g *localGuests) Delete(_ context.Context, id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.live, id)
	return nil
}

func runFixture(t *testing.T, m *Manifest, root string, g *localGuests, n int) *Result {
	t.Helper()
	shards, err := Plan(m, n, Timings{}, DefaultModel)
	if err != nil {
		t.Fatal(err)
	}
	g.tmp = t.TempDir()
	r := &Runner{Guests: g, Pool: "suite", Manifest: m, Shards: shards, Retries: 1, ShardTimeout: time.Minute,
		Script: ScriptOptions{Root: root, Tmp: g.tmp, TestTimeout: time.Minute}}
	res := r.Run(context.Background())
	if len(g.live) != 0 {
		t.Fatalf("guests left running: %v", g.live)
	}
	if got := r.Progress.Passed.Load(); got != int64(res.Passed) {
		t.Fatalf("live passed %d, merged %d", got, res.Passed)
	}
	return res
}

// Any shard count gives the same merged counts as one shard, every listed
// test reports exactly once, and subtests are not counted.
func TestRunMergeMatchesOneShard(t *testing.T) {
	m, root := fixture(t)
	if got := m.TotalTests(); got != 10 {
		t.Fatalf("listed %d tests: %+v", got, m.Packages)
	}
	g := &localGuests{root: root}
	base := runFixture(t, m, root, g, 1)
	if base.Passed != 9 || base.Skipped != 1 || base.Failed != 0 || len(base.NotRun) != 0 || len(base.Problems) != 0 {
		t.Fatalf("one shard: %+v", base)
	}
	for _, n := range []int{2, 3, 5, 10, 40} {
		res := runFixture(t, m, root, &localGuests{root: root}, n)
		if res.Passed != base.Passed || res.Skipped != base.Skipped || res.Failed != 0 || len(res.NotRun) != 0 || len(res.Problems) != 0 {
			t.Fatalf("%d shards: %+v", n, res)
		}
		sum := 0
		for _, s := range res.Shards {
			if s.State != "passed" || s.Attempts != 1 {
				t.Fatalf("%d shards: shard %+v", n, s)
			}
			sum += len(s.Units)
		}
		if len(res.Tests) != m.TotalTests() {
			t.Fatalf("%d shards: %d results", n, len(res.Tests))
		}
	}
}

// A failing test is reported with its own output and is not retried.
func TestRunReportsFailureWithOutput(t *testing.T) {
	m, root := fixture(t)
	g := &localGuests{root: root, env: []string{"FX_FAIL=1"}}
	res := runFixture(t, m, root, g, 3)
	if res.Failed != 1 || res.Passed != 8 || res.OK() {
		t.Fatalf("%+v", res)
	}
	var failed *TestResult
	for i := range res.Tests {
		if res.Tests[i].Status == Fail {
			failed = &res.Tests[i]
		}
	}
	if failed.Name != "TestFails" || !strings.Contains(failed.Output, "boom") || !strings.Contains(failed.Output, "about to fail") {
		t.Fatalf("failure output: %+v", failed)
	}
	if strings.Contains(failed.Output, "TestB") {
		t.Fatalf("output not narrowed to the failing test: %q", failed.Output)
	}
	if g.streams != len(res.Shards) {
		t.Fatalf("%d streams for %d shards: a test failure was retried", g.streams, len(res.Shards))
	}
}

// A shard whose exec breaks is retried once on a fresh guest; the retry's
// results count once. A shard that breaks twice is red, never dropped.
func TestRunRetriesCrashedShard(t *testing.T) {
	m, root := fixture(t)
	g := &localGuests{root: root, faults: func(k int, _ string) error {
		if k == 1 {
			return errors.New("guest connection reset")
		}
		return nil
	}}
	res := runFixture(t, m, root, g, 3)
	if !res.OK() || res.Passed != 9 || len(res.Tests) != 10 {
		t.Fatalf("%+v", res)
	}
	retried := 0
	for _, s := range res.Shards {
		if s.Attempts == 2 {
			retried++
		}
	}
	if retried != 1 || g.n.Load() != int64(len(res.Shards)+1) {
		t.Fatalf("retried %d shards with %d leases", retried, g.n.Load())
	}

	// A unit killed mid-run (no exit marker) is a crash, not a pass.
	g = &localGuests{root: root, faults: func(_ int, script string) error {
		if strings.Contains(script, "two.test") {
			return errors.New("guest died")
		}
		return nil
	}}
	res = runFixture(t, m, root, g, 2)
	red := 0
	for _, s := range res.Shards {
		if s.State == "red" {
			red++
			if s.Attempts != 2 || s.Reason == "" {
				t.Fatalf("red shard %+v", s)
			}
		}
	}
	if red == 0 || res.OK() || len(res.NotRun) == 0 || len(res.Problems) == 0 {
		t.Fatalf("crash not reported: %+v", res)
	}
}

func TestParserFlagsUnitWithoutExitMarker(t *testing.T) {
	m := &Manifest{Version: 1, SHA: "x", Packages: []Package{{ImportPath: "a", Binary: "a.test", Tests: []string{"TestA", "TestB"}}}}
	s := Shard{Units: []Unit{{Pkg: 0}}}
	p := NewShardParser(m, 0, s)
	now := time.Now()
	for _, l := range []string{"=hct-start 0", "--- PASS: TestA (0.01s)", "    --- PASS: TestA/sub (0.00s)"} {
		p.Line(l, now)
	}
	if p.Crash() == "" || len(p.Tests) != 1 {
		t.Fatalf("crash %q tests %d", p.Crash(), len(p.Tests))
	}
	p.Line("=hct-exit 0 137", now)
	if !strings.Contains(p.Crash(), "137") {
		t.Fatalf("killed unit not a crash: %q", p.Crash())
	}
}

func TestMergeFlagsDuplicateResults(t *testing.T) {
	m := &Manifest{Version: 1, SHA: "x", Packages: []Package{{ImportPath: "a", Binary: "a.test", Tests: []string{"TestA", "TestB"}}}}
	mk := func(lines ...string) *ShardParser {
		p := NewShardParser(m, 0, Shard{Units: []Unit{{Pkg: 0}}})
		for _, l := range append([]string{"=hct-start 0"}, append(lines, "=hct-exit 0 0")...) {
			p.Line(l, time.Now())
		}
		return p
	}
	a, b := mk("--- PASS: TestA (0.01s)"), mk("--- PASS: TestA (0.02s)", "--- SKIP: TestB (0.00s)")
	res := Merge(m, []ShardOutcome{{State: "passed"}, {Index: 1, State: "passed"}}, []*ShardParser{a, b})
	if res.Passed != 1 || res.Skipped != 1 || len(res.Problems) != 1 {
		t.Fatalf("%+v", res)
	}
}

func TestReadStreamRequiresExitStatus(t *testing.T) {
	var got []string
	in := `{"stdout":"` + base64.StdEncoding.EncodeToString([]byte("a\nb")) + `"}` + "\n" +
		`{"stdout":"` + base64.StdEncoding.EncodeToString([]byte("c\n")) + `"}` + "\n" + `{"exit_code":3,"stderr":""}` + "\n"
	code, err := readStream(strings.NewReader(in), func(l string) { got = append(got, l) })
	if err != nil || code != 3 || strings.Join(got, "|") != "a|bc" {
		t.Fatalf("code %d err %v lines %q", code, err, got)
	}
	if _, err := readStream(strings.NewReader(`{"stdout":"YQ=="}`+"\n"), func(string) {}); err == nil {
		t.Fatal("truncated stream accepted")
	}
	if _, err := readStream(strings.NewReader(`{"error":"guest gone"}`+"\n"), func(string) {}); err == nil {
		t.Fatal("error record accepted")
	}
}

func TestTimingsUpdateFeedsPlan(t *testing.T) {
	var tm Timings
	tm.Update(&Result{Tests: []TestResult{{Package: "a", Name: "TestA", Seconds: 3}},
		Shards: []ShardOutcome{{Units: []UnitResult{{Wall: 1.5, TestSeconds: 1}, {Wall: 2, TestSeconds: 1}, {Wall: 4, TestSeconds: 3}}}}})
	if s, _ := tm.Test("a", "TestA"); s != 3 || tm.Model().Overhead != 1 {
		t.Fatalf("%+v", tm)
	}
	path := filepath.Join(t.TempDir(), "x", "timings.json")
	if err := tm.Save(path); err != nil {
		t.Fatal(err)
	}
	back, err := LoadTimings(path)
	if err != nil || back.Overhead != 1 {
		t.Fatalf("%v %+v", err, back)
	}
}

// Cancelling the run (Ctrl-C) still deletes every leased guest and reports
// the interrupted shards instead of dropping them.
func TestRunCancelReleasesGuests(t *testing.T) {
	m, root := fixture(t)
	shards, err := Plan(m, 3, Timings{}, DefaultModel)
	if err != nil {
		t.Fatal(err)
	}
	g := &localGuests{root: root, env: []string{"FX_SLEEP=1"}, tmp: t.TempDir()}
	r := &Runner{Guests: g, Pool: "suite", Manifest: m, Shards: shards, Retries: 1, ShardTimeout: time.Minute,
		Script: ScriptOptions{Root: root, Tmp: g.tmp, TestTimeout: time.Minute}}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	start := time.Now()
	res := r.Run(ctx)
	if time.Since(start) > 10*time.Second {
		t.Fatalf("cancel took %s", time.Since(start))
	}
	if len(g.live) != 0 {
		t.Fatalf("guests left leased: %v", g.live)
	}
	if res.OK() || len(res.Problems) == 0 {
		t.Fatalf("interrupted run reported OK: %+v", res)
	}
	for _, s := range res.Shards {
		if s.State == "red" && s.Attempts != 1 {
			t.Fatalf("cancelled shard retried: %+v", s)
		}
	}
}
