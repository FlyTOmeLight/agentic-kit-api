package session

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/FlyTOmeLight/server-go/auth"
	serrors "github.com/FlyTOmeLight/server-go/errors"
	core "github.com/FlyTOmeLight/server-go/pkg"
	"github.com/FlyTOmeLight/server-go/pkg/binder"

	agentapp "github.com/FlyTOmeLight/agentic-kit-api/internal/app/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/app/apperror"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

// createSession 创建会话。
// @Summary 创建会话
// @Tags Session
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param request body agenticv1.CreateSessionRequest true "JSON 请求"
// @Success 201 {object} agenticv1.Session "成功"
// @Failure 400 {object} serrors.Error "参数无效"
// @Failure 401 {object} serrors.Error "身份校验失败"
// @Failure 404 {object} serrors.Error "资源不存在"
// @Failure 413 {object} serrors.Error "请求体超过限制"
// @Failure 500 {object} serrors.Error "内部错误"
// @Router /v1/sessions [post]
func (h *Controller) createSession(c *core.Context) {
	var req sdk.CreateSessionRequest
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	s, err := h.service.CreateSession(c.Request.Context(), auth.UserID(c), req.AgentID, req.Title)
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(201, s)
}

// getSession 查询会话。
// @Summary 查询会话
// @Tags Session
// @Produce json
// @Security BearerAuth
// @Param id path string true "id"
// @Success 200 {object} agenticv1.Session "成功"
// @Failure 400 {object} serrors.Error "参数无效"
// @Failure 401 {object} serrors.Error "身份校验失败"
// @Failure 404 {object} serrors.Error "资源不存在"
// @Failure 500 {object} serrors.Error "内部错误"
// @Router /v1/sessions/{id} [get]
func (h *Controller) getSession(c *core.Context) {
	var req sdk.GetSessionRequest
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	s, err := h.service.Session(c.Request.Context(), auth.UserID(c), req.ID)
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(200, s)
}

// forkSession 从指定截止消息序号分叉创建新会话。
// @Summary 分叉会话
// @Tags Session
// @Description 在单事务内复制来源会话的作用域、历史消息与压缩水位；若截断轮次存在已确认的 LayerFS 沙箱检查点，同步绑定 restoreFromSandboxID。
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "来源会话 ID"
// @Param request body agenticv1.ForkSessionRequest false "JSON 请求"
// @Success 201 {object} agenticv1.Session "成功"
// @Failure 400 {object} serrors.Error "参数无效或超出分叉消息上限"
// @Failure 401 {object} serrors.Error "身份校验失败"
// @Failure 403 {object} serrors.Error "缺少项目读权限"
// @Failure 404 {object} serrors.Error "来源会话或截止序号不存在"
// @Failure 409 {object} serrors.Error "截断点不在已完成轮次边界、存在交错未终态任务或工作区检查点尚未保存"
// @Failure 413 {object} serrors.Error "请求体超过限制"
// @Failure 500 {object} serrors.Error "内部错误"
// @Failure 503 {object} serrors.Error "权限校验依赖暂不可用"
// @Router /v1/sessions/{id}/fork [post]
func (h *Controller) forkSession(c *core.Context) {
	var req sdk.ForkSessionRequest
	if c.Request.Body != nil && c.Request.ContentLength < 0 {
		var peek [1]byte
		n, err := c.Request.Body.Read(peek[:])
		if err == io.EOF && n == 0 {
			c.Request.ContentLength = 0
		} else if n > 0 {
			c.Request.Body = struct {
				io.Reader
				io.Closer
			}{
				Reader: io.MultiReader(bytes.NewReader(peek[:n]), c.Request.Body),
				Closer: c.Request.Body,
			}
		} else if err != nil {
			serrors.AbortWithError(c, err)
			return
		}
	}
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	s, err := h.service.ForkSession(
		c.Request.Context(),
		auth.UserID(c),
		req.SessionID,
		durable.ForkSessionOptions{
			ThroughSeq: req.ThroughSeq,
			Title:      req.Title,
		},
	)
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(http.StatusCreated, s)
}

// listSessions 列出会话。
// @Summary 列出会话
// @Tags Session
// @Produce json
// @Security BearerAuth
// @Param limit query int false "每页数量" default(50) minimum(1) maximum(100)
// @Param after query string false "上一页末项游标"
// @Param agentID query string false "按 Agent 过滤"
// @Param query query string false "Optional case-insensitive title substring filter (max 200 Unicode characters)"
// @Success 200 {object} agenticv1.Page[agenticv1.Session] "成功"
// @Failure 400 {object} serrors.Error "参数无效"
// @Failure 401 {object} serrors.Error "身份校验失败"
// @Failure 500 {object} serrors.Error "内部错误"
// @Router /v1/sessions [get]
func (h *Controller) listSessions(c *core.Context) {
	var req sdk.ListSessionsRequest
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	items, err := h.service.ListSessions(c.Request.Context(), durable.SessionListFilter{
		Owner: auth.UserID(c), AgentID: req.AgentID, Query: req.Query, After: req.After, Limit: req.Limit,
	})
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(200, sdk.Page[sdk.Session]{Items: items})
}

// listMessages 列出会话消息。
// @Summary 列出会话消息
// @Tags Session
// @Produce json
// @Security BearerAuth
// @Param id path string true "id"
// @Param after query int false "消息序号游标" default(0) minimum(0)
// @Param limit query int false "每页数量" default(50) minimum(1) maximum(200)
// @Success 200 {object} agenticv1.Page[agenticv1.SessionMessage] "成功"
// @Failure 400 {object} serrors.Error "参数无效"
// @Failure 401 {object} serrors.Error "身份校验失败"
// @Failure 404 {object} serrors.Error "资源不存在"
// @Failure 500 {object} serrors.Error "内部错误"
// @Router /v1/sessions/{id}/messages [get]
func (h *Controller) listMessages(c *core.Context) {
	var req sdk.ListMessagesRequest
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	items, err := h.service.Messages(c.Request.Context(), auth.UserID(c), req.SessionID, req.After, req.Limit)
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(200, sdk.Page[sdk.SessionMessage]{Items: items})
}

// listSessionRuns 列出会话任务。
// @Summary 列出会话任务
// @Tags Session
// @Produce json
// @Security BearerAuth
// @Param id path string true "id"
// @Param limit query int false "每页数量" default(50) minimum(1) maximum(100)
// @Param after query string false "上一页末项游标"
// @Success 200 {object} agenticv1.Page[agenticv1.Run] "成功"
// @Failure 400 {object} serrors.Error "参数无效"
// @Failure 401 {object} serrors.Error "身份校验失败"
// @Failure 404 {object} serrors.Error "资源不存在"
// @Failure 500 {object} serrors.Error "内部错误"
// @Router /v1/sessions/{id}/runs [get]
func (h *Controller) listSessionRuns(c *core.Context) {
	var req sdk.ListSessionRunsRequest
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	items, err := h.service.SessionRuns(c.Request.Context(), auth.UserID(c), req.SessionID, req.After, req.Limit)
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	c.JSON(200, sdk.Page[durable.Run]{Items: items})
}

const (
	runLifetime    = 24 * time.Hour
	maxRunAttempts = 5
)

// submitMessage 提交用户消息。
// @Summary 提交用户消息
// @Tags Session
// @Description 消息与任务在同一事务创建；相同幂等标识重放返回原任务。
// @Description promptVariables 为本轮主 Agent 变量，subAgentPromptVariables 按子 Agent 的 name 传入。
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param id path string true "id"
// @Param Idempotency-Key header string true "幂等标识；相同请求重放返回已有任务" maxlength(128)
// @Param request body agenticv1.SendMessageRequest true "JSON 请求"
// @Success 202 {object} agenticv1.Run "成功"
// @Success 200 {object} agenticv1.Run "幂等重放"
// @Failure 400 {object} serrors.Error "参数无效"
// @Failure 401 {object} serrors.Error "身份校验失败"
// @Failure 403 {object} serrors.Error "召回作用域不匹配或缺少项目读权限"
// @Failure 404 {object} serrors.Error "资源不存在"
// @Failure 409 {object} serrors.Error "版本、任务状态、评测条件或幂等标识冲突"
// @Failure 413 {object} serrors.Error "请求体超过限制"
// @Failure 500 {object} serrors.Error "内部错误"
// @Failure 503 {object} serrors.Error "记忆或依赖暂不可用"
// @Router /v1/sessions/{id}/messages [post]
func (h *Controller) submitMessage(c *core.Context) {
	var req sdk.SendMessageRequest
	if err := binder.Bind(c, &req).All().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}

	var headers struct {
		IdempotencyKey string `header:"Idempotency-Key" binding:"required,max=128"`
	}
	if err := binder.Bind(c, &headers).Header().Error(); err != nil {
		serrors.AbortWithError(c, err)
		return
	}
	req.IdempotencyKey = headers.IdempotencyKey
	if strings.TrimSpace(req.IdempotencyKey) == "" || strings.TrimSpace(req.Query) == "" {
		serrors.Abort(
			c,
			http.StatusBadRequest,
			"InvalidParameter",
			"nonempty query and Idempotency-Key are required",
		)
		return
	}
	owner := auth.UserID(c)
	selection := memory.Selection(req.Memory)
	var filter memory.RecallFilter
	if req.MemoryFilter != nil {
		if selection != memory.SelectionRecall {
			serrors.Abort(
				c,
				http.StatusBadRequest,
				"InvalidParameter",
				"memoryFilter requires memory=Recall",
			)
			return
		}
		filter = memory.RecallFilter(*req.MemoryFilter)
	}
	run, created, err := h.service.Submit(
		c.Request.Context(),
		agentapp.RequestIdentity(c),
		owner,
		req.SessionID,
		req.IdempotencyKey,
		req.Query,
		req.Attachments,
		req.PromptVariables,
		req.SubAgentPromptVariables,
		runLifetime,
		maxRunAttempts,
		selection,
		filter,
	)
	if err != nil {
		apperror.Respond(c, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusAccepted
	}
	c.JSON(status, run)
}
