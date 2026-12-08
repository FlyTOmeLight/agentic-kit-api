package contextbuilder

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestConversationContextIntentNote(t *testing.T) {
	const header = "[Conversation context]\n"
	const note = "Note: Summary and pinned blocks capture prior or compressed state; for task intent, follow the latest user message (system and policy constraints still apply).\n"
	files := PinnedBlock{Label: "files", Content: "file index"}
	skills := PinnedBlock{Label: "skills", Content: "skill directory"}
	result := PinnedBlock{Label: "ReviewResult", Content: "prior review"}
	if got := renderContext("", nil); got.Content != "" || got.Role != "" {
		t.Fatalf("empty context: %+v", got)
	}
	if got := renderContext("", []PinnedBlock{files, skills}).Content; got != header+
		"[Pinned label=\"files\"]\nfile index\n[/Pinned]\n[Pinned label=\"skills\"]\nskill directory\n[/Pinned]\n[/Conversation context]" {
		t.Fatalf("directory-only context changed: %q", got)
	}
	for _, tc := range []struct {
		name    string
		summary string
		pins    []PinnedBlock
	}{
		{name: "summary only", summary: "prior summary"},
		{name: "interaction only", pins: []PinnedBlock{result}},
		{name: "mixed pins", pins: []PinnedBlock{files, skills, result}},
		{name: "summary and directories", summary: "prior summary", pins: []PinnedBlock{files, skills}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderContext(
				tc.summary,
				tc.pins,
			).Content; !strings.HasPrefix(got, header+note) ||
				strings.Count(got, note) != 1 {
				t.Fatalf("missing or repeated context note: %q", got)
			}
		})
	}
}

func TestLegacySnapshotIntentNoteCountsTowardBudget(t *testing.T) {
	payload := json.RawMessage(
		`{"memoryMode":"Off","materials":{"baseSummary":"prior progress"},"policy":{"version":"context-v4"},"budget":{}}`,
	)
	envelope := Envelope{
		Format:        SnapshotFormatV1,
		PolicyVersion: PolicyVersionV4,
		Digest:        digest(payload),
		Payload:       payload,
	}
	frozen, err := DecodeSnapshot(envelope)
	if err != nil {
		t.Fatal(err)
	}
	input := BuildInput{
		FrozenMaterials: frozen.Materials, Policy: frozen.Policy,
		CurrentTurn: []Message{{Role: RoleUser, Content: "change direction"}},
	}
	all := mustBuild(t, input)
	if len(all.Messages) != 2 || !strings.Contains(all.Messages[0].Content, contextIntentNote) {
		t.Fatalf("old envelope rendered %+v", all.Messages)
	}
	input.Budget.MaxInputBytes = all.Usage.InputBytes
	input.FrozenMaterials.History = []MessageGroup{
		historyGroup("old", Message{Role: RoleUser, Content: "old intent"}),
	}
	omitted := mustBuild(t, input)
	if len(omitted.OmittedSources) != 1 || omitted.Usage.InputBytes != all.Usage.InputBytes {
		t.Fatalf("budget omitted %+v, usage %+v", omitted.OmittedSources, omitted.Usage)
	}
	input.Budget.MaxInputBytes--
	if _, err := Build(input); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("one byte below required context: %v", err)
	}
}

func TestBudgetInputTokenLimit(t *testing.T) {
	tests := []struct {
		name   string
		budget Budget
		want   int64
	}{
		{
			name:   "explicit cap wins",
			budget: Budget{MaxInputTokens: 100, ContextWindow: 1000, OutputReserve: 900},
			want:   100,
		},
		{
			name:   "explicit cap below window",
			budget: Budget{MaxInputTokens: 100, ContextWindow: 1000, OutputReserve: 200},
			want:   100,
		},
		{
			name:   "explicit cap cannot exceed window",
			budget: Budget{MaxInputTokens: 900, ContextWindow: 1000, OutputReserve: 200},
			want:   800,
		},
		{name: "explicit cap without window", budget: Budget{MaxInputTokens: 100}, want: 100},
		{name: "window minus reserve", budget: Budget{ContextWindow: 1000, OutputReserve: 200}, want: 800},
		{name: "unlimited", budget: Budget{}, want: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.budget.InputTokenLimit(); got != test.want {
				t.Fatalf("limit %d, want %d", got, test.want)
			}
		})
	}
}

func TestBuildRejectsInvalidBudget(t *testing.T) {
	tests := []struct {
		name   string
		budget Budget
	}{
		{name: "negative limit", budget: Budget{MaxInputTokens: -1}},
		{name: "negative window", budget: Budget{ContextWindow: -1}},
		{name: "reserve consumes window", budget: Budget{ContextWindow: 100, OutputReserve: 100}},
		{name: "negative overhead", budget: Budget{ProtocolOverheadTokens: -1}},
		{name: "negative preview limit", budget: Budget{MaxToolResultBytes: -1}},
		{name: "preview cannot hold omission marker", budget: Budget{MaxToolResultBytes: 127}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			in := BuildInput{
				CurrentTurn: []Message{{Role: RoleUser, Content: "question"}},
				Policy:      Policy{Version: PolicyVersionV4},
				Budget:      test.budget,
			}
			if _, err := Build(in); !errors.Is(err, ErrInvalidBudget) {
				t.Fatalf("error %v, want ErrInvalidBudget", err)
			}
		})
	}
}

func TestBudgetExceededErrorShape(t *testing.T) {
	err := (&BudgetExceededError{InputTokens: 11, InputBytes: 22, TokenLimit: 10, ByteLimit: 20}).Error()
	if err != "context budget exceeded: tokens 11 > 10, bytes 22 > 20" {
		t.Fatalf("message %q", err)
	}
}
