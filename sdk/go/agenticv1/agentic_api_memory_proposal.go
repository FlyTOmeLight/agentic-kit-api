package agenticv1

import (
	"context"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

// MemoryProposalAPI submits and reviews proposed memory writes.
type MemoryProposalAPI interface {
	Create(ctx context.Context, req *CreateMemoryProposalRequest) (*memory.Proposal, error)
	Get(ctx context.Context, id string) (*memory.Proposal, error)
	List(ctx context.Context, opts *ListMemoryProposalsOptions) (*memory.ProposalPage, error)
	Approve(ctx context.Context, id string, req *ReviewMemoryProposalRequest) (*memory.Proposal, error)
	Reject(ctx context.Context, id string, req *ReviewMemoryProposalRequest) (*memory.Proposal, error)
}

type MemoryProposal = memory.Proposal

type MemoryProposalPage = memory.ProposalPage

type CreateMemoryProposalRequest struct {
	IdempotencyKey string `json:"-" header:"Idempotency-Key" binding:"required,max=128"`
	memory.ProposalInput
}

type ReviewMemoryProposalRequest struct {
	IdempotencyKey string `json:"-" header:"Idempotency-Key" binding:"required,max=128"`
	Note           string `json:"note,omitempty"`
}

type ListMemoryProposalsOptions = memory.ProposalFilter
