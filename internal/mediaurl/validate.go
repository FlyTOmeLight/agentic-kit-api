package mediaurl

import (
	"net/netip"
	"net/url"
	"strings"
)

var nonPublicPrefixes = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
}

// HasAttachmentCredentials rejects credentials and ambiguous queries in submitted HTTP(S) attachment references.
func HasAttachmentCredentials(u *url.URL) bool {
	if u == nil {
		return false
	}
	if u.User != nil {
		return true
	}
	values, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return true
	}
	var sasKeys map[string]struct{}
	for key := range values {
		key = strings.ToLower(strings.TrimSpace(key))
		if strings.HasPrefix(key, "x-amz-") || strings.HasPrefix(key, "x-goog-") ||
			strings.HasPrefix(key, "x-oss-") || strings.HasPrefix(key, "q-sign-") ||
			strings.HasSuffix(key, "_token") || strings.HasSuffix(key, "-token") ||
			strings.HasSuffix(key, "_secret") || strings.HasSuffix(key, "-secret") ||
			strings.HasSuffix(key, "_signature") || strings.HasSuffix(key, "-signature") {
			return true
		}
		switch key {
		case "googleaccessid", "awsaccesskeyid", "ossaccesskeyid", "accesskeyid",
			"q-ak", "q-key-time", "q-header-list", "q-url-param-list",
			"signature", "sig", "token", "auth", "authorization", "bearer", "jwt",
			"credential", "credentials", "api_key", "apikey", "api-key",
			"access_key", "access-key", "secret_key", "secret-key",
			"key", "secret", "password", "passwd", "pwd", "sas":
			return true
		case "sv", "se", "sp", "sr", "st":
			if sasKeys == nil {
				sasKeys = make(map[string]struct{}, 2)
			}
			sasKeys[key] = struct{}{}
			if len(sasKeys) > 1 {
				return true
			}
		}
	}
	return false
}

// RedactAttachmentCredentials removes credentials from existing attachment metadata.
// A credential-bearing query is removed as a whole because values can be related.
func RedactAttachmentCredentials(raw string) string {
	scheme, _, _ := strings.Cut(strings.TrimSpace(raw), ":")
	switch strings.ToLower(scheme) {
	case "http", "https":
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Hostname() == "" {
			return ""
		}
		if HasAttachmentCredentials(u) {
			u.User = nil
			u.RawQuery = ""
			u.ForceQuery = false
			u.Fragment = ""
			return u.String()
		}
	}
	return raw
}

// IsPublicHTTPS checks the scheme and host of a parsed media URL without resolving DNS.
func IsPublicHTTPS(u *url.URL) bool {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if u.Scheme != "https" || host == "" || host == "localhost" ||
		strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".svc") ||
		strings.HasSuffix(host, ".home.arpa") {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return strings.Contains(host, ".") && !looksNumericHost(host)
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

// looksNumericHost rejects non-standard numeric IPv4 encodings (e.g. 2130706433,
// 0x7f000001, 127.1, 0177.0.0.1) whose final label is purely numeric or hex.
func looksNumericHost(host string) bool {
	last := host
	if i := strings.LastIndexByte(host, '.'); i >= 0 {
		last = host[i+1:]
	}
	if last == "" {
		return true
	}
	if strings.HasPrefix(last, "0x") && len(last) > 2 {
		for i := 2; i < len(last); i++ {
			c := last[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			return false
		}
	}
	return true
}
