package shim

import (
	"testing"

	"github.com/containerd/containerd/cio"
)

func TestExecFIFOReleasePreservesOtherProcesses(t *testing.T) {
	shim := &HyperShim{fifos: make(map[string]map[string]cio.Config)}
	for _, id := range []string{"", "a", "b"} {
		if err := shim.addFIFOs("vm", id, cio.Config{}); err != nil {
			t.Fatal(err)
		}
	}
	shim.removeFIFOs("vm", "a")
	if len(shim.fifos["vm"]) != 2 {
		t.Fatal("releasing one process affected other FIFO records")
	}
	if err := shim.addFIFOs("vm", "a", cio.Config{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "a", "b"} {
		shim.removeFIFOs("vm", id)
	}
	if len(shim.fifos) != 0 {
		t.Fatal("leaked FIFO records")
	}
}
