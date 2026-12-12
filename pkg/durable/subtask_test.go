package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

// spawnWaitingParent creates a parent run, begins a spawn step, spawns the
// child and suspends the parent in WaitingExternal.
func spawnWaitingParent(t *testing.T, s *Store, ctx context.Context, query string) (*Run, *Run) {
	t.Helper()
	parent := createRun(t, s)
	claimed := claim(t, s, "worker")
	if claimed.ID != parent.ID {
		t.Fatalf("claimed run %s, want parent %s", claimed.ID, parent.ID)
	}
	intent := StepIntent{ID: "spawn-1", Input: query, Policy: Idempotent}
	if _, err := s.BeginStep(ctx, claimed.Lease(), intent); err != nil {
		t.Fatal(err)
	}
	child, err := s.SpawnChildRun(ctx, claimed.Lease(), intent.ID, query, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if child.ParentRunID != parent.ID || child.ParentStepID != intent.ID {
		t.Fatalf("child parent refs = %s/%s, want %s/%s",
			child.ParentRunID, child.ParentStepID, parent.ID, intent.ID)
	}
	if child.Status != Queued {
		t.Fatalf("child status = %s, want Queued", child.Status)
	}
	if err = s.CommitBoundary(ctx, claimed.Lease(), Boundary{
		Kind:        BoundaryAwaitExternal,
		State:       json.RawMessage(`{}`),
		Detail:      "awaiting subtask",
		WaitingStep: intent.ID,
		ExternalRef: childExternalRefPrefix + child.ID,
	}); err != nil {
		t.Fatal(err)
	}
	waiting, err := s.Get(ctx, "owner", parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if waiting.Status != WaitingExternal {
		t.Fatalf("parent status = %s, want WaitingExternal", waiting.Status)
	}
	return parent, child
}

func TestSubtaskCompletionWakesParent(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	parent, child := spawnWaitingParent(t, s, ctx, "child question")

	claimed := claim(t, s, "worker")
	if claimed.ID != child.ID {
		t.Fatalf("claimed run %s, want child %s", claimed.ID, child.ID)
	}
	if err := s.CommitBoundary(ctx, claimed.Lease(), Boundary{
		Kind:   BoundaryComplete,
		State:  json.RawMessage(`{}`),
		Output: "child answer",
	}); err != nil {
		t.Fatal(err)
	}

	woke, err := s.Get(ctx, "owner", parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if woke.Status != Queued {
		t.Fatalf("parent status = %s, want Queued after child completion", woke.Status)
	}
	var step table.Step
	if err = s.DB().WithContext(ctx).
		Where("run_id = ? AND step_id = ?", parent.ID, "spawn-1").
		Take(&step).Error; err != nil {
		t.Fatal(err)
	}
	if step.Status != "Completed" || step.Result != "child answer" {
		t.Fatalf("parent step = %s %q, want Completed child answer", step.Status, step.Result)
	}

	reclaimed := claim(t, s, "worker")
	if reclaimed.ID != parent.ID {
		t.Fatalf("claimed run %s, want parent %s", reclaimed.ID, parent.ID)
	}
	decision, err := s.BeginStep(ctx, reclaimed.Lease(), StepIntent{
		ID:     "spawn-1",
		Input:  "child question",
		Policy: Idempotent,
	})
	if err != nil {
		t.Fatal(err)
	}
	if decision.Outcome != StepReplay || decision.Result != "child answer" {
		t.Fatalf("expected StepReplay with child result, got %s %q", decision.Outcome, decision.Result)
	}
}

func TestSubtaskOrphanedWhenParentCanceled(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	parent, child := spawnWaitingParent(t, s, ctx, "child question")

	if err := s.Cancel(ctx, "owner", parent.ID); err != nil {
		t.Fatal(err)
	}
	// The active child is cascade-canceled with the parent.
	canceledChild, err := s.Get(ctx, "owner", child.ID)
	if err != nil {
		t.Fatal(err)
	}
	if canceledChild.Status != Canceled {
		t.Fatalf("child status = %s, want Canceled after parent cancel", canceledChild.Status)
	}
	var step table.Step
	if err = s.DB().WithContext(ctx).
		Where("run_id = ? AND step_id = ?", parent.ID, "spawn-1").
		Take(&step).Error; err != nil {
		t.Fatal(err)
	}
	if step.Status != "Started" {
		t.Fatalf("parent step = %s, want untouched Started", step.Status)
	}
	events, err := s.Events(ctx, "owner", child.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range events {
		if e.Kind == "ChildOrphaned" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected ChildOrphaned event on canceled child")
	}
}

func TestSubtaskBudgetChargesGoal(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	session, _ := testConversation(t, s, Spec{MaxTurns: 5})
	goal, _, err := s.CreateGoal(ctx, Goal{
		OwnerID:     "owner",
		SessionID:   session.ID,
		Objective:   "obj",
		RequestKey:  "goal-key",
		RequestHash: "goal-hash",
		Evaluator:   EvaluatorSpec{Kind: EvaluatorNone},
		Budget:      BudgetSpec{MaxTokens: 10},
	})
	if err != nil {
		t.Fatal(err)
	}
	parent, child := spawnWaitingParent(t, s, ctx, "child question")
	if err = s.db.WithContext(ctx).
		Model(&table.Run{}).
		Where("id IN ?", []string{parent.ID, child.ID}).
		Update("goal_id", goal.ID).Error; err != nil {
		t.Fatal(err)
	}

	claimed := claim(t, s, "worker")
	if claimed.ID != child.ID {
		t.Fatalf("claimed run %s, want child %s", claimed.ID, child.ID)
	}
	if err = s.RecordUsageWithCost(
		ctx,
		claimed.Lease(),
		1,
		"child-model",
		42,
		0.5,
		json.RawMessage(`{}`),
	); err != nil {
		t.Fatal(err)
	}
	if err = s.CommitBoundary(ctx, claimed.Lease(), Boundary{
		Kind:   BoundaryComplete,
		State:  json.RawMessage(`{}`),
		Output: "done",
	}); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetGoal(ctx, "owner", goal.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.TokensUsed != 42 || got.CostUSD != 0.5 {
		t.Fatalf("goal usage = %d/%v, want 42/0.5", got.TokensUsed, got.CostUSD)
	}
	if got.Status != GoalBlocked {
		t.Fatalf("goal status = %s, want Blocked after token budget exceeded", got.Status)
	}
}

func TestSubtaskTerminalChildResolvesParent(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	parent, child := spawnWaitingParent(t, s, ctx, "child question")

	claimed := claim(t, s, "worker")
	if claimed.ID != child.ID {
		t.Fatalf("claimed run %s, want child %s", claimed.ID, child.ID)
	}
	if err := s.Cancel(ctx, "owner", child.ID); err != nil {
		t.Fatal(err)
	}
	woke, err := s.Get(ctx, "owner", parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if woke.Status != Queued {
		t.Fatalf("parent status = %s, want Queued after child cancel", woke.Status)
	}
	var step table.Step
	if err = s.DB().WithContext(ctx).
		Where("run_id = ? AND step_id = ?", parent.ID, "spawn-1").
		Take(&step).Error; err != nil {
		t.Fatal(err)
	}
	if step.Status != "Completed" {
		t.Fatalf("parent step = %s, want Completed with failure summary", step.Status)
	}
	if step.Result == "" || step.Result == "child question" {
		t.Fatalf("parent step result = %q, want child failure summary", step.Result)
	}
	events, err := s.Events(ctx, "owner", parent.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	queued := false
	for _, e := range events {
		if e.Kind == "RunQueued" {
			queued = true
		}
	}
	if !queued {
		t.Fatalf("expected RunQueued event on parent")
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatal("unexpected ErrNotFound")
	}
}

func TestChildSpecBrowserPolicyAndBinding(t *testing.T) {
	for _, sub := range []string{"", "research"} {
		parent := Spec{
			Toolsets: []string{ToolsetBrowser}, SelfDelegate: true,
			Browser: &BrowserPolicy{AllowedDomains: []string{"parent.test"}},
			SubAgents: []SubAgentSnapshot{{
				Name: "research", Toolsets: []string{ToolsetBrowser},
				Browser: &BrowserPolicy{AllowedDomains: []string{"research.test"}},
			}},
		}
		req := ChildSpawnRequest{SubAgent: sub, Query: "browse"}
		if _, err := childSpec(parent, req, true); err != ErrInvalid {
			t.Fatalf("child %q without binding: %v", sub, err)
		}
		parent.Filesystem = &FilesystemBinding{Provider: "AIO"}
		if _, err := childSpec(parent, req, true); err != ErrInvalid {
			t.Fatalf("child %q on AIO: %v", sub, err)
		}
		parent.Filesystem.Provider = "Sandbox"
		child, err := childSpec(parent, req, true)
		want := "parent.test"
		if sub != "" {
			want = "research.test"
		}
		parent.Browser.AllowedDomains[0], parent.SubAgents[0].Browser.AllowedDomains[0] = "changed.test", "changed.test"
		if err != nil || child.Browser == nil || child.Browser.AllowedDomains[0] != want ||
			child.Filesystem.Provider != "Sandbox" {
			t.Fatalf("child %q did not freeze browser policy: %+v, %v", sub, child, err)
		}
	}
}

func TestBrowserChildDispatchFollowsFeatureGate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	parent := createRun(t, s)
	frozen := fmt.Sprintf(`{"filesystem":{"provider":"Sandbox","workspace":"/workspace"},
		"subAgents":[{"name":"research","agentID":%q,"toolsets":["browser"],"browser":{"allowedDomains":["research.test"]}}]}`, parent.AgentID)
	if err := s.DB().
		Exec(`UPDATE durable_run SET spec = spec || ?::jsonb WHERE id = ?`, frozen, parent.ID).
		Error; err != nil {
		t.Fatal(err)
	}
	running := claim(t, s, "worker")
	req := ChildSpawnRequest{StepID: "spawn-browser", SubAgent: "research", Query: "browse", TTL: time.Minute}
	if _, err := s.BeginStep(
		ctx,
		running.Lease(),
		StepIntent{ID: req.StepID, Input: req.Query, Policy: Idempotent},
	); err != nil {
		t.Fatal(err)
	}
	spawn := func() (*Run, error) {
		return s.SpawnChildAndAwait(ctx, running.Lease(), req, json.RawMessage(`{}`), "await child")
	}
	if child, err := spawn(); child != nil || !errors.Is(err, ErrInvalid) ||
		!strings.Contains(err.Error(), "browser toolset is disabled") {
		t.Fatalf("disabled dispatch: %+v (%v)", child, err)
	}
	got, err := s.Get(ctx, "owner", parent.ID)
	if err != nil || got.Status != Running {
		t.Fatalf("parent suspended after rejected dispatch: %+v (%v)", got, err)
	}
	var children int64
	if err := s.DB().
		Model(&table.Run{}).
		Where("parent_run_id = ?", parent.ID).
		Count(&children).
		Error; err != nil ||
		children != 0 {
		t.Fatalf("rejected dispatch created %d children (%v)", children, err)
	}
	s.WithBrowserEnabled(true)
	if child, err := spawn(); err != nil || child.Status != Queued || !child.Spec.UsesBrowser() {
		t.Fatalf("enabled dispatch: %+v (%v)", child, err)
	}
}

func TestCanaryChildBucket(t *testing.T) {
	s := testStore(t)
	parent := createRun(t, s)
	if err := s.DB().
		Model(&table.Run{}).
		Where("id = ?", parent.ID).
		Update("routing_bucket", "canary").
		Error; err != nil {
		t.Fatal(err)
	}
	claimed := claim(t, s, "worker")
	intent := StepIntent{ID: "spawn", Input: "question", Policy: Idempotent}
	if _, err := s.BeginStep(t.Context(), claimed.Lease(), intent); err != nil {
		t.Fatal(err)
	}
	child, err := s.SpawnChildRun(t.Context(), claimed.Lease(), intent.ID, intent.Input, time.Hour)
	if err != nil || child.RoutingBucket != "canary" {
		t.Fatalf("child: %+v %v", child, err)
	}
}
