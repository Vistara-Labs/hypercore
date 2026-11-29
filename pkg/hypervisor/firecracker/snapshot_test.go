package firecracker

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"vistara-node/pkg/models"
)

func TestSnapshotInputsBindTheGuestAndVMM(t *testing.T) {
	dir := t.TempDir()
	kernel := filepath.Join(dir, "kernel")
	root := filepath.Join(dir, "root")
	bin := filepath.Join(dir, "vmm")
	for _, path := range []string{kernel, root, bin} {
		if err := os.WriteFile(path, []byte("base"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	spec := models.MicroVMSpec{VCPU: 1, MemoryInMb: 512, Kernel: kernel, RootfsPath: root}
	before, err := snapshotInputs(bin, spec, 4096)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	after, err := snapshotInputs(bin, spec, 4096)
	if err != nil || before.RootfsSHA256 == after.RootfsSHA256 {
		t.Fatalf("changed rootfs identity: %v", err)
	}
	if _, err := snapshotInputs(bin, spec, 513); err == nil {
		t.Fatal("accepted misaligned disk")
	}
	for _, name := range []string{"../other", ".", "/etc", ""} {
		if _, err := poolDirectory(name); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
}

func TestSnapshotAPIErrorsAndBody(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "api.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PATCH" || r.URL.Path != "/vm" {
			http.Error(w, "bad route", 400)
			return
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["state"] != "Paused" {
			http.Error(w, "invalid state", 400)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	go server.Serve(ln)
	defer server.Close()
	v := snapshotVMM{api: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}}
	defer v.api.CloseIdleConnections()
	if err := v.request(context.Background(), "PATCH", "/vm", map[string]string{"state": "Paused"}); err != nil {
		t.Fatal(err)
	}
	if err := v.request(context.Background(), "PATCH", "/vm", map[string]string{}); err == nil {
		t.Fatal("ignored VMM API error")
	}
}
