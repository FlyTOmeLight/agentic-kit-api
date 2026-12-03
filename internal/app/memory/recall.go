package memory

import (
	"cmp"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

const (
	maxFTSQueryUnits  = 256
	maxFTSLexemeBytes = 2047

	// Leave room for positions and weights within PostgreSQL's tsvector limit.
	maxFTSTokenBytes = 256 * 1024
)

func searchProjection(entry *memory.Entry) (string, clause.Expr) {
	fields := []string{
		memory.BuildSearchTokens(entry.SubjectKey),
		memory.BuildSearchTokens(entry.Summary),
		memory.BuildSearchTokens(entry.SearchBodyText()),
	}
	searchText := strings.Join(
		slices.DeleteFunc(slices.Clone(fields), func(field string) bool { return field == "" }),
		" ",
	)
	remaining := maxFTSTokenBytes
	for i, field := range fields {
		if len(field) > remaining {
			end := strings.LastIndexByte(field[:remaining+1], ' ')
			fields[i] = field[:max(0, end)]
		}
		remaining -= len(fields[i])
	}
	vector := gorm.Expr(
		"setweight(to_tsvector('simple', ?), 'A') || setweight(to_tsvector('simple', ?), 'B') || setweight(to_tsvector('simple', ?), 'C')",
		fields[0],
		fields[1],
		fields[2],
	)
	return searchText, vector
}

// recallTSQuery receives only ExtractQueryUnits output. Bounding the operand
// count and size keeps PostgreSQL ranking safe for arbitrarily long input.
func recallTSQuery(units []string) string {
	operands := make([]string, 0, min(len(units), maxFTSQueryUnits))
	for _, unit := range units {
		if len(unit) > maxFTSLexemeBytes {
			continue
		}
		operands = append(operands, unit)
		if len(operands) == maxFTSQueryUnits {
			break
		}
	}
	return strings.Join(operands, " | ")
}

type recallRow struct {
	table.MemoryEntry
	FTSRank float64
}

type recallCandidate struct {
	entry    memory.Entry
	ftsRank  float64
	lexScore int
	rrf      float64
}

func selectEntries(rows []recallRow, query string, units []string, filter memory.RecallFilter) []memory.Entry {
	terms := filter.Terms
	if len(units) == 0 {
		terms = append(memory.MatchTerms(query), terms...)
	}
	matches := make([]recallCandidate, 0, len(rows))
	for i := range rows {
		entry := rows[i].ToDomain()
		if !entry.Matches(terms, filter.Tags) {
			continue
		}
		candidate := recallCandidate{entry: *entry, ftsRank: rows[i].FTSRank}
		if len(units) > 0 {
			matched, score := entry.ScoreQueryUnits(units)
			coverage := float64(matched) / float64(len(units))
			if matched == 0 || (len(units) <= 2 && coverage < 0.5) ||
				(len(units) >= 3 && coverage < 0.4 && matched < 2) {
				continue
			}
			candidate.lexScore = score
		}
		matches = append(matches, candidate)
	}
	if len(units) > 0 {
		fuseRecallRanks(matches)
	} else {
		slices.SortFunc(matches, compareRecallIdentity)
	}

	maxEntries, maxBytes := filter.MaxEntries, filter.MaxBytes
	if maxEntries == 0 {
		maxEntries = memory.DefaultRecallMaxEntries
	}
	if maxBytes == 0 {
		maxBytes = memory.DefaultRecallMaxBytes
	}
	selected := make([]memory.Entry, 0, len(matches))
	bytes := 0
	for _, match := range matches {
		if maxEntries >= 0 && len(selected) >= maxEntries {
			break
		}
		size := match.entry.MaterialBytes()
		if maxBytes >= 0 && bytes+size > maxBytes {
			continue
		}
		selected = append(selected, match.entry)
		bytes += size
	}
	return selected
}

func compareRecallIdentity(a, b recallCandidate) int {
	if order := cmp.Compare(b.entry.Revision, a.entry.Revision); order != 0 {
		return order
	}
	return cmp.Compare(a.entry.ID, b.entry.ID)
}

func fuseRecallRanks(matches []recallCandidate) {
	const rankOffset = 60
	slices.SortFunc(matches, func(a, b recallCandidate) int {
		if order := cmp.Compare(b.ftsRank, a.ftsRank); order != 0 {
			return order
		}
		return compareRecallIdentity(a, b)
	})
	for i := range matches {
		if matches[i].ftsRank <= 0 {
			break
		}
		matches[i].rrf = 1.0 / float64(rankOffset+i+1)
	}
	slices.SortFunc(matches, func(a, b recallCandidate) int {
		if order := cmp.Compare(b.lexScore, a.lexScore); order != 0 {
			return order
		}
		return compareRecallIdentity(a, b)
	})
	for i := range matches {
		if matches[i].lexScore <= 0 {
			break
		}
		matches[i].rrf += 1.0 / float64(rankOffset+i+1)
	}
	slices.SortStableFunc(matches, func(a, b recallCandidate) int {
		return cmp.Compare(b.rrf, a.rrf)
	})
}
