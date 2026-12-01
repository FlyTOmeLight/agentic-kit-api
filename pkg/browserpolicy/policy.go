// Package browserpolicy validates the browser's URL and network boundaries.
package browserpolicy

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

type Policy struct {
	AllowedDomains   []string `json:"allowedDomains,omitempty"`
	BlockedDomains   []string `json:"blockedDomains,omitempty"`
	AllowHTTP        bool     `json:"allowHTTP,omitempty"`
	MaxTimeoutSec    int      `json:"maxTimeoutSec,omitempty"`
	MaxTabs          int      `json:"maxTabs,omitempty"`
	MaxSnapshotBytes int      `json:"maxSnapshotBytes,omitempty"`
}

func (p Policy) Clone() Policy {
	p.AllowedDomains = slices.Clone(p.AllowedDomains)
	p.BlockedDomains = slices.Clone(p.BlockedDomains)
	return p
}

func (p Policy) Normalized() Policy {
	p = p.Clone()
	for _, domains := range [][]string{p.AllowedDomains, p.BlockedDomains} {
		for i, domain := range domains {
			domains[i] = canonicalDomain(domain)
		}
	}
	if p.MaxTimeoutSec == 0 {
		p.MaxTimeoutSec = 30
	}
	if p.MaxTabs == 0 {
		p.MaxTabs = 5
	}
	if p.MaxSnapshotBytes == 0 {
		p.MaxSnapshotBytes = 16384
	}
	return p
}

var (
	labelPattern    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	numberLabel     = regexp.MustCompile(`^(?:[0-9]+|0x[0-9a-f]*)$`)
	secretValue     = regexp.MustCompile(`sk-[A-Za-z0-9]{16,}`)
	reservedDomains = []string{
		"localhost",
		"local",
		"internal",
		"svc",
		"cluster.local",
		"home.arpa",
		"kubernetes.default",
	}
)

func canonicalDomain(raw string) string {
	return strings.TrimSuffix(strings.ToLower(raw), ".")
}

func ValidateDomainRule(rule string) (string, error) {
	if !validHost(canonicalDomain(strings.TrimPrefix(rule, "*."))) {
		return "", errors.New("invalid browser domain rule")
	}
	return canonicalDomain(rule), nil
}

func validHost(host string) bool {
	labels := strings.Split(host, ".")
	if len(host) > 253 || len(labels) < 2 || numberLabel.MatchString(labels[len(labels)-1]) {
		return false
	}
	for _, label := range labels {
		if !labelPattern.MatchString(label) {
			return false
		}
	}
	for _, suffix := range reservedDomains {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return false
		}
	}
	return true
}

func ValidatePolicy(p Policy) error {
	for _, domains := range [][]string{p.AllowedDomains, p.BlockedDomains} {
		if len(domains) > 100 {
			return errors.New("too many browser domain rules")
		}
		for _, rule := range domains {
			if _, err := ValidateDomainRule(rule); err != nil {
				return err
			}
		}
	}
	p = p.Normalized()
	if p.MaxTimeoutSec < 1 || p.MaxTimeoutSec > 120 || p.MaxTabs < 1 || p.MaxTabs > 10 ||
		p.MaxSnapshotBytes < 1024 || p.MaxSnapshotBytes > 32768 {
		return errors.New("invalid browser policy limits")
	}
	return nil
}

func ValidateHost(host string, p Policy) error {
	host = canonicalDomain(host)
	if !validHost(host) {
		return errors.New("invalid browser host")
	}
	if matchesAny(host, p.BlockedDomains) || (len(p.AllowedDomains) > 0 && !matchesAny(host, p.AllowedDomains)) {
		return errors.New("browser host excluded by policy")
	}
	return nil
}

func matchesAny(host string, rules []string) bool {
	for _, raw := range rules {
		rule := canonicalDomain(raw)
		if rule == host {
			return true
		}
		if strings.HasPrefix(rule, "*.") {
			_, domain, _ := strings.Cut(host, ".")
			if domain == rule[2:] {
				return true
			}
		}
	}
	return false
}

func ValidateNavigationURL(rawURL string, p Policy) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.User != nil || u.Host == "" || u.Opaque != "" || strings.HasSuffix(u.Host, ":") ||
		strings.ContainsAny(rawURL, "\\\r\n\t") || strings.Contains(u.Host, "[") {
		return nil, errors.New("invalid browser URL")
	}
	port := u.Port()
	if !(u.Scheme == "https" && (port == "" || port == "443")) &&
		!(p.AllowHTTP && u.Scheme == "http" && (port == "" || port == "80")) {
		return nil, errors.New("browser URL scheme or port excluded by policy")
	}
	if err := ValidateHost(u.Hostname(), p); err != nil {
		return nil, err
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("invalid browser URL query")
	}
	for key, values := range query {
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "api_key",
			"apikey",
			"access_token",
			"auth_token",
			"token",
			"secret",
			"password",
			"passwd",
			"credential",
			"session_id":
			return nil, errors.New("sensitive browser URL query")
		}
		for _, value := range values {
			if secretValue.MatchString(value) {
				return nil, errors.New("sensitive browser URL query")
			}
		}
	}
	return u, nil
}

var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b::/96"), netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

func IsPublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.Zone() != "" {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}
