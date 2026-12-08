package agenticv1

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

// WorkerMemoryProposalAPI is a separate capability for allowlisted Workers.
type WorkerMemoryProposalAPI interface {
	CreateWorkerMemoryProposal(
		ctx context.Context,
		req *CreateWorkerMemoryProposalRequest,
	) (*WorkerMemoryProposalReceipt, error)
}

// CreateWorkerMemoryProposalRequest submits a candidate for a started tool step.
// The server supplies the document's identity, scope, visibility and evidence.
type CreateWorkerMemoryProposalRequest struct {
	ID            string           `json:"-" uri:"id" binding:"required,max=128"`
	WorkerID      string           `json:"workerID" binding:"required,max=128"`
	Epoch         int64            `json:"epoch" binding:"required,min=1"`
	StepID        string           `json:"stepID" binding:"required"`
	ScopeKind     memory.ScopeKind `json:"scopeKind" binding:"required"`
	Document      memory.Document  `json:"document" binding:"required"`
	TargetEntryID string           `json:"targetEntryID,omitempty"`
	BaseRevision  int64            `json:"baseRevision,omitempty"`
	Rationale     string           `json:"rationale,omitempty"`
}

type WorkerMemoryProposalReceipt = memory.WorkerProposalReceipt

var _ WorkerMemoryProposalAPI = (*Client)(nil)

func (c *Client) CreateWorkerMemoryProposal(
	ctx context.Context, req *CreateWorkerMemoryProposalRequest,
) (*WorkerMemoryProposalReceipt, error) {
	if req == nil || strings.TrimSpace(req.ID) == "" {
		return nil, errors.New("run id is required")
	}
	return jsonResult[WorkerMemoryProposalReceipt](
		ctx,
		c.transport,
		http.MethodPost,
		"/internal/v1/worker/runs/"+url.PathEscape(req.ID)+"/memory-proposals",
		req,
		nil,
		http.StatusOK,
	)
}
