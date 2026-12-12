package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"gorm.io/gorm"

	agentapp "github.com/FlyTOmeLight/agentic-kit-api/internal/app/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func migrationAgent(t *testing.T, store *durable.Store) table.Agent {
	t.Helper()
	row := table.Agent{
		ID: "rollout", OwnerID: "owner", TenantID: "tenant", ProjectID: "project",
		PublishedVersion: 1, LatestVersion: 3, CanaryVersion: new(int64(2)), CanaryWeight: 100,
	}
	if err := store.DB().Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	for _, n := range []int64{1, 2, 3} {
		if err := store.DB().Create(&table.AgentVersion{AgentID: row.ID, Number: n}).Error; err != nil {
			t.Fatal(err)
		}
	}
	return row
}

func forceRollback(
	ctx context.Context,
	db *gorm.DB,
	row table.Agent,
	revision int64,
) (*sdk.AgentRolloutResponse, error) {
	ctx = access.WithScope(ctx, access.Scope{TenantID: row.TenantID, ProjectID: row.ProjectID})
	return agentapp.NewService(db, nil, false, nil, nil).UpdateAgentRollout(ctx, client.Identity{}, row.OwnerID,
		sdk.UpdateAgentRolloutRequest{
			ID:                         row.ID,
			ExpectedRolloutRevision:    revision,
			ForceMigrateActiveSessions: true,
		})
}

func TestForceRollbackOnlyIdleCanary(t *testing.T) {
	store := integrationStore(t)
	ctx := t.Context()
	row := migrationAgent(t, store)
	buckets := []string{"canary", "primary", "direct"}
	for _, bucket := range buckets {
		session := table.Session{
			ID: bucket, OwnerID: row.OwnerID, TenantID: row.TenantID, ProjectID: row.ProjectID,
			AgentID: row.ID, PinnedAgentVersion: 2, RoutingBucket: bucket,
		}
		if err := store.DB().Create(&session).Error; err != nil {
			t.Fatal(err)
		}
	}
	res, err := forceRollback(ctx, store.DB(), row, 0)
	if err != nil || res.MigratedSessions != 1 {
		t.Fatalf("migration: %+v %v", res, err)
	}
	for _, bucket := range buckets {
		wantVersion, wantBucket := int64(2), bucket
		if bucket == "canary" {
			wantVersion, wantBucket = 1, "primary"
		}
		session, err := store.Session(ctx, row.OwnerID, bucket)
		if err != nil || session.PinnedAgentVersion != wantVersion || session.RoutingBucket != wantBucket {
			t.Fatalf("after rollback of %s: %+v %v", bucket, session, err)
		}
	}
}

func TestForceRollbackAuditAtomicity(t *testing.T) {
	store := integrationStore(t)
	ctx := t.Context()
	db := store.DB()
	row := migrationAgent(t, store)
	sess, err := store.CreateSession(ctx, row.OwnerID, row.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	svc := agentapp.NewService(db, nil, false, nil, nil)
	if _, err := svc.UpdateAgentRollout(ctx, client.Identity{}, row.OwnerID, sdk.UpdateAgentRolloutRequest{
		ID: row.ID, ForceMigrateActiveSessions: true, CanaryVersion: new(int64(3)),
	}); !errors.Is(err, agent.ErrInvalid) {
		t.Fatalf("replace existing candidate: %v", err)
	}
	abort := errors.New("abort after audit insert")
	err = db.Transaction(func(tx *gorm.DB) error {
		if _, err := forceRollback(ctx, tx, row, 0); err != nil {
			return err
		}
		var pending table.AgentRolloutAudit
		if err := tx.Take(&pending).Error; err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatal(err)
	}
	var count int64
	if err := db.Model(&table.AgentRolloutAudit{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("audit after abort: %d %v", count, err)
	}
	got, err := store.Session(ctx, row.OwnerID, sess.ID)
	if err != nil || got.RoutingBucket != "canary" {
		t.Fatalf("session after abort: %+v %v", got, err)
	}
	if _, err := forceRollback(ctx, db, row, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := forceRollback(ctx, db, row, 0); !errors.Is(err, agent.ErrConflict) {
		t.Fatalf("stale revision: %v", err)
	}
	if _, err := forceRollback(ctx, db, row, 1); err != nil {
		t.Fatal(err)
	}
	var audits []table.AgentRolloutAudit
	if err := db.Order("rollout_revision").Find(&audits).Error; err != nil || len(audits) != 2 {
		t.Fatalf("audit history: %+v %v", audits, err)
	}
	for i, a := range audits {
		if a.ID == 0 || a.TenantID != row.TenantID || a.ProjectID != row.ProjectID || a.AgentID != row.ID ||
			a.ActorID != row.OwnerID || a.RolloutRevision != int64(i+1) || a.FromCanaryVersion != 2 ||
			a.ToPublishedVersion != 1 || a.MigratedSessions != int64(1-i) || a.CreatedAt.IsZero() {
			t.Fatalf("audit: %+v", a)
		}
	}
}

func TestForceRollbackSerializesWithFork(t *testing.T) {
	store := integrationStore(t)
	row := migrationAgent(t, store)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	session, err := store.CreateSession(ctx, row.OwnerID, row.ID, "")
	if err != nil {
		t.Fatal(err)
	}

	// Pause the rollback after the agent lock. A session-first fork will
	// block at its FK check here, then deadlock when migration resumes.
	tx := store.DB().WithContext(ctx).Begin()
	defer tx.Rollback()
	if _, err := table.LockAgent(tx, row.OwnerID, row.ID); err != nil {
		t.Fatal(err)
	}
	var pid int
	if err := tx.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
		t.Fatal(err)
	}
	var fork *durable.Session
	var forkErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		fork, forkErr = store.ForkSession(ctx, row.OwnerID, session.ID, durable.ForkSessionOptions{})
	}()
	defer func() { cancel(); <-done }()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-done:
			t.Fatalf("fork ended before agent unlock: %+v %v", fork, forkErr)
		case <-ticker.C:
		}
		var waiting bool
		if err := store.DB().WithContext(ctx).Raw(
			"SELECT EXISTS (SELECT FROM pg_stat_activity WHERE ? = ANY(pg_blocking_pids(pid)))", pid,
		).Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
	}
	res, err := forceRollback(ctx, tx, row, 0)
	if err != nil || res.MigratedSessions != 1 {
		t.Fatalf("rollback: %+v %v", res, err)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatal(err)
	}
	<-done
	if forkErr != nil || fork.RoutingBucket != "primary" || fork.PinnedAgentVersion != 1 {
		t.Fatalf("fork after migration: %+v %v", fork, forkErr)
	}
}

func bindCommandGoal(t *testing.T, store *durable.Store, run *durable.Run) *durable.Goal {
	t.Helper()
	goal, _, err := store.CreateGoal(t.Context(), durable.Goal{
		SessionID:  run.SessionID,
		OwnerID:    "owner",
		RequestKey: "goal",
		Objective:  "verify output",
		Evaluator:  durable.EvaluatorSpec{Kind: durable.EvaluatorCommand, Config: "check"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.BindGoalToRun(t.Context(), "owner", goal.ID, run.ID); err != nil {
		t.Fatal(err)
	}
	return goal
}

func completeRolloutRun(t *testing.T, store *durable.Store, id string) {
	t.Helper()
	run, err := store.Claim(t.Context(), "worker", time.Minute)
	if err != nil || run.ID != id {
		t.Fatalf("claim: %+v %v", run, err)
	}
	if err := store.CommitBoundary(t.Context(), run.Lease(), durable.Boundary{
		Kind: durable.BoundaryComplete, State: json.RawMessage(`{}`), Output: "answer",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestForceRollbackSkipsActiveGoalBetweenIterations(t *testing.T) {
	store := integrationStore(t)
	ctx := t.Context()
	db := store.DB()
	run := createDurableRun(t, store)
	// V1 was selected as a canary after V2 became primary.
	if err := db.Exec(
		"UPDATE agent SET published_version=2, latest_version=2, canary_version=1 WHERE id=?",
		run.AgentID,
	).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(
		"UPDATE agent_session SET routing_bucket='canary' WHERE id=?",
		run.SessionID,
	).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("UPDATE durable_run SET routing_bucket='canary' WHERE id=?", run.ID).Error; err != nil {
		t.Fatal(err)
	}
	row, err := table.GetAgent(db, "owner", run.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	goal := bindCommandGoal(t, store, run)
	evaluate := func(id string, status durable.EvaluationStatus, want durable.GoalStatus) {
		t.Helper()
		completeRolloutRun(t, store, id)
		if _, err := store.RecordEvaluation(ctx, "owner", goal.ID, id, status, "result"); err != nil {
			t.Fatal(err)
		}
		current, err := store.CheckGoalProgress(ctx, "owner", goal.ID)
		if err != nil || current.Status != want {
			t.Fatalf("goal: %+v %v", current, err)
		}
	}
	evaluate(run.ID, durable.EvaluationFailed, durable.GoalActive)
	if res, err := forceRollback(ctx, db, row, 0); err != nil || res.MigratedSessions != 0 {
		t.Fatalf("active goal: %+v %v", res, err)
	}
	if err := store.TransitionGoal(ctx, "owner", goal.ID, durable.GoalPaused); err != nil {
		t.Fatal(err)
	}
	if res, err := forceRollback(ctx, db, row, 1); err != nil || res.MigratedSessions != 0 {
		t.Fatalf("paused goal: %+v %v", res, err)
	}
	var pausedAudit table.AgentRolloutAudit
	if err := db.Where("agent_id = ? AND rollout_revision = ?", run.AgentID, 2).
		Take(&pausedAudit).
		Error; err != nil ||
		pausedAudit.MigratedSessions != 0 {
		t.Fatalf("paused audit: %+v %v", pausedAudit, err)
	}
	if err := store.TransitionGoal(ctx, "owner", goal.ID, durable.GoalActive); err != nil {
		t.Fatal(err)
	}
	next, err := store.QueueGoalIteration(ctx)
	if err != nil || next == nil || next.ConfigVersion != "1" || next.RoutingBucket != "canary" {
		t.Fatalf("next run: %+v %v", next, err)
	}
	evaluate(next.ID, durable.EvaluationPassed, durable.GoalComplete)
	if res, err := forceRollback(ctx, db, row, 2); err != nil || res.MigratedSessions != 1 {
		t.Fatalf("complete goal: %+v %v", res, err)
	}
	session, err := store.Session(ctx, "owner", run.SessionID)
	if err != nil || session.PinnedAgentVersion != 2 || session.RoutingBucket != "primary" {
		t.Fatalf("session: %+v %v", session, err)
	}
}
