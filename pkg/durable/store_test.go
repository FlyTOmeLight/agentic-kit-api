package durable

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/testdb"
)

var sharedTestPool = testdb.NewSchemaPool[*Store](testdb.DefaultPoolSize())

func TestMain(m *testing.M) {
	os.Exit(runWithSharedTestStore(m))
}

func runWithSharedTestStore(m *testing.M) int {
	defer sharedTestPool.Cleanup()
	return m.Run()
}

func openSharedTestStore(ctx context.Context, dsn string) (*Store, *gorm.DB, func(), error) {
	var admin, s *Store
	var schema string
	cleanup := func() {
		if s != nil {
			s.Close()
		}
		if admin != nil {
			if schema != "" {
				_ = admin.db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`).Error
			}
			admin.Close()
		}
	}
	adminDSN, err := testdb.FastTestDSN(dsn, "")
	if err != nil {
		return nil, nil, cleanup, err
	}
	admin, err = Open(ctx, adminDSN)
	if err != nil {
		return nil, nil, cleanup, err
	}
	schema = "test_" + NewID()
	if err = admin.db.WithContext(ctx).Exec(`CREATE SCHEMA ` + schema).Error; err != nil {
		return nil, nil, cleanup, err
	}
	scopedDSN, err := testdb.FastTestDSN(dsn, schema)
	if err != nil {
		return nil, nil, cleanup, err
	}
	s, err = Open(ctx, scopedDSN)
	if err != nil {
		return nil, nil, cleanup, err
	}
	if err = s.InitSchema(ctx); err != nil {
		return nil, nil, cleanup, err
	}
	return s, s.db, cleanup, nil
}

func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL required for PostgreSQL integration tests")
	}
	s := sharedTestPool.Borrow(t, dsn, openSharedTestStore)
	return &Store{db: s.db}
}

func testConversation(t *testing.T, s *Store, spec Spec) (*Session, AgentConfig) {
	t.Helper()
	return chatSessionFixture(t, s, spec)
}

func createRun(t *testing.T, s *Store) *Run {
	t.Helper()
	session, cfg := testConversation(t, s, Spec{MaxTurns: 5})
	r, _, err := submitFixture(t, s, "owner", session.ID, NewID(), "question", time.Hour, 3, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func claim(t *testing.T, s *Store, worker string) *Run {
	t.Helper()
	r, err := s.Claim(context.Background(), worker, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestConcurrentClaimAndFence(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	r := createRun(t, s)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var winners []*Run
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := s.Claim(ctx, NewID(), time.Minute)
			if err == nil {
				mu.Lock()
				winners = append(winners, r)
				mu.Unlock()
			} else if !errors.Is(err, ErrNoWork) {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(winners) != 1 {
		t.Fatalf("got %d owners", len(winners))
	}
	old := winners[0]
	if err := s.db.WithContext(ctx).
		Model(&table.Run{}).
		Where("id = ?", r.ID).
		Update("lease_until", gorm.Expr("clock_timestamp()-interval '1 second'")).
		Error; err != nil {
		t.Fatal(err)
	}
	next := claim(t, s, "replacement")
	if next.Epoch <= old.Epoch {
		t.Fatal("epoch did not increase")
	}
	if err := s.CommitBoundary(
		ctx,
		old.Lease(),
		Boundary{Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "stale"},
	); !errors.Is(
		err,
		ErrLeaseLost,
	) {
		t.Fatalf("stale save accepted: %v", err)
	}
	if err := s.Renew(ctx, old.Lease(), time.Minute); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale renewal accepted: %v", err)
	}
	if err := s.CommitBoundary(
		ctx,
		next.Lease(),
		Boundary{Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "correct"},
	); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "owner", r.ID)
	if err != nil || got.Output != "correct" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestIdempotencyOwnershipAndCancellation(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	spec := Spec{Query: "hello", MaxTurns: 2}
	key := NewID()
	session, cfg := testConversation(t, s, spec)
	r, created, err := submitFixture(t, s, "owner", session.ID, key, spec.Query, time.Hour, 3, cfg)
	if err != nil || !created {
		t.Fatal(err)
	}
	repeat, created, err := submitFixture(t, s, "owner", session.ID, key, spec.Query, time.Hour, 3, cfg)
	if err != nil || created || repeat.ID != r.ID {
		t.Fatal("submission not idempotent", err)
	}
	spec.Query = "changed"
	if _, _, err = submitFixture(
		t,
		s,
		"owner",
		session.ID,
		key,
		spec.Query,
		time.Hour,
		3,
		cfg,
	); !errors.Is(
		err,
		ErrConflict,
	) {
		t.Fatal(err)
	}
	if _, err = s.Get(ctx, "other", r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal("cross owner read", err)
	}
	active := claim(t, s, "a")
	if err = s.Cancel(ctx, "owner", r.ID); err != nil {
		t.Fatal(err)
	}
	if err = s.CommitBoundary(
		ctx,
		active.Lease(),
		Boundary{Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "wrong"},
	); !errors.Is(
		err,
		ErrLeaseLost,
	) {
		t.Fatal(err)
	}
	if _, err = s.Claim(ctx, "b", time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatal("canceled task reclaimed", err)
	}
}

func TestUnsafeStepAndHumanResolution(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	createRun(t, s)
	r := claim(t, s, "a")
	if d, err := s.BeginStep(
		ctx,
		r.Lease(),
		StepIntent{ID: "submit", Input: "arguments", Policy: Unsafe},
	); err != nil ||
		d.Outcome != StepExecute {
		t.Fatalf("first step: %+v %v", d, err)
	}
	if d, err := s.BeginStep(
		ctx,
		r.Lease(),
		StepIntent{ID: "submit", Input: "arguments", Policy: Unsafe},
	); err != nil ||
		d.Outcome != StepUncertain {
		t.Fatalf("unsafe repeated: %+v %v", d, err)
	}
	state := json.RawMessage(`{}`)
	if err := s.CommitBoundary(ctx, r.Lease(), Boundary{
		Kind:        BoundaryAwaitReview,
		State:       state,
		Detail:      "uncertain",
		WaitingStep: "submit",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SupplyResult(ctx, "owner", r.ID, "wrong", "ok", InteractionReview); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := s.SupplyResult(ctx, "owner", r.ID, "submit", "external receipt", InteractionReview); err != nil {
		t.Fatal(err)
	}
	next := claim(t, s, "b")
	d, err := s.BeginStep(ctx, next.Lease(), StepIntent{ID: "submit", Input: "arguments", Policy: Unsafe})
	if err != nil || d.Outcome != StepReplay || d.Result != "external receipt" {
		t.Fatalf("decision=%+v err=%v", d, err)
	}
}

func TestResultAndEventCommitTogether(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	createRun(t, s)
	r := claim(t, s, "a")
	// Force an event insert failure: the state update MUST roll back too.
	t.Cleanup(func() {
		_ = s.db.Exec(
			`DROP TRIGGER IF EXISTS reject_event ON durable_event; DROP FUNCTION IF EXISTS reject_event()`,
		).Error
	})
	err := s.db.WithContext(ctx).
		Exec(`CREATE FUNCTION reject_event() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'injected failure'; END; $$; CREATE TRIGGER reject_event BEFORE INSERT ON durable_event FOR EACH ROW EXECUTE FUNCTION reject_event()`).
		Error
	if err != nil {
		t.Fatal(err)
	}
	err = s.CommitBoundary(
		ctx,
		r.Lease(),
		Boundary{Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "should roll back"},
	)
	if err == nil {
		t.Fatal("expected transaction failure")
	}
	got, err := s.Get(ctx, "owner", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != Running || got.Output != "" {
		t.Fatalf("partial commit: %+v", got)
	}
}

func TestDeadlineAndAttemptLimit(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	r := createRun(t, s)
	if err := s.db.WithContext(ctx).
		Model(&table.Run{}).
		Where("id = ?", r.ID).
		Update("deadline", gorm.Expr("clock_timestamp()-interval '1 second'")).
		Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Claim(ctx, "a", time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "owner", r.ID)
	if err != nil || got.Status != Failed {
		t.Fatalf("deadline not enforced: %+v %v", got, err)
	}
}

func TestSessionHistoryAndSingleActiveRun(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	session, cfg := testConversation(t, s, Spec{})
	first, _, err := submitFixture(t, s, "owner", session.ID, "first", "first question", time.Hour, 3, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = submitFixture(
		t, s, "owner", session.ID, "second", "second question", time.Hour, 3, cfg,
	); !errors.Is(
		err,
		ErrConflict,
	) {
		t.Fatal("active predecessor accepted", err)
	}
	running := claim(t, s, "a")
	if running.ID != first.ID {
		t.Fatal("wrong task")
	}
	if err = s.CommitBoundary(
		ctx,
		running.Lease(),
		Boundary{Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "first answer"},
	); err != nil {
		t.Fatal(err)
	}
	second, _, err := submitFixture(t, s, "owner", session.ID, "second", "second question", time.Hour, 3, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Spec.History) != 2 || second.Spec.History[0].Content != "first question" ||
		second.Spec.History[1].Content != "first answer" {
		t.Fatalf("history %+v", second.Spec.History)
	}
}

func TestJSONRoundTripAndRepeatedSchemaInit(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	temperature := float32(0.3)
	spec := Spec{
		PricingFrozen: true,
		AgentID:       "agent",
		ConfigVersion: "1",
		Query:         "中文问题",
		MaxTurns:      5,
		Model: ModelSpec{
			Name:        "model",
			BaseURL:     "http://localhost:11434/v1",
			Temperature: &temperature,
		},
		Tools: []ToolSpec{
			{
				Name: "lookup",
				URL:  "http://localhost:9000/tool",
				Parameters: json.RawMessage(
					`{"type":"object","properties":{"term":{"type":"string"}}}`,
				),
				Policy: ReadOnly,
			},
		},
	}
	session, cfg := testConversation(t, s, spec)
	spec.AgentID = session.AgentID
	run, _, err := submitFixture(t, s, "owner", session.ID, "request", spec.Query, time.Hour, 3, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.InitSchema(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "owner", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := json.Marshal(spec)
	gotJSON, _ := json.Marshal(got.Spec)
	var wantValue, gotValue any
	if err = json.Unmarshal(wantJSON, &wantValue); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(gotJSON, &gotValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(wantValue, gotValue) {
		t.Fatalf("configuration changed: %s", gotJSON)
	}
	active := claim(t, s, "worker")
	if err = s.CommitBoundary(ctx, active.Lease(), Boundary{
		Kind:  BoundaryModelStarted,
		State: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.CommitBoundary(
		ctx,
		active.Lease(),
		Boundary{Kind: BoundaryComplete, State: json.RawMessage(`{}`)},
	); err != nil {
		t.Fatal(err)
	}
	got, err = s.Get(ctx, "owner", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Output != "" || got.Error != "" || got.WaitingStep != "" || got.LeaseUntil != nil {
		t.Fatalf("zero or NULL values not persisted: %+v", got)
	}
	events, err := s.Events(ctx, "owner", run.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Status Status
		Output string
	}
	if err = json.Unmarshal(events[len(events)-1].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Status != Completed || payload.Output != "" {
		t.Fatalf("event JSON changed: %+v", payload)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.Get(canceled, "owner", run.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("query ignored cancellation: %v", err)
	}
}
