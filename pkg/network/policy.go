package network

import (
	"bufio"
	"fmt"
	"io"
	"net/netip"
	"os"
	"sort"
	"strconv"
	"strings"
)

// The host veth carries frames from the guest regardless of the guest's source IP.
// Reserve this interface group for Hypercore microVMs. Membership dies with the veth.
const microVMGroup = "47328"

// DefaultEgressAllowFile lists the only IPv4 TCP destinations guests may open,
// one "address[/prefix]:port" per line. A missing file means deny all egress.
const DefaultEgressAllowFile = "/etc/hypercore/egress-allow.conf"

// EgressAllowFileEnv overrides DefaultEgressAllowFile for a host or test run.
const EgressAllowFileEnv = "HYPERCORE_EGRESS_ALLOW_FILE"

// EgressRule admits new guest-initiated IPv4 TCP connections to Prefix:Port.
type EgressRule struct {
	Prefix netip.Prefix
	Port   uint16
}

func (r EgressRule) String() string {
	return fmt.Sprintf("%s:%d", r.Prefix, r.Port)
}

// Destinations the allowlist must never open: the host itself, link-local
// (including cloud metadata at 169.254.169.254), multicast and unspecified.
var forbiddenEgress = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/3"),
}

// ParseEgressRule accepts "a.b.c.d:port" or "a.b.c.d/len:port", IPv4 only.
func ParseEgressRule(entry string) (EgressRule, error) {
	host, portText, ok := strings.Cut(strings.TrimSpace(entry), ":")
	if !ok {
		return EgressRule{}, fmt.Errorf("egress entry %q: expected address[/prefix]:port", entry)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return EgressRule{}, fmt.Errorf("egress entry %q: invalid TCP port", entry)
	}
	var prefix netip.Prefix
	if strings.Contains(host, "/") {
		prefix, err = netip.ParsePrefix(host)
	} else {
		var addr netip.Addr
		addr, err = netip.ParseAddr(host)
		if err == nil {
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
	}
	if err != nil || !prefix.Addr().Is4() || prefix != prefix.Masked() {
		return EgressRule{}, fmt.Errorf("egress entry %q: expected a canonical IPv4 address or prefix (IPv6 egress is always denied)", entry)
	}
	if prefix.Bits() < 8 {
		return EgressRule{}, fmt.Errorf("egress entry %q: prefix is broader than /8", entry)
	}
	for _, f := range forbiddenEgress {
		if f.Overlaps(prefix) {
			return EgressRule{}, fmt.Errorf("egress entry %q overlaps forbidden range %s", entry, f)
		}
	}
	return EgressRule{Prefix: prefix, Port: uint16(port)}, nil
}

// ParseEgressAllowlist reads one entry per line; '#' starts a comment.
func ParseEgressAllowlist(r io.Reader) ([]EgressRule, error) {
	var rules []EgressRule
	seen := map[EgressRule]bool{}
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line, _, _ := strings.Cut(scanner.Text(), "#")
		if strings.TrimSpace(line) == "" {
			continue
		}
		rule, err := ParseEgressRule(line)
		if err != nil {
			return nil, err
		}
		if !seen[rule] {
			seen[rule] = true
			rules = append(rules, rule)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(rules) > 64 {
		return nil, fmt.Errorf("egress allowlist has %d entries; at most 64 are supported", len(rules))
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].String() < rules[j].String() })
	return rules, nil
}

// LoadEgressAllowlist reads the host allowlist. A missing file denies all egress.
func LoadEgressAllowlist() ([]EgressRule, error) {
	path := os.Getenv(EgressAllowFileEnv)
	if path == "" {
		path = DefaultEgressAllowFile
	}
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rules, err := ParseEgressAllowlist(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return rules, nil
}

// HostRules renders the host-netns nftables policy for every microVM uplink.
// It runs as one atomic transaction and is safe to reapply per guest.
//
//   - All IPv6 from a guest is dropped first, including neighbor discovery,
//     router solicitations and replies, so no guest IPv6 configuration or
//     capability matters. A postrouting chain drops IPv6 toward guests.
//   - IPv4 replies to host-initiated connections are accepted.
//   - Guest-initiated IPv4 TCP is accepted only to allowlisted address:port.
//   - Everything else from a guest is counted and dropped.
//
// Prerouting runs after conntrack and before DNAT, so it covers local and
// forwarded destinations and cannot be bypassed by a published port.
func HostRules(allow []EgressRule) string {
	var b strings.Builder
	t := "inet hypercore_microvm"
	fmt.Fprintf(&b, "add table %s\n", t)
	fmt.Fprintf(&b, "add chain %s ingress { type filter hook prerouting priority -150; policy accept; }\n", t)
	fmt.Fprintf(&b, "add chain %s egress { type filter hook postrouting priority 150; policy accept; }\n", t)
	fmt.Fprintf(&b, "add set %s egress_allow { type ipv4_addr . inet_service; flags interval; }\n", t)
	fmt.Fprintf(&b, "flush chain %s ingress\n", t)
	fmt.Fprintf(&b, "flush chain %s egress\n", t)
	fmt.Fprintf(&b, "flush set %s egress_allow\n", t)
	if len(allow) > 0 {
		elems := make([]string, len(allow))
		for i, r := range allow {
			elems[i] = fmt.Sprintf("%s . %d", r.Prefix, r.Port)
		}
		fmt.Fprintf(&b, "add element %s egress_allow { %s }\n", t, strings.Join(elems, ", "))
	}
	g := "meta iifgroup " + microVMGroup
	fmt.Fprintf(&b, "add rule %s ingress %s meta nfproto ipv6 counter drop comment \"guest-ipv6\"\n", t, g)
	fmt.Fprintf(&b, "add rule %s ingress %s ct direction reply ct state established accept\n", t, g)
	fmt.Fprintf(&b, "add rule %s ingress %s ip daddr . tcp dport @egress_allow counter accept comment \"guest-egress-allow\"\n", t, g)
	fmt.Fprintf(&b, "add rule %s ingress %s counter drop comment \"guest-default-drop\"\n", t, g)
	fmt.Fprintf(&b, "add rule %s egress meta oifgroup %s meta nfproto ipv6 counter drop comment \"to-guest-ipv6\"\n", t, microVMGroup)
	return b.String()
}
