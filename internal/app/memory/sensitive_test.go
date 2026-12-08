package memory

import (
	"context"
	"errors"
	"testing"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

func TestSensitiveMemoryWriteBoundariesPreserveExistingReceiptsAndVersions(t *testing.T) {
	archive := &historyArchiver{documents: make(map[string]memory.Document)}
	svc, _ := testServiceWithArchive(t, archive)
	ctx := archiveTestContext()
	scope := archiveTestScope("owner")
	doc := factDocument(scope, "old", "legacy contact", "13812345678")
	if _, err := svc.Create(
		ctx,
		"owner",
		"owner",
		"new-sensitive",
		doc,
	); !errors.Is(
		err,
		memory.ErrSensitiveContent,
	) {
		t.Fatalf("new Create = %v", err)
	}

	// Stage the legacy receipt without the new admission rule, then publish it
	// using the same path existing versions used before this change.
	doc.SchemaVersion = schemaVersion
	doc.Source.Actor = "owner"
	doc.OutputVisibility = memory.OutputPrivate
	doc.EntryID = newEntryID()
	op := operationFromDocument(&doc, "owner", "owner", "old-sensitive", memory.OperationCreate, 0)
	entry, err := svc.runContentOperation(ctx, op, nil)
	if err != nil || entry.ActiveVersionRef == nil {
		t.Fatalf("legacy entry = %+v, %v", entry, err)
	}
	ref := *entry.ActiveVersionRef
	if replay, err := svc.Create(ctx, "owner", "owner", "old-sensitive", doc); err != nil || replay.ID != entry.ID {
		t.Fatalf("same-key Create replay = %+v, %v", replay, err)
	}
	if _, err := svc.Update(
		ctx,
		"owner",
		"owner",
		"rejected-update",
		entry.ID,
		entry.Revision,
		doc,
	); !errors.Is(
		err,
		memory.ErrSensitiveContent,
	) {
		t.Fatalf("sensitive Update = %v", err)
	}
	clean := factDocument(scope, "old", "corrected memory", "no contact details")
	entry, err = svc.Update(ctx, "owner", "owner", "accepted-update", entry.ID, entry.Revision, clean)
	if err != nil {
		t.Fatal(err)
	}
	old, err := svc.GetVersion(ctx, "owner", entry.ID, ref.VersionID)
	if err != nil || old.Active || string(old.Document.Body) != string(doc.Body) {
		t.Fatalf("archived legacy version = %+v, %v", old, err)
	}
	entry, err = svc.Retire(ctx, "owner", "owner", "retire", entry.ID, entry.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Restore(
		ctx,
		"owner",
		"owner",
		"rejected-restore",
		entry.ID,
		entry.Revision,
		doc,
	); !errors.Is(
		err,
		memory.ErrSensitiveContent,
	) {
		t.Fatalf("sensitive Restore = %v", err)
	}

	doc.EntryID, doc.SubjectKey = newEntryID(), "old-pending"
	archive.failPublish = memory.ErrUnavailable
	op = operationFromDocument(&doc, "owner", "owner", "pending", memory.OperationCreate, 0)
	if _, err := svc.runContentOperation(ctx, op, nil); !errors.Is(err, memory.ErrUnavailable) {
		t.Fatalf("prepare legacy Pending = %v", err)
	}
	archive.failPublish = nil
	if resumed, err := svc.ResumePending(ctx, 10); resumed != 1 || err != nil {
		t.Fatalf("resume legacy Pending = %d, %v", resumed, err)
	}
}

func TestProposalRejectsSensitiveRationaleEvidenceAndStoredPendingReview(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectReadCheck(allowMemoryProject).WithProjectWriteCheck(allowMemoryProject)
	seedProposalEvidence(t, store.DB())
	ctx := sharedContext(t.Context())
	doc := sharedFact()
	const credential = "sk-test-0123456789abcdefghij"
	if _, err := svc.CreateProposal(
		ctx,
		"alice",
		"alice",
		"rationale",
		memory.ProposalInput{
			Document:  doc,
			Rationale: credential,
		},
	); !errors.Is(err, memory.ErrSensitiveContent) {
		t.Fatalf("sensitive rationale = %v", err)
	}

	if err := store.DB().Model(&table.Run{}).Where("id = 'app'").Update("output", credential).Error; err != nil {
		t.Fatal(err)
	}
	doc.Source.Evidence = []memory.SourceEvidence{{RunID: "app", Summary: "clean placeholder"}}
	if _, err := svc.CreateProposal(ctx, "alice", "alice", "evidence",
		memory.ProposalInput{Document: doc}); !errors.Is(err, memory.ErrSensitiveContent) {
		t.Fatalf("sensitive server evidence = %v", err)
	}
	var count int64
	if err := store.DB().Model(&table.MemoryProposal{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("rejected proposals persisted: %d, %v", count, err)
	}

	proposal := mustCreateProposal(t, svc, ctx, "alice", "legacy", memory.ProposalInput{Document: sharedFact()})
	if err := store.DB().Model(&table.MemoryProposal{}).Where("id = ?", proposal.ID).
		Update("rationale", credential).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ApproveProposal(
		ctx,
		"alice",
		"alice",
		"approve",
		proposal.ID,
		"",
	); !errors.Is(
		err,
		memory.ErrSensitiveContent,
	) {
		t.Fatalf("approving sensitive legacy proposal = %v", err)
	}
	if err := store.DB().Model(&table.MemoryOperation{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("approval staged an operation: %d, %v", count, err)
	}
	rejected, err := svc.RejectProposal(ctx, "alice", "alice", "reject-legacy", proposal.ID, "content removed")
	if err != nil || rejected.Status != memory.ProposalRejected || rejected.ReviewNote != "content removed" {
		t.Fatalf("clean rejection of a sensitive legacy proposal = %+v, %v", rejected, err)
	}
}

func TestSensitiveLegacyRevisionOperationReplay(t *testing.T) {
	for _, opType := range []memory.OperationType{memory.OperationUpdate, memory.OperationRestore} {
		t.Run(string(opType), func(t *testing.T) {
			svc, _ := testService(t)
			ctx := archiveTestContext()
			scope := archiveTestScope("owner")
			clean := factDocument(scope, "legacy", "initial", "safe")
			entry, err := svc.Create(ctx, "owner", "owner", "initial", clean)
			if err != nil {
				t.Fatal(err)
			}
			write := svc.Update
			if opType == memory.OperationRestore {
				entry, err = svc.Retire(ctx, "owner", "owner", "retire", entry.ID, entry.Revision)
				if err != nil {
					t.Fatal(err)
				}
				write = svc.Restore
			}
			doc := factDocument(scope, "legacy", "old accepted content", "contact: 13812345678")
			doc.EntryID = entry.ID
			doc.SchemaVersion = schemaVersion
			doc.Source.Actor = "owner"
			doc.OutputVisibility = memory.OutputPrivate
			accepted, err := svc.runContentOperation(
				ctx,
				operationFromDocument(
					&doc,
					"owner",
					"owner",
					"legacy-key",
					opType,
					entry.Revision,
				),
				nil,
			)
			if err != nil || accepted.Revision != entry.Revision+1 {
				t.Fatalf("seed successful legacy operation: %+v, %v", accepted, err)
			}
			replayed, err := write(ctx, "owner", "owner", "legacy-key", entry.ID, entry.Revision, doc)
			if err != nil || replayed.ID != accepted.ID || replayed.Revision != accepted.Revision {
				t.Fatalf("same intent replay = %+v, %v", replayed, err)
			}
			edited := doc
			edited.Summary = "different intent"
			if _, err := write(
				ctx,
				"owner",
				"owner",
				"legacy-key",
				entry.ID,
				entry.Revision,
				edited,
			); !errors.Is(
				err,
				memory.ErrConflict,
			) {
				t.Fatalf("same key with different sensitive intent: %v", err)
			}
			if _, err := write(
				ctx,
				"owner",
				"owner",
				"new-key",
				entry.ID,
				entry.Revision,
				doc,
			); !errors.Is(
				err,
				memory.ErrSensitiveContent,
			) {
				t.Fatalf("first admission of sensitive content: %v", err)
			}
		})
	}
}

func TestSensitiveLegacyPublicProposalReplay(t *testing.T) {
	svc, store := testService(t)
	ctx := archiveTestContext()
	doc := factDocument(archiveTestScope("owner"), "legacy", "legacy proposal", "contact: 13812345678")
	input := memory.ProposalInput{Document: doc, Rationale: "legacy rationale"}
	stored := input
	stored.Document.SchemaVersion = schemaVersion
	stored.Document.OutputVisibility = memory.OutputPrivate
	stored.Document.Source = memory.Source{Class: memory.SourceProposal, Actor: "owner", Proposer: "owner"}
	row := table.MemoryProposal{
		ID: "mp_legacy", TenantID: doc.Scope.Tenant, OwnerID: "owner", ActorID: "owner",
		RequestKey: "legacy-key", IntentDigest: proposalIntentDigest(stored), TargetScopeKind: doc.Scope.Kind,
		Document: stored.Document, Rationale: input.Rationale, Status: memory.ProposalPendingReview,
	}
	row.Document.Source.ProposalID = row.ID
	if err := store.DB().Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	replayed, err := svc.CreateProposal(ctx, "owner", "owner", row.RequestKey, input)
	if err != nil || replayed.ID != row.ID || replayed.Status != row.Status {
		t.Fatalf("legacy proposal replay = %+v, %v", replayed, err)
	}
	input.Rationale = "different rationale"
	if _, err := svc.CreateProposal(
		ctx,
		"owner",
		"owner",
		row.RequestKey,
		input,
	); !errors.Is(
		err,
		memory.ErrConflict,
	) {
		t.Fatalf("same key with different sensitive proposal: %v", err)
	}
	input.Rationale = row.Rationale
	if _, err := svc.CreateProposal(
		ctx,
		"owner",
		"owner",
		"fresh-key",
		input,
	); !errors.Is(
		err,
		memory.ErrSensitiveContent,
	) {
		t.Fatalf("new sensitive proposal = %v", err)
	}
}

func TestProposalReviewNotesRejectSensitiveText(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectReadCheck(allowMemoryProject).WithProjectWriteCheck(allowMemoryProject)
	ctx := sharedContext(t.Context())
	doc := sharedFact()
	target, err := svc.Create(ctx, "alice", "alice", "manual-target", doc)
	if err != nil {
		t.Fatal(err)
	}
	fresh := mustCreateProposal(t, svc, ctx, "alice", "fresh", memory.ProposalInput{Document: doc})
	stale := mustCreateProposal(t, svc, ctx, "alice", "stale", memory.ProposalInput{
		Document: doc, TargetEntryID: target.ID, BaseRevision: target.Revision,
	})
	doc.Summary = "changed after the proposal"
	if _, err := svc.Update(ctx, "alice", "alice", "manual-update", target.ID, target.Revision, doc); err != nil {
		t.Fatal(err)
	}
	const sensitive = "contact: 13812345678"
	for _, tc := range []struct {
		name, id string
		approve  bool
	}{
		{name: "normal approval", id: fresh.ID, approve: true},
		{name: "approval with revision conflict", id: stale.ID, approve: true},
		{name: "rejection", id: fresh.ID},
	} {
		var err error
		if tc.approve {
			_, err = svc.ApproveProposal(ctx, "alice", "alice", tc.name, tc.id, sensitive)
		} else {
			_, err = svc.RejectProposal(ctx, "alice", "alice", tc.name, tc.id, sensitive)
		}
		if !errors.Is(err, memory.ErrSensitiveContent) {
			t.Errorf("%s: %v", tc.name, err)
		}
		var row table.MemoryProposal
		if err := store.DB().Where("id = ?", tc.id).Take(&row).Error; err != nil || row.ReviewNote != "" ||
			row.Status != memory.ProposalPendingReview || row.ReviewRequestKey != "" {
			t.Fatalf("%s changed review state: %+v, %v", tc.name, row, err)
		}
	}
	if _, err := svc.ApproveProposal(
		ctx,
		"alice",
		"alice",
		"clean-conflict",
		stale.ID,
		"reviewed",
	); !errors.Is(
		err,
		memory.ErrConflict,
	) {
		t.Fatalf("clean approval on the stale revision: %v", err)
	}
}

func TestLegacySensitiveReviewNoteReplaysTerminalReceipt(t *testing.T) {
	svc, store := testService(t)
	ctx := archiveTestContext()
	doc := factDocument(archiveTestScope("owner"), "reviewed", "legacy decision", "editor guidance")
	const legacyNote = "contact: 13812345678"
	for _, tc := range []struct {
		status memory.ProposalStatus
		review func(context.Context, string, string, string, string, string) (*memory.Proposal, error)
	}{
		{status: memory.ProposalApproved, review: svc.ApproveProposal},
		{status: memory.ProposalRejected, review: svc.RejectProposal},
	} {
		t.Run(string(tc.status), func(t *testing.T) {
			proposal := mustCreateProposal(
				t,
				svc,
				ctx,
				"owner",
				string(tc.status),
				memory.ProposalInput{Document: doc},
			)
			const reviewKey = "original-review"
			before, err := tc.review(ctx, "owner", "owner", reviewKey, proposal.ID, "original decision")
			if err != nil || before.Status != tc.status {
				t.Fatalf("create terminal receipt = %+v, %v", before, err)
			}
			// Simulate a review note accepted before sensitive-text validation.
			if err := store.DB().Model(&table.MemoryProposal{}).Where("id = ?", proposal.ID).
				Update("review_note", legacyNote).Error; err != nil {
				t.Fatal(err)
			}
			replayed, err := tc.review(ctx, "owner", "owner", reviewKey, proposal.ID, legacyNote)
			if err != nil || replayed.ID != before.ID || replayed.Status != tc.status ||
				replayed.ReviewNote != legacyNote || replayed.AppliedOperationID != before.AppliedOperationID {
				t.Fatalf("replay legacy terminal receipt = %+v, %v", replayed, err)
			}
			if _, err := tc.review(
				ctx,
				"owner",
				"owner",
				"new-review",
				proposal.ID,
				legacyNote,
			); !errors.Is(
				err,
				memory.ErrConflict,
			) {
				t.Fatalf("terminal receipt with a new key: %v", err)
			}
		})
	}
}
