package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

func TestProposalAuthorizationAutoApplyAndReplay(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectReadCheck(allowMemoryProject).
		WithProjectWriteCheck(func(_ context.Context, user string, _ access.Scope) (bool, error) {
			return user == "writer", nil
		})
	ctx := sharedContext(t.Context())
	request, _ := access.FromContext(ctx)
	recallCtx := access.WithProjectRead(ctx, "reader", request)
	req := memory.ProposalInput{Document: sharedFact(), AutoApply: true}
	pending := mustCreateProposal(t, svc, ctx, "reader", "shared", req)
	if pending.Status != memory.ProposalPendingReview || pending.AutoApply || pending.AppliedOperationID != "" {
		t.Fatalf("shared proposal = %+v", pending)
	}
	if entries := recallInTx(
		t,
		recallCtx,
		svc,
		store,
		pending.Scope,
		"",
		"editor",
		memory.RecallFilter{},
	); len(
		entries,
	) != 0 {
		t.Fatalf("pending proposal in recall: %+v", entries)
	}
	replay := mustCreateProposal(t, svc, ctx, "reader", "shared", req)
	if replay.ID != pending.ID {
		t.Fatalf("create replay = %s, want %s", replay.ID, pending.ID)
	}
	changed := req
	changed.Rationale = "different intent"
	if _, err := svc.CreateProposal(
		ctx,
		"reader",
		"reader",
		"shared",
		changed,
	); !errors.Is(
		err,
		memory.ErrConflict,
	) {
		t.Fatalf("changed create replay = %v", err)
	}
	if _, err := svc.ApproveProposal(
		ctx,
		"reader",
		"reader",
		"approve",
		pending.ID,
		"",
	); !errors.Is(
		err,
		memory.ErrForbidden,
	) {
		t.Fatalf("read-only approval = %v", err)
	}
	approved, err := svc.ApproveProposal(ctx, "writer", "writer", "approve", pending.ID, "checked")
	if err != nil || approved.Status != memory.ProposalApproved || approved.ReviewNote != "checked" ||
		approved.ReviewedAt == nil {
		t.Fatalf("approval = %+v, %v", approved, err)
	}
	reviewReplay, err := svc.ApproveProposal(ctx, "writer", "writer", "approve", pending.ID, "checked")
	if err != nil || reviewReplay.AppliedOperationID != approved.AppliedOperationID {
		t.Fatalf("approve replay = %+v, %v", reviewReplay, err)
	}
	if _, err := svc.ApproveProposal(
		ctx,
		"writer",
		"writer",
		"different",
		pending.ID,
		"",
	); !errors.Is(
		err,
		memory.ErrConflict,
	) {
		t.Fatalf("different approve key = %v", err)
	}
	entries := recallInTx(t, recallCtx, svc, store, pending.Scope, "", "editor", memory.RecallFilter{})
	if len(entries) != 1 || entries[0].ID != approved.AppliedEntryID ||
		entries[0].Source.Class != memory.SourceProposal ||
		entries[0].Source.Proposer != "reader" ||
		entries[0].Source.Actor != "writer" ||
		entries[0].Source.ProposalID != pending.ID {
		t.Fatalf("approved proposal recall = %+v", entries)
	}
	withdraw := mustCreateProposal(t, svc, ctx, "reader", "withdraw", req)
	for range 2 {
		rejected, err := svc.RejectProposal(ctx, "reader", "reader", "withdraw", withdraw.ID, "withdrawn")
		if err != nil || rejected.Status != memory.ProposalRejected || rejected.ReviewNote != "withdrawn" ||
			rejected.AppliedOperationID != "" {
			t.Fatalf("withdrawal = %+v, %v", rejected, err)
		}
	}

	privateCtx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant"})
	private := memory.ProposalInput{
		Document: factDocument(memory.Scope{Kind: memory.ScopeOwnerPrivate, Tenant: "tenant"},
			"private", "personal knowledge", "personal"),
		AutoApply: true,
	}
	auto := mustCreateProposal(t, svc, privateCtx, "reader", "auto", private)
	if auto.Status != memory.ProposalApproved || auto.ReviewedBy != "reader" || auto.ReviewedAt == nil ||
		auto.AppliedOperationID == "" || auto.AppliedEntryID == "" || auto.AppliedRevision == nil || *auto.AppliedRevision != 1 {
		t.Fatalf("automatic approval = %+v", auto)
	}
	if got := mustCreateProposal(
		t,
		svc,
		privateCtx,
		"reader",
		"auto",
		private,
	); got.AppliedOperationID != auto.AppliedOperationID {
		t.Fatalf("automatic replay = %+v", got)
	}
	if _, err := svc.GetProposal(privateCtx, "writer", auto.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("foreign private proposal = %v", err)
	}
	private.AutoApply = false
	private.Document.SubjectKey, private.Document.Summary = "candidate", "pending candidate"
	candidate := mustCreateProposal(t, svc, privateCtx, "reader", "candidate", private)
	entries = recallInTx(t, privateCtx, svc, store, candidate.Scope, "", "candidate", memory.RecallFilter{})
	if len(entries) != 0 {
		t.Fatalf("private candidate in recall: %+v", entries)
	}
}

func TestProposalRejectsStaleRevision(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectReadCheck(allowMemoryProject).WithProjectWriteCheck(allowMemoryProject)
	ctx := sharedContext(t.Context())
	doc := sharedFact()
	entry, err := svc.Create(ctx, "alice", "alice", "create", doc)
	if err != nil {
		t.Fatal(err)
	}
	doc.Summary = "candidate revision"
	proposal := mustCreateProposal(t, svc, ctx, "bob", "candidate", memory.ProposalInput{
		Document: doc, TargetEntryID: entry.ID, BaseRevision: entry.Revision,
	})
	doc.Summary = "human correction"
	if _, err := svc.Update(ctx, "alice", "alice", "correct", entry.ID, entry.Revision, doc); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveProposal(
		ctx,
		"alice",
		"alice",
		"approve",
		proposal.ID,
		"checked",
	); !errors.Is(
		err,
		memory.ErrConflict,
	) {
		t.Fatalf("stale approval = %v", err)
	}
	got, err := svc.GetProposal(ctx, "bob", proposal.ID)
	if err != nil || got.Status != memory.ProposalRejected ||
		!strings.Contains(got.ReviewNote, "RevisionConflict") ||
		got.AppliedOperationID != "" {
		t.Fatalf("stale proposal = %+v, %v", got, err)
	}
	replayed, err := svc.RejectProposal(ctx, "alice", "alice", "approve", proposal.ID, "ignored")
	if err != nil || replayed.Status != got.Status || replayed.ReviewNote != got.ReviewNote {
		t.Fatalf("stale proposal review replay = %+v, %v", replayed, err)
	}
	current, err := svc.Get(ctx, "bob", entry.ID)
	if err != nil || current.Revision != 2 || current.Summary != "human correction" {
		t.Fatalf("corrected entry = %+v, %v", current, err)
	}
	assertProposalOperations(t, store.DB(), proposal.ID, 0)

	duplicate := mustCreateProposal(t, svc, ctx, "bob", "duplicate", memory.ProposalInput{Document: doc})
	if _, err := svc.ApproveProposal(
		ctx,
		"alice",
		"alice",
		"duplicate",
		duplicate.ID,
		"checked",
	); !errors.Is(
		err,
		memory.ErrSubjectConflict,
	) {
		t.Fatalf("duplicate subject approval = %v", err)
	}
	got, err = svc.GetProposal(ctx, "bob", duplicate.ID)
	if err != nil || got.Status != memory.ProposalRejected || got.ReviewNote != "checked\n"+subjectConflictReason {
		t.Fatalf("duplicate subject proposal = %+v, %v", got, err)
	}
	assertProposalOperations(t, store.DB(), duplicate.ID, 1)
}

func TestProposalConcurrentReviewAndExpiry(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectReadCheck(allowMemoryProject).WithProjectWriteCheck(allowMemoryProject)
	ctx, cancel := context.WithTimeout(sharedContext(t.Context()), 15*time.Second)
	defer cancel()
	for _, expired := range []bool{false, true} {
		doc := sharedFact()
		doc.SubjectKey = ""
		req := memory.ProposalInput{Document: doc}
		if expired {
			future := time.Now().Add(time.Hour).Unix()
			req.ExpiresAt = &future
		}
		proposal := mustCreateProposal(t, svc, ctx, "alice", fmt.Sprint(expired), req)
		if expired {
			past := time.Now().Add(-time.Minute).Unix()
			if err := store.DB().Model(&table.MemoryProposal{}).
				Where("id = ?", proposal.ID).
				Update("expires_at", past).Error; err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range 24 {
			wg.Go(func() {
				<-start
				var err error
				key := fmt.Sprintf("review-%d", i)
				switch i % 3 {
				case 0:
					_, err = svc.ApproveProposal(
						ctx,
						"alice",
						"alice",
						key,
						proposal.ID,
						"approved",
					)
				case 1:
					_, err = svc.RejectProposal(ctx, "bob", "bob", key, proposal.ID, "rejected")
				case 2:
					// Review attempts on the expired candidate also compete to record Expired.
					_, err = svc.ApproveProposal(
						ctx,
						"bob",
						"bob",
						key,
						proposal.ID,
						"expiry check",
					)
				}
				var sqlErr interface{ SQLState() string }
				if errors.As(err, &sqlErr) && sqlErr.SQLState() == "40P01" {
					t.Errorf("PostgreSQL deadlocked: %v", err)
				} else if err != nil && !errors.Is(err, memory.ErrConflict) && !errors.Is(err, memory.ErrPending) {
					t.Errorf("review %d failed: %v", i, err)
				}
			})
		}
		close(start)
		wg.Wait()
		got, err := svc.GetProposal(ctx, "alice", proposal.ID)
		if err != nil {
			t.Fatal(err)
		}
		var operationCount int64
		switch {
		case expired && got.Status == memory.ProposalExpired:
		case !expired && got.Status == memory.ProposalRejected:
		case !expired && got.Status == memory.ProposalApproved:
			operationCount = 1
		default:
			t.Fatalf("unexpected terminal state: expired=%t proposal=%+v", expired, got)
		}
		assertProposalOperations(t, store.DB(), proposal.ID, operationCount)
	}
}

func TestProposalProjectQueueCapacity(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectReadCheck(allowMemoryProject)
	ctx := sharedContext(t.Context())
	req := memory.ProposalInput{Document: sharedFact()}
	first := mustCreateProposal(t, svc, ctx, "alice", "first", req)
	expired := time.Now().Add(-time.Minute).Unix()
	rows := make([]table.MemoryProposal, MaxPendingProjectProposals)
	for i := range rows {
		key := fmt.Sprintf("seed-%d", i)
		rows[i] = table.MemoryProposal{
			ID: key, TenantID: "tenant", OwnerID: "alice", ProjectID: "project",
			ActorID: "alice", RequestKey: key, TargetScopeKind: memory.ScopeProjectShared,
			Document: first.Document, Status: memory.ProposalApplying,
		}
	}
	rows[0].ExpiresAt = &expired
	rows[1].Status = memory.ProposalRejected
	if err := store.DB().Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	// 199 candidates count before both admissions. Exactly one slot remains.
	results := make(chan error, 2)
	for i := range 2 {
		go func() {
			_, err := svc.CreateProposal(ctx, "alice", "alice", fmt.Sprintf("admission-%d", i), req)
			results <- err
		}()
	}
	var admitted, rejected int
	for range 2 {
		switch err := <-results; {
		case err == nil:
			admitted++
		case errors.Is(err, memory.ErrConflict):
			rejected++
		default:
			t.Fatal(err)
		}
	}
	if admitted != 1 || rejected != 1 {
		t.Fatalf("admitted=%d rejected=%d", admitted, rejected)
	}
	if replay := mustCreateProposal(t, svc, ctx, "alice", "first", req); replay.ID != first.ID {
		t.Fatalf("replay at capacity = %+v", replay)
	}
}

func TestProposalPolishReviewConstraints(t *testing.T) {
	svc, store := testService(t)
	canRead := true
	canWrite := true
	svc.WithProjectReadCheck(func(_ context.Context, _ string, _ access.Scope) (bool, error) {
		return canRead, nil
	}).WithProjectWriteCheck(func(_ context.Context, _ string, _ access.Scope) (bool, error) {
		return canWrite, nil
	})
	ctxA := access.WithScope(t.Context(), access.Scope{TenantID: "tenant", ProjectID: "proj-a"})
	ctxB := access.WithScope(t.Context(), access.Scope{TenantID: "tenant", ProjectID: "proj-b"})

	// S-4: rationale / review note bounds and expiresAt validation.
	docA := factDocument(
		memory.Scope{
			Kind:    memory.ScopeActorProject,
			Owner:   "alice",
			Tenant:  "tenant",
			Project: "proj-a",
			Actor:   "alice",
		},
		"k1",
		"s1",
		"b1",
	)
	if _, err := svc.CreateProposal(ctxA, "alice", "alice", "too-long", memory.ProposalInput{
		Document:  docA,
		Rationale: strings.Repeat("x", MaxProposalRationaleBytes+1),
	}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("long rationale = %v, want ErrInvalid", err)
	}
	past := time.Now().Add(-time.Minute).Unix()
	if _, err := svc.CreateProposal(ctxA, "alice", "alice", "past-exp", memory.ProposalInput{
		Document:  docA,
		ExpiresAt: &past,
	}); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("past expiresAt = %v, want ErrInvalid", err)
	}

	// S-3: personal project proposals stay isolated by project and project read permission.
	future := time.Now().Add(time.Hour).Unix()
	propA := mustCreateProposal(t, svc, ctxA, "alice", "prop-a", memory.ProposalInput{
		Document:  docA,
		ExpiresAt: &future,
	})
	if _, err := svc.RejectProposal(ctxA, "alice", "alice", "long-note", propA.ID,
		strings.Repeat("n", MaxProposalReviewNoteBytes+1)); !errors.Is(err, memory.ErrInvalid) {
		t.Fatalf("long review note = %v, want ErrInvalid", err)
	}
	if _, err := svc.GetProposal(ctxB, "alice", propA.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("cross-project GetProposal = %v, want ErrNotFound", err)
	}
	pageB, err := svc.ListProposals(ctxB, "alice", memory.ProposalFilter{})
	if err != nil || len(pageB.Items) != 0 {
		t.Fatalf("cross-project ListProposals = %+v, err=%v", pageB, err)
	}
	canRead = false
	if _, err := svc.GetProposal(ctxA, "alice", propA.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("revoked project read GetProposal = %v, want ErrNotFound", err)
	}
	if _, err := svc.ListProposals(ctxA, "alice", memory.ProposalFilter{}); !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("revoked project read ListProposals = %v, want ErrForbidden", err)
	}
	canRead = true

	// PendingReview list filters out expired proposals.
	if err := store.DB().Model(&table.MemoryProposal{}).
		Where("id = ?", propA.ID).
		Update("expires_at", past).Error; err != nil {
		t.Fatal(err)
	}
	pendingPage, err := svc.ListProposals(
		ctxA,
		"alice",
		memory.ProposalFilter{Status: memory.ProposalPendingReview},
	)
	if err != nil || len(pendingPage.Items) != 0 {
		t.Fatalf("expired PendingReview still listed: %+v, err=%v", pendingPage, err)
	}

	// S-4: AutoApply rejection returns 409 consistently on both initial attempt and idempotent replay.
	created, err := svc.Create(ctxA, "alice", "alice", "seed-entry", docA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Update(ctxA, "alice", "alice", "seed-update", created.ID, 1, docA); err != nil {
		t.Fatal(err)
	}
	autoReq := memory.ProposalInput{
		TargetEntryID: created.ID,
		BaseRevision:  1,
		Document:      docA,
		AutoApply:     true,
	}
	if _, err := svc.CreateProposal(
		ctxA,
		"alice",
		"alice",
		"auto-conflict",
		autoReq,
	); !errors.Is(
		err,
		memory.ErrConflict,
	) {
		t.Fatalf("first AutoApply conflict = %v, want ErrConflict", err)
	}
	if _, err := svc.CreateProposal(
		ctxA,
		"alice",
		"alice",
		"auto-conflict",
		autoReq,
	); !errors.Is(
		err,
		memory.ErrConflict,
	) {
		t.Fatalf("replayed AutoApply conflict = %v, want ErrConflict", err)
	}

	// S-1: Applying proposal whose reviewer loses write permission transitions to Rejected instead of wedging.
	sharedDoc := factDocument(
		memory.Scope{Kind: memory.ScopeProjectShared, Tenant: "tenant", Project: "proj-a"},
		"shared-k", "shared summary", "shared body",
	)
	sharedDoc.OutputVisibility = memory.OutputProject
	sharedProp := mustCreateProposal(t, svc, ctxA, "alice", "shared-s1", memory.ProposalInput{Document: sharedDoc})
	var opID string
	if err := store.DB().Transaction(func(tx *gorm.DB) error {
		locked, err := lockProposal(tx, "tenant", sharedProp.ID)
		if err != nil {
			return err
		}
		op, err := stageProposal(tx, locked, nil, "alice", "alice", "alice:stage-s1", "ok")
		if err != nil {
			return err
		}
		opID = op.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Revoke alice's write permission while bob keeps write permission.
	svc.WithProjectWriteCheck(func(_ context.Context, user string, _ access.Scope) (bool, error) {
		return user == "bob", nil
	})
	if _, err := svc.ApproveProposal(
		ctxA,
		"bob",
		"bob",
		"bob-retry",
		sharedProp.ID,
		"retry",
	); !errors.Is(
		err,
		memory.ErrForbidden,
	) {
		t.Fatalf("bob continuing forbidden reviewer's Applying proposal = %v, want ErrForbidden", err)
	}
	got, err := svc.GetProposal(ctxA, "bob", sharedProp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != memory.ProposalRejected || !strings.Contains(got.ReviewNote, reviewerForbiddenReason) {
		t.Fatalf("wedged Applying proposal not rejected: %+v", got)
	}
	var opRow table.MemoryOperation
	if err := store.DB().Where("id = ?", opID).Take(&opRow).Error; err != nil {
		t.Fatal(err)
	}
	if opRow.Status != string(memory.OperationRejected) || opRow.ErrorReason != reviewerForbiddenReason {
		t.Fatalf("operation not rejected with ReviewerForbidden: %+v", opRow)
	}
}

func mustCreateProposal(
	t *testing.T,
	svc *Service,
	ctx context.Context,
	caller, key string,
	req memory.ProposalInput,
) *memory.Proposal {
	t.Helper()
	proposal, err := svc.CreateProposal(ctx, caller, caller, key, req)
	if err != nil {
		t.Fatal(err)
	}
	return proposal
}

func assertProposalOperations(t *testing.T, db *gorm.DB, proposalID string, want int64) {
	t.Helper()
	var got int64
	if err := db.Model(&table.MemoryOperation{}).
		Where("proposal_id = ? OR request_key = ?", proposalID, "proposal:"+proposalID).
		Count(&got).
		Error; err != nil ||
		got != want {
		t.Fatalf("proposal %s operation count = %d, want %d, err=%v", proposalID, got, want, err)
	}
}
