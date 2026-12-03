package table

import (
	"encoding/json"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

// MemoryEntry stores the local projection of one active memory. The complete
// payload projection is stored alongside for local recall without a remote read.
type MemoryEntry struct {
	ID               string          `gorm:"type:text;primaryKey;not null"`
	OwnerID          string          `gorm:"type:text;not null;index:memory_entry_owner,priority:1"`
	ScopeKind        string          `gorm:"type:text;not null;check:memory_entry_scope_kind,scope_kind IN ('OwnerPrivate','ActorPrivate','ActorProject','ProjectShared')"`
	TenantID         string          `gorm:"type:text;not null;default:''"`
	ProjectID        string          `gorm:"type:text;not null;default:''"`
	ActorID          string          `gorm:"type:text;not null;default:''"`
	AgentID          string          `gorm:"type:text;not null;default:''"`
	Kind             string          `gorm:"type:text;not null;check:memory_entry_kind,kind IN ('Fact','Preference','Procedure')"`
	SubjectKey       string          `gorm:"type:text;not null;default:''"`
	Summary          string          `gorm:"type:text;not null"`
	SearchText       string          `gorm:"type:text;not null;default:''"`
	SearchVector     *string         `gorm:"type:tsvector;<-:update"`
	Body             json.RawMessage `gorm:"serializer:json;type:jsonb;not null"`
	Conditions       json.RawMessage `gorm:"serializer:json;type:jsonb;not null;default:'{}'"`
	OutputVisibility string          `gorm:"type:text;not null;default:'Private';check:memory_entry_output_visibility,output_visibility IN ('Private','Project')"`
	Source           json.RawMessage `gorm:"serializer:json;type:jsonb;not null"`
	ValidUntil       *int64          `gorm:"type:bigint"`
	Binding          json.RawMessage `gorm:"serializer:json;type:jsonb"`
	ActiveVersionRef json.RawMessage `gorm:"serializer:json;type:jsonb"`
	Revision         int64           `gorm:"type:bigint;not null;default:1"`
	RetiredAt        *int64          `gorm:"type:bigint"`
	CreatedAt        time.Time       `gorm:"type:timestamptz;not null;default:clock_timestamp();autoCreateTime:false"`
	UpdatedAt        time.Time       `gorm:"type:timestamptz;not null;default:clock_timestamp();autoUpdateTime:false"`
}

func (MemoryEntry) TableName() string { return "memory_entry" }

// MemoryEntrySubjectUnique enforces one entry per (scope, agent, kind, subject).
// Entries with an empty subjectKey are not constrained.
const MemoryEntrySubjectUnique = `
CREATE UNIQUE INDEX IF NOT EXISTS memory_entry_subject_identity
ON memory_entry (owner_id, scope_kind, tenant_id, project_id, actor_id, agent_id, kind, subject_key)
WHERE subject_key != '';
`

// MemoryEntryProjectActive indexes active entries by tenant, project and scope.
const MemoryEntryProjectActive = `
CREATE INDEX IF NOT EXISTS memory_entry_project_active
ON memory_entry (tenant_id, project_id, scope_kind)
WHERE retired_at IS NULL;
`

const MemoryEntrySearchVectorGIN = `
CREATE INDEX IF NOT EXISTS memory_entry_search_vector_gin
ON memory_entry USING GIN (search_vector);
`

// MemoryOperation is a durable receipt for one write intent.
// It enables idempotent replay and cross-service recovery.
type MemoryOperation struct {
	ID               string          `gorm:"type:text;primaryKey;not null"`
	TenantID         string          `gorm:"type:text;not null;default:'';uniqueIndex:memory_operation_tenant_owner_key,priority:1"`
	OwnerID          string          `gorm:"type:text;not null;index:memory_operation_owner,priority:1;uniqueIndex:memory_operation_tenant_owner_key,priority:2"`
	RequestKey       string          `gorm:"type:text;not null;uniqueIndex:memory_operation_tenant_owner_key,priority:3"`
	ProposalID       string          `gorm:"type:text;not null;default:''"`
	IntentDigest     string          `gorm:"type:text;not null"`
	OpType           string          `gorm:"type:text;not null;check:memory_operation_op_type,op_type IN ('Create','Update','Restore','Retire')"`
	EntryID          string          `gorm:"type:text;not null"`
	ExpectedRevision int64           `gorm:"type:bigint;not null"`
	ActorID          string          `gorm:"type:text;not null"`
	Document         json.RawMessage `gorm:"serializer:json;type:jsonb"`
	Binding          json.RawMessage `gorm:"serializer:json;type:jsonb"`
	VersionRef       json.RawMessage `gorm:"serializer:json;type:jsonb"`
	Status           string          `gorm:"type:text;not null;default:'Pending';check:memory_operation_status,status IN ('Pending','Applied','Rejected')"`
	AppliedRevision  *int64          `gorm:"type:bigint"`
	AppliedAt        *int64          `gorm:"type:bigint"`
	ErrorReason      string          `gorm:"type:text;not null;default:''"`
	ArchiveClaim     string          `gorm:"type:text;not null;default:''"`
	ArchiveUntil     *time.Time      `gorm:"type:timestamptz"`
	CreatedAt        time.Time       `gorm:"type:timestamptz;not null;default:clock_timestamp();autoCreateTime:false"`
	UpdatedAt        time.Time       `gorm:"type:timestamptz;not null;default:clock_timestamp();autoUpdateTime:false"`
}

func (MemoryOperation) TableName() string { return "memory_operation" }

// MemoryOperationEntryRevision indexes the applied revisions of an entry.
const MemoryOperationEntryRevision = `
CREATE INDEX IF NOT EXISTS memory_operation_tenant_entry_revision
ON memory_operation (tenant_id, entry_id, applied_revision)
WHERE status = 'Applied' AND applied_revision IS NOT NULL;
`

const MemoryOperationProposalIndex = `
CREATE INDEX IF NOT EXISTS memory_operation_proposal_id
ON memory_operation (proposal_id) WHERE proposal_id != '';
`

const MemoryOperationPendingIndex = `
CREATE INDEX IF NOT EXISTS memory_operation_pending ON memory_operation (created_at, id) WHERE status = 'Pending';
`

// MemoryEntryFromDomain converts the pure domain value to its table row.
func MemoryEntryFromDomain(e *memory.Entry) *MemoryEntry {
	return &MemoryEntry{
		ID:               e.ID,
		OwnerID:          e.Scope.Owner,
		ScopeKind:        string(e.Scope.Kind),
		TenantID:         e.Scope.Tenant,
		ProjectID:        e.Scope.Project,
		ActorID:          e.Scope.Actor,
		AgentID:          e.AgentID,
		Kind:             string(e.Kind),
		SubjectKey:       e.SubjectKey,
		Summary:          e.Summary,
		Body:             e.Body,
		Conditions:       mustMarshal(e.Conditions),
		OutputVisibility: string(e.OutputVisibility),
		Source:           mustMarshal(e.Source),
		ValidUntil:       e.ValidUntil,
		Binding:          marshalOptional(e.Binding),
		ActiveVersionRef: marshalOptional(e.ActiveVersionRef),
		Revision:         e.Revision,
		RetiredAt:        e.RetiredAt,
	}
}

// ToDomain converts the table row back to the pure domain value.
func (r *MemoryEntry) ToDomain() *memory.Entry {
	var conditions memory.Conditions
	_ = json.Unmarshal(r.Conditions, &conditions)
	var source memory.Source
	_ = json.Unmarshal(r.Source, &source)
	return &memory.Entry{
		ID: r.ID,
		Scope: memory.Scope{
			Kind:    memory.ScopeKind(r.ScopeKind),
			Owner:   r.OwnerID,
			Tenant:  r.TenantID,
			Project: r.ProjectID,
			Actor:   r.ActorID,
		},
		AgentID:          r.AgentID,
		Kind:             memory.Kind(r.Kind),
		SubjectKey:       r.SubjectKey,
		Summary:          r.Summary,
		Body:             r.Body,
		Conditions:       conditions,
		OutputVisibility: memory.OutputVisibility(r.OutputVisibility),
		Source:           source,
		ValidUntil:       r.ValidUntil,
		Binding:          unmarshalBinding(r.Binding),
		ActiveVersionRef: unmarshalVersionRef(r.ActiveVersionRef),
		Revision:         r.Revision,
		RetiredAt:        r.RetiredAt,
	}
}

func mustMarshal(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
}

func marshalOptional(value any) json.RawMessage {
	data := mustMarshal(value)
	if string(data) == "null" {
		return nil
	}
	return data
}

// MemoryOperationFromDomain converts the operation to its table row.
func MemoryOperationFromDomain(op *memory.Operation) *MemoryOperation {
	return &MemoryOperation{
		ID:               op.ID,
		TenantID:         op.TenantID,
		OwnerID:          op.OwnerID,
		RequestKey:       op.RequestKey,
		ProposalID:       op.ProposalID,
		IntentDigest:     op.IntentDigest,
		OpType:           string(op.Type),
		EntryID:          op.EntryID,
		ExpectedRevision: op.ExpectedRevision,
		ActorID:          op.ActorID,
		Document:         op.Document,
		Binding:          marshalOptional(op.Binding),
		VersionRef:       marshalOptional(op.VersionRef),
		Status:           string(op.Status),
		AppliedRevision:  op.AppliedRevision,
		AppliedAt:        op.AppliedAt,
		ErrorReason:      op.ErrorReason,
	}
}

// ToDomain converts the operation row back to the pure domain value.
func (r *MemoryOperation) ToDomain() *memory.Operation {
	return &memory.Operation{
		Binding:          unmarshalBinding(r.Binding),
		VersionRef:       unmarshalVersionRef(r.VersionRef),
		ID:               r.ID,
		TenantID:         r.TenantID,
		OwnerID:          r.OwnerID,
		RequestKey:       r.RequestKey,
		ProposalID:       r.ProposalID,
		IntentDigest:     r.IntentDigest,
		Type:             memory.OperationType(r.OpType),
		EntryID:          r.EntryID,
		ExpectedRevision: r.ExpectedRevision,
		ActorID:          r.ActorID,
		Document:         r.Document,
		Status:           memory.OperationStatus(r.Status),
		AppliedRevision:  r.AppliedRevision,
		AppliedAt:        r.AppliedAt,
		ErrorReason:      r.ErrorReason,
	}
}

func unmarshalBinding(data json.RawMessage) *memory.ArtifactBinding {
	if len(data) == 0 {
		return nil
	}
	var b *memory.ArtifactBinding
	if json.Unmarshal(data, &b) != nil {
		return nil
	}
	return b
}

func unmarshalVersionRef(data json.RawMessage) *memory.VersionRef {
	if len(data) == 0 {
		return nil
	}
	var v *memory.VersionRef
	if json.Unmarshal(data, &v) != nil {
		return nil
	}
	return v
}
