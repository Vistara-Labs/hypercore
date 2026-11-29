package testrun

import (
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

// Exec request bodies are capped at 256 KiB by the API; leave room for JSON.
const maxScriptBytes = 200 << 10

// TailBytes bounds the output a failing unit sends back.
const TailBytes = 64 << 10

// ScriptOptions are the per-run flags passed to every test binary.
type ScriptOptions struct {
	TestTimeout time.Duration // -test.timeout for each unit
	Parallel    int           // -test.parallel, 0 for the binary's default
	Root        string        // bundle location, default GuestRoot
	Tmp         string        // scratch directory, default /tmp/hct
}

// Script returns the shell program that runs one shard in one exec. Only
// top-level results, unit markers and panics stream back while the shard
// runs; a unit that exits non-zero also sends the bounded tail of its output.
func Script(m *Manifest, s Shard, o ScriptOptions) (string, error) {
	root, tmp := o.Root, o.Tmp
	if root == "" {
		root = GuestRoot
	}
	if tmp == "" {
		tmp = "/tmp/hct"
	}
	log := shellQuote(tmp + "/u.log")
	var b strings.Builder
	fmt.Fprintf(&b, "mkdir -p %s || exit 1\n", shellQuote(tmp))
	for i, u := range s.Units {
		p := m.Packages[u.Pkg]
		flags := []string{"-test.v", "-test.count=1"}
		if o.TestTimeout > 0 {
			flags = append(flags, "-test.timeout="+o.TestTimeout.String())
		}
		if o.Parallel > 0 {
			flags = append(flags, fmt.Sprintf("-test.parallel=%d", o.Parallel))
		}
		if len(u.Run) > 0 {
			flags = append(flags, "-test.run", shellQuote(namePattern(u.Run)))
		}
		if len(u.Skip) > 0 {
			flags = append(flags, "-test.skip", shellQuote(namePattern(u.Skip)))
		}
		dir := path.Join(root, "repo", p.Dir)
		bin := path.Join(root, "bin", p.Binary)
		fmt.Fprintf(&b, "cd %s 2>/dev/null || cd %s\n", shellQuote(dir), shellQuote(tmp))
		fmt.Fprintf(&b, "printf '=hct-start %d\\n'\n", i)
		fmt.Fprintf(&b, "{ %s %s 2>&1; printf '\\n=hct-exit %d %%d\\n' $?; } | tee %s | "+
			"awk '/^(--- (PASS|FAIL|SKIP): |panic: |=hct-exit )/ { print; fflush() }'\n",
			shellQuote(bin), strings.Join(flags, " "), i, log)
		fmt.Fprintf(&b, "rc=$(sed -n 's/^=hct-exit %d //p' %s | tail -n 1)\n", i, log)
		fmt.Fprintf(&b, "if [ \"$rc\" != 0 ]; then printf '=hct-tail %d\\n'; tail -c %d %s | grep -v '^=hct-'; printf '\\n=hct-endtail %d\\n'; fi\n",
			i, TailBytes, log, i)
	}
	b.WriteString("exit 0\n")
	if b.Len() > maxScriptBytes {
		return "", fmt.Errorf("shard script is %d bytes, over the %d byte exec limit; use more shards", b.Len(), maxScriptBytes)
	}
	return b.String(), nil
}

// namePattern matches exactly the given top-level test names.
func namePattern(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = regexp.QuoteMeta(n)
	}
	return "^(" + strings.Join(q, "|") + ")$"
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
