package hypercore

import (
	"strings"
	"testing"

	"vistara-node/internal/testrun"
)

func TestSelectPackages(t *testing.T) {
	mk := func() *testrun.Manifest {
		return &testrun.Manifest{Packages: []testrun.Package{{Dir: "."}, {Dir: "a"}, {Dir: "a/b"}, {Dir: "ab"}}}
	}
	cases := map[string][]string{
		"":         {".", "a", "a/b", "ab"},
		"./...":    {".", "a", "a/b", "ab"},
		"./a/...":  {"a", "a/b"},
		"./a":      {"a"},
		".":        {"."},
		"./a ./ab": {"a", "ab"},
	}
	for pats, want := range cases {
		m := mk()
		args := []string{"go", "test"}
		args = append(args, strings.Fields(pats)...)
		if err := selectPackages(m, args); err != nil {
			t.Fatalf("%q: %v", pats, err)
		}
		var got []string
		for _, p := range m.Packages {
			got = append(got, p.Dir)
		}
		if len(got) != len(want) {
			t.Fatalf("%q: got %v want %v", pats, got, want)
		}
		for i := range got {
			if got[i] != want[i] {
				t.Fatalf("%q: got %v want %v", pats, got, want)
			}
		}
	}
	for _, bad := range [][]string{{"pytest"}, {"go", "test", "-run", "X"}, {"go", "test", "./zzz"}} {
		if err := selectPackages(mk(), bad); err == nil {
			t.Fatalf("%v accepted", bad)
		}
	}
}
