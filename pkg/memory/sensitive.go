package memory

import (
	"bytes"
	"encoding/json"
	"regexp"
	"time"
	"unicode"
	"unicode/utf8"
)

var (
	privateKeyPattern = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	credentialPattern = regexp.MustCompile(
		`sk-(?:proj-|ant-|live-|test-)?[A-Za-z0-9_-]{20,}|` +
			`(?:AKIA|ASIA)[0-9A-Z]{16}|(?:gh[posru]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{22,})|` +
			`AIza[0-9A-Za-z_-]{25,}|xox[baprs]-[0-9A-Za-z-]{10,}|` +
			`(?i:Bearer)\s+[A-Za-z0-9._~+/\-]{20,}=*|` +
			`eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}|` +
			`(?i:postgres(?:ql)?|mysql|redis|rediss|mongodb(?:\+srv)?|amqp)://[^/\s:@]+:[^/\s@]+@`,
	)
	idCardPattern = regexp.MustCompile(`[0-9]{17}[0-9Xx]`)
	phonePattern  = regexp.MustCompile(`(?:\+?86[ -]?)?1[3-9][0-9][ -]?[0-9]{4}[ -]?[0-9]{4}`)
)

// DetectSensitiveContent reports a category without returning the matched text.
// Callers validate document structure before using it to admit new writes.
func DetectSensitiveContent(doc *Document, extraTexts ...string) (category string, found bool) {
	if category, found := DetectSensitiveText(extraTexts...); found {
		return category, true
	}
	if doc == nil {
		return "", false
	}
	for _, value := range []string{doc.SubjectKey, doc.Summary} {
		if category := sensitiveText(value); category != "" {
			return category, true
		}
	}
	for _, group := range [][]string{doc.Conditions.TaskTags, doc.Conditions.ToolNames} {
		for _, value := range group {
			if category := sensitiveText(value); category != "" {
				return category, true
			}
		}
	}
	for _, evidence := range doc.Source.Evidence {
		if category := sensitiveText(evidence.Summary); category != "" {
			return category, true
		}
	}
	body := doc.Body
	if len(body) > 256<<10 {
		// The document size limit applies to normalized JSON. Preserve keys,
		// including duplicates, when removing excess whitespace.
		var compact bytes.Buffer
		if json.Compact(&compact, body) != nil {
			return "", false
		}
		body = compact.Bytes()
	}
	if len(body) <= 256<<10 {
		decoder := json.NewDecoder(bytes.NewReader(body))
		decoder.UseNumber()
		for {
			token, err := decoder.Token()
			if err != nil {
				break
			}
			switch value := token.(type) {
			case string:
				category = sensitiveText(value)
			case json.Number:
				category = sensitiveText(value.String())
			}
			if category != "" {
				return category, true
			}
		}
	}
	return "", false
}

// DetectSensitiveText scans each text independently and returns only a category.
func DetectSensitiveText(texts ...string) (category string, found bool) {
	for _, value := range texts {
		if category := sensitiveText(value); category != "" {
			return category, true
		}
	}
	return "", false
}

func sensitiveText(value string) string {
	switch {
	case privateKeyPattern.MatchString(value):
		return "private_key"
	case credentialPattern.MatchString(value):
		return "credential"
	}
	for _, match := range idCardPattern.FindAllStringIndex(value, -1) {
		if independentSensitiveToken(value, match[0], match[1]) && validIDCard(value[match[0]:match[1]]) {
			return "id_card"
		}
	}
	for _, match := range phonePattern.FindAllStringIndex(value, -1) {
		if independentSensitiveToken(value, match[0], match[1]) {
			return "phone"
		}
	}
	return ""
}

func independentSensitiveToken(value string, start, end int) bool {
	before, _ := utf8.DecodeLastRuneInString(value[:start])
	after, _ := utf8.DecodeRuneInString(value[end:])
	return !sensitiveTokenRune(before) && !sensitiveTokenRune(after)
}

func sensitiveTokenRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' || r == '-'
}

func validIDCard(value string) bool {
	birth, err := time.Parse("20060102", value[6:14])
	if err != nil || birth.Year() < 1900 || birth.Year() > 2100 {
		return false
	}
	weights := [...]int{7, 9, 10, 5, 8, 4, 2, 1, 6, 3, 7, 9, 10, 5, 8, 4, 2}
	var sum int
	for i, weight := range weights {
		sum += int(value[i]-'0') * weight
	}
	check := "10X98765432"[sum%11]
	return value[17] == check || check == 'X' && value[17] == 'x'
}
