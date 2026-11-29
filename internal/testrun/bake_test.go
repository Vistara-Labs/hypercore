package testrun

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=nobody"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestBakeWritesLayerAndManifest(t *testing.T) {
	for _, tool := range []string{"go", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not available")
		}
	}
	repo := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":           "module example.com/bk\n\ngo 1.21\n",
		"lib.go":           "package bk\n\nfunc One() int { return 1 }\n",
		"lib_test.go":      "package bk\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {}\n",
		"sub/sub_test.go":  "package sub\n\nimport \"testing\"\n\nfunc TestSub(t *testing.T) {}\n",
		"sub/testdata/a":   "a",
		"notest/notest.go": "package notest\n",
	} {
		p := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "x")

	out := t.TempDir()
	list := func(_ context.Context, bin, dir string) ([]string, error) {
		if _, err := os.Stat(bin); err != nil {
			return nil, err
		}
		if strings.HasSuffix(dir, "sub") {
			return []string{"TestSub"}, nil
		}
		return []string{"TestOne"}, nil
	}
	if err := os.WriteFile(filepath.Join(repo, "lib.go"), []byte("package bk\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Bake(context.Background(), BakeOptions{Repo: repo, Out: out, List: list}); err == nil {
		t.Fatal("dirty repository accepted")
	}
	git(t, repo, "checkout", "--", "lib.go")

	m, layer, err := Bake(context.Background(), BakeOptions{Repo: repo, Out: out, List: list})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Packages) != 2 || m.TotalTests() != 2 || m.Packages[0].Dir != "." || m.Packages[1].Binary != "sub.test" || len(m.SHA) != 40 {
		t.Fatalf("%+v", m)
	}
	f, err := os.Open(layer)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(zr)
	var names []string
	var sha string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		switch h.Name {
		case "opt/hctest/SHA":
			b, _ := io.ReadAll(tr)
			sha = strings.TrimSpace(string(b))
		case "opt/hctest/MANIFEST.json":
			var back Manifest
			if err := json.NewDecoder(tr).Decode(&back); err != nil || back.SHA != m.SHA {
				t.Fatalf("manifest in layer: %v %+v", err, back)
			}
		}
	}
	sort.Strings(names)
	joined := strings.Join(names, "\n")
	for _, want := range []string{"opt/hctest/bin/root.test", "opt/hctest/bin/sub.test", "opt/hctest/repo/sub/testdata/a", "opt/hctest/repo/go.mod"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("layer lacks %s:\n%s", want, joined)
		}
	}
	if sha != m.SHA {
		t.Fatalf("SHA file %q", sha)
	}
}
