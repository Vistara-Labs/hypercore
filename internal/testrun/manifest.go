// Package testrun splits a repository's test suite across warm-pool microVMs,
// runs one shard per guest, and merges the results.
package testrun

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
)

// GuestRoot is where a baked bundle lives inside every guest.
const GuestRoot = "/opt/hctest"

// Manifest describes one baked bundle: the repository revision and every
// test package with its top-level tests, as listed by the compiled binary.
type Manifest struct {
	Version  int       `json:"version"`
	Repo     string    `json:"repo"`
	SHA      string    `json:"sha"`
	Module   string    `json:"module"`
	Packages []Package `json:"packages"`
}

// Package is one compiled test binary.
type Package struct {
	ImportPath string   `json:"import_path"`
	Dir        string   `json:"dir"`    // relative to the repository root
	Binary     string   `json:"binary"` // file name under GuestRoot/bin
	Tests      []string `json:"tests"`  // top-level Test, Fuzz and Example names
}

// TotalTests counts the listed top-level tests.
func (m *Manifest) TotalTests() int {
	n := 0
	for _, p := range m.Packages {
		n += len(p.Tests)
	}
	return n
}

// Validate rejects manifests whose names would be ambiguous in a plan.
func (m *Manifest) Validate() error {
	if m.Version != 1 || m.SHA == "" {
		return errors.New("unsupported or incomplete test manifest")
	}
	seenPkg := map[string]bool{}
	seenBin := map[string]bool{}
	for _, p := range m.Packages {
		if p.ImportPath == "" || p.Binary == "" || seenPkg[p.ImportPath] || seenBin[p.Binary] {
			return fmt.Errorf("duplicate or empty package entry %q", p.ImportPath)
		}
		seenPkg[p.ImportPath], seenBin[p.Binary] = true, true
		seen := map[string]bool{}
		for _, t := range p.Tests {
			if t == "" || seen[t] {
				return fmt.Errorf("duplicate or empty test %q in %s", t, p.ImportPath)
			}
			seen[t] = true
		}
	}
	return nil
}

// LoadManifest reads and validates a manifest file.
func LoadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	sort.Slice(m.Packages, func(i, j int) bool { return m.Packages[i].ImportPath < m.Packages[j].ImportPath })
	return &m, nil
}
