package memory

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestMatchTermsASCIIAndHan(t *testing.T) {
	terms := MatchTerms("Use go-vet 与 缓存")
	want := []string{"use", "go", "vet", "与", "缓", "存"}
	if len(terms) != len(want) {
		t.Fatalf("MatchTerms len = %d, want %d: %v", len(terms), len(want), terms)
	}
	for i := range want {
		if terms[i] != want[i] {
			t.Fatalf("MatchTerms[%d] = %q, want %q (%v)", i, terms[i], want[i], terms)
		}
	}
}

func TestSearchTokensAndQueryUnits(t *testing.T) {
	if got, want := BuildSearchTokens("Go_vet2 部署，回滚"), "go vet2 部 署 部署 回 滚 回滚"; got != want {
		t.Fatalf("BuildSearchTokens = %q, want %q", got, want)
	}
	for _, test := range []struct {
		query string
		want  []string
	}{
		{query: "the Go_vet2 部署 部署 库", want: []string{"go", "vet2", "部署", "库"}},
		{query: "请帮我部署", want: []string{"我部", "部署"}},
		{query: "的"},
		{query: "是"},
		{query: "的是"},
		{query: "的 是"},
		{query: "!!! & |"},
		{query: "the and in"},
	} {
		got := ExtractQueryUnits(test.query)
		if !slices.Equal(got, test.want) || test.want == nil && got != nil {
			t.Errorf("ExtractQueryUnits(%q) = %#v, want %#v", test.query, got, test.want)
		}
	}
}

func TestEntryMatchesTermsAndTags(t *testing.T) {
	entry := &Entry{
		SubjectKey: "editor",
		Summary:    "editor preference",
		Body:       json.RawMessage(`"use tabs and gofmt"`),
		Conditions: Conditions{TaskTags: []string{"Go", "Style"}},
	}

	if !entry.Matches([]string{"editor", "tabs"}, nil) {
		t.Fatal("terms present in text did not match")
	}
	if entry.Matches([]string{"nope"}, nil) {
		t.Fatal("missing terms must not match")
	}
	if !entry.Matches(nil, []string{"go", "style"}) {
		t.Fatal("tags are case-insensitive")
	}
	if entry.Matches(nil, []string{"go", "missing"}) {
		t.Fatal("unknown tag must not match")
	}
	entry.Summary = "编辑器部署流程"
	entry.Body = json.RawMessage(`"Run Go vet before deployment"`)
	if !entry.Matches([]string{" 部署 ", "GO vet", " "}, nil) {
		t.Fatal("Han phrase and normalized ASCII filter must match")
	}
	if entry.Matches([]string{"部署", "vet install"}, nil) {
		t.Fatal("ASCII filter requires all words")
	}
	entry.Summary = "部分署名"
	if entry.Matches([]string{"部署"}, nil) {
		t.Fatal("disjoint Han characters must not match an explicit phrase")
	}
	if entry.Matches([]string{"!!!"}, nil) {
		t.Fatal("punctuation-only filter term must not match")
	}
	entry.Summary = "plain"
	entry.Body = json.RawMessage(`{"note":"\u90e8\u7f72\u6d41\u7a0b <ok>"}`)
	if !strings.Contains(entry.SearchBodyText(), "部署流程 <ok>") {
		t.Fatalf("SearchBodyText did not unescape JSON unicode/HTML: %q", entry.SearchBodyText())
	}
	if !entry.Matches([]string{"部署流程"}, nil) {
		t.Fatal("JSON unicode-escaped Han phrase must match")
	}
}
