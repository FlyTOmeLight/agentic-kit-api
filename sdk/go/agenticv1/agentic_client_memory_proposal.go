package agenticv1

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

const memoryProposalsPath = "/v1/memory-proposals"

type memoryProposalClient struct{ transport *transport }

var _ MemoryProposalAPI = (*memoryProposalClient)(nil)

func (c *memoryProposalClient) Create(ctx context.Context, req *CreateMemoryProposalRequest) (*memory.Proposal, error) {
	return jsonResult[memory.Proposal](ctx, c.transport, http.MethodPost, memoryProposalsPath,
		req, http.Header{"Idempotency-Key": {req.IdempotencyKey}}, http.StatusCreated)
}

func (c *memoryProposalClient) Get(ctx context.Context, id string) (*memory.Proposal, error) {
	return jsonResult[memory.Proposal](ctx, c.transport, http.MethodGet, memoryProposalsPath+"/"+url.PathEscape(id),
		nil, nil, http.StatusOK)
}

func (c *memoryProposalClient) List(
	ctx context.Context,
	opts *ListMemoryProposalsOptions,
) (*memory.ProposalPage, error) {
	query := url.Values{}
	if opts != nil {
		if opts.Status != "" {
			query.Set("status", string(opts.Status))
		}
		if opts.ScopeKind != "" {
			query.Set("scopeKind", string(opts.ScopeKind))
		}
		if opts.TargetEntryID != "" {
			query.Set("targetEntryID", opts.TargetEntryID)
		}
		if opts.Limit != 0 {
			query.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.Cursor != "" {
			query.Set("cursor", opts.Cursor)
		}
	}
	return jsonResult[memory.ProposalPage](ctx, c.transport, http.MethodGet, withQuery(memoryProposalsPath, query),
		nil, nil, http.StatusOK)
}

func (c *memoryProposalClient) Approve(
	ctx context.Context,
	id string,
	req *ReviewMemoryProposalRequest,
) (*memory.Proposal, error) {
	return c.review(ctx, id, "/approve", req)
}

func (c *memoryProposalClient) Reject(
	ctx context.Context,
	id string,
	req *ReviewMemoryProposalRequest,
) (*memory.Proposal, error) {
	return c.review(ctx, id, "/reject", req)
}

func (c *memoryProposalClient) review(
	ctx context.Context,
	id, action string,
	req *ReviewMemoryProposalRequest,
) (*memory.Proposal, error) {
	return jsonResult[memory.Proposal](
		ctx,
		c.transport,
		http.MethodPost,
		memoryProposalsPath+"/"+url.PathEscape(id)+action,
		req,
		http.Header{"Idempotency-Key": {req.IdempotencyKey}},
		http.StatusOK,
	)
}
