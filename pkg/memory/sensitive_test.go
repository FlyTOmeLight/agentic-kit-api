package memory

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDetectSensitiveContent(t *testing.T) {
	for _, tt := range []struct {
		name, value, category string
	}{
		{name: "PEM", value: "-----BEGIN OPENSSH PRIVATE KEY-----", category: "private_key"},
		{name: "prefixed key", value: "sk-proj-" + strings.Repeat("a", 20), category: "credential"},
		{name: "AWS", value: "ASIA" + strings.Repeat("1A", 8), category: "credential"},
		{name: "GitHub", value: "ghp_" + strings.Repeat("a", 20), category: "credential"},
		{name: "GitHub fine grained", value: "github_pat_" + strings.Repeat("a_", 11), category: "credential"},
		{name: "Google", value: "AIza" + strings.Repeat("b", 25), category: "credential"},
		{name: "Slack", value: "xoxb-" + strings.Repeat("0", 10), category: "credential"},
		{name: "bearer", value: "bearer " + strings.Repeat("x", 20) + "=", category: "credential"},
		{name: "JWT", value: "eyJ" + strings.Repeat("a", 10) + ".eyJ" + strings.Repeat("b", 10) + "." + strings.Repeat("c", 10), category: "credential"},
		{name: "database password", value: "postgresql://example:fixture-password@db.test/catalog", category: "credential"},
		{name: "ID card", value: "身份证：11010519491231002X。", category: "id_card"},
		{name: "lowercase check digit", value: "(11010519491231002x)", category: "id_card"},
		{name: "incorrect check digit", value: "110105194912310021"},
		{name: "invalid calendar date with correct checksum", value: "110105194902310026"},
		{name: "invalid year with correct checksum", value: "110105189912310023"},
		{name: "embedded ID", value: "order_11010519491231002X"},
		{name: "mainland phone", value: "联系电话：13812345678。", category: "phone"},
		{name: "country code and separators", value: "(+86 138-1234-5678)", category: "phone"},
		{name: "bare country code", value: "8613812345678", category: "phone"},
		{name: "embedded phone", value: "order-13812345678"},
		{name: "unicode boundary", value: "编号13812345678"},
		{name: "order number", value: "2026120813812345678"},
		{name: "git sha", value: "46d8fa9f41250f468fb550d3df2e59cd1365ca09"},
		{name: "uuid", value: "3ea1a138-1308-4db9-93f1-4a27326ed58b"},
		{name: "sha256", value: strings.Repeat("0123456789abcdef", 4)},
		{name: "version", value: "agentic-kit v1.138.1234.5678"},
		{name: "database URL without password", value: "postgresql://reader@db.test/catalog"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if category, found := DetectSensitiveContent(
				nil,
				tt.value,
			); category != tt.category ||
				found != (tt.category != "") {
				t.Fatalf("category = %q, found = %t, want %q", category, found, tt.category)
			}
		})
	}
}

func TestSensitiveContentScansDocumentFieldsAndJSONTokens(t *testing.T) {
	const phone = "13812345678"
	for _, tt := range []struct {
		name string
		doc  Document
	}{
		{name: "subject", doc: Document{SubjectKey: phone}},
		{name: "summary", doc: Document{Summary: phone}},
		{name: "task tags", doc: Document{Conditions: Conditions{TaskTags: []string{phone}}}},
		{name: "tool names", doc: Document{Conditions: Conditions{ToolNames: []string{phone}}}},
		{name: "evidence", doc: Document{Source: Source{Evidence: []SourceEvidence{{Summary: phone}}}}},
		{name: "escaped JSON key", doc: Document{Body: json.RawMessage(`{"outer":[{"\u00313812345678":"ok"}]}`)}},
		{name: "duplicate key", doc: Document{Body: json.RawMessage(`{"number":"13812345678","number":"ok"}`)}},
		{name: "number literal", doc: Document{Body: json.RawMessage(`{"outer":[13812345678]}`)}},
		{name: "escaped JSON string", doc: Document{Body: json.RawMessage(`{"number":"\u0031\u0033812345678"}`)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if category, found := DetectSensitiveContent(&tt.doc); !found || category != "phone" {
				t.Fatalf("category = %q, found = %t", category, found)
			}
		})
	}
	doc := Document{Summary: "138", Body: json.RawMessage(`{"first":"1234","second":5678}`)}
	if _, found := DetectSensitiveContent(&doc); found {
		t.Fatal("combined unrelated text fields into a single identifier")
	}
	doc.Body = json.RawMessage(strings.Repeat(" ", 256<<10) + `{"number":13812345678}`)
	if category, found := DetectSensitiveContent(&doc); !found || category != "phone" {
		t.Fatalf("whitespace hid phone number: %q, %t", category, found)
	}
}
