package opsquery

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const maxErrorRunes = 512

var (
	urlQuery      = regexp.MustCompile(`(?i)(https?://[^\s"'<>?#]+)\?[^\s"'<>#]*|\?[^\s"'<>#]*=[^\s"'<>#]*`)
	authorization = regexp.MustCompile(`(?i)\b(authorization|x-api-key|api-key)["']?[ \t]*[:=][ \t]*[^\r\n]*`)
	bearer        = regexp.MustCompile(`(?i)\bbearer[ \t]+[^\s,;"'<>]+`)
	credential    = regexp.MustCompile(
		`(?i)(^|[^A-Za-z0-9_-])(api_key|apikey|access_token|password|key|token)["']?[ \t]*[:=][ \t]*(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s&,;"'<>}]+)`,
	)
	skKey = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{8,}\b`)
)

// SanitizeError redacts credentials before truncating to a valid UTF-8 preview.
func SanitizeError(raw string) string {
	clean := strings.ToValidUTF8(raw, "\uFFFD")
	clean = urlQuery.ReplaceAllString(clean, "${1}?[redacted]")
	clean = authorization.ReplaceAllString(clean, "${1}: [redacted]")
	clean = bearer.ReplaceAllString(clean, "Bearer [redacted]")
	clean = credential.ReplaceAllString(clean, "${1}${2}=[redacted]")
	clean = skKey.ReplaceAllString(clean, "sk-[redacted]")
	if utf8.RuneCountInString(clean) <= maxErrorRunes {
		return clean
	}
	end := 0
	for range maxErrorRunes - 3 {
		_, width := utf8.DecodeRuneInString(clean[end:])
		end += width
	}
	return clean[:end] + "..."
}
