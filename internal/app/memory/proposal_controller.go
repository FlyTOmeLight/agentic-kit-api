package memory

import (
	"net/http"

	"github.com/FlyTOmeLight/server-go/auth"
	serrors "github.com/FlyTOmeLight/server-go/errors"
	core "github.com/FlyTOmeLight/server-go/pkg"
	"github.com/FlyTOmeLight/server-go/pkg/binder"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/app/apperror"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

// @Summary 提交记忆提议
// @Tags Memory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param Idempotency-Key header string true "幂等键"
// @Param request body agenticv1.CreateMemoryProposalRequest true "记忆提议"
// @Success 201 {object} memory.Proposal
// @Failure 400 {object} serrors.Error
// @Failure 403 {object} serrors.Error
// @Failure 409 {object} serrors.Error
// @Failure 503 {object} serrors.Error
// @Router /v1/memory-proposals [post]
func (h *Controller) createProposal(c *core.Context) {
	var req sdk.CreateMemoryProposalRequest
	if !bindIdempotencyKey(c, &req.IdempotencyKey) {
		return
	}
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	caller := auth.UserID(c)
	proposal, err := h.service.CreateProposal(
		c.Request.Context(),
		caller,
		caller,
		req.IdempotencyKey,
		req.ProposalInput,
	)
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(http.StatusCreated, proposal)
}

// @Summary 列出可见的记忆提议
// @Tags Memory
// @Produce json
// @Security BearerAuth
// @Param status query string false "持久化状态"
// @Param scopeKind query string false "目标范围"
// @Param targetEntryID query string false "目标条目 ID"
// @Param limit query int false "每页数量，默认 50，最大 100"
// @Param cursor query string false "上一页返回的 nextCursor"
// @Success 200 {object} memory.ProposalPage
// @Failure 400 {object} serrors.Error
// @Failure 403 {object} serrors.Error
// @Failure 503 {object} serrors.Error
// @Router /v1/memory-proposals [get]
func (h *Controller) listProposals(c *core.Context) {
	var filter sdk.ListMemoryProposalsOptions
	if err := binder.Bind(c, &filter).Query().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	page, err := h.service.ListProposals(c.Request.Context(), auth.UserID(c), filter)
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(http.StatusOK, page)
}

// @Summary 查看记忆提议
// @Tags Memory
// @Produce json
// @Security BearerAuth
// @Param id path string true "提议 ID"
// @Success 200 {object} memory.Proposal
// @Failure 403 {object} serrors.Error
// @Failure 404 {object} serrors.Error
// @Failure 503 {object} serrors.Error
// @Router /v1/memory-proposals/{id} [get]
func (h *Controller) getProposal(c *core.Context) {
	proposal, err := h.service.GetProposal(c.Request.Context(), auth.UserID(c), c.Param("id"))
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(http.StatusOK, proposal)
}

// @Summary 批准记忆提议
// @Description 项目写权限成员可审批自己的提议。归档暂不可用时可用同一键重试。
// @Tags Memory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "提议 ID"
// @Param Idempotency-Key header string true "幂等键"
// @Param request body agenticv1.ReviewMemoryProposalRequest true "审批备注"
// @Success 200 {object} memory.Proposal
// @Failure 400 {object} serrors.Error
// @Failure 403 {object} serrors.Error
// @Failure 404 {object} serrors.Error
// @Failure 409 {object} serrors.Error
// @Failure 503 {object} serrors.Error
// @Router /v1/memory-proposals/{id}/approve [post]
func (h *Controller) approveProposal(c *core.Context) {
	h.reviewProposal(c, true)
}

// @Summary 驳回或撤回记忆提议
// @Tags Memory
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "提议 ID"
// @Param Idempotency-Key header string true "幂等键"
// @Param request body agenticv1.ReviewMemoryProposalRequest true "驳回或撤回备注"
// @Success 200 {object} memory.Proposal
// @Failure 400 {object} serrors.Error
// @Failure 403 {object} serrors.Error
// @Failure 404 {object} serrors.Error
// @Failure 409 {object} serrors.Error
// @Failure 503 {object} serrors.Error
// @Router /v1/memory-proposals/{id}/reject [post]
func (h *Controller) rejectProposal(c *core.Context) {
	h.reviewProposal(c, false)
}

func (h *Controller) reviewProposal(c *core.Context, approve bool) {
	var req sdk.ReviewMemoryProposalRequest
	if !bindIdempotencyKey(c, &req.IdempotencyKey) {
		return
	}
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	caller := auth.UserID(c)
	review := h.service.RejectProposal
	if approve {
		review = h.service.ApproveProposal
	}
	proposal, err := review(c.Request.Context(), caller, caller, req.IdempotencyKey, c.Param("id"), req.Note)
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(http.StatusOK, proposal)
}
