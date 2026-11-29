package network

import (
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
