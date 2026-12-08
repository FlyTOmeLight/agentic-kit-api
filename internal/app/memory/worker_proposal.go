package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

const (
	maxWorkerProposalsPerRun    = 10
	workerProposalRequestPrefix = proposalRequestPrefix + "worker:"
)

// CreateWorkerProposal stages a private, human-reviewed proposal for a started tool step.
func (s *Service) CreateWorkerProposal(
	ctx context.Context, lease durable.Lease, stepID string, kind memory.ScopeKind, req memory.ProposalInput,
) (*memory.WorkerProposalReceipt, error) {
	if lease.RunID == "" || lease.WorkerID == "" || lease.Epoch < 1 || stepID == "" ||
		len(req.Rationale) > MaxProposalRationaleBytes || req.Document.ValidUntil != nil ||
		(req.TargetEntryID == "" && req.BaseRevision != 0) || (req.TargetEntryID != "" && req.BaseRevision < 1) {
		return nil, memory.ErrInvalid
	}
	var preflight table.Run
	if err := s.db.WithContext(ctx).Select("id", "tenant_id", "project_id", "owner_id", "parent_run_id", "spec").
		Where("id = ?", lease.RunID).Take(&preflight).Error; err != nil {
		return nil, mapError(err)
	}
	scope, err := workerProposalScope(&preflight, kind)
	if err != nil {
		return nil, err
	}
	doc := &req.Document
	doc.Scope = scope
	doc.EntryID = req.TargetEntryID
	doc.SchemaVersion = schemaVersion
	doc.AgentID = ""
	doc.OutputVisibility = memory.OutputPrivate
	doc.ValidUntil = nil
	doc.Source = memory.Source{Class: memory.SourceProposal, Actor: scope.Owner, Proposer: scope.Owner}
	req.AutoApply = false
	req.ExpiresAt = nil
	validate := validateDocumentContent
	if req.TargetEntryID != "" && doc.SubjectKey == "" {
		validate = validateDocumentFields
	}
	if err := validate(doc); err != nil {
		return nil, err
	}
	admissionErr := validateSensitiveDocument(doc, req.Rationale)
	if scope.Project != "" {
		if err := s.checkProjectWrite(ctx, scope.Owner, access.Scope{
			TenantID: scope.Tenant, ProjectID: scope.Project,
		}); err != nil {
			return nil, err
		}
	}

	var row table.MemoryProposal
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		run, err := table.LockRunLease(tx, lease)
		if err != nil {
			return err
		}
		lockedScope, err := workerProposalScope(run, kind)
		if err != nil {
			return err
		}
		if lockedScope != scope {
			return memory.ErrForbidden
		}
		body, subjectExplicit, err := workerProposalCallBody(tx, run, stepID, req)
		if err != nil {
			return err
		}
		if admissionErr != nil {
			return admissionErr
		}
		// Use the frozen body, including duplicate keys, for the final sensitive-content scan.
		doc.Body = body
		prefix := workerProposalRequestPrefix + run.ID + ":"
		key := prefix + stepID
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("tenant_id = ? AND owner_id = ? AND request_key = ?", run.TenantID, run.OwnerID, key).
			Take(&row).Error
		switch {
		case err == nil:
			// Replay uses the originally authorized target metadata even if the
			// entry has since changed or been retired.
			doc.AgentID = row.Document.AgentID
			doc.OutputVisibility = row.Document.OutputVisibility
			doc.ValidUntil = row.Document.ValidUntil
			if req.TargetEntryID != "" && !subjectExplicit {
				doc.SubjectKey = row.Document.SubjectKey
			}
			if row.IntentDigest != proposalIntentDigest(req) {
				return memory.ErrConflict
			}
			return table.CheckRunLeaseTime(tx, run)
		case !errors.Is(err, gorm.ErrRecordNotFound):
			return err
		}

		var count int64
		// Escape the literal prefix before using it as a LIKE pattern.
		pattern := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(prefix) + "%"
		if err := tx.Model(&table.MemoryProposal{}).
			Where("tenant_id = ? AND owner_id = ? AND request_key LIKE ?", run.TenantID, run.OwnerID, pattern).
			Count(&count).Error; err != nil {
			return err
		}
		if count >= maxWorkerProposalsPerRun {
			return memory.ErrConflict
		}
		if req.TargetEntryID != "" {
			target, err := activeProposalTarget(tx, lockedScope, req.TargetEntryID)
			if err != nil {
				return err
			}
			if target.Kind != doc.Kind || (subjectExplicit && target.SubjectKey != doc.SubjectKey) {
				return memory.ErrInvalid
			}
			if !subjectExplicit {
				doc.SubjectKey = target.SubjectKey
			}
			doc.AgentID = target.AgentID
			doc.OutputVisibility = target.OutputVisibility
			if target.ValidUntil != nil {
				validUntil := *target.ValidUntil
				doc.ValidUntil = &validUntil
			}
		}
		row, err = workerProposalRow(tx, run, key, req)
		if err != nil {
			return err
		}
		if err := tx.Create(&row).Error; err != nil {
			return err
		}
		return table.CheckRunLeaseTime(tx, run)
	})
	if err != nil {
		return nil, err
	}
	return &memory.WorkerProposalReceipt{ID: row.ID, Status: row.Status, ScopeKind: row.TargetScopeKind}, nil
}

func workerProposalScope(run *table.Run, kind memory.ScopeKind) (memory.Scope, error) {
	if run.ParentRunID != "" || !slices.Contains(run.Spec.Toolsets, agent.ToolsetMemory) {
		return memory.Scope{}, memory.ErrForbidden
	}
	scope := memory.Scope{Kind: kind, Tenant: run.TenantID, Owner: run.OwnerID}
	binding := run.Spec.Scope
	switch kind {
	case memory.ScopeOwnerPrivate:
		if binding != nil && binding.ActorID != "" && binding.ActorID != run.OwnerID {
			return memory.Scope{}, memory.ErrForbidden
		}
		scope.Project = run.ProjectID
	case memory.ScopeActorPrivate:
		if run.ProjectID != "" || binding == nil || binding.ActorID != run.OwnerID {
			return memory.Scope{}, memory.ErrForbidden
		}
		scope.Actor = run.OwnerID
	case memory.ScopeActorProject:
		if run.ProjectID == "" || binding == nil || binding.ProjectID != run.ProjectID ||
			binding.ActorID != run.OwnerID {
			return memory.Scope{}, memory.ErrForbidden
		}
		scope.Actor = run.OwnerID
		scope.Project = run.ProjectID
	case memory.ScopeProjectShared:
		return memory.Scope{}, memory.ErrForbidden
	default:
		return memory.Scope{}, memory.ErrInvalid
	}
	return scope, nil
}

// workerProposalCallBody proves the request matches the frozen model decision
// and the exact idempotent intent recorded before invoking the tool.
func workerProposalCallBody(
	tx *gorm.DB, run *table.Run, stepID string, req memory.ProposalInput,
) (json.RawMessage, bool, error) {
	var step table.Step
	if err := tx.Select("input_hash", "policy").
		Where("run_id = ? AND step_id = ? AND status = 'Started'", run.ID, stepID).
		Take(&step).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, durable.ErrConflict
		}
		return nil, false, err
	}
	if step.Policy != agent.Idempotent {
		return nil, false, durable.ErrConflict
	}

	var decision table.Message
	callID := string(mustMarshal([]map[string]string{{"id": stepID}}))
	if err := tx.Select("message").
		Where("session_id = ? AND run_id = ? AND kind = 'Assistant'", run.SessionID, run.ID).
		Where("message->'toolCalls' @> ?::jsonb", callID).
		Order("seq DESC").Take(&decision).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, false, memory.ErrForbidden
		}
		return nil, false, err
	}
	for _, call := range decision.Message.ToolCalls {
		if call.ID != stepID || call.Name != agent.ProposeMemoryToolName {
			continue
		}
		if durable.Hash([]byte(agent.ProposeMemoryToolName+"\x00"+call.Arguments)) != step.InputHash {
			return nil, false, durable.ErrConflict
		}
		var args workerProposalArguments
		if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil || !args.matches(req) {
			return nil, false, memory.ErrForbidden
		}
		return args.Body, args.SubjectKey != nil, nil
	}
	return nil, false, memory.ErrForbidden
}

type workerProposalArguments struct {
	ScopeKind     memory.ScopeKind `json:"scope_kind"`
	Kind          memory.Kind      `json:"kind"`
	SubjectKey    *string          `json:"subject_key,omitempty"`
	Summary       string           `json:"summary"`
	Body          json.RawMessage  `json:"body"`
	TaskTags      []string         `json:"task_tags,omitempty"`
	ToolNames     []string         `json:"tool_names,omitempty"`
	TargetEntryID string           `json:"target_entry_id,omitempty"`
	BaseRevision  int64            `json:"base_revision,omitempty"`
	Rationale     string           `json:"rationale,omitempty"`
}

func (args workerProposalArguments) matches(req memory.ProposalInput) bool {
	doc := req.Document
	var callSubject string
	if args.SubjectKey != nil {
		callSubject = *args.SubjectKey
	}
	return args.ScopeKind == doc.Scope.Kind && args.Kind == doc.Kind &&
		callSubject == doc.SubjectKey && args.Summary == doc.Summary &&
		bytes.Equal(canonicalProposalBody(args.Body), canonicalProposalBody(doc.Body)) &&
		slices.Equal(args.TaskTags, doc.Conditions.TaskTags) &&
		slices.Equal(args.ToolNames, doc.Conditions.ToolNames) &&
		args.TargetEntryID == req.TargetEntryID && args.BaseRevision == req.BaseRevision && args.Rationale == req.Rationale
}

func workerProposalRow(
	tx *gorm.DB, run *table.Run, key string, req memory.ProposalInput,
) (table.MemoryProposal, error) {
	digest := proposalIntentDigest(req)
	id := "mp_" + durable.NewID()
	doc := &req.Document
	doc.Source.ProposalID = id
	evidence := memory.SourceEvidence{RunID: run.ID}
	var initial table.Message
	err := tx.Select("seq").Where("session_id = ? AND run_id = ? AND kind = 'User'", run.SessionID, run.ID).
		Order("seq").Take(&initial).Error
	switch {
	case err == nil:
		evidence.MessageID = fmt.Sprintf("%s:%d", run.SessionID, initial.Seq)
	case !errors.Is(err, gorm.ErrRecordNotFound):
		return table.MemoryProposal{}, err
	}
	doc.Source.Evidence = []memory.SourceEvidence{evidence}
	if err := verifyProposalEvidence(tx, run.OwnerID, doc); err != nil {
		return table.MemoryProposal{}, err
	}
	if err := validateStoredDocument(doc); err != nil {
		return table.MemoryProposal{}, err
	}
	if err := validateSensitiveDocument(doc, req.Rationale); err != nil {
		return table.MemoryProposal{}, err
	}
	return table.MemoryProposal{
		ID:              id,
		TenantID:        run.TenantID,
		OwnerID:         run.OwnerID,
		ProjectID:       doc.Scope.Project,
		ActorID:         run.OwnerID,
		RequestKey:      key,
		IntentDigest:    digest,
		TargetScopeKind: doc.Scope.Kind,
		TargetEntryID:   req.TargetEntryID,
		BaseRevision:    req.BaseRevision,
		Document:        *doc,
		Rationale:       req.Rationale,
		Status:          memory.ProposalPendingReview,
	}, nil
}
