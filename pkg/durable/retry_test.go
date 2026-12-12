package durable

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

func TestDeferPreservesAttemptBudget(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := t.Context()
	session, cfg := testConversation(t, s, Spec{MaxTurns: 5})
	run, _, err := submitFixture(t, s, "owner", session.ID, NewID(), "wait for workspace", time.Hour, 1, cfg)
	if err != nil {
		t.Fatal(err)
	}
	state := json.RawMessage(`{"workspace":"waiting"}`)
	for range 3 {
		current := claim(t, s, "worker")
		if current.ID != run.ID || current.Attempt != 1 {
			t.Fatalf("claim used extra attempt: %+v", current)
		}
		if err := s.Defer(ctx, current.Lease(), state, "workspace settling", 0); err != nil {
			t.Fatal(err)
		}
		queued, err := s.Get(ctx, "owner", run.ID)
		if err != nil || queued.Status != Queued || queued.WorkerID != "" || queued.LeaseUntil != nil ||
			!json.Valid(queued.State) {
			t.Fatalf("deferred run = %+v, err = %v", queued, err)
		}
		var saved map[string]string
		if err := json.Unmarshal(queued.State, &saved); err != nil || saved["workspace"] != "waiting" {
			t.Fatalf("saved state = %s, err = %v", queued.State, err)
		}
		if err := s.Defer(ctx, current.Lease(), state, "stale claim", 0); !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("stale defer = %v, want ErrLeaseLost", err)
		}
	}
	current := claim(t, s, "worker")
	if current.Attempt != 1 || current.Epoch != 4 {
		t.Fatalf("fourth claim = %+v", current)
	}
	if err := s.CommitBoundary(
		ctx,
		current.Lease(),
		Boundary{Kind: BoundaryComplete, State: state, Output: "workspace acquired"},
	); err != nil {
		t.Fatal(err)
	}
	completed, err := s.Get(ctx, "owner", run.ID)
	if err != nil || completed.Status != Completed {
		t.Fatalf("completed run = %+v, err = %v", completed, err)
	}
	events, err := s.Events(ctx, "owner", run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	deferred := 0
	for i, event := range events {
		if event.Seq != int64(i+1) {
			t.Fatalf("event sequence has a gap: %+v", events)
		}
		if event.Kind == "RunDeferred" {
			deferred++
		}
	}
	if deferred != 3 || int64(len(events)) != completed.EventSeq {
		t.Fatalf(
			"deferred events = %d, events = %d, run event seq = %d",
			deferred,
			len(events),
			completed.EventSeq,
		)
	}
}

func TestDeferFailsAtDeadline(t *testing.T) {
	t.Parallel()
	for _, delay := range []time.Duration{0, time.Minute} {
		t.Run(delay.String(), func(t *testing.T) {
			s := testStore(t)
			ctx := t.Context()
			run := createRun(t, s)
			current := claim(t, s, "worker")
			deadlineOffset := -1
			if delay > 0 {
				deadlineOffset = 30
			}
			if err := s.DB().Model(&table.Run{}).Where("id = ?", run.ID).
				Update("deadline", gorm.Expr("clock_timestamp() + ? * interval '1 second'", deadlineOffset)).
				Error; err != nil {
				t.Fatal(err)
			}
			if err := s.Defer(
				ctx,
				current.Lease(),
				json.RawMessage(`{}`),
				"workspace settling",
				delay,
			); err != nil {
				t.Fatal(err)
			}
			failed, err := s.Get(ctx, "owner", run.ID)
			if err != nil || failed.Status != Failed || failed.Error != "execution deadline exceeded" ||
				failed.Attempt != 1 {
				t.Fatalf("deadline result = %+v, err = %v", failed, err)
			}
			events, err := s.Events(ctx, "owner", run.ID, failed.EventSeq-1)
			if err != nil || len(events) != 1 || events[0].Kind != "RunFailed" {
				t.Fatalf("deadline events = %+v, err = %v", events, err)
			}
		})
	}
}

func TestRunFinishedAtTerminalTransitions(t *testing.T) {
	store := testStore(t)
	ctx := t.Context()
	check := func(id string, want Status) {
		t.Helper()
		var row table.Run
		if err := store.DB().Select("status", "finished_at").Where("id = ?", id).Take(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.Status != want || (row.FinishedAt != nil) != want.Terminal() {
			t.Fatalf("run %s: status %s, finished_at %v, want %s", id, row.Status, row.FinishedAt, want)
		}
	}
	state := json.RawMessage(`{}`)
	for _, path := range []string{"retry", "defer", "failure", "expiry"} {
		t.Run(path, func(t *testing.T) {
			run := createRun(t, store)
			check(run.ID, Queued)
			if path == "expiry" {
				if err := store.DB().
					Exec("UPDATE durable_run SET deadline=clock_timestamp() WHERE id=?", run.ID).
					Error; err != nil {
					t.Fatal(err)
				}
				if _, err := store.Claim(ctx, "worker", time.Minute); !errors.Is(err, ErrNoWork) {
					t.Fatal(err)
				}
			} else {
				current := claim(t, store, "worker")
				check(run.ID, Running)
				switch path {
				case "retry":
					for {
						if err := store.Retry(
							ctx,
							current.Lease(),
							state,
							"failed",
							0,
						); err != nil {
							t.Fatal(err)
						}
						if current.Attempt >= current.MaxAttempts {
							break
						}
						check(run.ID, Queued)
						current = claim(t, store, "worker")
					}
				case "defer":
					if err := store.Defer(
						ctx,
						current.Lease(),
						state,
						"unavailable",
						2*time.Hour,
					); err != nil {
						t.Fatal(err)
					}
				case "failure":
					if err := store.CommitBoundary(
						ctx,
						current.Lease(),
						Boundary{Kind: BoundaryFail, State: state, Detail: "failed"},
					); err != nil {
						t.Fatal(err)
					}
				}
			}
			check(run.ID, Failed)
		})
	}
	parent, child := spawnWaitingParent(t, store, ctx, "child question")
	if err := store.Cancel(ctx, "owner", parent.ID); err != nil {
		t.Fatal(err)
	}
	check(parent.ID, Canceled)
	check(child.ID, Canceled)
}
