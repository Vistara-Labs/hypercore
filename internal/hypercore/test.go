package hypercore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	toml "github.com/pelletier/go-toml/v2"
	"github.com/spf13/cobra"
	"vistara-node/internal/testrun"
)

func defaultTestState(pool string) string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "hypercore", "test", pool)
}

// TestCommand splits a repository's test suite across warm-pool guests.
func TestCommand() *cobra.Command {
	var api, tokenFile, pool, state string
	var shards, parallel, retries int
	var timeout, testTimeout time.Duration
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "test [flags] [-- go test [packages]]",
		Short: "Run a baked Go test suite across warm-pool microVMs, one shard per guest",
		Long: "Splits the suite baked by `hypercore test bake` into shards balanced on measured time, runs each shard as one " +
			"streamed exec in its own leased guest, retries a shard that crashes or times out once on a fresh guest, and merges " +
			"the results. Counts are top-level tests; subtests are not counted.",
		RunE: func(cmd *cobra.Command, args []string) error {
			start := time.Now()
			if pool == "" || tokenFile == "" {
				return errors.New("--pool and --token-file are required")
			}
			if state == "" {
				state = defaultTestState(pool)
			}
			m, err := testrun.LoadManifest(filepath.Join(state, "manifest.json"))
			if err != nil {
				return fmt.Errorf("load the bake's manifest (run `hypercore test bake` first): %w", err)
			}
			if err := selectPackages(m, args); err != nil {
				return err
			}
			timings, err := testrun.LoadTimings(filepath.Join(state, "timings.json"))
			if err != nil {
				return err
			}
			plan, err := testrun.Plan(m, shards, timings, timings.Model())
			if err != nil {
				return err
			}
			client, err := testrun.NewClient(api, tokenFile)
			if err != nil {
				return err
			}
			r := &testrun.Runner{Guests: client, Pool: pool, Manifest: m, Shards: plan, Retries: retries, ShardTimeout: timeout,
				Script: testrun.ScriptOptions{TestTimeout: testTimeout, Parallel: parallel}, Progress: &testrun.Progress{}}
			// On Ctrl-C or SIGTERM, cancel every attempt; each still deletes its
			// guest, so no lease outlives the command.
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			stop := liveLine(r.Progress, m.TotalTests(), len(plan), start)
			res := r.Run(ctx)
			stop()
			res.Wall = time.Since(start).Seconds()
			if len(res.Problems) == 0 {
				timings.Update(res)
				if err := timings.Save(filepath.Join(state, "timings.json")); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not save timings: %v\n", err)
				}
			}
			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", " ")
				if err := enc.Encode(res); err != nil {
					return err
				}
			} else {
				testrun.WriteSummary(cmd.OutOrStdout(), res)
			}
			if !res.OK() {
				cmd.SilenceUsage = true
				return errors.New("test run failed")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&api, "api", "http://127.0.0.1:8002", "hypercore api base URL")
	cmd.Flags().StringVar(&tokenFile, "token-file", os.Getenv("HYPERCORE_TOKEN_FILE"), "Private bearer-token file")
	cmd.Flags().StringVar(&pool, "pool", "", "Warm pool serving the baked image")
	cmd.Flags().StringVar(&state, "state", "", "Bake output and timing history (default: user cache dir/hypercore/test/POOL)")
	cmd.Flags().IntVar(&shards, "shards", 10, "Number of guests, one shard each")
	cmd.Flags().IntVar(&parallel, "parallel", 0, "-test.parallel inside each guest (0: binary default)")
	cmd.Flags().IntVar(&retries, "retries", 1, "Extra attempts on a fresh guest for a shard that crashes or times out")
	cmd.Flags().DurationVar(&timeout, "timeout", 15*time.Minute, "Limit for one shard attempt")
	cmd.Flags().DurationVar(&testTimeout, "test-timeout", 10*time.Minute, "-test.timeout for each package binary")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the merged result as JSON")
	cmd.AddCommand(testBakeCommand())
	return cmd
}

func testBakeCommand() *cobra.Command {
	var repo, pool, hac, state, name string
	var memory, cores, jobs int
	cmd := &cobra.Command{
		Use:   "bake --repo PATH --pool NAME --hac BASE.toml [packages]",
		Short: "Compile a Go repository's tests into a layer, bake it into the pool's image, and write the pool's hac",
		RunE: func(cmd *cobra.Command, args []string) error {
			if repo == "" || pool == "" || hac == "" {
				return errors.New("--repo, --pool and --hac are required")
			}
			if state == "" {
				state = defaultTestState(pool)
			}
			data, err := os.ReadFile(hac)
			if err != nil {
				return err
			}
			var cfg map[string]any
			if err := toml.Unmarshal(data, &cfg); err != nil {
				return err
			}
			hw, ok := cfg["hardware"].(map[string]any)
			base, _ := hw["ref"].(string)
			if !ok || !pinnedWorkload.MatchString(base) {
				return errors.New("the base hac needs a digest-pinned hardware.ref")
			}
			if err := os.MkdirAll(state, 0o700); err != nil {
				return err
			}
			ctx := cmd.Context()
			logf := func(f string, a ...any) { fmt.Fprintf(cmd.ErrOrStderr(), f+"\n", a...) }
			t0 := time.Now()
			m, layer, err := testrun.Bake(ctx, testrun.BakeOptions{Repo: repo, Patterns: args, Out: state, Jobs: jobs, Logf: logf})
			if err != nil {
				return err
			}
			compiled := time.Since(t0)
			ref, err := extendImage(ctx, WarmNamespace(pool), base, layer, name)
			if err != nil {
				return err
			}
			hw["ref"] = ref
			if memory > 0 {
				hw["memory"] = memory
			}
			if cores > 0 {
				hw["cores"] = cores
			}
			out, err := toml.Marshal(cfg)
			if err != nil {
				return err
			}
			hacOut := filepath.Join(state, "hac.toml")
			if err := os.WriteFile(hacOut, out, 0o644); err != nil {
				return err
			}
			logf("baked %s at %s: %d packages, %d top-level tests (compile and list %.1f s, total %.1f s)",
				m.Module, m.SHA[:12], len(m.Packages), m.TotalTests(), compiled.Seconds(), time.Since(t0).Seconds())
			fmt.Fprintln(cmd.OutOrStdout(), ref)
			logf("start the pool with: sudo hypercore warm serve --pool %s --hac %s --capacity N", pool, hacOut)
			return nil
		},
	}
	cmd.Flags().StringVar(&repo, "repo", ".", "Go repository checkout (clean)")
	cmd.Flags().StringVar(&pool, "pool", "", "Warm pool that will serve the bundle")
	cmd.Flags().StringVar(&hac, "hac", "", "Base hac whose digest-pinned image gets the layer")
	cmd.Flags().StringVar(&state, "state", "", "Output directory (default: user cache dir/hypercore/test/POOL)")
	cmd.Flags().StringVar(&name, "name", "localhost/hypercore-test", "Repository name for the baked image")
	cmd.Flags().IntVar(&memory, "memory", 0, "Guest memory in MiB for the written hac (0: keep the base hac's)")
	cmd.Flags().IntVar(&cores, "cores", 0, "Guest vCPUs for the written hac (0: keep the base hac's)")
	cmd.Flags().IntVar(&jobs, "jobs", 0, "Concurrent package compiles (0: CPU count)")
	return cmd
}

// selectPackages narrows the manifest to `go test` package patterns: ./...,
// ./dir and ./dir/... relative to the repository root.
func selectPackages(m *testrun.Manifest, args []string) error {
	if len(args) == 0 {
		return nil
	}
	if len(args) < 2 || args[0] != "go" || args[1] != "test" {
		return errors.New("only `go test` suites are supported: hypercore test -- go test ./...")
	}
	pats := args[2:]
	if len(pats) == 0 {
		pats = []string{"./..."}
	}
	var keep []testrun.Package
	for _, p := range m.Packages {
		for _, pat := range pats {
			if strings.HasPrefix(pat, "-") {
				return fmt.Errorf("go test flags are not supported yet: %s", pat)
			}
			if packageMatches(p.Dir, pat) {
				keep = append(keep, p)
				break
			}
		}
	}
	if len(keep) == 0 {
		return errors.New("no baked package matches the patterns")
	}
	m.Packages = keep
	return nil
}

func packageMatches(dir, pat string) bool {
	pat = strings.TrimPrefix(strings.TrimPrefix(pat, "./"), "/")
	if pat == "..." {
		return true
	}
	if prefix, ok := strings.CutSuffix(pat, "/..."); ok {
		return dir == prefix || strings.HasPrefix(dir, prefix+"/")
	}
	if pat == "" || pat == "." {
		return dir == "."
	}
	return dir == pat
}

func liveLine(p *testrun.Progress, listed, shards int, start time.Time) func() {
	st, err := os.Stderr.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				fmt.Fprintf(os.Stderr, "\r\033[K%s\n", testrun.LiveLine(p, listed, shards, time.Since(start)))
				return
			case <-t.C:
				fmt.Fprintf(os.Stderr, "\r\033[K%s", testrun.LiveLine(p, listed, shards, time.Since(start)))
			}
		}
	}()
	return func() { cancel(); <-done }
}
