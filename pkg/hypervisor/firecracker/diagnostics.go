package firecracker

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const diagnosticTailBytes = 64 * 1024

// RestoreFailureSignals reads only the tail of this VMM's private logs. Guest
// console data is untrusted; only fixed, low-cardinality labels leave here.
func RestoreFailureSignals(stateRoot, vmID string) string {
	var tail []byte
	readable := false
	for _, name := range []string{"firecracker.stdout", "firecracker.stderr"} {
		file, err := os.OpenFile(filepath.Join(stateRoot, vmID, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			continue
		}
		st, err := file.Stat()
		if err == nil && st.Mode().IsRegular() {
			size := min(st.Size(), int64(diagnosticTailBytes))
			data := make([]byte, size)
			n, _ := file.ReadAt(data, st.Size()-size)
			readable = true
			tail = append(tail, '\n')
			tail = append(tail, bytes.ToLower(data[:n])...)
		}
		file.Close()
	}
	if !readable {
		return "logs-unavailable"
	}
	var signals []string
	for _, candidate := range []struct {
		label    string
		patterns []string
	}{
		{"kernel-panic", []string{"kernel panic - not syncing"}},
		{"kernel-oops", []string{"oops:", "bug: unable to handle"}},
		{"guest-oom", []string{"out of memory: killed process", "oom-kill:"}},
		{"guest-block-io", []string{"buffer i/o error on dev", "i/o error, dev vdb", "blk_update_request: i/o error"}},
		{"guest-filesystem-error", []string{"ext4-fs error", "ext4-fs (vdb): unable", "bad magic number in super-block"}},
		{"agent-unit-exit", []string{"firecracker-agent.service: main process exited", "firecracker-containerd-agent.service: main process exited"}},
		{"agent-panic", []string{"panic: runtime error:", "fatal error: concurrent map"}},
		{"runc-error", []string{"runc create failed", "runc run failed", "unable to start container process"}},
		{"vsock-reset", []string{"vsock: transport reset"}},
	} {
		for _, pattern := range candidate.patterns {
			if bytes.Contains(tail, []byte(pattern)) {
				signals = append(signals, candidate.label)
				break
			}
		}
	}
	if len(signals) == 0 {
		return "no-known-pattern"
	}
	return strings.Join(signals, ",")
}
