package run

import (
	"context"
	"net/http"

	serrors "github.com/FlyTOmeLight/server-go/errors"
	core "github.com/FlyTOmeLight/server-go/pkg"
	"github.com/FlyTOmeLight/server-go/pkg/binder"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/app/apperror"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

type workerProposalCreator interface {
	CreateWorkerProposal(
		context.Context,
		durable.Lease,
		string,
		memory.ScopeKind,
		memory.ProposalInput,
	) (*memory.WorkerProposalReceipt, error)
}

// createWorkerMemoryProposal 为有效租约下的已冻结 propose_memory 调用创建待审私人记忆提议。
// @Summary 提交 Worker 记忆提议
// @Tags Run
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "Run ID"
// @Param request body agenticv1.CreateWorkerMemoryProposalRequest true "JSON 请求"
// @Success 200 {object} memory.WorkerProposalReceipt "提议回执"
// @Header 200 {string} Cache-Control "no-store"
// @Failure 400 {object} serrors.Error "参数无效或文档包含敏感信息"
// @Failure 401 {object} serrors.Error "服务身份校验失败"
// @Failure 403 {object} serrors.Error "权限不足、范围不允许或请求与冻结工具实参不匹配"
// @Failure 404 {object} serrors.Error "Run 不存在"
// @Failure 409 {object} serrors.Error "租约失效、工具步骤无效、配额或幂等冲突"
// @Failure 503 {object} serrors.Error "项目权限服务暂不可用"
// @Router /internal/v1/worker/runs/{id}/memory-proposals [post]
func createWorkerMemoryProposal(proposals workerProposalCreator) core.HandlerFunc {
	return func(c *core.Context) {
		var req sdk.CreateWorkerMemoryProposalRequest
		if err := binder.Bind(c, &req).All().Error(); err != nil {
			serrors.AbortWithError(c, err)
			return
		}
		receipt, err := proposals.CreateWorkerProposal(
			c.Request.Context(),
			durable.Lease{RunID: req.ID, WorkerID: req.WorkerID, Epoch: req.Epoch},
			req.StepID, req.ScopeKind,
			memory.ProposalInput{
				Document:      req.Document,
				TargetEntryID: req.TargetEntryID,
				BaseRevision:  req.BaseRevision,
				Rationale:     req.Rationale,
			},
		)
		if err != nil {
			apperror.Respond(c, err)
			return
		}
		c.JSON(http.StatusOK, receipt)
	}
}
