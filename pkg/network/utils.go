package network

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

func MaskToString(mask net.IPMask) string {
	builder := strings.Builder{}
	for idx, octet := range mask {
		if idx > 0 {
			builder.WriteString(".")
		}
		builder.WriteString(strconv.Itoa(int(octet)))
	}

	return builder.String()
}

func GetLinkMacIP(linkName string) (net.HardwareAddr, net.IP, error) {
	link, err := net.InterfaceByName(linkName)
	if err != nil {
		return net.HardwareAddr{}, net.IP{}, fmt.Errorf("failed to get link %s: %w", linkName, err)
	}

	addrs, err := link.Addrs()
	if err != nil {
		return net.HardwareAddr{}, net.IP{}, fmt.Errorf("failed to get addresses for link %s: %w", linkName, err)
	}

	for _, addr := range addrs {
		ip, ok := addr.(*net.IPNet)
		if ok && ip.IP.To4() != nil {
			return link.HardwareAddr, ip.IP.To4(), nil
		}
	}

	return net.HardwareAddr{}, net.IP{}, fmt.Errorf("no ip addresses found for link %s", linkName)
}

// GetLinkMacIPNet returns the link's MAC and its first IPv4 address together
// with the prefix the network setup (CNI) assigned to it.
func GetLinkMacIPNet(linkName string) (net.HardwareAddr, *net.IPNet, error) {
	link, err := net.InterfaceByName(linkName)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get link %s: %w", linkName, err)
	}
	addrs, err := link.Addrs()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get addresses for link %s: %w", linkName, err)
	}
	for _, addr := range addrs {
		if n, ok := addr.(*net.IPNet); ok && n.IP.To4() != nil {
			return link.HardwareAddr, &net.IPNet{IP: n.IP.To4(), Mask: n.Mask}, nil
		}
	}
	return nil, nil, fmt.Errorf("no ip addresses found for link %s", linkName)
}

// DefaultGateway returns the IPv4 default gateway of this process's network
// namespace (this thread's, which may have joined a netns), from /proc/thread-self/net/route.
func DefaultGateway() (net.IP, error) {
	data, err := os.ReadFile("/proc/thread-self/net/route")
	if err != nil {
		return nil, err
	}
	return parseDefaultGateway(string(data))
}

func parseDefaultGateway(table string) (net.IP, error) {
	for _, line := range strings.Split(table, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		v, err := strconv.ParseUint(f[2], 16, 32)
		if err != nil || v == 0 {
			continue
		}
		// The kernel prints the address as a host-order (little-endian) word.
		return net.IPv4(byte(v), byte(v>>8), byte(v>>16), byte(v>>24)).To4(), nil
	}
	return nil, errors.New("no IPv4 default route")
}

// GuestIPArg builds the kernel ip= value for a guest from the address and
// gateway the network setup assigned, never from the guest address alone.
func GuestIPArg(addr *net.IPNet, gw net.IP) string {
	return fmt.Sprintf("%s::%s:%s::eth0::%s", addr.IP, gw, MaskToString(addr.Mask), "1.1.1.1")
}
