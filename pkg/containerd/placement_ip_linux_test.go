package containerd

import (
	current "github.com/containernetworking/cni/pkg/types/100"
	"net"
	"testing"
)

func TestAllocatedGuestIP(t *testing.T) {
	i := 1
	r := &current.Result{Interfaces: []*current.Interface{{Name: "veth"}, {Name: "eth0", Sandbox: "/run/netns/owned"}}, IPs: []*current.IPConfig{{Interface: &i, Address: net.IPNet{IP: net.IPv4(10, 88, 1, 3)}}}}
	ip, err := allocatedGuestIP(r, "/run/netns/owned")
	if ip != "10.88.1.3" || err != nil {
		t.Fatal(ip, err)
	}
	if _, err := allocatedGuestIP(r, "/run/netns/other"); err == nil {
		t.Fatal("address from other namespace accepted")
	}
	r.IPs[0].Address.IP = net.IPv4(127, 0, 0, 1)
	if _, err := allocatedGuestIP(r, "/run/netns/owned"); err == nil {
		t.Fatal("loopback target accepted")
	}
}
