package memory

// ProposalStatus tracks review and adoption of a proposed memory document.
type ProposalStatus string

const (
	ProposalPendingReview ProposalStatus = "PendingReview"
	ProposalApplying      ProposalStatus = "Applying"
	ProposalApproved      ProposalStatus = "Approved"
	ProposalRejected      ProposalStatus = "Rejected"
	ProposalExpired       ProposalStatus = "Expired"
)

// Proposal stores the submitted document and the outcome of its review.
// Timestamps are Unix seconds.
type Proposal struct {
	ID                 string         `json:"id"`
	Scope              Scope          `json:"scope"`
	Owner              string         `json:"owner"`
	Actor              string         `json:"actor"`
	TargetEntryID      string         `json:"targetEntryID,omitempty"`
	BaseRevision       int64          `json:"baseRevision,omitempty"`
	Document           Document       `json:"document"`
	Rationale          string         `json:"rationale,omitempty"`
	AutoApply          bool           `json:"autoApply"`
	Status             ProposalStatus `json:"status"`
	ReviewedBy         string         `json:"reviewedBy,omitempty"`
	ReviewNote         string         `json:"reviewNote,omitempty"`
	ReviewedAt         *int64         `json:"reviewedAt,omitempty"`
	AppliedEntryID     string         `json:"appliedEntryID,omitempty"`
	AppliedRevision    *int64         `json:"appliedRevision,omitempty"`
	AppliedOperationID string         `json:"appliedOperationID,omitempty"`
	ExpiresAt          *int64         `json:"expiresAt,omitempty"`
	CreatedAt          int64          `json:"createdAt"`
	UpdatedAt          int64          `json:"updatedAt"`
}

type ProposalPage struct {
	Items      []Proposal `json:"items"`
	NextCursor string     `json:"nextCursor,omitempty"`
}

// ProposalInput is the caller's candidate and review intent.
type ProposalInput struct {
	Document      Document `json:"document" binding:"required"`
	TargetEntryID string   `json:"targetEntryID,omitempty"`
	BaseRevision  int64    `json:"baseRevision,omitempty"`
	Rationale     string   `json:"rationale,omitempty"`
	AutoApply     bool     `json:"autoApply,omitempty"`
	ExpiresAt     *int64   `json:"expiresAt,omitempty"`
}

// WorkerProposalReceipt contains the metadata a Worker needs to resume its step.
type WorkerProposalReceipt struct {
	ID        string         `json:"id"`
	Status    ProposalStatus `json:"status"`
	ScopeKind ScopeKind      `json:"scopeKind"`
}

// ProposalFilter narrows the proposals visible in the current request scope.
type ProposalFilter struct {
	Status        ProposalStatus `form:"status"`
	ScopeKind     ScopeKind      `form:"scopeKind"`
	TargetEntryID string         `form:"targetEntryID"`
	Limit         int            `form:"limit" binding:"omitempty,min=1,max=100"`
	Cursor        string         `form:"cursor"`
}
