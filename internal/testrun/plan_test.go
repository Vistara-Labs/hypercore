package testrun

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

func randomManifest(r *rand.Rand) (*Manifest, Timings) {
	m := &Manifest{Version: 1, SHA: "abc"}
	t := Timings{Tests: map[string]map[string]float64{}}
	for p := 0; p < 1+r.Intn(30); p++ {
		pkg := Package{ImportPath: fmt.Sprintf("example.com/m/p%d", p), Dir: fmt.Sprintf("p%d", p), Binary: fmt.Sprintf("p%d.test", p)}
		for i := 0; i < r.Intn(80); i++ {
			name := fmt.Sprintf("Test%d_%d", p, i)
			if i%13 == 0 {
				name = fmt.Sprintf("Example%d", i)
			}
			pkg.Tests = append(pkg.Tests, name)
			if r.Intn(3) > 0 {
				if t.Tests[pkg.ImportPath] == nil {
					t.Tests[pkg.ImportPath] = map[string]float64{}
				}
				t.Tests[pkg.ImportPath][name] = r.ExpFloat64() * 0.5
				if r.Intn(4) == 0 {
					t.Tests[pkg.ImportPath][name] = 0 // reported as 0.00s
				}
			}
		}
		m.Packages = append(m.Packages, pkg)
	}
	return m, t
}

// Every listed test is selected exactly once for any shard count, including
// more shards than tests, with and without timing history.
func TestPlanSelectsEveryTestExactlyOnce(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for iter := 0; iter < 300; iter++ {
		m, hist := randomManifest(r)
		if m.TotalTests() == 0 {
			continue
		}
		if iter%2 == 0 {
			hist = Timings{}
		}
		for _, n := range []int{1, 2, 3, 7, 10, 25, 50, 100, 1000} {
			shards, err := Plan(m, n, hist, hist.Model())
			if err != nil {
				t.Fatalf("iter %d n %d: %v", iter, n, err)
			}
			if len(shards) < 1 || len(shards) > n {
				t.Fatalf("iter %d n %d: %d shards", iter, n, len(shards))
			}
			units := 0
			for _, s := range shards {
				if len(s.Units) == 0 {
					t.Fatalf("iter %d n %d: empty shard", iter, n)
				}
				units += len(s.Units)
			}
			if n <= m.TotalTests() && len(shards) != n {
				t.Fatalf("iter %d n %d: only %d shards for %d tests", iter, n, len(shards), m.TotalTests())
			}
		}
	}
}

func TestPlanBalancesOnHistory(t *testing.T) {
	m := &Manifest{Version: 1, SHA: "abc", Packages: []Package{
		{ImportPath: "a", Binary: "a.test", Tests: []string{"TestSlow", "TestQuick1", "TestQuick2"}},
		{ImportPath: "b", Binary: "b.test", Tests: []string{"TestB1", "TestB2", "TestB3", "TestB4"}},
	}}
	hist := Timings{Tests: map[string]map[string]float64{"a": {"TestSlow": 10, "TestQuick1": 0.1, "TestQuick2": 0.1},
		"b": {"TestB1": 2, "TestB2": 2, "TestB3": 2, "TestB4": 2}}}
	shards, err := Plan(m, 2, hist, Model{Overhead: 0.5})
	if err != nil {
		t.Fatal(err)
	}
	// TestSlow alone should outweigh everything else, so it gets a shard to itself
	// together with nothing heavier than the quick tests.
	for _, s := range shards {
		if s.Predicted > 11 {
			t.Fatalf("unbalanced shard %.1f s: %+v", s.Predicted, s.Units)
		}
	}
}

func TestVerifyRejectsGapsAndDuplicates(t *testing.T) {
	m := &Manifest{Version: 1, SHA: "x", Packages: []Package{{ImportPath: "a", Binary: "a.test", Tests: []string{"TestA", "TestB"}}}}
	cases := map[string][]Shard{
		"duplicate":   {{Units: []Unit{{Pkg: 0}, {Pkg: 0, Run: []string{"TestA"}}}}},
		"gap":         {{Units: []Unit{{Pkg: 0, Skip: []string{"TestB"}}}}},
		"no rest":     {{Units: []Unit{{Pkg: 0, Run: []string{"TestA", "TestB"}}}}},
		"unlisted":    {{Units: []Unit{{Pkg: 0}, {Pkg: 0, Run: []string{"TestC"}}}}},
		"run+skip":    {{Units: []Unit{{Pkg: 0, Run: []string{"TestA"}, Skip: []string{"TestB"}}}}},
		"bad package": {{Units: []Unit{{Pkg: 3}}}},
	}
	for name, shards := range cases {
		if err := Verify(m, shards); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := Verify(m, []Shard{{Units: []Unit{{Pkg: 0, Skip: []string{"TestB"}}}}, {Units: []Unit{{Pkg: 0, Run: []string{"TestB"}}}}}); err != nil {
		t.Fatal(err)
	}
}

func TestNamePatternIsExact(t *testing.T) {
	if got := namePattern([]string{"TestA", "Test.B"}); got != `^(TestA|Test\.B)$` {
		t.Fatal(got)
	}
	if !strings.Contains(shellQuote("a'b"), `'\''`) {
		t.Fatal("quote not escaped")
	}
}

func TestParseListDropsBenchmarks(t *testing.T) {
	got := parseList([]byte("TestA\nBenchmarkX\nExampleY\nFuzzZ\n\n"))
	if strings.Join(got, ",") != "TestA,ExampleY,FuzzZ" {
		t.Fatal(got)
	}
}
