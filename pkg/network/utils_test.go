package network

import (
	"net"
	"testing"
)

const routeTable = `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eth0	0100580A	00000000	0005	0	0	0	FFFFFFFF	0	0	0
eth0	0000580A	0100580A	0003	0	0	0	0000FFFF	0	0	0
eth0	00000000	0100580A	0003	0	0	0	00000000	0	0	0
`

func TestGuestPastFirstSlash24KeepsRealGateway(t *testing.T) {
	gw, err := parseDefaultGateway(routeTable)
	if err != nil || gw.String() != "10.88.0.1" {
		t.Fatalf("gateway = %v, %v; want 10.88.0.1", gw, err)
	}
	addr := &net.IPNet{IP: net.ParseIP("10.88.1.7").To4(), Mask: net.CIDRMask(16, 32)}
	if got, want := GuestIPArg(addr, gw), "10.88.1.7::10.88.0.1:255.255.0.0::eth0::1.1.1.1"; got != want {
		t.Fatalf("ip= %q, want %q", got, want)
	}
}

func TestNoDefaultRoute(t *testing.T) {
	if _, err := parseDefaultGateway(routeTable[:len(routeTable)-60]); err == nil {
		t.Fatal("want an error without a default route")
	}
}
