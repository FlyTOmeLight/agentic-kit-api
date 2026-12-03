package memory

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/workspace"
)

func TestProposalEvidenceRequiresOwnedProjectAudience(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectReadCheck(allowMemoryProject)
	seedProposalEvidence(t, store.DB())
	ctx := sharedContext(t.Context())
	for _, test := range []struct {
		name string
		ref  memory.SourceEvidence
		want error
	}{
		{name: "missing run ID", ref: memory.SourceEvidence{}, want: memory.ErrInvalid},
		{name: "unknown run", ref: memory.SourceEvidence{RunID: "unknown"}, want: memory.ErrForbidden},
		{name: "other owner", ref: memory.SourceEvidence{RunID: "other-owner"}, want: memory.ErrForbidden},
		{name: "other project", ref: memory.SourceEvidence{RunID: "other-project"}, want: memory.ErrForbidden},
		{name: "other tenant", ref: memory.SourceEvidence{RunID: "other-tenant"}, want: memory.ErrForbidden},
		{name: "chat", ref: memory.SourceEvidence{RunID: "chat"}, want: memory.ErrForbidden},
		{name: "wrong audience project", ref: memory.SourceEvidence{RunID: "mismatched-spec"}, want: memory.ErrForbidden},
		{name: "no audience actor", ref: memory.SourceEvidence{RunID: "no-spec-actor"}, want: memory.ErrForbidden},
		{name: "unknown message", ref: memory.SourceEvidence{RunID: "app", MessageID: "99"}, want: memory.ErrInvalid},
		{name: "different session", ref: memory.SourceEvidence{RunID: "app", MessageID: "other-session:1"}, want: memory.ErrInvalid},
		{name: "different run message", ref: memory.SourceEvidence{RunID: "app", MessageID: "session:2"}, want: memory.ErrInvalid},
		{name: "unknown step", ref: memory.SourceEvidence{RunID: "app", StepID: "missing"}, want: memory.ErrInvalid},
		{name: "different run step", ref: memory.SourceEvidence{RunID: "app", StepID: "chat-only"}, want: memory.ErrInvalid},
		{name: "unknown event", ref: memory.SourceEvidence{RunID: "app", EventID: "99"}, want: memory.ErrInvalid},
		{name: "different run event", ref: memory.SourceEvidence{RunID: "app", EventID: "chat:1"}, want: memory.ErrInvalid},
		{name: "ambiguous child", ref: memory.SourceEvidence{RunID: "app", MessageID: "1", StepID: "step"}, want: memory.ErrInvalid},
	} {
		t.Run(test.name, func(t *testing.T) {
			doc := sharedFact()
			doc.Source.Evidence = []memory.SourceEvidence{test.ref}
			if _, err := svc.CreateProposal(
				ctx,
				"alice",
				"alice",
				test.name,
				memory.ProposalInput{Document: doc},
			); !errors.Is(
				err,
				test.want,
			) {
				t.Fatalf("evidence %v = %v, want %v", test.ref, err, test.want)
			}
		})
	}
	doc := sharedFact()
	doc.Source = memory.Source{
		Class: memory.SourceHumanConfirmed, Proposer: "someone", ProposalID: "fake", Actor: "someone",
		Evidence: []memory.SourceEvidence{
			{RunID: "app", MessageID: "session:1", Summary: "client copy"},
			{RunID: "app", MessageID: "1", Summary: "client copy"},
			{RunID: "app", StepID: "step", Summary: "client copy"},
			{RunID: "app", EventID: "app:1", Summary: "client copy"},
			{RunID: "app", Summary: "client copy"},
		},
	}
	proposal := mustCreateProposal(t, svc, ctx, "alice", "evidence", memory.ProposalInput{Document: doc})
	source := proposal.Document.Source
	if source.Class != memory.SourceProposal || source.Proposer != "alice" || source.Actor != "alice" ||
		source.ProposalID != proposal.ID {
		t.Fatalf("proposal source = %+v", source)
	}
	for i, want := range []string{strings.Repeat("证", 166), strings.Repeat("证", 166), "step output", `{"event": "recorded"}`, "run output"} {
		got := source.Evidence[i].Summary
		if got != want || len(got) > 500 || !utf8.ValidString(got) {
			t.Fatalf("evidence %d length=%d summary=%q", i, len(got), got)
		}
	}
	doc.Source.Evidence[0].Summary = "different client copy"
	if replay := mustCreateProposal(
		t,
		svc,
		ctx,
		"alice",
		"evidence",
		memory.ProposalInput{Document: doc},
	); replay.ID != proposal.ID {
		t.Fatalf("server-owned summary influenced idempotency: %+v", replay)
	}
	doc.Source.Evidence = make([]memory.SourceEvidence, 11)
	for i := range doc.Source.Evidence {
		doc.Source.Evidence[i].RunID = "app"
	}
	if _, err := svc.CreateProposal(
		ctx,
		"alice",
		"alice",
		"too many",
		memory.ProposalInput{Document: doc},
	); !errors.Is(
		err,
		memory.ErrInvalid,
	) {
		t.Fatalf("oversize evidence = %v", err)
	}
	var count int64
	if err := store.DB().Model(&table.MemoryProposal{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("valid proposal count = %d, %v", count, err)
	}
}

func seedProposalEvidence(t *testing.T, db *gorm.DB) {
	t.Helper()
	appScope := &workspace.Scope{TenantID: "tenant", ProjectID: "project", ActorID: "alice"}
	wrongProject := &workspace.Scope{TenantID: "tenant", ProjectID: "other", ActorID: "alice"}
	noActor := &workspace.Scope{TenantID: "tenant", ProjectID: "project"}
	rows := []any{
		&table.Agent{ID: "agent", TenantID: "tenant", ProjectID: "project", OwnerID: "alice", Revision: 1},
		&table.Session{
			ID:        "session",
			TenantID:  "tenant",
			ProjectID: "project",
			OwnerID:   "alice",
			AgentID:   "agent",
		},
	}
	for _, spec := range []struct {
		id, tenant, project, owner string
		scope                      *workspace.Scope
	}{
		{id: "app", tenant: "tenant", project: "project", owner: "alice", scope: appScope},
		{id: "chat", tenant: "tenant", project: "project", owner: "alice", scope: nil},
		{id: "other-owner", tenant: "tenant", project: "project", owner: "bob", scope: appScope},
		{id: "other-project", tenant: "tenant", project: "other", owner: "alice", scope: wrongProject},
		{id: "other-tenant", tenant: "other", project: "project", owner: "alice", scope: appScope},
		{id: "mismatched-spec", tenant: "tenant", project: "project", owner: "alice", scope: wrongProject},
		{id: "no-spec-actor", tenant: "tenant", project: "project", owner: "alice", scope: noActor},
	} {
		rows = append(rows, &table.Run{
			ID: spec.id, TenantID: spec.tenant, ProjectID: spec.project, OwnerID: spec.owner,
			SessionID: "session", RequestKey: spec.id, Spec: table.ExecutionSnapshot{Scope: spec.scope},
			Status: "Completed", Deadline: time.Now(), MaxAttempts: 1, Output: "run output",
		})
	}
	rows = append(
		rows,
		&table.Message{
			SessionID: "session",
			RunID:     "app",
			Seq:       1,
			Kind:      "Final",
			Message:   execution.Message{Content: strings.Repeat("证", 180)},
		},
		&table.Message{
			SessionID: "session",
			RunID:     "chat",
			Seq:       2,
			Kind:      "Final",
			Message:   execution.Message{Content: "private output"},
		},
		&table.Step{
			RunID:  "app",
			StepID: "step",
			Policy: "ReadOnly",
			Status: "Completed",
			Result: "step output",
		},
		&table.Step{
			RunID:  "chat",
			StepID: "chat-only",
			Policy: "ReadOnly",
			Status: "Completed",
			Result: "private output",
		},
		&table.Event{
			RunID:   "app",
			Seq:     1,
			Kind:    "RunCompleted",
			Payload: json.RawMessage(`{"event":"recorded"}`),
		},
	)
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}
}
