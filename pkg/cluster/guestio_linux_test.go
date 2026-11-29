package cluster

import (
	"bytes"
	"github.com/google/uuid"
	"os"
	"path/filepath"
	"testing"
)

func TestGuestStreamsUseFIFOs(t *testing.T) {
	dir := t.TempDir()
	id := uuid.NewString()
	fifoDir := filepath.Join(dir, "fifo")
	if err := os.Mkdir(fifoDir, 0700); err != nil {
		t.Fatal(err)
	}
	streams, err := guestIO(filepath.Join(dir, "logs"), fifoDir)(id)
	if err != nil {
		t.Fatal(err)
	}
	defer streams.Close()
	defer streams.Cancel()
	c := streams.Config()
	for _, f := range []string{c.Stdin, c.Stdout, c.Stderr} {
		info, err := os.Stat(f)
		if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("expected a FIFO for guest IO: %s %v", f, err)
		}
	}
	output := &guestLogWriter{dir: filepath.Join(dir, "logs"), id: id}
	data := bytes.Repeat([]byte("x"), maxLogBytes+64)
	n, err := output.Write(data)
	if n != len(data) || err != nil {
		t.Fatal(n, err)
	}
	b, err := readWorkloadLog(output.dir, id)
	if err != nil || len(b) != maxLogBytes {
		t.Fatal(len(b), err)
	}
	if _, err := prepareLogPath(dir, "../other"); err == nil {
		t.Fatal("invalid guest ID accepted")
	}
}
