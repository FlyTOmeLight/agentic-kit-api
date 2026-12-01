package durable

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

func TestGoalIterationRequiresSavedWorkspace(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{
		"saved", "idle", "saving", "released without checkpoint", "old epoch", "wrong profile", "lost", "ambiguous", "outside workspace",
	} {
		t.Run(scenario, func(t *testing.T) {
			store := testStore(t)
			goal, previous := failedGoalIteration(t, store)
			ctx := context.Background()
			current, err := store.Get(ctx, "owner", previous.ID)
			if err != nil {
				t.Fatal(err)
			}
			spec := current.Spec
			spec.Toolsets = []string{"filesystem"}
			spec.Filesystem = &FilesystemBinding{
				Provider: "Sandbox", URL: "http://sandbox-center", TokenEnv: "SANDBOX_TOKEN",
				Workspace: "/workspace/repo", RestoreFromSandboxID: "older-sandbox",
			}
			if scenario == "outside workspace" {
				spec.Filesystem.Workspace = "/tmp/repo"
			}
			data, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			if err = store.db.Model(&table.Run{}).
				Where("id = ?", previous.ID).
				Update("spec", string(data)).
				Error; err != nil {
				t.Fatal(err)
			}
			env := table.RunEnvironment{
				ID:              NewID(),
				RunID:           previous.ID,
				RequestKey:      NewID(),
				RunEpoch:        current.Epoch,
				ProfileID:       "coding",
				ProfileRevision: 1,
				SandboxID:       "saved-sandbox",
				LeaseID:         "saved-lease",
				Generation:      1,
				Status:          EnvironmentReleased,
				SavedCheckpoint: fmt.Sprintf("sha256:%064x:%064x", 1, 2),
			}
			switch scenario {
			case "idle":
				env.Status = EnvironmentIdle
				env.SavedCheckpoint = ""
			case "saving":
				env.Status = EnvironmentActive
				env.SavedCheckpoint = ""
			case "released without checkpoint":
				env.SavedCheckpoint = ""
			case "old epoch":
				env.RunEpoch--
			case "wrong profile":
				env.ProfileID = "different"
			case "lost":
				env.Status = EnvironmentLost
			}
			if err = store.db.Create(&env).Error; err != nil {
				t.Fatal(err)
			}
			if scenario == "ambiguous" {
				other := env
				other.ID, other.RequestKey, other.SandboxID = NewID(), NewID(), "another-sandbox"
				if err = store.db.Create(&other).Error; err != nil {
					t.Fatal(err)
				}
			}
			next, err := store.QueueGoalIteration(ctx)
			if scenario == "saving" {
				if !errors.Is(err, ErrNoWork) {
					t.Fatalf("saving workspace was eligible: next=%+v err=%v", next, err)
				}
				state, readErr := store.GetGoal(ctx, "owner", goal.ID)
				if readErr != nil || state.Status != GoalActive {
					t.Fatalf("saving goal did not remain active: %+v %v", state, readErr)
				}
				if err = store.db.Model(&table.RunEnvironment{}).Where("id = ?", env.ID).
					Updates(map[string]any{"status": EnvironmentReleased, "saved_checkpoint": fmt.Sprintf("sha256:%064x:%064x", 1, 2)}).
					Error; err != nil {
					t.Fatal(err)
				}
				next, err = store.QueueGoalIteration(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "saved" || scenario == "saving" || scenario == "idle" {
				source := env.SandboxID
				if scenario == "idle" {
					source = ""
				}
				if next == nil || next.Spec.Filesystem == nil ||
					next.Spec.Filesystem.RestoreFromSandboxID != source || !next.Spec.Filesystem.PersistWorkspace ||
					next.Spec.Filesystem.Workspace != spec.Filesystem.Workspace ||
					next.GoalID != goal.ID {
					t.Fatalf("continuation lost workspace identity: %+v", next)
				}
				original, readErr := store.Get(ctx, "owner", previous.ID)
				if readErr != nil || original.Spec.Filesystem.RestoreFromSandboxID != "older-sandbox" {
					t.Fatalf("previous snapshot changed: %+v %v", original, readErr)
				}
				if _, err = store.QueueGoalIteration(ctx); !errors.Is(err, ErrNoWork) {
					t.Fatalf("workspace continuation duplicated: %v", err)
				}
				return
			}
			state, readErr := store.GetGoal(ctx, "owner", goal.ID)
			if next != nil || readErr != nil || state.Status != GoalBlocked ||
				state.ActiveRunID != previous.ID {
				t.Fatalf(
					"unrecoverable workspace did not block: next=%+v goal=%+v err=%v",
					next,
					state,
					readErr,
				)
			}
		})
	}
}

func TestGoalIterationIgnoresUnboundPreparingFromPriorEpoch(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := t.Context()
	session, cfg := testConversation(t, s, Spec{MaxTurns: 5})
	input := newTestGoal(session.ID, NewID(), "finish workspace changes")
	input.Evaluator = EvaluatorSpec{Kind: EvaluatorCommand, Config: "check"}
	goal, _, err := s.CreateGoal(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	run, _, err := submitFixture(t, s, "owner", session.ID, NewID(), "change workspace", time.Hour, 3, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.BindGoalToRun(ctx, "owner", goal.ID, run.ID); err != nil {
		t.Fatal(err)
	}
	spec := run.Spec
	spec.Toolsets = []string{"filesystem"}
	spec.Filesystem = &FilesystemBinding{
		Provider:         "Sandbox",
		URL:              "http://sandbox-center",
		TokenEnv:         "SANDBOX_TOKEN",
		Workspace:        "/workspace",
		PersistWorkspace: true,
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DB().Model(&table.Run{}).Where("id = ?", run.ID).Update("spec", string(data)).Error; err != nil {
		t.Fatal(err)
	}
	first := claim(t, s, "first-worker")
	for _, key := range []string{"abandon", "left-behind"} {
		if _, err := s.PrepareEnvironment(ctx, first.Lease(), key, "coding", 1); err != nil {
			t.Fatal(err)
		}
	}
	state := json.RawMessage(`{}`)
	if err := s.Retry(ctx, first.Lease(), state, "worker interrupted", 0); err != nil {
		t.Fatal(err)
	}
	second := claim(t, s, "second-worker")
	if second.Epoch != first.Epoch+1 {
		t.Fatalf("expected next epoch, got %d after %d", second.Epoch, first.Epoch)
	}
	if err := s.AbandonPreparingEnvironment(ctx, first.Lease(), "abandon"); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale abandon = %v, want ErrLeaseLost", err)
	}
	for _, key := range []string{"abandon", "abandon", "missing"} {
		if err := s.AbandonPreparingEnvironment(ctx, second.Lease(), key); err != nil {
			t.Fatal(err)
		}
	}
	abandoned, err := s.GetEnvironment(ctx, run.ID, "abandon")
	if err != nil || abandoned.Status != EnvironmentLost || abandoned.ReleasedAt == nil ||
		abandoned.SandboxID != "" {
		t.Fatalf("abandoned environment = %+v, err = %v", abandoned, err)
	}
	if _, err := s.PrepareEnvironment(ctx, second.Lease(), "saved", "coding", 1); err != nil {
		t.Fatal(err)
	}
	env, err := s.ActivateEnvironment(ctx, second.Lease(), "saved", "saved-sandbox", "saved-lease", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AbandonPreparingEnvironment(ctx, second.Lease(), "saved"); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoundary(
		ctx,
		second.Lease(),
		Boundary{Kind: BoundaryComplete, State: state, Output: "workspace changed"},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordEvaluation(ctx, "owner", goal.ID, run.ID, EvaluationFailed, "try again"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CheckGoalProgress(ctx, "owner", goal.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueueGoalIteration(ctx); !errors.Is(err, ErrNoWork) {
		t.Fatalf("active workspace should block continuation, got %v", err)
	}
	if err := s.DB().Model(&table.RunEnvironment{}).Where("id = ?", env.ID).
		Updates(map[string]any{"status": EnvironmentReleased, "saved_checkpoint": fmt.Sprintf("sha256:%064x:%064x", 1, 2)}).
		Error; err != nil {
		t.Fatal(err)
	}
	bound := table.RunEnvironment{
		ID: NewID(), RunID: run.ID, RunEpoch: first.Epoch, RequestKey: "old-bound", ProfileID: "coding",
		SandboxID: "old-sandbox", LeaseID: "old-lease", Generation: 1, Status: EnvironmentActive,
	}
	if err := s.DB().Create(&bound).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueueGoalIteration(ctx); !errors.Is(err, ErrNoWork) {
		t.Fatalf("old epoch still has a bound workspace, got %v", err)
	}
	if err := s.MarkEnvironmentReleased(ctx, bound.ID); err != nil {
		t.Fatal(err)
	}
	left, err := s.GetEnvironment(ctx, run.ID, "left-behind")
	if err != nil || left.Status != EnvironmentPreparing || left.SandboxID != "" || left.RunEpoch != first.Epoch {
		t.Fatalf("old unbound environment = %+v, err = %v", left, err)
	}
	next, err := s.QueueGoalIteration(ctx)
	if err != nil || next == nil || next.GoalID != goal.ID ||
		next.Spec.Filesystem.RestoreFromSandboxID != "saved-sandbox" {
		t.Fatalf("next iteration = %+v, err = %v", next, err)
	}
}
