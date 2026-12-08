package memory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

const (
	MaxPendingProjectProposals = 200
	MaxProposalRationaleBytes  = 2000
	MaxProposalReviewNoteBytes = 2000
	reviewerForbiddenReason    = "ReviewerForbidden"
)

func (s *Service) CreateProposal(
	ctx context.Context, caller, actor, requestKey string, req memory.ProposalInput,
) (*memory.Proposal, error) {
	if caller == "" || actor == "" || !validMemoryRequestKey(requestKey) ||
		len(req.Rationale) > MaxProposalRationaleBytes ||
		(req.ExpiresAt != nil && *req.ExpiresAt <= 0) ||
		(req.TargetEntryID == "" && req.BaseRevision != 0) || (req.TargetEntryID != "" && req.BaseRevision < 1) {
		return nil, memory.ErrInvalid
	}
	doc := &req.Document
	if err := authorizeDocument(ctx, caller, actor, doc); err != nil {
		return nil, err
	}
	if err := validateWriteScope(doc.Scope, caller, actor); err != nil {
		return nil, err
	}
	shared := doc.Scope.Kind == memory.ScopeProjectShared
	if shared {
		if err := s.authorizeProjectRead(
			ctx,
			caller,
			access.Scope{TenantID: doc.Scope.Tenant, ProjectID: doc.Scope.Project},
		); err != nil {
			return nil, err
		}
	} else if err := s.authorizeProjectWrite(ctx, caller, doc.Scope); err != nil {
		return nil, err
	}

	if len(doc.Source.Evidence) > maxProposalEvidence {
		return nil, memory.ErrInvalid
	}
	admissionErr := validateSensitiveDocument(doc, req.Rationale)
	evidence := append([]memory.SourceEvidence(nil), doc.Source.Evidence...)
	for i := range evidence {
		if !validEvidenceReference(evidence[i]) {
			return nil, memory.ErrInvalid
		}
		evidence[i].Summary = ""
	}
	doc.EntryID = req.TargetEntryID
	doc.SchemaVersion = schemaVersion
	doc.Source = memory.Source{Class: memory.SourceProposal, Actor: actor, Proposer: caller, Evidence: evidence}
	if err := validateDocumentContent(doc); err != nil {
		return nil, err
	}
	// The retry digest covers the requested AutoApply flag and evidence references.
	// Proposal IDs and authoritative evidence summaries are assigned once by the server.
	digest := proposalIntentDigest(req)
	id := "mp_" + durable.NewID()
	doc.Source.ProposalID = id
	row := table.MemoryProposal{
		ID: id, TenantID: doc.Scope.Tenant, OwnerID: caller, ProjectID: doc.Scope.Project, ActorID: actor,
		RequestKey: requestKey, IntentDigest: digest, TargetScopeKind: doc.Scope.Kind,
		TargetEntryID: req.TargetEntryID, BaseRevision: req.BaseRevision, Document: *doc,
		Rationale: req.Rationale, AutoApply: req.AutoApply && !shared, ExpiresAt: req.ExpiresAt,
		Status: memory.ProposalPendingReview,
	}
	var op *memory.Operation
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if shared {
			// Serialize admissions across instances so concurrent inserts cannot exceed the queue cap.
			key := string(mustMarshal([]string{"memory_proposal", row.TenantID, row.ProjectID}))
			if err := tx.Exec(
				"SELECT pg_advisory_xact_lock(hashtextextended(?, 0))",
				key,
			).Error; err != nil {
				return err
			}
		}
		created := false
		if admissionErr == nil {
			res := tx.Clauses(clause.OnConflict{Columns: []clause.Column{
				{Name: "tenant_id"}, {Name: "owner_id"}, {Name: "request_key"},
			}, DoNothing: true}).Create(&row)
			if res.Error != nil {
				return res.Error
			}
			created = res.RowsAffected != 0
		}
		if !created {
			row = table.MemoryProposal{}
			if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("tenant_id = ? AND owner_id = ? AND request_key = ?", doc.Scope.Tenant, caller, requestKey).
				Take(&row).Error; err != nil {
				if admissionErr != nil && errors.Is(err, gorm.ErrRecordNotFound) {
					return admissionErr
				}
				return err
			}
			if row.IntentDigest != digest || row.ActorID != actor {
				return memory.ErrConflict
			}
			if row.Status == memory.ProposalApplying ||
				(row.AutoApply && row.Status == memory.ProposalRejected && row.AppliedOperationID != "") {
				var err error
				op, err = proposalOperation(tx, &row)
				return err
			}
			return nil
		}
		now, err := proposalClock(tx)
		if err != nil {
			return err
		}
		if row.ExpiresAt != nil && *row.ExpiresAt <= now.Unix() {
			return memory.ErrInvalid
		}
		if shared {
			var count int64
			if err := tx.Model(&table.MemoryProposal{}).
				Where("tenant_id = ? AND project_id = ? AND target_scope_kind = ? AND id <> ?",
					row.TenantID, row.ProjectID, memory.ScopeProjectShared, row.ID).
				Where("status IN ? AND (expires_at IS NULL OR expires_at >= extract(epoch from clock_timestamp()))",
					[]memory.ProposalStatus{
						memory.ProposalPendingReview,
						memory.ProposalApplying,
					}).
				Count(&count).Error; err != nil {
				return err
			}
			if count >= MaxPendingProjectProposals {
				return memory.ErrConflict
			}
		}
		target, err := proposalTarget(tx, &row)
		if err != nil {
			return err
		}
		if err := verifyProposalEvidence(tx, caller, doc); err != nil {
			return err
		}
		if err := validateStoredDocument(doc); err != nil {
			return err
		}
		if err := validateSensitiveDocument(doc, row.Rationale); err != nil {
			return err
		}
		row.Document = *doc
		if err := updateProposal(tx, &row, map[string]any{"document": mustMarshal(doc)}); err != nil {
			return err
		}
		if row.AutoApply {
			if proposalExpiredAt(&row, row.CreatedAt) {
				return updateProposal(tx, &row, map[string]any{"status": memory.ProposalExpired})
			}
			op, err = stageProposal(tx, &row, target, caller, actor, "", "")
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.finishProposal(ctx, &row, op)
}

func proposalIntentDigest(req memory.ProposalInput) string {
	req.Document.Body = canonicalProposalBody(req.Document.Body)
	sum := sha256.Sum256(mustMarshal(req))
	return hex.EncodeToString(sum[:])
}

func canonicalProposalBody(raw json.RawMessage) json.RawMessage {
	// Canonicalize object key order and whitespace while preserving JSON numbers.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var body any
	if decoder.Decode(&body) == nil {
		return mustMarshal(body)
	}
	return raw
}

func (s *Service) ApproveProposal(
	ctx context.Context, caller, actor, requestKey, id, note string,
) (*memory.Proposal, error) {
	return s.reviewProposal(ctx, caller, actor, requestKey, id, note, true)
}

func (s *Service) RejectProposal(
	ctx context.Context, caller, actor, requestKey, id, note string,
) (*memory.Proposal, error) {
	return s.reviewProposal(ctx, caller, actor, requestKey, id, note, false)
}

func (s *Service) reviewProposal(
	ctx context.Context, caller, actor, requestKey, id, note string, approve bool,
) (*memory.Proposal, error) {
	if caller == "" || actor == "" || !validMemoryRequestKey(requestKey) || id == "" ||
		len(note) > MaxProposalReviewNoteBytes {
		return nil, memory.ErrInvalid
	}
	scope, err := requireScope(ctx)
	if err != nil {
		return nil, err
	}
	var row table.MemoryProposal
	if err := s.db.WithContext(ctx).
		Where("tenant_id = ? AND id = ? AND project_id = ?", scope.TenantID, id, scope.ProjectID).
		Take(&row).
		Error; err != nil {
		return nil, mapError(err)
	}
	shared := row.TargetScopeKind == memory.ScopeProjectShared
	if !shared && row.OwnerID != caller {
		return nil, memory.ErrForbidden
	}
	// A writer may approve their own proposal. Its owner may withdraw it even after losing write access.
	if approve || row.OwnerID != caller {
		if err := s.authorizeProjectWrite(ctx, caller, row.Document.Scope); err != nil {
			return nil, err
		}
	} else if strings.HasPrefix(row.RequestKey, workerProposalRequestPrefix) {
		// Withdrawal returns the proposal, including its Run evidence.
		if err := s.authorizeProjectRead(ctx, caller, scope); err != nil {
			return nil, err
		}
	}
	if approve {
		if err := validateWriteScope(row.Document.Scope, caller, actor); err != nil {
			return nil, err
		}
	}
	key := caller + ":" + requestKey
	var op *memory.Operation
	var conflict bool
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		locked, err := lockProposal(tx, scope.TenantID, id)
		if err != nil {
			return err
		}
		row = *locked
		sameReviewer := row.ReviewedBy == caller && row.ReviewRequestKey == key
		switch row.Status {
		case memory.ProposalApproved:
			if approve && sameReviewer {
				return nil
			}
			return memory.ErrConflict
		case memory.ProposalRejected:
			if !approve && sameReviewer {
				return nil
			}
			return memory.ErrConflict
		case memory.ProposalApplying:
			if !approve {
				return memory.ErrConflict
			}
			op, err = proposalOperation(tx, &row)
			return err
		case memory.ProposalExpired:
			return memory.ErrConflict
		}

		if _, found := memory.DetectSensitiveText(note); found {
			return memory.ErrSensitiveContent
		}
		now, err := proposalClock(tx)
		if err != nil {
			return err
		}
		if proposalExpiredAt(&row, now) {
			conflict = true
			return updateProposal(tx, &row, map[string]any{"status": memory.ProposalExpired})
		}
		if !approve {
			return updateProposal(tx, &row, map[string]any{
				"status": memory.ProposalRejected, "reviewed_by": caller, "review_note": note,
				"reviewed_at": now.Unix(), "review_request_key": key,
			})
		}
		if err := validateSensitiveDocument(&row.Document, row.Rationale); err != nil {
			return err
		}
		target, targetErr := proposalTarget(tx, &row)
		if targetErr != nil && !errors.Is(targetErr, memory.ErrInvalid) {
			return targetErr
		}
		if targetErr != nil || target != nil && target.Revision != row.BaseRevision {
			conflict = true
			return updateProposal(tx, &row, map[string]any{
				"status": memory.ProposalRejected, "reviewed_by": caller,
				"review_note": appendReviewReason(note, "RevisionConflict"), "reviewed_at": now.Unix(),
				"review_request_key": key,
			})
		}
		op, err = stageProposal(tx, &row, target, caller, actor, key, note)
		return err
	})
	if err != nil {
		return nil, err
	}
	if conflict {
		return nil, memory.ErrConflict
	}
	return s.finishProposal(ctx, &row, op)
}

// proposalTarget reads a snapshot without locking the entry. prepare and activate
// acquire its lock after the proposal and operation, then recheck the revision.
func proposalTarget(tx *gorm.DB, row *table.MemoryProposal) (*memory.Entry, error) {
	if row.TargetEntryID == "" {
		return nil, nil
	}
	doc := &row.Document
	entry, err := activeProposalTarget(tx, doc.Scope, row.TargetEntryID)
	if err != nil {
		return nil, err
	}
	if entry.AgentID != doc.AgentID || entry.Kind != doc.Kind || entry.SubjectKey != doc.SubjectKey {
		return nil, memory.ErrInvalid
	}
	return entry, nil
}

func activeProposalTarget(tx *gorm.DB, scope memory.Scope, entryID string) (*memory.Entry, error) {
	var target table.MemoryEntry
	if err := tx.Where("tenant_id = ? AND id = ? AND owner_id = ? AND project_id = ?", scope.Tenant, entryID, scope.Owner, scope.Project).
		Where("scope_kind = ? AND actor_id = ? AND retired_at IS NULL", scope.Kind, scope.Actor).
		Take(&target).
		Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, memory.ErrInvalid
		}
		return nil, err
	}
	return target.ToDomain(), nil
}

func stageProposal(
	tx *gorm.DB, row *table.MemoryProposal, target *memory.Entry, caller, actor, key, note string,
) (*memory.Operation, error) {
	doc := row.Document
	doc.Source.Actor = actor
	doc.EntryID = row.TargetEntryID
	opType := memory.OperationUpdate
	if target == nil {
		opType = memory.OperationCreate
		doc.EntryID = "mem_" + strings.TrimPrefix(row.ID, "mp_")
	}
	if err := validateStoredDocument(&doc); err != nil {
		return nil, err
	}
	now, err := proposalClock(tx)
	if err != nil {
		return nil, err
	}
	op := operationFromDocument(&doc, caller, actor, proposalRequestPrefix+row.ID, opType, row.BaseRevision)
	op.ProposalID = row.ID
	if target != nil {
		op.Binding = target.Binding
	}
	if err := tx.Create(table.MemoryOperationFromDomain(op)).Error; err != nil {
		return nil, err
	}
	return op, updateProposal(tx, row, map[string]any{
		"status": memory.ProposalApplying, "reviewed_by": caller, "review_note": note,
		"reviewed_at": now.Unix(), "review_request_key": key, "applied_operation_id": op.ID,
	})
}

func (s *Service) finishProposal(
	ctx context.Context,
	row *table.MemoryProposal,
	op *memory.Operation,
) (*memory.Proposal, error) {
	if op == nil {
		return row.ToDomain(), nil
	}
	if op.Status == memory.OperationRejected {
		return nil, operationRejection(op)
	}
	if op.Status == memory.OperationPending {
		if _, err := s.runContentOperation(ctx, op, nil); err != nil {
			if errors.Is(err, memory.ErrForbidden) && op.ProposalID != "" {
				if rejectErr := s.rejectForbiddenProposalOperation(ctx, op); rejectErr != nil {
					return nil, rejectErr
				}
			}
			return nil, err
		}
	}
	if err := s.db.WithContext(ctx).
		Where("tenant_id = ? AND id = ?", row.TenantID, row.ID).
		Take(row).
		Error; err != nil {
		return nil, errors.Join(memory.ErrOperationOutcomeUnknown, err)
	}
	return row.ToDomain(), nil
}

func proposalClock(tx *gorm.DB) (time.Time, error) {
	var now time.Time
	err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error
	return now, err
}

func proposalExpiredAt(row *table.MemoryProposal, now time.Time) bool {
	return row.ExpiresAt != nil && time.Unix(*row.ExpiresAt, 0).Before(now)
}

func lockProposal(tx *gorm.DB, tenant, id string) (*table.MemoryProposal, error) {
	var row table.MemoryProposal
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("tenant_id = ? AND id = ?", tenant, id).
		Take(&row).
		Error
	return &row, err
}

func updateProposal(tx *gorm.DB, row *table.MemoryProposal, values map[string]any) error {
	values["updated_at"] = gorm.Expr("clock_timestamp()")
	return requireUpdated(tx.Model(row).Clauses(clause.Returning{}).
		Where("tenant_id = ? AND id = ?", row.TenantID, row.ID).Updates(values))
}

// proposalOperation is called with the proposal already locked.
func proposalOperation(tx *gorm.DB, row *table.MemoryProposal) (*memory.Operation, error) {
	var receipt table.MemoryOperation
	if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("tenant_id = ? AND id = ? AND proposal_id = ?", row.TenantID, row.AppliedOperationID, row.ID).
		Take(&receipt).Error; err != nil {
		return nil, errors.Join(memory.ErrOperationOutcomeUnknown, err)
	}
	op := receipt.ToDomain()
	return op, settleProposal(tx, row, op)
}

func settleProposal(tx *gorm.DB, row *table.MemoryProposal, op *memory.Operation) error {
	if row == nil || row.Status != memory.ProposalApplying {
		return nil
	}
	if row.AppliedOperationID != op.ID || row.ID != op.ProposalID {
		return fmt.Errorf("%w: mismatched proposal receipt", memory.ErrOperationOutcomeUnknown)
	}
	switch op.Status {
	case memory.OperationApplied:
		return updateProposal(tx, row, map[string]any{
			"status": memory.ProposalApproved, "applied_entry_id": op.EntryID,
			"applied_revision": op.AppliedRevision, "applied_operation_id": op.ID,
		})
	case memory.OperationRejected:
		return updateProposal(tx, row, map[string]any{
			"status":      memory.ProposalRejected,
			"review_note": appendReviewReason(row.ReviewNote, op.ErrorReason),
		})
	}
	return nil
}

func appendReviewReason(note, reason string) string {
	if note == "" {
		return reason
	}
	return note + "\n" + reason
}

// Lock order for linked writes is proposal, operation, entry. Claim-only
// updates touch the operation alone and release its lock before remote calls.
func lockOperationProposal(tx *gorm.DB, op *memory.Operation) (*table.MemoryProposal, error) {
	if op.ProposalID == "" {
		return nil, nil
	}
	row, err := lockProposal(tx, op.TenantID, op.ProposalID)
	if err != nil {
		return nil, err
	}
	if row.AppliedOperationID != op.ID {
		return nil, memory.ErrOperationOutcomeUnknown
	}
	return row, nil
}

func operationWriter(scope memory.Scope, op *memory.Operation) string {
	if op.ProposalID != "" {
		return op.OwnerID
	}
	return projectWriter(scope, op.OwnerID, op.ActorID)
}
