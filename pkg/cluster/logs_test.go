package cluster

import (
	"bytes"
	"errors"
	"golang.org/x/sys/unix"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const logTestID = "b1e05ca2-6fb0-4987-a393-e7f5d2858cf2"

func TestWorkloadLogsRequireUUIDAndPreserveBytes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	for _, id := range []string{"", "bad", strings.ToUpper(logTestID), "../" + logTestID, logTestID + "/child"} {
		if _, err := prepareLogPath(dir, id); !errors.Is(err, errLogID) {
			t.Fatalf("prepare returned %v", err)
		}
		if _, err := readWorkloadLog(dir, id); !errors.Is(err, errLogID) {
			t.Fatalf("read returned %v", err)
		}
	}
	path, err := prepareLogPath(dir, logTestID)
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("first line\n\"quoted\"\n")
	if err := os.WriteFile(path, want, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareLogPath(dir, logTestID); err != nil {
		t.Fatal(err)
	}
	got, err := readWorkloadLog(dir, logTestID)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("log mismatch %q %v", got, err)
	}
	if err := os.Truncate(path, maxLogBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := readWorkloadLog(dir, logTestID); !errors.Is(err, errLogTooLarge) {
		t.Fatalf("oversize file: %v", err)
	}
	if _, err := boundedLog(strings.NewReader("four"), 3); !errors.Is(err, errLogTooLarge) {
		t.Fatalf("oversize response: %v", err)
	}
}

func TestWorkloadLogsRejectLinksAndUnsafeFiles(t *testing.T) {
	for _, kind := range []string{"symlink dir", "writable dir", "symlink file", "hardlinked file", "writable file", "FIFO", "directory"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			dir := filepath.Join(base, "logs")
			path, err := prepareLogPath(dir, logTestID)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink dir":
				link := filepath.Join(base, "link")
				err = os.Symlink(dir, link)
				dir = link
			case "writable dir":
				err = os.Chmod(dir, 0777)
			case "symlink file":
				if err = os.Rename(path, path+".other"); err == nil {
					err = os.Symlink(path+".other", path)
				}
			case "hardlinked file":
				err = os.Link(path, path+".other")
			case "writable file":
				err = os.Chmod(path, 0666)
			case "FIFO":
				if err = os.Remove(path); err == nil {
					err = unix.Mkfifo(path, 0600)
				}
			case "directory":
				if err = os.Remove(path); err == nil {
					err = os.Mkdir(path, 0700)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := readWorkloadLog(dir, logTestID); !errors.Is(err, errLogUnavailable) {
				t.Fatalf("unsafe file accepted: %v", err)
			}
			if _, err := prepareLogPath(dir, logTestID); !errors.Is(err, errLogUnavailable) {
				t.Fatalf("unsafe log sink accepted: %v", err)
			}
		})
	}
}
