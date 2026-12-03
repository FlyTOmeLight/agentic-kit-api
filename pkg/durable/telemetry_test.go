package durable

import (
	"context"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/telemetry"
)

const (
	businessTraceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"
	otherTraceParent    = "00-12345678901234567890123456789012-1234567890123456-01"
)

func TestSubmitStoresTraceParentWithoutChangingReplay(t *testing.T) {
	for _, borrowed := range []bool{false, true} {
		name := "accept"
		if borrowed {
			name = "submit"
		}
		t.Run(name, func(t *testing.T) {
			store := testStore(t)
			session, cfg := testConversation(t, store, Spec{MaxTurns: 5})
			agentID, version := sessionPublishedFixture(t, store, session.ID)
			cmd := execution.SubmitCommand{
				Owner: "owner", RequestKey: "traced", RequestHash: "hash", Query: "question",
				Kind: execution.SubmitChat, SessionID: session.ID, TTL: time.Hour, MaxAttempts: 3,
			}
			prepare := PrepareChatSubmission(cfg, agentID, version, nil)
			submit := func(ctx context.Context) (result execution.Submission, err error) {
				if borrowed {
					err = store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
						result, err = BindTransaction(tx).Submit(ctx, cmd, prepare)
						return err
					})
				} else {
					result.Run, result.Created, err = store.Accept(ctx, cmd, prepare)
				}
				return result, err
			}
			first, err := submit(telemetry.ContextWithTraceParent(t.Context(), businessTraceParent))
			if err != nil || !first.Created || first.Run.TraceParent != businessTraceParent {
				t.Fatalf("first submission: %+v %v", first, err)
			}
			replay, err := submit(telemetry.ContextWithTraceParent(t.Context(), otherTraceParent))
			if err != nil || replay.Created || replay.Run.ID != first.Run.ID ||
				replay.Run.TraceParent != first.Run.TraceParent {
				t.Fatalf("replay: %+v %v", replay, err)
			}
			var row table.Run
			if err = store.db.Where("id = ?", first.Run.ID).
				Take(&row).
				Error; err != nil ||
				row.RequestHash != cmd.RequestHash {
				t.Fatalf("request hash changed: %q %v", row.RequestHash, err)
			}
		})
	}
}

func TestChildTraceParent(t *testing.T) {
	for _, tc := range []struct{ name, active, want string }{
		{name: "inherit", active: "", want: businessTraceParent}, {name: "prefer active", active: otherTraceParent, want: otherTraceParent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := testStore(t)
			parent := createRun(t, store)
			parent.Spec.SelfDelegate = true
			updateChildTestSpec(t, store, parent, parent.Spec)
			setTestRunTraceParent(t, store, parent.ID, businessTraceParent)
			claimed := startChildStep(t, store, parent)
			ctx := telemetry.ContextWithTraceParent(t.Context(), tc.active)
			child, err := store.SpawnChildAndAwait(ctx, claimed.Lease(), ChildSpawnRequest{
				StepID: childTestStep, Query: "question", TTL: time.Minute,
			}, []byte(`{}`), "waiting for child")
			if err != nil || child.TraceParent != tc.want {
				t.Fatalf("child: %+v %v", child, err)
			}
		})
	}
}

func TestGoalIterationTraceParent(t *testing.T) {
	for _, tc := range []struct{ name, previous, want string }{
		{name: "prefer previous", previous: businessTraceParent, want: businessTraceParent}, {name: "legacy fallback", previous: "", want: otherTraceParent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := testStore(t)
			_, previous := failedGoalIteration(t, store)
			setTestRunTraceParent(t, store, previous.ID, tc.previous)
			next, err := store.QueueGoalIteration(
				telemetry.ContextWithTraceParent(t.Context(), otherTraceParent),
			)
			if err != nil || next.TraceParent != tc.want {
				t.Fatalf("iteration: %+v %v", next, err)
			}
		})
	}
}

func TestClaimOutboxWithTraceLocksOnlyEventAndKeepsOrder(t *testing.T) {
	store := testStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first := createRun(t, store)
	setTestRunTraceParent(t, store, first.ID, businessTraceParent)
	if err := store.Cancel(ctx, "owner", first.ID); err != nil {
		t.Fatal(err)
	}
	second := createRun(t, store)
	lock, head, ok, err := store.ClaimOutboxWithTrace(ctx)
	if err != nil || !ok || head.Event.RunID != first.ID || head.Event.Seq != 1 ||
		head.TraceParent != businessTraceParent {
		t.Fatalf("first claim: %+v, %v, %v", head, ok, err)
	}
	defer lock.Rollback()
	if err := store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL lock_timeout = '250ms'").Error; err != nil {
			return err
		}
		return tx.Exec("SELECT 1 FROM durable_run WHERE id = ? FOR UPDATE", first.ID).Error
	}); err != nil {
		t.Fatalf("outbox claim locked the run: %v", err)
	}
	other, next, ok, err := store.ClaimOutboxWithTrace(ctx)
	if err != nil || !ok || next.Event.RunID != second.ID || next.TraceParent != "" {
		t.Fatalf("claim while first head is locked: %+v, %v, %v", next, ok, err)
	}
	defer other.Rollback()
	if err := MarkPublished(lock, head.Event); err != nil {
		t.Fatal(err)
	}
	if err := lock.Commit().Error; err != nil {
		t.Fatal(err)
	}
	last, next, ok, err := store.ClaimOutboxWithTrace(ctx)
	if err != nil || !ok || next.Event.RunID != first.ID || next.Event.Seq != 2 ||
		next.TraceParent != businessTraceParent {
		t.Fatalf("next event: %+v, %v, %v", next, ok, err)
	}
	defer last.Rollback()
}

func setTestRunTraceParent(t *testing.T, store *Store, id, parent string) {
	t.Helper()
	if err := store.db.Model(&table.Run{}).Where("id = ?", id).Update("trace_parent", parent).Error; err != nil {
		t.Fatal(err)
	}
}
