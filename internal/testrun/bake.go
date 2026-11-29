package testrun

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BakeOptions describe how to build a bundle from a Go repository.
type BakeOptions struct {
	Repo     string   // repository checkout; must be clean
	Patterns []string // package patterns, default ./...
	Out      string   // directory for binaries, manifest and layer
	Jobs     int      // concurrent compiles, default NumCPU
	Logf     func(format string, args ...any)
	// List returns a compiled binary's top-level tests. The default runs the
	// binary with -test.list, which needs a linux/amd64 host.
	List func(ctx context.Context, bin, dir string) ([]string, error)
}

// Bake compiles every test package as a static linux/amd64 binary, lists its
// tests, and writes a gzipped layer holding the repository tree, the binaries
// and the manifest under GuestRoot. Dependencies are compiled in, so guests
// need no network.
func Bake(ctx context.Context, o BakeOptions) (*Manifest, string, error) {
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if len(o.Patterns) == 0 {
		o.Patterns = []string{"./..."}
	}
	if o.Jobs < 1 {
		o.Jobs = runtime.NumCPU()
	}
	if o.List == nil {
		if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
			return nil, "", errors.New("bake lists tests by running the binaries; run it on the linux/amd64 host that serves the pool")
		}
		o.List = listTests
	}
	root, err := gitOut(ctx, o.Repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, "", err
	}
	if dirty, err := gitOut(ctx, root, "status", "--porcelain", "--untracked-files=no"); err != nil || dirty != "" {
		return nil, "", errors.New("repository has uncommitted changes; commit or stash them so the bundle matches one revision")
	}
	sha, err := gitOut(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return nil, "", err
	}
	stamp, err := gitOut(ctx, root, "show", "-s", "--format=%ct", "HEAD")
	if err != nil {
		return nil, "", err
	}
	secs, _ := strconv.ParseInt(stamp, 10, 64)
	mtime := time.Unix(secs, 0)
	module, err := goOut(ctx, o.Repo, "list", "-m")
	if err != nil {
		return nil, "", err
	}
	module, _, _ = strings.Cut(module, "\n")

	listing, err := goOut(ctx, o.Repo, append([]string{"list", "-f", "{{.ImportPath}}\t{{.Dir}}\t{{len .TestGoFiles}}\t{{len .XTestGoFiles}}"}, o.Patterns...)...)
	if err != nil {
		return nil, "", err
	}
	var pkgs []Package
	for _, l := range strings.Split(listing, "\n") {
		f := strings.Split(l, "\t")
		if len(f) != 4 || (f[2] == "0" && f[3] == "0") {
			continue
		}
		rel, err := filepath.Rel(root, f[1])
		if err != nil || strings.HasPrefix(rel, "..") {
			return nil, "", fmt.Errorf("package %s is outside the repository", f[0])
		}
		rel = filepath.ToSlash(rel)
		name := strings.ReplaceAll(rel, "/", "_")
		if rel == "." {
			name = "root"
		}
		pkgs = append(pkgs, Package{ImportPath: f[0], Dir: rel, Binary: name + ".test"})
	}
	if len(pkgs) == 0 {
		return nil, "", errors.New("no packages with tests")
	}
	bindir := filepath.Join(o.Out, "bin")
	if err := os.MkdirAll(bindir, 0o755); err != nil {
		return nil, "", err
	}
	o.Logf("compiling %d test packages", len(pkgs))
	errs := make([]error, len(pkgs))
	sem := make(chan struct{}, o.Jobs)
	var wg sync.WaitGroup
	for i := range pkgs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			p := &pkgs[i]
			bin := filepath.Join(bindir, p.Binary)
			if _, err := goOut(ctx, o.Repo, "test", "-c", "-trimpath", "-ldflags=-s -w", "-o", bin, p.ImportPath); err != nil {
				errs[i] = fmt.Errorf("compile %s: %w", p.ImportPath, err)
				return
			}
			tests, err := o.List(ctx, bin, filepath.Join(root, filepath.FromSlash(p.Dir)))
			if err != nil {
				errs[i] = fmt.Errorf("list %s: %w", p.ImportPath, err)
				return
			}
			p.Tests = tests
		}(i)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, "", err
	}
	sort.Slice(pkgs, func(i, j int) bool { return pkgs[i].ImportPath < pkgs[j].ImportPath })
	m := &Manifest{Version: 1, Repo: filepath.Base(root), SHA: sha, Module: module, Packages: pkgs}
	if err := m.Validate(); err != nil {
		return nil, "", err
	}
	mj, err := json.MarshalIndent(m, "", " ")
	if err != nil {
		return nil, "", err
	}
	if err := os.WriteFile(filepath.Join(o.Out, "manifest.json"), mj, 0o644); err != nil {
		return nil, "", err
	}
	layer := filepath.Join(o.Out, "layer.tar.gz")
	o.Logf("packing %d tests from %d packages", m.TotalTests(), len(pkgs))
	if err := writeLayer(ctx, root, bindir, m, mj, mtime, layer); err != nil {
		return nil, "", err
	}
	return m, layer, nil
}

// listTests asks a compiled test binary for its top-level tests. Benchmarks
// are dropped because they only run with -test.bench.
func listTests(ctx context.Context, bin, dir string) ([]string, error) {
	cmd := exec.CommandContext(ctx, bin, "-test.list", ".*")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return parseList(out), nil
}

func parseList(out []byte) []string {
	var tests []string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		n := strings.TrimSpace(sc.Text())
		if n == "" || strings.HasPrefix(n, "Benchmark") || strings.ContainsAny(n, " \t") {
			continue
		}
		tests = append(tests, n)
	}
	return tests
}

func writeLayer(ctx context.Context, root, bindir string, m *Manifest, manifest []byte, mtime time.Time, dest string) error {
	f, err := os.Create(dest)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := gzip.NewWriter(f)
	tw := tar.NewWriter(zw)
	base := strings.TrimPrefix(GuestRoot, "/")
	dirs := []string{"opt/", base + "/", base + "/repo/", base + "/bin/"}
	for _, d := range dirs {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o755, ModTime: mtime, Format: tar.FormatPAX}); err != nil {
			return err
		}
	}
	// The tracked tree at HEAD, so tests find their testdata.
	arch := exec.CommandContext(ctx, "git", "-C", root, "archive", "--format=tar", "HEAD")
	ar, err := arch.StdoutPipe()
	if err != nil {
		return err
	}
	if err := arch.Start(); err != nil {
		return err
	}
	tr := tar.NewReader(ar)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			_ = arch.Wait()
			return err
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		clean := path.Clean(h.Name)
		if strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
			_ = arch.Wait()
			return fmt.Errorf("unsafe path %q in repository archive", h.Name)
		}
		h.Name = base + "/repo/" + strings.TrimPrefix(h.Name, "./")
		h.Uname, h.Gname, h.Uid, h.Gid = "", "", 0, 0
		h.Format = tar.FormatPAX
		if err := tw.WriteHeader(h); err != nil {
			_ = arch.Wait()
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			_ = arch.Wait()
			return err
		}
	}
	if err := arch.Wait(); err != nil {
		return fmt.Errorf("git archive: %w", err)
	}
	for _, p := range m.Packages {
		if err := addFile(tw, filepath.Join(bindir, p.Binary), base+"/bin/"+p.Binary, 0o755, mtime); err != nil {
			return err
		}
	}
	for name, data := range map[string][]byte{"MANIFEST.json": manifest, "SHA": []byte(m.SHA + "\n")} {
		if err := tw.WriteHeader(&tar.Header{Name: base + "/" + name, Mode: 0o644, Size: int64(len(data)), ModTime: mtime, Format: tar.FormatPAX}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return f.Close()
}

func addFile(tw *tar.Writer, src, name string, mode int64, mtime time.Time) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: st.Size(), ModTime: mtime, Format: tar.FormatPAX}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func gitOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

func goOut(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("go %s: %w: %.2000s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}
