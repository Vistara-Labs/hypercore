package firecracker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRestoreFailureSignals(t *testing.T) {
	dir := t.TempDir()
	if got := RestoreFailureSignals(dir, "."); got != "logs-unavailable" {
		t.Fatal(got)
	}
	content := "Kernel panic - not syncing" + strings.Repeat("x", diagnosticTailBytes) +
		"Buffer I/O error on dev vdb secret data runc create failed"
	if err := os.WriteFile(filepath.Join(dir, "firecracker.stdout"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if got := RestoreFailureSignals(dir, "."); got != "guest-block-io,runc-error" {
		t.Fatal(got)
	}
}
