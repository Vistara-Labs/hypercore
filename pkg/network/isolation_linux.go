package network

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
)

// Host sysctls for the guest's host-side veth. IPv6 stays enabled there so
// the host filter can observe and count dropped guest IPv6; it must never
// learn routes or addresses from a guest.
var hostUplinkSysctls = map[string]string{
	"accept_ra":        "0",
	"autoconf":         "0",
	"accept_redirects": "0",
	"forwarding":       "0",
}

func writeSysctl(path, value string) error {
	if err := os.WriteFile(path, []byte(value), 0o644); err != nil {
		return fmt.Errorf("set %s=%s: %w", path, value, err)
	}
	return nil
}

func IsolateMicroVM(ctx context.Context, netnsPath, ifName string) error {
	allow, err := LoadEgressAllowlist()
	if err != nil {
		return fmt.Errorf("load egress allowlist: %w", err)
	}
	var peerIndex int
	err = ns.WithNetNSPath(netnsPath, func(_ ns.NetNS) error {
		link, err := netlink.LinkByName(ifName)
		if err != nil {
			return err
		}
		veth, ok := link.(*netlink.Veth)
		if !ok {
			return fmt.Errorf("expected a veth at %s", ifName)
		}
		peerIndex, err = netlink.VethPeerIndex(veth)
		if err != nil {
			return err
		}
		// The CNI netns only redirects frames between the TAP and the veth at
		// tc; it has no IPv6 role. Disable its IPv6 stack so it neither answers
		// nor originates neighbor discovery. /proc/sys/net follows this thread.
		for _, name := range []string{"all", "default"} {
			if err := writeSysctl("/proc/sys/net/ipv6/conf/"+name+"/disable_ipv6", "1"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("locate microVM uplink: %w", err)
	}
	peer, err := netlink.LinkByIndex(peerIndex)
	if err != nil {
		return err
	}
	if peer.Type() != "veth" {
		return fmt.Errorf("unexpected host uplink type %s", peer.Type())
	}
	name := peer.Attrs().Name
	for key, value := range hostUplinkSysctls {
		path := "/proc/sys/net/ipv6/conf/" + name + "/" + key
		if _, err := os.Stat(path); os.IsNotExist(err) {
			continue // host kernel without IPv6: nothing to configure
		}
		if err := writeSysctl(path, value); err != nil {
			return err
		}
	}

	// Install the rules atomically before marking the link and starting the guest.
	nft := exec.CommandContext(ctx, "nft", "-f", "-")
	nft.Stdin = strings.NewReader(HostRules(allow))
	if out, err := nft.CombinedOutput(); err != nil {
		return fmt.Errorf("install microVM firewall: %w: %s", err, out)
	}
	if out, err := exec.CommandContext(ctx, "ip", "link", "set", "dev", name, "group", microVMGroup).CombinedOutput(); err != nil {
		return fmt.Errorf("protect microVM uplink: %w: %s", err, out)
	}
	return nil
}
