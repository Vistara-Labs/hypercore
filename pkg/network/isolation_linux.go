package network

import (
	"context"
	"fmt"
	"net/netip"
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
	if err := runNFT(ctx, HostRules(allow)); err != nil {
		return fmt.Errorf("install microVM firewall: %w", err)
	}
	// A veth name can be reused; never let a new guest inherit the dispatch
	// entry of an earlier guest whose cleanup did not run. Absent is fine.
	if unlink, err := VMEgressUnlink(name); err == nil {
		_ = runNFT(ctx, unlink)
	}
	if out, err := exec.CommandContext(ctx, "ip", "link", "set", "dev", name, "group", microVMGroup).CombinedOutput(); err != nil {
		return fmt.Errorf("protect microVM uplink: %w: %s", err, out)
	}
	return nil
}

func runNFT(ctx context.Context, rules string) error {
	nft := exec.CommandContext(ctx, "nft", "-f", "-")
	nft.Stdin = strings.NewReader(rules)
	if out, err := nft.CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// HostUplink returns the name of the host-side veth for the guest interface
// ifName inside netnsPath.
func HostUplink(netnsPath, ifName string) (string, error) {
	var peerIndex int
	err := ns.WithNetNSPath(netnsPath, func(_ ns.NetNS) error {
		link, err := netlink.LinkByName(ifName)
		if err != nil {
			return err
		}
		veth, ok := link.(*netlink.Veth)
		if !ok {
			return fmt.Errorf("expected a veth at %s", ifName)
		}
		peerIndex, err = netlink.VethPeerIndex(veth)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("locate microVM uplink: %w", err)
	}
	peer, err := netlink.LinkByIndex(peerIndex)
	if err != nil {
		return "", err
	}
	if peer.Type() != "veth" {
		return "", fmt.Errorf("unexpected host uplink type %s", peer.Type())
	}
	return peer.Attrs().Name, nil
}

func hostAddrs() ([]netip.Addr, error) {
	addrs, err := netlink.AddrList(nil, netlink.FAMILY_V4)
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range addrs {
		if ip, ok := netip.AddrFromSlice(a.IP.To4()); ok {
			out = append(out, ip)
		}
	}
	return out, nil
}

// ApplyVMEgress gives guest id, whose host veth is link, its own egress
// allowlist on top of the host policy. Rules may not reach a host address.
func ApplyVMEgress(ctx context.Context, id, link string, allow []EgressRule) error {
	host, err := hostAddrs()
	if err != nil {
		return fmt.Errorf("list host addresses: %w", err)
	}
	if err := CheckEgressAgainstHost(allow, host); err != nil {
		return err
	}
	rules, err := VMEgressRules(id, link, allow)
	if err != nil {
		return err
	}
	if unlink, err := VMEgressUnlink(link); err == nil {
		_ = runNFT(ctx, unlink) // absent unless a stale entry survived
	}
	if err := runNFT(ctx, rules); err != nil {
		return fmt.Errorf("install guest egress allowlist: %w", err)
	}
	return nil
}

// RemoveVMEgress deletes guest id's dispatch entry, chain and set.
func RemoveVMEgress(ctx context.Context, id, link string) error {
	remove, err := VMEgressRemove(id)
	if err != nil {
		return err
	}
	if unlink, err := VMEgressUnlink(link); err == nil {
		_ = runNFT(ctx, unlink) // the entry must go before the chain it jumps to
	}
	if err := runNFT(ctx, remove); err != nil {
		return fmt.Errorf("remove guest egress allowlist: %w", err)
	}
	return nil
}
