package contextbuilder

import (
	"errors"
	"strings"
	"testing"
)

func TestConversationContextIntentNote(t *testing.T) {
	const header = "[Conversation context]\n"
	const directory = "[Pinned label=\"skills\"]\nskill directory\n[/Pinned]\n"
	skills := PinnedBlock{Label: "skills", Content: "skill directory"}
	result := PinnedBlock{Label: "ReviewResult", Content: "prior review"}
	if got := renderPreamble("", nil); got.Content != "" || got.Role != "" {
		t.Fatalf("empty context: %+v", got)
	}
	if got := renderPreamble("", []PinnedBlock{skills}).Content; got != header+directory+"[/Conversation context]" {
		t.Fatalf("directory-only context changed: %q", got)
	}
	for _, tc := range []struct {
		name    string
		summary string
		pins    []PinnedBlock
		prefix  string
	}{
		{name: "summary only", summary: "prior summary"},
		{name: "interaction only", pins: []PinnedBlock{result}},
		{name: "mixed pins", pins: []PinnedBlock{result, skills}, prefix: directory},
		{name: "summary and skills", summary: "prior summary", pins: []PinnedBlock{skills}, prefix: directory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := renderPreamble(tc.summary, tc.pins).Content
			if !strings.HasPrefix(got, header+tc.prefix+contextIntentNote) ||
				strings.Count(got, contextIntentNote) != 1 {
				t.Fatalf("missing or repeated context note: %q", got)
			}
		})
	}
}

func TestIntentNoteCountsTowardBudget(t *testing.T) {
	input := BuildInput{
		FrozenMaterials: FrozenMaterials{BaseSummary: "prior progress"},
		Policy:          Policy{Version: PolicyVersionV5},
		CurrentTurn:     []Message{{Role: RoleUser, Content: "change direction"}},
	}
	all := mustBuild(t, input)
	if len(all.Messages) != 2 || !strings.Contains(all.Messages[0].Content, contextIntentNote) {
		t.Fatalf("summary rendered %+v", all.Messages)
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
				Policy:      Policy{Version: PolicyVersionV5},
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
