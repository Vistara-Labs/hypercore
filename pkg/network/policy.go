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

// MaxEgressRules bounds one allowlist, host-wide or per guest.
const MaxEgressRules = 64

// ParseEgressAllowlist reads one entry per line; '#' starts a comment.
func ParseEgressAllowlist(r io.Reader) ([]EgressRule, error) {
	var entries []string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line, _, _ := strings.Cut(scanner.Text(), "#")
		if strings.TrimSpace(line) != "" {
			entries = append(entries, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return ParseEgressList(entries)
}

// ParseEgressList parses, deduplicates and sorts allowlist entries, such as a
// per-guest list sent with a create request.
func ParseEgressList(entries []string) ([]EgressRule, error) {
	var rules []EgressRule
	seen := map[EgressRule]bool{}
	for _, e := range entries {
		rule, err := ParseEgressRule(e)
		if err != nil {
			return nil, err
		}
		if !seen[rule] {
			seen[rule] = true
			rules = append(rules, rule)
		}
	}
	if len(rules) > MaxEgressRules {
		return nil, fmt.Errorf("egress allowlist has %d entries; at most %d are supported", len(rules), MaxEgressRules)
	}
	sort.Slice(rules, func(i, j int) bool { return rules[i].String() < rules[j].String() })
	return rules, nil
}

// CheckEgressAgainstHost rejects a rule that would reach one of the host's own
// addresses, such as the API port on the uplink or the guest bridge gateway.
// The forbidden ranges cover loopback and metadata; this covers the rest.
func CheckEgressAgainstHost(rules []EgressRule, host []netip.Addr) error {
	for _, r := range rules {
		for _, a := range host {
			if a.Is4() && r.Prefix.Contains(a) {
				return fmt.Errorf("egress entry %s covers host address %s", r, a)
			}
		}
	}
	return nil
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
	// Per-guest allowlists live in their own chains, reached through this map
	// keyed by the guest's host veth. Reapplying the host policy keeps them.
	fmt.Fprintf(&b, "add map %s %s { type ifname : verdict; }\n", t, vmDispatch)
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
	fmt.Fprintf(&b, "add rule %s ingress %s iifname vmap @%s\n", t, g, vmDispatch)
	fmt.Fprintf(&b, "add rule %s ingress %s counter drop comment \"guest-default-drop\"\n", t, g)
	fmt.Fprintf(&b, "add rule %s egress meta oifgroup %s meta nfproto ipv6 counter drop comment \"to-guest-ipv6\"\n", t, microVMGroup)
	return b.String()
}

const (
	nftTable   = "inet hypercore_microvm"
	vmDispatch = "vm_dispatch"
)

// vmName turns a container ID into an nft identifier.
func vmName(prefix, id string) (string, error) {
	if len(id) == 0 || len(id) > 64 {
		return "", fmt.Errorf("invalid guest ID %q", id)
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return "", fmt.Errorf("invalid guest ID %q", id)
		}
	}
	return prefix + strings.ReplaceAll(id, "-", "_"), nil
}

func checkLink(link string) error {
	if link == "" || len(link) > 15 || strings.ContainsAny(link, "\" \t\n/\\") {
		return fmt.Errorf("invalid host link name %q", link)
	}
	return nil
}

// VMEgressRules renders one guest's allowlist on top of the host policy. The
// guest's traffic, identified by the host veth it arrives on, jumps to its own
// chain: an allowlisted IPv4 TCP destination is counted and accepted, anything
// else is counted and dropped. IPv6, replies and the host allowlist are decided
// before the jump, so a per-guest list can only widen TCP egress, and only to
// destinations ParseEgressRule accepts. Apply it after HostRules.
func VMEgressRules(id, link string, allow []EgressRule) (string, error) {
	chain, err := vmName("vm_", id)
	if err != nil {
		return "", err
	}
	set, _ := vmName("vmallow_", id)
	if err := checkLink(link); err != nil {
		return "", err
	}
	if len(allow) > MaxEgressRules {
		return "", fmt.Errorf("egress allowlist has %d entries; at most %d are supported", len(allow), MaxEgressRules)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "add chain %s %s\n", nftTable, chain)
	fmt.Fprintf(&b, "flush chain %s %s\n", nftTable, chain)
	fmt.Fprintf(&b, "add set %s %s { type ipv4_addr . inet_service; flags interval; }\n", nftTable, set)
	fmt.Fprintf(&b, "flush set %s %s\n", nftTable, set)
	if len(allow) > 0 {
		elems := make([]string, len(allow))
		for i, r := range allow {
			elems[i] = fmt.Sprintf("%s . %d", r.Prefix, r.Port)
		}
		fmt.Fprintf(&b, "add element %s %s { %s }\n", nftTable, set, strings.Join(elems, ", "))
	}
	fmt.Fprintf(&b, "add rule %s %s ip daddr . tcp dport @%s counter accept comment \"vm-egress-allow\"\n", nftTable, chain, set)
	fmt.Fprintf(&b, "add rule %s %s counter drop comment \"vm-default-drop\"\n", nftTable, chain)
	fmt.Fprintf(&b, "add element %s %s { \"%s\" : jump %s }\n", nftTable, vmDispatch, link, chain)
	return b.String(), nil
}

// VMEgressUnlink renders the removal of whatever dispatch entry a host link
// has. A new guest's veth may reuse a name, so isolation clears it first.
func VMEgressUnlink(link string) (string, error) {
	if err := checkLink(link); err != nil {
		return "", err
	}
	return fmt.Sprintf("delete element %s %s { \"%s\" }\n", nftTable, vmDispatch, link), nil
}

// VMEgressRemove renders the removal of one guest's chain and set. Run
// VMEgressUnlink for its link first, in the same transaction or before.
func VMEgressRemove(id string) (string, error) {
	chain, err := vmName("vm_", id)
	if err != nil {
		return "", err
	}
	set, _ := vmName("vmallow_", id)
	return fmt.Sprintf("flush chain %[1]s %[2]s\ndelete chain %[1]s %[2]s\ndelete set %[1]s %[3]s\n", nftTable, chain, set), nil
}
