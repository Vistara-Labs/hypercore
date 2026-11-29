package testrun

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// Timings is a repository's measured history: seconds per top-level test and
// the measured cost of starting one unit inside a guest under load.
type Timings struct {
	Tests    map[string]map[string]float64 `json:"tests"`
	Overhead float64                       `json:"unit_overhead_s,omitempty"`
}

// Test returns the recorded seconds for one test.
func (t Timings) Test(pkg, name string) (float64, bool) {
	s, ok := t.Tests[pkg][name]
	return s, ok
}

// Model returns the planning model, using the recorded unit overhead if any.
func (t Timings) Model() Model {
	md := DefaultModel
	if t.Overhead > 0 {
		md.Overhead = t.Overhead
	}
	return md
}

// Update folds a finished run into the history. Every test result replaces
// its previous time; the unit overhead becomes the median of each unit's wall
// time minus the time its tests reported.
func (t *Timings) Update(r *Result) {
	if t.Tests == nil {
		t.Tests = map[string]map[string]float64{}
	}
	for _, tr := range r.Tests {
		if t.Tests[tr.Package] == nil {
			t.Tests[tr.Package] = map[string]float64{}
		}
		t.Tests[tr.Package][tr.Name] = tr.Seconds
	}
	var extra []float64
	for _, s := range r.Shards {
		for _, u := range s.Units {
			if u.Wall > 0 && u.Wall >= u.TestSeconds {
				extra = append(extra, u.Wall-u.TestSeconds)
			}
		}
	}
	if len(extra) > 0 {
		sort.Float64s(extra)
		t.Overhead = extra[len(extra)/2]
	}
}

// LoadTimings reads a timing file; a missing file is an empty history.
func LoadTimings(path string) (Timings, error) {
	var t Timings
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	return t, json.Unmarshal(data, &t)
}

// Save writes the history atomically.
func (t Timings) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(t, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
