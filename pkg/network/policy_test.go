package network

import (
	"net/netip"
	"strings"
	"testing"
)

func TestEgressAllowlistParsing(t *testing.T) {
	rules, err := ParseEgressAllowlist(strings.NewReader(`
# model endpoint
203.0.113.10:443
198.51.100.0/24:80   # package mirror
203.0.113.10:443
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 || rules[0].String() != "198.51.100.0/24:80" || rules[1].String() != "203.0.113.10/32:443" {
		t.Fatalf("unexpected rules %v", rules)
	}
	for _, bad := range []string{
		"203.0.113.10", "203.0.113.10:0", "203.0.113.10:70000", "[2001:db8::1]:443", "2001:db8::1:443",
		"169.254.169.254:80", "169.254.0.0/16:80", "127.0.0.1:443", "10.0.0.0/4:443", "0.0.0.0/0:443",
		"203.0.113.10/24:443", "224.0.0.1:443", "host.example:443",
	} {
		if _, err := ParseEgressRule(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestHostRulesDropIPv6BeforeAnyAccept(t *testing.T) {
	text := HostRules([]EgressRule{mustRule(t, "203.0.113.10:443"), mustRule(t, "198.51.100.0/24:80")})
	lines := strings.Split(text, "\n")
	index := func(fragment string) int {
		for i, l := range lines {
			if strings.Contains(l, fragment) {
				return i
			}
		}
		t.Fatalf("missing %q in\n%s", fragment, text)
		return -1
	}
	v6 := index(`meta nfproto ipv6 counter drop comment "guest-ipv6"`)
	reply := index("ct direction reply ct state established accept")
	allow := index("@egress_allow counter accept")
	drop := index(`counter drop comment "guest-default-drop"`)
	if !(v6 < reply && reply < allow && allow < drop) {
		t.Fatalf("rule order wrong:\n%s", text)
	}
	index(`meta oifgroup 47328 meta nfproto ipv6 counter drop`)
	index("add element inet hypercore_microvm egress_allow { 203.0.113.10/32 . 443, 198.51.100.0/24 . 80 }")
	if strings.Contains(HostRules(nil), "add element") {
		t.Fatal("empty allowlist must not add elements")
	}
	if !strings.Contains(HostRules(nil), "flush set inet hypercore_microvm egress_allow") {
		t.Fatal("reapplying the policy must clear stale allowlist entries")
	}
}

func mustRule(t *testing.T, s string) EgressRule {
	t.Helper()
	r, err := ParseEgressRule(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestHostRulesDispatchToGuestChainsBeforeDefaultDrop(t *testing.T) {
	text := HostRules(nil)
	lines := strings.Split(text, "\n")
	find := func(fragment string) int {
		for i, l := range lines {
			if strings.Contains(l, fragment) {
				return i
			}
		}
		t.Fatalf("missing %q in\n%s", fragment, text)
		return -1
	}
	mapDecl := find("add map inet hypercore_microvm vm_dispatch { type ifname : verdict; }")
	reply := find("ct direction reply ct state established accept")
	v6 := find(`comment "guest-ipv6"`)
	dispatch := find("meta iifgroup 47328 iifname vmap @vm_dispatch")
	drop := find(`comment "guest-default-drop"`)
	if !(mapDecl < dispatch && v6 < dispatch && reply < dispatch && dispatch < drop) {
		t.Fatalf("dispatch must come after IPv6 drop and replies, before default drop:\n%s", text)
	}
	if strings.Contains(text, "flush map") {
		t.Fatal("reapplying the host policy must keep per-guest dispatch entries")
	}
}

func TestVMEgressRules(t *testing.T) {
	id := "0f8fad5b-d9cb-469f-a165-70867728950e"
	text, err := VMEgressRules(id, "veth1a2b3c4d", []EgressRule{mustRule(t, "198.51.100.7:443")})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"add chain inet hypercore_microvm vm_0f8fad5b_d9cb_469f_a165_70867728950e",
		"flush chain inet hypercore_microvm vm_0f8fad5b_d9cb_469f_a165_70867728950e",
		"flush set inet hypercore_microvm vmallow_0f8fad5b_d9cb_469f_a165_70867728950e",
		"add element inet hypercore_microvm vmallow_0f8fad5b_d9cb_469f_a165_70867728950e { 198.51.100.7/32 . 443 }",
		`@vmallow_0f8fad5b_d9cb_469f_a165_70867728950e counter accept comment "vm-egress-allow"`,
		`counter drop comment "vm-default-drop"`,
		`add element inet hypercore_microvm vm_dispatch { "veth1a2b3c4d" : jump vm_0f8fad5b_d9cb_469f_a165_70867728950e }`,
	}
	last := -1
	for _, w := range want {
		i := strings.Index(text, w)
		if i < 0 || i < last {
			t.Fatalf("missing or out of order %q in\n%s", w, text)
		}
		last = i
	}
	// The guest chain is fully built before traffic is dispatched to it.
	if !strings.HasSuffix(strings.TrimSpace(text), "jump vm_0f8fad5b_d9cb_469f_a165_70867728950e }") {
		t.Fatalf("dispatch entry must be last:\n%s", text)
	}
	empty, err := VMEgressRules(id, "veth1a2b3c4d", nil)
	if err != nil || strings.Contains(empty, "add element inet hypercore_microvm vmallow_") {
		t.Fatalf("empty list must add no set elements: %v\n%s", err, empty)
	}
	for _, bad := range [][2]string{{"", "veth0"}, {"a b", "veth0"}, {"x;drop", "veth0"}, {id, ""}, {id, `veth"0`}, {id, "veth0123456789abc"}} {
		if _, err := VMEgressRules(bad[0], bad[1], nil); err == nil {
			t.Errorf("accepted id %q link %q", bad[0], bad[1])
		}
	}
	many := make([]EgressRule, MaxEgressRules+1)
	if _, err := VMEgressRules(id, "veth0", many); err == nil {
		t.Error("accepted an oversized list")
	}
}

func TestVMEgressRemoval(t *testing.T) {
	id := "0f8fad5b-d9cb-469f-a165-70867728950e"
	unlink, err := VMEgressUnlink("veth1a2b3c4d")
	if err != nil || unlink != "delete element inet hypercore_microvm vm_dispatch { \"veth1a2b3c4d\" }\n" {
		t.Fatalf("unlink %q %v", unlink, err)
	}
	rm, err := VMEgressRemove(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"flush chain inet hypercore_microvm vm_0f8fad5b", "delete chain inet hypercore_microvm vm_0f8fad5b", "delete set inet hypercore_microvm vmallow_0f8fad5b"} {
		if !strings.Contains(rm, w) {
			t.Fatalf("missing %q in\n%s", w, rm)
		}
	}
	if _, err := VMEgressRemove("../x"); err == nil {
		t.Fatal("accepted a bad ID")
	}
}

func TestParseEgressListAndHostCheck(t *testing.T) {
	rules, err := ParseEgressList([]string{"203.0.113.10:443", "203.0.113.10:443", "198.51.100.0/24:80"})
	if err != nil || len(rules) != 2 || rules[0].String() != "198.51.100.0/24:80" {
		t.Fatalf("%v %v", rules, err)
	}
	if _, err := ParseEgressList([]string{"169.254.169.254:80"}); err == nil {
		t.Fatal("metadata accepted")
	}
	host := []netip.Addr{netip.MustParseAddr("10.0.100.1"), netip.MustParseAddr("2001:db8::1")}
	if err := CheckEgressAgainstHost(rules, host); err != nil {
		t.Fatal(err)
	}
	if err := CheckEgressAgainstHost([]EgressRule{mustRule(t, "10.0.0.0/8:8002")}, host); err == nil {
		t.Fatal("rule covering the host's bridge address accepted")
	}
	if err := CheckEgressAgainstHost([]EgressRule{mustRule(t, "10.0.100.1:443")}, host); err == nil {
		t.Fatal("rule naming a host address accepted")
	}
}
