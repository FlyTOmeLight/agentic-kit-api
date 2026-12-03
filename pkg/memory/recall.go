package memory

import (
	"bytes"
	"encoding/json"
	"iter"
	"strings"
	"unicode"
)

// DefaultRecallMaxEntries bounds how many entries one recall freezes.
const DefaultRecallMaxEntries = 8

// DefaultRecallMaxBytes bounds the total frozen summary plus body bytes.
const DefaultRecallMaxBytes = 32 * 1024

// MatchTerms tokenizes text into lowercase terms. ASCII letters and digits
// split on any other byte; each Han character is one term so Chinese queries
// match per character without a segmentation dependency.
func MatchTerms(text string) []string {
	var (
		terms   []string
		current strings.Builder
	)
	flush := func() {
		if current.Len() > 0 {
			terms = append(terms, current.String())
			current.Reset()
		}
	}
	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flush()
			terms = append(terms, string(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			current.WriteRune(unicode.ToLower(r))
		default:
			flush()
		}
	}
	flush()
	return terms
}

// matchableText is the searchable text of one entry.
func (e *Entry) matchableText() string {
	return e.SubjectKey + "\n" + e.Summary + "\n" + canonicalJSONText(e.Body)
}

// Matches reports whether every query term appears in the entry text and
// every requested tag is listed in Conditions.TaskTags.
func (e *Entry) Matches(terms, tags []string) bool {
	if len(tags) > 0 {
		owned := make(map[string]struct{}, len(e.Conditions.TaskTags))
		for _, tag := range e.Conditions.TaskTags {
			owned[strings.ToLower(tag)] = struct{}{}
		}
		for _, tag := range tags {
			if _, ok := owned[strings.ToLower(tag)]; !ok {
				return false
			}
		}
	}
	if len(terms) == 0 {
		return true
	}
	text := strings.ToLower(e.matchableText())
	indexed := make(map[string]struct{})
	for _, term := range MatchTerms(text) {
		indexed[term] = struct{}{}
	}
	for _, term := range terms {
		term = strings.ToLower(strings.TrimSpace(term))
		if strings.ContainsFunc(term, func(r rune) bool { return unicode.Is(unicode.Han, r) }) {
			if !strings.Contains(text, term) {
				return false
			}
			continue
		}
		units := MatchTerms(term)
		if term != "" && len(units) == 0 {
			return false
		}
		for _, unit := range units {
			if _, ok := indexed[unit]; !ok {
				return false
			}
		}
	}
	return true
}

const (
	englishStopWords = " a an the is are was were be to of in for on with and or by at from as it this that "
	hanStopWords     = "的了是在我你他她它这那有和与就都也很吗呢吧啊哦嗯把被让给到去来请帮"
)

// BuildSearchTokens emits ASCII words, Han characters and adjacent Han pairs.
func BuildSearchTokens(text string) string {
	var builder strings.Builder
	for token := range searchTokens(text, false) {
		if builder.Len() > 0 {
			builder.WriteByte(' ')
		}
		builder.WriteString(token)
	}
	return builder.String()
}

// ExtractQueryUnits returns distinct ASCII words and Han pairs or standalone
// Han characters. A pair is kept when at least one character carries meaning.
func ExtractQueryUnits(query string) []string {
	var units []string
	seen := make(map[string]struct{})
	for token := range searchTokens(query, true) {
		if _, ok := seen[token]; !ok {
			units = append(units, token)
			seen[token] = struct{}{}
		}
	}
	return units
}

func searchTokens(text string, query bool) iter.Seq[string] {
	return func(yield func(string) bool) {
		asciiStart := -1
		var prevHan rune
		var paired bool
		flush := func(end int) bool {
			if asciiStart >= 0 {
				word := strings.ToLower(text[asciiStart:end])
				asciiStart = -1
				return (query && strings.Contains(englishStopWords, " "+word+" ")) || yield(word)
			}
			keep := query && prevHan != 0 && !paired && !strings.ContainsRune(hanStopWords, prevHan)
			last := prevHan
			prevHan, paired = 0, false
			return !keep || yield(string(last))
		}
		for i, r := range text {
			switch {
			case unicode.Is(unicode.Han, r):
				if asciiStart >= 0 && !flush(i) {
					return
				}
				if !query && !yield(string(r)) {
					return
				}
				if prevHan != 0 {
					paired = true
					if !query || !strings.ContainsRune(hanStopWords, prevHan) ||
						!strings.ContainsRune(hanStopWords, r) {
						if !yield(string([]rune{prevHan, r})) {
							return
						}
					}
				}
				prevHan = r
			case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9':
				if asciiStart < 0 {
					if !flush(i) {
						return
					}
					asciiStart = i
				}
			default:
				if !flush(i) {
					return
				}
			}
		}
		flush(len(text))
	}
}

// SearchBodyText is the searchable body and tag field shared by both rankers.
func (e *Entry) SearchBodyText() string {
	return strings.Join(e.Conditions.TaskTags, " ") + " " + canonicalJSONText(e.Body)
}

func canonicalJSONText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return string(raw)
	}
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return string(raw)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// ScoreQueryUnits counts matched units and sums the weights of the fields
// in which they occur. One unit contributes to coverage only once.
func (e *Entry) ScoreQueryUnits(units []string) (matched, score int) {
	weights := make(map[string]int)
	for i, field := range []string{e.SubjectKey, e.Summary, e.SearchBodyText()} {
		seen := make(map[string]struct{})
		for token := range searchTokens(field, false) {
			if _, ok := seen[token]; !ok {
				weights[token] += 3 - i
				seen[token] = struct{}{}
			}
		}
	}
	for _, unit := range units {
		if weight := weights[unit]; weight > 0 {
			matched++
			score += weight
		}
	}
	return matched, score
}

// MaterialBytes is the frozen size contribution of one entry.
func (e *Entry) MaterialBytes() int {
	return len(e.Summary) + len(e.Body)
}
