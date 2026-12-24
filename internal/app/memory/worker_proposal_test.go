package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/workspace"
)

func seedWorkerProposalRun(
	t *testing.T, store *durable.Store, project, parent, userMessage string, scope *workspace.Scope,
) *table.Run {
	t.Helper()
	db := store.DB()
	agentRow := table.Agent{
		ID:        durable.NewID(),
		TenantID:  "tenant",
		ProjectID: project,
		OwnerID:   "owner",
		Revision:  1,
	}
	session := table.Session{
		ID: durable.NewID(), TenantID: agentRow.TenantID, ProjectID: project, OwnerID: agentRow.OwnerID,
		AgentID: agentRow.ID,
	}
	if userMessage != "" {
		session.MessageSeq = 1
	}
	run := table.Run{
		ID:          durable.NewID(),
		TenantID:    agentRow.TenantID,
		ProjectID:   project,
		OwnerID:     agentRow.OwnerID,
		SessionID:   session.ID,
		RequestKey:  durable.NewID(),
		Status:      execution.Queued,
		MaxAttempts: 3,
		ParentRunID: parent,
		Spec:        table.ExecutionSnapshot{Scope: scope, Toolsets: []string{agent.ToolsetMemory}},
	}
	if err := db.Raw("SELECT clock_timestamp() + interval '2 minutes'").Scan(&run.Deadline).Error; err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{&agentRow, &session, &run} {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}
	if userMessage != "" {
		initial := table.Message{
			SessionID: session.ID, RunID: run.ID, Seq: 1, Kind: "User",
			Message: execution.Message{Role: "user", Content: userMessage},
		}
		if err := db.Create(&initial).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Model(&run).Updates(map[string]any{
		"status": execution.Running, "worker_id": "worker", "epoch": 1,
		"lease_until": gorm.Expr("clock_timestamp() + interval '1 minute'"),
	}).Error; err != nil {
		t.Fatal(err)
	}
	return &run
}

func startWorkerProposalStep(
	t *testing.T,
	store *durable.Store,
	lease durable.Lease,
	stepID string,
	kind memory.ScopeKind,
	input memory.ProposalInput,
) {
	t.Helper()
	doc := input.Document
	var subjectPtr *string
	if doc.SubjectKey != "" {
		subject := doc.SubjectKey
		subjectPtr = &subject
	}
	args := workerProposalArguments{
		ScopeKind: kind, Kind: doc.Kind, SubjectKey: subjectPtr, Summary: doc.Summary, Body: doc.Body,
		TaskTags: doc.Conditions.TaskTags, ToolNames: doc.Conditions.ToolNames,
		TargetEntryID: input.TargetEntryID, BaseRevision: input.BaseRevision, Rationale: input.Rationale,
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	startWorkerToolStep(t, store, lease, stepID, agent.ProposeMemoryToolName, string(raw), agent.Idempotent)
}

func startWorkerToolStep(
	t *testing.T, store *durable.Store, lease durable.Lease, stepID, name, args string, policy agent.Policy,
) {
	t.Helper()
	if err := store.RecordDecision(t.Context(), lease, json.RawMessage(`{}`), durable.Message{
		Role: "assistant", ToolCalls: []durable.ToolCall{{ID: stepID, Name: name, Arguments: args}},
	}); err != nil {
		t.Fatal(err)
	}
	decision, err := store.BeginStep(t.Context(), lease, durable.StepIntent{
		ID: stepID, Input: name + "\x00" + args, Policy: policy,
	})
	if err != nil || decision.Outcome != durable.StepExecute {
		t.Fatalf("start step %s = %+v, %v", stepID, decision, err)
	}
}

func workerProposalInput() memory.ProposalInput {
	return memory.ProposalInput{Document: memory.Document{
		Scope: memory.Scope{
			Kind:    memory.ScopeProjectShared,
			Owner:   "invented",
			Tenant:  "invented",
			Project: "invented",
		},
		Kind:    memory.KindFact,
		AgentID: "invented",
		Summary: "a preference",
		Body:    json.RawMessage(`{"value":"tabs"}`),
		Source: memory.Source{
			Evidence: []memory.SourceEvidence{{RunID: "invented", MessageID: "invented"}},
		},
		OutputVisibility: memory.OutputProject,
	}, Rationale: "user asked to remember", AutoApply: true}
}

func TestWorkerProposalQuotaWithIndependentConnectionsAndReviewReplay(t *testing.T) {
	svc, store := testService(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	run := seedWorkerProposalRun(t, store, "", "", "first user request", nil)
	lease := durable.Lease{RunID: run.ID, WorkerID: "worker", Epoch: 1}
	input := workerProposalInput()
	var first *memory.WorkerProposalReceipt
	for i := range 11 {
		stepID := fmt.Sprintf("step:%d", i)
		startWorkerProposalStep(t, store, lease, stepID, memory.ScopeOwnerPrivate, input)
		if i >= 9 {
			continue
		}
		receipt, err := svc.CreateWorkerProposal(ctx, lease, stepID, memory.ScopeOwnerPrivate, input)
		if err != nil || receipt.Status != memory.ProposalPendingReview ||
			receipt.ScopeKind != memory.ScopeOwnerPrivate {
			t.Fatalf("proposal %d = %+v, %v", i, receipt, err)
		}
		if i == 0 {
			first = receipt
		}
	}
	var row table.MemoryProposal
	if err := store.DB().Where("id = ?", first.ID).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	wantScope := memory.Scope{Kind: memory.ScopeOwnerPrivate, Owner: run.OwnerID, Tenant: run.TenantID}
	wantEvidence := memory.SourceEvidence{
		RunID:     run.ID,
		MessageID: run.SessionID + ":1",
		Summary:   "first user request",
	}
	if row.Document.Scope != wantScope || row.AutoApply || row.Document.AgentID != "" ||
		row.Document.OutputVisibility != memory.OutputPrivate ||
		len(row.Document.Source.Evidence) != 1 || row.Document.Source.Evidence[0] != wantEvidence ||
		row.Document.Source.Actor != run.OwnerID || row.Document.Source.ProposalID != first.ID {
		t.Fatalf("proposal authority = %+v", row)
	}
	reviewerContext := access.WithScope(ctx, access.Scope{TenantID: run.TenantID})
	if approved, err := svc.ApproveProposal(
		reviewerContext,
		run.OwnerID,
		run.OwnerID,
		"review",
		first.ID,
		"",
	); err != nil ||
		approved.Status != memory.ProposalApproved {
		t.Fatalf("human approval = %+v, %v", approved, err)
	}

	ready := make(chan int, 2)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, stepID := range []string{"step:9", "step:10"} {
		go func() {
			results <- store.DB().WithContext(ctx).Connection(func(conn *gorm.DB) error {
				var backend int
				if err := conn.Raw("SELECT pg_backend_pid()").Scan(&backend).Error; err != nil {
					return err
				}
				ready <- backend
				select {
				case <-start:
				case <-ctx.Done():
					return ctx.Err()
				}
				_, err := NewService(conn, nil).CreateWorkerProposal(ctx, lease, stepID, memory.ScopeOwnerPrivate, input)
				return err
			})
		}()
	}
	var backends []int
	for range 2 {
		select {
		case backend := <-ready:
			backends = append(backends, backend)
		case err := <-results:
			t.Fatalf("open competing connection: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	close(start)
	if backends[0] == backends[1] {
		t.Fatalf("tests reused a backend: %v", backends)
	}
	var winners, conflicts int
	for range 2 {
		select {
		case err := <-results:
			switch {
			case err == nil:
				winners++
			case errors.Is(err, memory.ErrConflict):
				conflicts++
			default:
				t.Fatalf("quota race = %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	var count int64
	if err := store.DB().Model(&table.MemoryProposal{}).Count(&count).Error; err != nil ||
		winners != 1 || conflicts != 1 || count != 10 {
		t.Fatalf("quota race: winners %d, conflicts %d, persisted %d, error %v", winners, conflicts, count, err)
	}
	replayed, err := svc.CreateWorkerProposal(ctx, lease, "step:0", memory.ScopeOwnerPrivate, input)
	if err != nil || replayed.ID != first.ID || replayed.Status != memory.ProposalApproved {
		t.Fatalf("approved replay at capacity = %+v, %v", replayed, err)
	}
	input.Rationale = "different intent"
	if _, err := svc.CreateWorkerProposal(
		ctx,
		lease,
		"step:0",
		memory.ScopeOwnerPrivate,
		input,
	); !errors.Is(
		err,
		memory.ErrForbidden,
	) {
		t.Fatalf("replay with a different intent: %v", err)
	}
}

func TestWorkerProposalScopeStepsAndSensitiveEvidence(t *testing.T) {
	svc, store := testService(t)
	ctx := t.Context()
	projectScope := &workspace.Scope{TenantID: "tenant", ProjectID: "project", ActorID: "owner"}
	projectRun := seedWorkerProposalRun(t, store, "project", "", "project request", projectScope)
	projectLease := durable.Lease{RunID: projectRun.ID, WorkerID: "worker", Epoch: 1}
	input := workerProposalInput()
	for _, kind := range []memory.ScopeKind{
		memory.ScopeProjectShared, memory.ScopeActorPrivate, memory.ScopeActorProject, memory.ScopeOwnerPrivate,
	} {
		if _, err := svc.CreateWorkerProposal(
			ctx,
			projectLease,
			"project",
			kind,
			input,
		); !errors.Is(
			err,
			memory.ErrForbidden,
		) {
			t.Errorf("scope %s without grant = %v", kind, err)
		}
	}
	var checks int
	svc.WithProjectWriteCheck(func(_ context.Context, owner string, scope access.Scope) (bool, error) {
		checks++
		return owner == "owner" && scope == (access.Scope{TenantID: "tenant", ProjectID: "project"}), nil
	})
	if _, err := svc.CreateWorkerProposal(
		ctx,
		projectLease,
		"fake",
		memory.ScopeActorProject,
		input,
	); !errors.Is(
		err,
		durable.ErrConflict,
	) {
		t.Fatalf("nonexistent step = %v", err)
	}
	for _, kind := range []memory.ScopeKind{memory.ScopeActorProject, memory.ScopeOwnerPrivate} {
		step := string(kind)
		startWorkerProposalStep(t, store, projectLease, step, kind, input)
		receipt, err := svc.CreateWorkerProposal(ctx, projectLease, step, kind, input)
		if err != nil || receipt.ScopeKind != kind {
			t.Fatalf("project Run proposal for %s = %+v, %v", kind, receipt, err)
		}
	}
	if checks != 3 {
		t.Fatalf("Forge project checks = %d", checks)
	}

	child := seedWorkerProposalRun(t, store, "", projectRun.ID, "", nil)
	childLease := durable.Lease{RunID: child.ID, WorkerID: "worker", Epoch: 1}
	if _, err := svc.CreateWorkerProposal(
		ctx,
		childLease,
		"child",
		memory.ScopeOwnerPrivate,
		input,
	); !errors.Is(
		err,
		memory.ErrForbidden,
	) {
		t.Fatalf("child Run = %v", err)
	}

	private := seedWorkerProposalRun(t, store, "", "", "", &workspace.Scope{TenantID: "tenant", ActorID: "owner"})
	privateLease := durable.Lease{RunID: private.ID, WorkerID: "worker", Epoch: 1}
	startWorkerProposalStep(t, store, privateLease, "private", memory.ScopeActorPrivate, input)
	receipt, err := svc.CreateWorkerProposal(ctx, privateLease, "private", memory.ScopeActorPrivate, input)
	if err != nil || receipt.ScopeKind != memory.ScopeActorPrivate {
		t.Fatalf("actor-private proposal = %+v, %v", receipt, err)
	}
	var accepted table.MemoryProposal
	if err := store.DB().Where("id = ?", receipt.ID).Take(&accepted).Error; err != nil {
		t.Fatal(err)
	}
	if got := accepted.Document.Source.Evidence; len(got) != 1 ||
		got[0] != (memory.SourceEvidence{RunID: private.ID}) {
		t.Fatalf("evidence without initial message = %+v", got)
	}

	sensitive := seedWorkerProposalRun(t, store, "", "", "contact: 13812345678", nil)
	sensitiveLease := durable.Lease{RunID: sensitive.ID, WorkerID: "worker", Epoch: 1}
	startWorkerProposalStep(t, store, sensitiveLease, "sensitive", memory.ScopeOwnerPrivate, input)
	if _, err := svc.CreateWorkerProposal(
		ctx,
		sensitiveLease,
		"sensitive",
		memory.ScopeOwnerPrivate,
		input,
	); !errors.Is(
		err,
		memory.ErrSensitiveContent,
	) {
		t.Fatalf("sensitive initial User evidence = %v", err)
	}
	var count int64
	if err := store.DB().Model(&table.MemoryProposal{}).Count(&count).Error; err != nil || count != 3 {
		t.Fatalf("accepted proposals = %d, %v", count, err)
	}
}

func TestWorkerProposalChecksLeaseAfterForgeAndRunLock(t *testing.T) {
	t.Run("during Forge check", func(t *testing.T) {
		svc, store := testService(t)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		run := seedWorkerProposalRun(t, store, "project", "", "project request",
			&workspace.Scope{TenantID: "tenant", ProjectID: "project", ActorID: "owner"})
		lease := durable.Lease{RunID: run.ID, WorkerID: "worker", Epoch: 1}
		startWorkerProposalStep(t, store, lease, "call", memory.ScopeActorProject, workerProposalInput())
		svc.WithProjectWriteCheck(func(ctx context.Context, _ string, _ access.Scope) (bool, error) {
			// This independent transaction can update the row only if the
			// preflight is calling Forge without holding the Run lock.
			err := store.DB().WithContext(ctx).Model(&table.Run{}).Where("id = ?", run.ID).
				Update("lease_until", gorm.Expr("clock_timestamp()")).Error
			return err == nil, err
		})
		if _, err := svc.CreateWorkerProposal(
			ctx,
			lease,
			"call",
			memory.ScopeActorProject,
			workerProposalInput(),
		); !errors.Is(
			err,
			durable.ErrLeaseLost,
		) {
			t.Fatalf("stale lease after Forge: %v", err)
		}
	})
	t.Run("while waiting for the Run row", func(t *testing.T) {
		_, store := testService(t)
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		run := seedWorkerProposalRun(t, store, "", "", "request", nil)
		lease := durable.Lease{RunID: run.ID, WorkerID: "worker", Epoch: 1}
		startWorkerProposalStep(t, store, lease, "call", memory.ScopeOwnerPrivate, workerProposalInput())
		db := store.DB().WithContext(ctx)
		if err := db.Model(&table.Run{}).Where("id = ?", run.ID).
			Update("lease_until", gorm.Expr("clock_timestamp() + interval '2 seconds'")).Error; err != nil {
			t.Fatal(err)
		}
		locker := db.Begin()
		if locker.Error != nil {
			t.Fatal(locker.Error)
		}
		defer locker.Rollback()
		if err := locker.Exec("SELECT id FROM durable_run WHERE id = ? FOR UPDATE", run.ID).Error; err != nil {
			t.Fatal(err)
		}
		backend := make(chan int, 1)
		result := make(chan error, 1)
		go func() {
			result <- db.Connection(func(conn *gorm.DB) error {
				var pid int
				if err := conn.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
					return err
				}
				backend <- pid
				_, err := NewService(conn, nil).CreateWorkerProposal(ctx, lease, "call", memory.ScopeOwnerPrivate, workerProposalInput())
				return err
			})
		}()
		var pid int
		select {
		case pid = <-backend:
		case err := <-result:
			t.Fatalf("start blocked request: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			var blocked bool
			if err := locker.Raw("SELECT pg_backend_pid() = ANY(pg_blocking_pids(?))", pid).
				Scan(&blocked).
				Error; err != nil {
				t.Fatal(err)
			}
			if blocked {
				break
			}
			select {
			case err := <-result:
				t.Fatalf("request did not wait for the Run lock: %v", err)
			case <-ticker.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		// Wait until the database clock crosses the original lease without
		// changing the locked row, so PostgreSQL cannot recheck a newer tuple.
		if err := locker.Exec(`SELECT pg_sleep(greatest(0, extract(epoch FROM lease_until - clock_timestamp())))
			FROM durable_run WHERE id = ?`, run.ID).Error; err != nil {
			t.Fatal(err)
		}
		if err := locker.Commit().Error; err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-result:
			if !errors.Is(err, durable.ErrLeaseLost) {
				t.Fatalf("stale lease after lock wait: %v", err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		var count int64
		if err := db.Model(&table.MemoryProposal{}).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("expired proposal persisted: %d, %v", count, err)
		}
	})
}

func TestWorkerOwnerPrivateProposalStaysInSourceProject(t *testing.T) {
	svc, store := testService(t)
	project := access.Scope{TenantID: "tenant", ProjectID: "project"}
	ctx := access.WithScope(t.Context(), project)
	tenantCtx := access.WithScope(t.Context(), access.Scope{TenantID: project.TenantID})
	allowed := true
	check := func(_ context.Context, owner string, got access.Scope) (bool, error) {
		return allowed && owner == "owner" && got == project, nil
	}
	svc.WithProjectReadCheck(check).WithProjectWriteCheck(check)
	run := seedWorkerProposalRun(t, store, project.ProjectID, "", "source project excerpt",
		&workspace.Scope{TenantID: project.TenantID, ProjectID: project.ProjectID, ActorID: "owner"})
	lease := durable.Lease{RunID: run.ID, WorkerID: "worker", Epoch: 1}
	input := workerProposalInput()
	startWorkerProposalStep(t, store, lease, "accepted", memory.ScopeOwnerPrivate, input)
	startWorkerProposalStep(t, store, lease, "revoked", memory.ScopeOwnerPrivate, input)
	receipt, err := svc.CreateWorkerProposal(ctx, lease, "accepted", memory.ScopeOwnerPrivate, input)
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.GetProposal(ctx, "owner", receipt.ID)
	if err != nil || got.Scope.Project != run.ProjectID ||
		got.Document.Source.Evidence[0].Summary != "source project excerpt" {
		t.Fatalf("project proposal = %+v, %v", got, err)
	}
	var row table.MemoryProposal
	if err := store.DB().
		Where("id = ?", receipt.ID).
		Take(&row).
		Error; err != nil ||
		row.ProjectID != run.ProjectID {
		t.Fatalf("stored source project = %q, %v", row.ProjectID, err)
	}
	if _, err := svc.GetProposal(tenantCtx, "owner", receipt.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("tenant-level project proposal read: %v", err)
	}
	allowed = false
	if _, err := svc.GetProposal(ctx, "owner", receipt.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("read after revocation: %v", err)
	}
	if _, err := svc.ApproveProposal(
		ctx,
		"owner",
		"owner",
		"approve",
		receipt.ID,
		"",
	); !errors.Is(
		err,
		memory.ErrForbidden,
	) {
		t.Fatalf("approval after revocation: %v", err)
	}
	if _, err := svc.RejectProposal(
		ctx,
		"owner",
		"owner",
		"withdraw",
		receipt.ID,
		"",
	); !errors.Is(
		err,
		memory.ErrForbidden,
	) {
		t.Fatalf("withdrawal would return the project evidence after revocation: %v", err)
	}
	for _, step := range []string{"accepted", "revoked"} {
		if _, err := svc.CreateWorkerProposal(
			ctx,
			lease,
			step,
			memory.ScopeOwnerPrivate,
			input,
		); !errors.Is(
			err,
			memory.ErrForbidden,
		) {
			t.Fatalf("submit after revocation for %s: %v", step, err)
		}
	}
}

func TestWorkerProposalRequiresFrozenIdempotentToolCall(t *testing.T) {
	svc, store := testService(t)
	ctx := t.Context()
	run := seedWorkerProposalRun(
		t,
		store,
		"",
		"",
		"request",
		&workspace.Scope{TenantID: "tenant", ActorID: "owner"},
	)
	lease := durable.Lease{RunID: run.ID, WorkerID: "worker", Epoch: 1}
	kind := memory.ScopeOwnerPrivate
	input := workerProposalInput()
	input.Document.SubjectKey = "subject"
	input.Document.Body = json.RawMessage(`{"value":"tabs","nested":{"b":2,"a":1}}`)
	input.Document.Conditions = memory.Conditions{TaskTags: []string{"editing"}, ToolNames: []string{"read_file"}}
	const args = `{"scope_kind":"OwnerPrivate","kind":"Fact","subject_key":"subject","summary":"a preference","body":{"value":"tabs","nested":{"b":2,"a":1}},"task_tags":["editing"],"tool_names":["read_file"],"rationale":"user asked to remember"}`
	startWorkerToolStep(t, store, lease, "other-tool", "read_file", args, agent.Idempotent)
	startWorkerToolStep(t, store, lease, "wrong-policy", agent.ProposeMemoryToolName, args, agent.ReadOnly)
	startWorkerToolStep(t, store, lease, "wrong-hash", agent.ProposeMemoryToolName, args, agent.Idempotent)
	if err := store.DB().Model(&table.Step{}).Where("run_id = ? AND step_id = ?", run.ID, "wrong-hash").
		Update("input_hash", durable.Hash([]byte("different intent"))).Error; err != nil {
		t.Fatal(err)
	}
	for stepID, want := range map[string]error{
		"other-tool": memory.ErrForbidden, "wrong-policy": durable.ErrConflict, "wrong-hash": durable.ErrConflict,
	} {
		if _, err := svc.CreateWorkerProposal(ctx, lease, stepID, kind, input); !errors.Is(err, want) {
			t.Errorf("step %q: %v, want %v", stepID, err, want)
		}
	}

	startWorkerToolStep(t, store, lease, "matches", agent.ProposeMemoryToolName, args, agent.Idempotent)
	if _, err := svc.CreateWorkerProposal(
		ctx,
		lease,
		"matches",
		memory.ScopeActorPrivate,
		input,
	); !errors.Is(
		err,
		memory.ErrForbidden,
	) {
		t.Fatalf("tampered scope kind: %v", err)
	}
	for name, change := range map[string]func(*memory.ProposalInput){
		"kind":      func(p *memory.ProposalInput) { p.Document.Kind = memory.KindPreference },
		"subject":   func(p *memory.ProposalInput) { p.Document.SubjectKey = "other" },
		"summary":   func(p *memory.ProposalInput) { p.Document.Summary = "changed" },
		"body":      func(p *memory.ProposalInput) { p.Document.Body = json.RawMessage(`{"value":"spaces"}`) },
		"tags":      func(p *memory.ProposalInput) { p.Document.Conditions.TaskTags = []string{"another"} },
		"tools":     func(p *memory.ProposalInput) { p.Document.Conditions.ToolNames = nil },
		"target":    func(p *memory.ProposalInput) { p.TargetEntryID, p.BaseRevision = "other", 1 },
		"rationale": func(p *memory.ProposalInput) { p.Rationale = "different explanation" },
	} {
		t.Run(name, func(t *testing.T) {
			edited := input
			change(&edited)
			if _, err := svc.CreateWorkerProposal(
				ctx,
				lease,
				"matches",
				kind,
				edited,
			); !errors.Is(
				err,
				memory.ErrForbidden,
			) {
				t.Fatalf("tampered parameter %s = %v", name, err)
			}
		})
	}
	semanticMatch := input
	semanticMatch.Document.Body = json.RawMessage(`{ "nested": {"a": 1, "b": 2}, "value": "tabs" }`)
	receipt, err := svc.CreateWorkerProposal(ctx, lease, "matches", kind, semanticMatch)
	if err != nil || receipt.Status != memory.ProposalPendingReview {
		t.Fatalf("semantically equivalent tool body = %+v, %v", receipt, err)
	}
	replay, err := svc.CreateWorkerProposal(ctx, lease, "matches", kind, input)
	if err != nil || replay.ID != receipt.ID {
		t.Fatalf("matching replay = %+v, %v", replay, err)
	}
	duplicateKey := strings.Replace(args, `"value":"tabs"`, `"value":"13812345678","value":"tabs"`, 1)
	startWorkerToolStep(
		t,
		store,
		lease,
		"duplicate-key",
		agent.ProposeMemoryToolName,
		duplicateKey,
		agent.Idempotent,
	)
	if _, err := svc.CreateWorkerProposal(
		ctx,
		lease,
		"duplicate-key",
		kind,
		input,
	); !errors.Is(
		err,
		memory.ErrSensitiveContent,
	) {
		t.Fatalf("canonicalized request hid sensitive frozen body: %v", err)
	}
}

func TestWorkerMergePreservesAgentProjectAudienceAndExpiration(t *testing.T) {
	svc, store := testService(t)
	project := access.Scope{TenantID: "tenant", ProjectID: "project"}
	ctx := access.WithScope(t.Context(), project)
	svc.WithProjectReadCheck(allowMemoryProject).WithProjectWriteCheck(allowMemoryProject)
	scope := memory.Scope{
		Kind:    memory.ScopeActorProject,
		Owner:   "owner",
		Actor:   "owner",
		Tenant:  "tenant",
		Project: "project",
	}
	doc := factDocument(scope, "editor", "editor settings", "original editor")
	doc.AgentID = "configured-agent"
	doc.OutputVisibility = memory.OutputProject
	validUntil := time.Now().Add(5 * time.Second).Unix()
	doc.ValidUntil = &validUntil
	entry, err := svc.Create(ctx, "owner", "owner", "manual-seed", doc)
	if err != nil {
		t.Fatal(err)
	}
	run := seedWorkerProposalRun(t, store, project.ProjectID, "", "project editor request",
		&workspace.Scope{TenantID: project.TenantID, ProjectID: project.ProjectID, ActorID: "owner"})
	lease := durable.Lease{RunID: run.ID, WorkerID: "worker", Epoch: 1}
	input := memory.ProposalInput{
		Document:      factDocument(scope, doc.SubjectKey, "editor settings merged", "new editor preference"),
		TargetEntryID: entry.ID, BaseRevision: entry.Revision,
	}
	input.Document.AgentID = "worker-supplied-agent"
	input.Document.OutputVisibility = memory.OutputPrivate
	startWorkerProposalStep(t, store, lease, "merge", memory.ScopeActorProject, input)
	changedExpiration := input
	changedExpiration.Document.ValidUntil = &validUntil
	if _, err := svc.CreateWorkerProposal(
		ctx,
		lease,
		"merge",
		memory.ScopeActorProject,
		changedExpiration,
	); !errors.Is(
		err,
		memory.ErrInvalid,
	) {
		t.Fatalf("worker-supplied expiration: %v", err)
	}
	staleInput := input
	staleInput.BaseRevision++
	if _, err := svc.CreateWorkerProposal(
		ctx,
		lease,
		"merge",
		memory.ScopeActorProject,
		staleInput,
	); !errors.Is(
		err,
		memory.ErrForbidden,
	) {
		t.Fatalf("tampered base revision: %v", err)
	}
	receipt, err := svc.CreateWorkerProposal(ctx, lease, "merge", memory.ScopeActorProject, input)
	if err != nil {
		t.Fatal(err)
	}
	proposal, err := svc.GetProposal(ctx, "owner", receipt.ID)
	if err != nil || proposal.Document.AgentID != doc.AgentID ||
		proposal.Document.OutputVisibility != memory.OutputProject ||
		proposal.Document.ValidUntil == nil || *proposal.Document.ValidUntil != validUntil {
		t.Fatalf("merge proposal metadata = %+v, %v", proposal, err)
	}
	approved, err := svc.ApproveProposal(ctx, "owner", "owner", "approve-merge", receipt.ID, "")
	if err != nil || approved.Status != memory.ProposalApproved || approved.AppliedEntryID != entry.ID {
		t.Fatalf("merge approval = %+v, %v", approved, err)
	}
	recallCtx := access.WithProjectRead(ctx, "owner", project)
	entries, err := svc.RecallTx(recallCtx, store.DB().WithContext(recallCtx), scope,
		memory.AudienceProject, doc.AgentID, "editor", memory.RecallFilter{})
	if err != nil || len(entries) != 1 || entries[0].ID != entry.ID ||
		entries[0].AgentID != doc.AgentID || entries[0].OutputVisibility != memory.OutputProject ||
		entries[0].Summary != input.Document.Summary || entries[0].ValidUntil == nil || *entries[0].ValidUntil != validUntil {
		t.Fatalf("project audience recall = %+v, %v", entries, err)
	}
	revision := entries[0].Revision
	// Recall compares Unix seconds, so the entry expires at the next second.
	expiration := time.NewTimer(time.Until(time.Unix(validUntil+1, 0)))
	defer expiration.Stop()
	select {
	case <-expiration.C:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	entries, err = svc.RecallTx(recallCtx, store.DB().WithContext(recallCtx), scope,
		memory.AudienceProject, doc.AgentID, "editor", memory.RecallFilter{})
	if err != nil || len(entries) != 0 {
		t.Fatalf("expired target recalled: %+v, %v", entries, err)
	}
	if _, err := svc.Retire(ctx, "owner", "owner", "retire-target", entry.ID, revision); err != nil {
		t.Fatal(err)
	}
	replayed, err := svc.CreateWorkerProposal(ctx, lease, "merge", memory.ScopeActorProject, input)
	if err != nil || replayed.ID != receipt.ID || replayed.Status != memory.ProposalApproved {
		t.Fatalf("merge replay after target retirement = %+v, %v", replayed, err)
	}
	replayedProposal, err := svc.GetProposal(ctx, "owner", replayed.ID)
	if err != nil || replayedProposal.Document.ValidUntil == nil ||
		*replayedProposal.Document.ValidUntil != validUntil {
		t.Fatalf("merge replay changed the frozen expiration: %+v, %v", replayedProposal, err)
	}
}

func TestWorkerMergeResolvesSubjectFromTargetRecalledInModelContext(t *testing.T) {
	svc, store := testService(t)
	ctx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant"})
	scope := memory.Scope{Kind: memory.ScopeOwnerPrivate, Owner: "owner", Tenant: "tenant"}
	var targets []*memory.Entry
	for _, kind := range []memory.Kind{memory.KindFact, memory.KindPreference, memory.KindProcedure} {
		doc := factDocument(scope, "hidden.subject."+string(kind), "editor guidance", "editor workflow")
		doc.Kind = kind
		target, err := svc.Create(ctx, "owner", "owner", "create-"+string(kind), doc)
		if err != nil {
			t.Fatal(err)
		}
		targets = append(targets, target)
	}
	run := seedWorkerProposalRun(t, store, "", "", "update editor guidance", nil)
	var session table.Session
	if err := store.DB().Where("id = ?", run.SessionID).Take(&session).Error; err != nil {
		t.Fatal(err)
	}
	config := agent.AgentConfig{
		Prompt: &agent.PromptSpec{Inline: "System instructions."},
		Model:  agent.ModelSpec{Name: "test", BaseURL: "http://model.test/v1"}, MaxTurns: 3,
		Toolsets: []string{agent.ToolsetMemory},
	}
	prepare := durable.PrepareChatSubmission(config, session.AgentID, 1, svc)
	prepared, err := prepare(ctx, store.DB().WithContext(ctx), execution.SubmissionFacts{
		Owner: "owner", SessionID: session.ID, SessionAgentID: session.AgentID, Kind: execution.SubmitChat,
		Query: "editor", Memory: memory.SelectionRecall,
	})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := contextbuilder.DecodeSnapshot(contextbuilder.Envelope(prepared.ContextSnapshot))
	if err != nil {
		t.Fatal(err)
	}
	built, err := contextbuilder.Build(contextbuilder.BuildInput{
		FrozenMaterials: snapshot.Materials, Policy: snapshot.Policy, Budget: snapshot.Budget,
		CurrentTurn: []contextbuilder.Message{{Role: contextbuilder.RoleUser, Content: "editor"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.MemoryMode != contextbuilder.MemoryRecall || len(snapshot.Materials.Memory) != len(targets) {
		t.Fatalf("prepared snapshot did not recall all targets: %+v", snapshot.Materials.Memory)
	}
	var rendered strings.Builder
	for _, msg := range built.Messages {
		rendered.WriteString(msg.Content)
	}
	lease := durable.Lease{RunID: run.ID, WorkerID: "worker", Epoch: 1}
	for _, target := range targets {
		t.Run(string(target.Kind), func(t *testing.T) {
			wantRef := fmt.Sprintf("[memory id=%q revision=%d", target.ID, target.Revision)
			if !strings.Contains(rendered.String(), wantRef) ||
				!strings.Contains(
					rendered.String(),
					`\u005b`+string(target.Kind)+"] "+target.Summary,
				) ||
				strings.Contains(rendered.String(), target.SubjectKey) {
				t.Fatalf(
					"model context omitted reference or disclosed the subject: %s",
					rendered.String(),
				)
			}
			input := memory.ProposalInput{
				Document: factDocument(
					scope,
					"",
					"editor guidance merged",
					"updated editor workflow",
				),
				TargetEntryID: target.ID,
				BaseRevision:  target.Revision,
			}
			input.Document.Kind = target.Kind
			stepID := "merge-" + string(target.Kind)
			startWorkerProposalStep(t, store, lease, stepID, scope.Kind, input)
			explicitEmptyRaw := fmt.Sprintf(
				`{"scope_kind":%q,"kind":%q,"subject_key":"","summary":%q,"body":%s,"target_entry_id":%q,"base_revision":%d}`,
				scope.Kind,
				target.Kind,
				input.Document.Summary,
				string(input.Document.Body),
				target.ID,
				target.Revision,
			)
			startWorkerToolStep(
				t,
				store,
				lease,
				stepID+"-explicit-empty",
				agent.ProposeMemoryToolName,
				explicitEmptyRaw,
				agent.Idempotent,
			)
			if _, err := svc.CreateWorkerProposal(
				ctx,
				lease,
				stepID+"-explicit-empty",
				scope.Kind,
				input,
			); !errors.Is(err, memory.ErrInvalid) {
				t.Fatalf("explicit empty subject_key in frozen call: %v", err)
			}
			explicitWrong := input
			explicitWrong.Document.SubjectKey = "wrong.subject"
			startWorkerProposalStep(t, store, lease, stepID+"-wrong", scope.Kind, explicitWrong)
			if _, err := svc.CreateWorkerProposal(
				ctx,
				lease,
				stepID+"-wrong",
				scope.Kind,
				explicitWrong,
			); !errors.Is(
				err,
				memory.ErrInvalid,
			) {
				t.Fatalf("explicit wrong subject: %v", err)
			}
			explicitMatch := input
			explicitMatch.Document.SubjectKey = target.SubjectKey
			startWorkerProposalStep(t, store, lease, stepID+"-explicit-match", scope.Kind, explicitMatch)
			matchedReceipt, err := svc.CreateWorkerProposal(
				ctx,
				lease,
				stepID+"-explicit-match",
				scope.Kind,
				explicitMatch,
			)
			if err != nil || matchedReceipt.Status != memory.ProposalPendingReview {
				t.Fatalf("explicit matching subject = %+v, %v", matchedReceipt, err)
			}
			receipt, err := svc.CreateWorkerProposal(ctx, lease, stepID, scope.Kind, input)
			if err != nil {
				t.Fatal(err)
			}
			explicitMatching := input
			explicitMatching.Document.SubjectKey = target.SubjectKey
			if _, err := svc.CreateWorkerProposal(
				ctx,
				lease,
				stepID,
				scope.Kind,
				explicitMatching,
			); !errors.Is(
				err,
				memory.ErrForbidden,
			) {
				t.Fatalf("changing omitted frozen subject to an explicit value: %v", err)
			}
			proposal, err := svc.ApproveProposal(ctx, "owner", "owner", "approve-"+stepID, receipt.ID, "")
			if err != nil || proposal.Status != memory.ProposalApproved ||
				proposal.Document.SubjectKey != target.SubjectKey || proposal.AppliedEntryID != target.ID {
				t.Fatalf("approve merge = %+v, %v", proposal, err)
			}
			updated, err := svc.Get(ctx, "owner", target.ID)
			if err != nil || updated.SubjectKey != target.SubjectKey ||
				updated.Summary != input.Document.Summary {
				t.Fatalf("updated memory = %+v, %v", updated, err)
			}
			replayed, err := svc.CreateWorkerProposal(ctx, lease, stepID, scope.Kind, input)
			if err != nil || replayed.ID != receipt.ID || replayed.Status != memory.ProposalApproved {
				t.Fatalf("replay with omitted subject = %+v, %v", replayed, err)
			}
		})
	}
}
