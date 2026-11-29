package testrun

import (
	"container/heap"
	"errors"
	"fmt"
	"math"
	"sort"
)

// Unit runs one package binary once. With neither Run nor Skip it runs the
// whole package. With Run it runs exactly those top-level tests. With Skip it
// runs everything else, so a test the listing missed still runs exactly once.
type Unit struct {
	Pkg       int      `json:"pkg"` // index into Manifest.Packages
	Run       []string `json:"run,omitempty"`
	Skip      []string `json:"skip,omitempty"`
	Predicted float64  `json:"predicted_s"`
}

// Shard is the work one guest does in a single exec.
type Shard struct {
	Units     []Unit  `json:"units"`
	Predicted float64 `json:"predicted_s"`
}

// Model predicts a unit's guest time: Overhead per binary start plus each
// test's recorded seconds, or DefaultTest for a test with no history.
type Model struct {
	Overhead    float64
	DefaultTest float64
}

// DefaultModel is used before a repository has timing history.
var DefaultModel = Model{Overhead: 0.6, DefaultTest: 0.05}

func (md Model) test(t Timings, pkg, name string) float64 {
	if s, ok := t.Test(pkg, name); ok {
		return s
	}
	return md.DefaultTest
}

// Plan splits the manifest into at most n shards balanced on predicted time.
// Packages heavier than an even share are split across several units.
func Plan(m *Manifest, n int, t Timings, md Model) ([]Shard, error) {
	if n < 1 {
		return nil, errors.New("shards must be at least 1")
	}
	type pkgCost struct {
		idx   int
		tests []float64
		sum   float64
		parts int
	}
	var pkgs []*pkgCost
	total := 0.0
	for i, p := range m.Packages {
		if len(p.Tests) == 0 {
			continue
		}
		pc := &pkgCost{idx: i, parts: 1}
		for _, name := range p.Tests {
			c := md.test(t, p.ImportPath, name)
			pc.tests = append(pc.tests, c)
			pc.sum += c
		}
		total += pc.sum + md.Overhead
		pkgs = append(pkgs, pc)
	}
	if len(pkgs) == 0 {
		return nil, errors.New("no tests to run")
	}
	target := total / float64(n)
	units := 0
	for _, pc := range pkgs {
		if pc.sum+md.Overhead > target && len(pc.tests) > 1 && target > md.Overhead {
			pc.parts = int(math.Ceil(pc.sum / (target - md.Overhead)))
			pc.parts = min(pc.parts, len(pc.tests))
		}
		units += pc.parts
	}
	// Fill every shard when there are fewer units than shards and tests to spare.
	for units < n {
		var best *pkgCost
		for _, pc := range pkgs {
			if pc.parts < len(pc.tests) && (best == nil || pc.sum/float64(pc.parts) > best.sum/float64(best.parts)) {
				best = pc
			}
		}
		if best == nil {
			break
		}
		best.parts++
		units++
	}

	var all []Unit
	for _, pc := range pkgs {
		p := m.Packages[pc.idx]
		if pc.parts == 1 {
			all = append(all, Unit{Pkg: pc.idx, Predicted: pc.sum + md.Overhead})
			continue
		}
		// Longest test first into the part with the least predicted time.
		order := make([]int, len(p.Tests))
		for i := range order {
			order[i] = i
		}
		sort.SliceStable(order, func(a, b int) bool { return pc.tests[order[a]] > pc.tests[order[b]] })
		groups := make([][]string, pc.parts)
		load := make([]float64, pc.parts)
		for _, ti := range order {
			best := 0
			for g := 1; g < pc.parts; g++ {
				// Ties (tests recorded at 0.00s) go to the part with fewer tests,
				// so every part gets at least one test.
				if load[g] < load[best] || (load[g] == load[best] && len(groups[g]) < len(groups[best])) {
					best = g
				}
			}
			groups[best] = append(groups[best], p.Tests[ti])
			load[best] += pc.tests[ti]
		}
		var others []string
		for g := 1; g < pc.parts; g++ {
			if len(groups[g]) == 0 {
				continue // an empty Run would run the whole package again
			}
			sort.Strings(groups[g])
			others = append(others, groups[g]...)
			all = append(all, Unit{Pkg: pc.idx, Run: groups[g], Predicted: load[g] + md.Overhead})
		}
		sort.Strings(others)
		all = append(all, Unit{Pkg: pc.idx, Skip: others, Predicted: load[0] + md.Overhead})
	}

	// Longest unit first onto the least-loaded shard.
	sort.SliceStable(all, func(a, b int) bool { return all[a].Predicted > all[b].Predicted })
	shards := make([]Shard, min(n, len(all)))
	h := make(shardHeap, len(shards))
	for i := range h {
		h[i] = &shardLoad{idx: i}
	}
	heap.Init(&h)
	for _, u := range all {
		s := heap.Pop(&h).(*shardLoad)
		shards[s.idx].Units = append(shards[s.idx].Units, u)
		shards[s.idx].Predicted += u.Predicted
		s.load += u.Predicted
		heap.Push(&h, s)
	}
	if err := Verify(m, shards); err != nil {
		return nil, err
	}
	return shards, nil
}

// Verify checks that every listed test is selected by exactly one unit, and
// that every package with tests has exactly one unit that runs unlisted tests.
func Verify(m *Manifest, shards []Shard) error {
	seen := map[int]map[string]int{}
	rest := map[int]int{}
	for _, s := range shards {
		for _, u := range s.Units {
			if u.Pkg < 0 || u.Pkg >= len(m.Packages) {
				return fmt.Errorf("unit names package %d, outside the manifest", u.Pkg)
			}
			if len(u.Run) > 0 && len(u.Skip) > 0 {
				return errors.New("a unit may not both select and skip tests")
			}
			p := m.Packages[u.Pkg]
			if seen[u.Pkg] == nil {
				seen[u.Pkg] = map[string]int{}
			}
			if len(u.Run) > 0 {
				for _, t := range u.Run {
					seen[u.Pkg][t]++
				}
				continue
			}
			rest[u.Pkg]++
			skip := map[string]bool{}
			for _, t := range u.Skip {
				skip[t] = true
			}
			for _, t := range p.Tests {
				if !skip[t] {
					seen[u.Pkg][t]++
				}
			}
		}
	}
	for i, p := range m.Packages {
		if len(p.Tests) == 0 {
			continue
		}
		if rest[i] != 1 {
			return fmt.Errorf("%s has %d units running unlisted tests, want 1", p.ImportPath, rest[i])
		}
		for _, t := range p.Tests {
			if c := seen[i][t]; c != 1 {
				return fmt.Errorf("%s %s is selected %d times, want 1", p.ImportPath, t, c)
			}
		}
		listed := map[string]bool{}
		for _, t := range p.Tests {
			listed[t] = true
		}
		for t := range seen[i] {
			if !listed[t] {
				return fmt.Errorf("%s %s is selected but not listed", p.ImportPath, t)
			}
		}
	}
	return nil
}

type shardLoad struct {
	idx  int
	load float64
}

type shardHeap []*shardLoad

func (h shardHeap) Len() int { return len(h) }
func (h shardHeap) Less(i, j int) bool {
	if h[i].load != h[j].load {
		return h[i].load < h[j].load
	}
	return h[i].idx < h[j].idx
}
func (h shardHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *shardHeap) Push(x any)   { *h = append(*h, x.(*shardLoad)) }
func (h *shardHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}
