package run

import (
	"net/http"
	"time"

	"github.com/FlyTOmeLight/server-go/auth"
	serrors "github.com/FlyTOmeLight/server-go/errors"
	core "github.com/FlyTOmeLight/server-go/pkg"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/opsquery"
)

type BlockedRunItem struct {
	ID               string    `json:"id"`
	TenantID         string    `json:"tenantID"`
	ProjectID        string    `json:"projectID"`
	OwnerID          string    `json:"ownerID"`
	SessionID        string    `json:"sessionID"`
	GoalID           string    `json:"goalID"`
	ParentRunID      string    `json:"parentRunID"`
	Epoch            int64     `json:"epoch"`
	Attempt          int       `json:"attempt"`
	MaxAttempts      int       `json:"maxAttempts"`
	Error            string    `json:"error"`
	InflightKind     string    `json:"inflightKind,omitempty"`
	InflightSequence *int64    `json:"inflightSequence,omitempty"`
	Deadline         time.Time `json:"deadline"`
	CreatedAt        time.Time `json:"createdAt"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

type BlockedRunPage struct {
	Items      []BlockedRunItem `json:"items"`
	NextCursor string           `json:"nextCursor,omitempty"`
}

func (h *Controller) RegisterOpsRoutes(ops *core.RouterGroup) {
	ops.GET("/blocked-runs", h.listBlockedRuns)
}

// listBlockedRuns 巡检进入 Blocked 的任务。
// @Summary 巡检 Blocked 任务
// @Tags Ops
// @Produce json
// @Security BearerAuth
// @Param tenantID query string false "租户 ID"
// @Param projectID query string false "项目 ID，须同时提供 tenantID"
// @Param ownerID query string false "Owner ID，须同时提供 tenantID"
// @Param minAgeSeconds query int false "最短滞留秒数" default(0) minimum(0) maximum(31536000)
// @Param cursor query string false "上一页返回的 nextCursor"
// @Param limit query int false "每页数量" default(50) minimum(1) maximum(100)
// @Success 200 {object} BlockedRunPage "成功"
// @Failure 400 {object} serrors.Error "参数无效"
// @Failure 401 {object} serrors.Error "服务身份校验失败"
// @Failure 403 {object} serrors.Error "服务不在巡检白名单"
// @Failure 500 {object} serrors.Error "内部错误"
// @Router /internal/v1/ops/blocked-runs [get]
func (h *Controller) listBlockedRuns(c *core.Context) {
	filter, _, err := opsquery.Parse(c.Request.URL.RawQuery)
	if err != nil {
		serrors.Abort(c, http.StatusBadRequest, "InvalidParameter", "invalid inspection query")
		return
	}
	ctx := c.Request.Context()
	rows, err := h.service.ListBlockedRuns(ctx, filter)
	if err != nil {
		filter.Audit(ctx, auth.UserID(c), "blocked-runs", 0, "failed", true)
		serrors.Abort(c, http.StatusInternalServerError, "InternalError", "inspection query failed")
		return
	}
	items := make([]BlockedRunItem, len(rows))
	for i, row := range rows {
		row.Error = opsquery.SanitizeError(row.Error)
		items[i] = BlockedRunItem(row)
	}
	items, next := opsquery.Paginate(items, filter.Limit, func(row BlockedRunItem) (time.Time, string) {
		return row.UpdatedAt, row.ID
	})
	filter.Audit(ctx, auth.UserID(c), "blocked-runs", len(items))
	c.JSON(http.StatusOK, BlockedRunPage{Items: items, NextCursor: next})
}
