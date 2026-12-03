package table

import (
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

// MemoryProposal is a candidate document, its review, and its linked operation.
type MemoryProposal struct {
	ID                 string                `gorm:"type:text;primaryKey;not null"`
	TenantID           string                `gorm:"type:text;not null;uniqueIndex:memory_proposal_tenant_owner_key,priority:1"`
	OwnerID            string                `gorm:"type:text;not null;uniqueIndex:memory_proposal_tenant_owner_key,priority:2"`
	ProjectID          string                `gorm:"type:text;not null;default:''"`
	ActorID            string                `gorm:"type:text;not null"`
	RequestKey         string                `gorm:"type:text;not null;uniqueIndex:memory_proposal_tenant_owner_key,priority:3"`
	IntentDigest       string                `gorm:"type:text;not null"`
	TargetScopeKind    memory.ScopeKind      `gorm:"type:text;not null;check:memory_proposal_scope_kind,target_scope_kind IN ('OwnerPrivate','ActorPrivate','ActorProject','ProjectShared')"`
	TargetEntryID      string                `gorm:"type:text;not null;default:''"`
	BaseRevision       int64                 `gorm:"type:bigint;not null;default:0"`
	Document           memory.Document       `gorm:"serializer:json;type:jsonb;not null"`
	Rationale          string                `gorm:"type:text;not null;default:''"`
	AutoApply          bool                  `gorm:"not null;default:false"`
	Status             memory.ProposalStatus `gorm:"type:text;not null;check:memory_proposal_status,status IN ('PendingReview','Applying','Approved','Rejected','Expired')"`
	ReviewedBy         string                `gorm:"type:text;not null;default:''"`
	ReviewNote         string                `gorm:"type:text;not null;default:''"`
	ReviewedAt         *int64                `gorm:"type:bigint"`
	ReviewRequestKey   string                `gorm:"type:text;not null;default:''"`
	AppliedEntryID     string                `gorm:"type:text;not null;default:''"`
	AppliedRevision    *int64                `gorm:"type:bigint"`
	AppliedOperationID string                `gorm:"type:text;not null;default:''"`
	ExpiresAt          *int64                `gorm:"type:bigint"`
	CreatedAt          time.Time             `gorm:"type:timestamptz;not null;default:clock_timestamp();autoCreateTime:false"`
	UpdatedAt          time.Time             `gorm:"type:timestamptz;not null;default:clock_timestamp();autoUpdateTime:false"`
}

func (MemoryProposal) TableName() string { return "memory_proposal" }

const MemoryProposalIndexes = `
CREATE INDEX IF NOT EXISTS memory_proposal_project_queue
ON memory_proposal (tenant_id, project_id, target_scope_kind, status, created_at DESC, id);
CREATE INDEX IF NOT EXISTS memory_proposal_owner_list
ON memory_proposal (tenant_id, owner_id, status, created_at DESC, id);
CREATE INDEX IF NOT EXISTS memory_proposal_target_entry
ON memory_proposal (tenant_id, target_entry_id) WHERE target_entry_id != '';
`

func (r *MemoryProposal) ToDomain() *memory.Proposal {
	return &memory.Proposal{
		ID:                 r.ID,
		Scope:              r.Document.Scope,
		Owner:              r.OwnerID,
		Actor:              r.ActorID,
		TargetEntryID:      r.TargetEntryID,
		BaseRevision:       r.BaseRevision,
		Document:           r.Document,
		Rationale:          r.Rationale,
		AutoApply:          r.AutoApply,
		Status:             r.Status,
		ReviewedBy:         r.ReviewedBy,
		ReviewNote:         r.ReviewNote,
		ReviewedAt:         r.ReviewedAt,
		AppliedEntryID:     r.AppliedEntryID,
		AppliedRevision:    r.AppliedRevision,
		AppliedOperationID: r.AppliedOperationID,
		ExpiresAt:          r.ExpiresAt,
		CreatedAt:          r.CreatedAt.Unix(),
		UpdatedAt:          r.UpdatedAt.Unix(),
	}
}
