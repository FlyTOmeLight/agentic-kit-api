package browserpolicy

import (
	"net/netip"
	"strings"
	"testing"
)

func TestNavigationURL(t *testing.T) {
	strict := Policy{
		AllowedDomains: []string{"*.Example.com."},
		BlockedDomains: []string{"deny.example.com"},
		AllowHTTP:      true,
	}
	for _, tc := range []struct {
		url    string
		policy Policy
		allow  bool
	}{
		{url: "https://example.com/path?q=book", policy: Policy{}, allow: true},
		{url: "https://PUBLIC.Example.com.:443/", policy: strict, allow: true},
		{url: "http://public.example.com:80/", policy: strict, allow: true},
		{url: "http://example.com/", policy: Policy{}, allow: false},
		{url: "https://example.com/", policy: strict, allow: false},
		{url: "https://a.b.example.com/", policy: strict, allow: false},
		{url: "https://deny.example.com/", policy: strict, allow: false},
		{url: "https://deny.example.com/", policy: Policy{BlockedDomains: []string{"*.example.com"}}, allow: false},
		{url: "https://127.0.0.1/", policy: Policy{}, allow: false},
		{url: "https://[::ffff:127.0.0.1]/", policy: Policy{}, allow: false},
		{url: "https://2130706433/", policy: Policy{}, allow: false},
		{url: "https://0x7f.0.0.0x1/", policy: Policy{}, allow: false},
		{url: "https://0177.1/", policy: Policy{}, allow: false},
		{url: "https://metadata.google.internal/", policy: Policy{}, allow: false},
		{url: "https://kubernetes.default/", policy: Policy{}, allow: false},
		{url: "https://user@example.com/", policy: Policy{}, allow: false},
		{url: "https://example.com:8443/", policy: Policy{}, allow: false},
		{url: "http://public.example.com:443/", policy: strict, allow: false},
		{url: "https://example.com/?%61ccess_token=secret", policy: Policy{}, allow: false},
		{url: "https://example.com/?value=sk-abcdefghijklmnop", policy: Policy{}, allow: false},
		{url: "https://example.com/?x=a;token=b", policy: Policy{}, allow: false},
		{url: "https://example.com/?value=%aa%", policy: Policy{}, allow: false},
		{url: "file:///workspace/", policy: Policy{}, allow: false},
		{url: "wss://example.com/", policy: Policy{}, allow: false},
	} {
		t.Run(tc.url, func(t *testing.T) {
			if _, err := ValidateNavigationURL(tc.url, tc.policy); (err == nil) != tc.allow {
				t.Fatalf("allow = %t, got %v", tc.allow, err)
			}
		})
	}
}

func TestDomainRulesAndLimits(t *testing.T) {
	for _, rule := range []string{"", "*", "*.*.example.com", "https://example.com", "example.com:443", "a@example.com", "example.com/path", "localhost", "a.localhost", "system.local", "a.svc", "a.cluster.local", "a.home.arpa", "127.1", "0x7f000001", "[::1]", strings.Repeat("a", 64) + ".com"} {
		if _, err := ValidateDomainRule(rule); err == nil {
			t.Errorf("accepted %q", rule)
		}
	}
	p := Policy{AllowedDomains: []string{"*.Example.COM."}, BlockedDomains: []string{"blocked.Example.COM."}}
	if got, err := ValidateDomainRule(p.AllowedDomains[0]); got != "*.example.com" || err != nil {
		t.Fatalf("domain = %q, %v", got, err)
	}
	if ValidateHost("blocked.example.com.", p) == nil || ValidateHost("public.example.com", p) != nil ||
		ValidateHost("example.org", Policy{}) != nil {
		t.Fatal("effective host policy is incorrect")
	}
	got := p.Normalized()
	if got.MaxTimeoutSec != 30 || got.MaxTabs != 5 || got.MaxSnapshotBytes != 16384 ||
		got.AllowedDomains[0] != "*.example.com" ||
		got.BlockedDomains[0] != "blocked.example.com" {
		t.Fatalf("normalized policy = %+v", got)
	}
	got.AllowedDomains[0], got.BlockedDomains[0] = "a.example.com", "b.example.com"
	if p.AllowedDomains[0] == got.AllowedDomains[0] || p.BlockedDomains[0] == got.BlockedDomains[0] {
		t.Fatal("normalization shares caller policy storage")
	}
	for _, invalid := range []Policy{{MaxTimeoutSec: 121}, {MaxTimeoutSec: -1}, {MaxTabs: 11}, {MaxSnapshotBytes: 1023}, {MaxSnapshotBytes: 32769}, {AllowedDomains: make([]string, 101)}} {
		if ValidatePolicy(invalid) == nil {
			t.Errorf("accepted invalid policy %+v", invalid)
		}
	}
}

func TestPublicAddr(t *testing.T) {
	for _, raw := range strings.Fields("0.2.3.4 127.0.0.1 10.1.2.3 172.16.0.1 192.168.0.1 169.254.169.254 100.64.0.1 192.0.0.1 192.0.2.1 192.88.99.1 198.18.0.1 198.51.100.1 203.0.113.1 224.0.0.1 240.0.0.1 255.255.255.255 :: ::1 ::1:2 fc00::1 fe80::1 ff00::1 ::ffff:127.0.0.1 100::1 2001:db8::1 2002:7f00:1::1 64:ff9b::7f00:1 64:ff9b:1::1") {
		if IsPublicAddr(netip.MustParseAddr(raw)) {
			t.Errorf("accepted non-public address %s", raw)
		}
	}
	for _, raw := range []string{"1.1.1.1", "::ffff:1.1.1.1", "2606:4700:4700::1111"} {
		if !IsPublicAddr(netip.MustParseAddr(raw)) {
			t.Errorf("rejected public address %s", raw)
		}
	}
}
