package containerd

import (
	"slices"
	"testing"

	"github.com/containernetworking/cni/libcni"

	"vistara-node/pkg/models"
)

func TestNetworkCleanupInputs(t *testing.T) {
	const id = "example-task"
	const path = "/run/netns/cni-390d549e-8e73-48c8-b6c5-a5239f38360c"
	for _, path := range []string{"/run/netns/default", "/proc/1/ns/net", "/run/netns/../netns/cni-390d549e-8e73-48c8-b6c5-a5239f38360c"} {
		if generatedNamespacePath(path) {
			t.Fatalf("accepted unmanaged mount path %q", path)
		}
	}
	if !generatedNamespacePath(path) {
		t.Fatalf("rejected managed path %q", path)
	}

	attachment := &libcni.NetworkAttachment{ContainerID: id, Network: "hypercore-cni", IfName: "eth0", NetNS: path}
	items := []*libcni.NetworkAttachment{attachment}
	if !hasLegacyAttachment(items, id, path) || hasLegacyAttachment(items, "other-task", path) || hasLegacyAttachment(items, id, "/run/netns/other") {
		t.Fatal("legacy ownership must match task and namespace")
	}
	attachment.IfName = "other"
	if hasLegacyAttachment(items, id, path) {
		t.Fatal("accepted unrelated CNI interface")
	}

	for _, tc := range []struct {
		runtime string
		plugins []string
	}{
		{"hypercore.example", []string{"ptp", "firewall", "tc-redirect-tap"}},
		{"io.containerd.runc.v2", []string{"ptp", "firewall"}},
	} {
		_, list, conf := containerNetwork(id, path, tc.runtime)
		var chain []string
		for _, plugin := range list.Plugins {
			chain = append(chain, plugin.Network.Type)
		}
		if !slices.Equal(chain, tc.plugins) || conf.NetNS != path || conf.ContainerID != id {
			t.Fatalf("incorrect CNI configuration for %s: %v %+v", tc.runtime, chain, conf)
		}
	}
}

func TestNetworklessRestoreAdmission(t *testing.T) {
	var opts CreateContainerOpts
	opts.Runtime.Name = "hypercore.example"
	spec := &models.MicroVMSpec{Provider: "firecracker"}
	opts.Runtime.Options = spec
	if isNetworklessRestore(opts) {
		t.Fatal("cold boot lost its network")
	}
	spec.RestorePool = "test"
	if !isNetworklessRestore(opts) {
		t.Fatal("restore requested unused CNI resources")
	}
	spec.Provider = "cloudhypervisor"
	if isNetworklessRestore(opts) {
		t.Fatal("unexpected provider bypassed the CNI")
	}
	spec.Provider = "firecracker"
	opts.Runtime.Name = "io.containerd.runc.v2"
	if isNetworklessRestore(opts) {
		t.Fatal("incorrect runtime bypassed the CNI")
	}
}
