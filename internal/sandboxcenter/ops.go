package sandboxcenter

import (
	"context"
	"net/http"
	"time"

	"github.com/FlyTOmeLight/server-go/auth"
	serrors "github.com/FlyTOmeLight/server-go/errors"
	core "github.com/FlyTOmeLight/server-go/pkg"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/opsquery"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

type SaveBlockedSandboxItem struct {
	ID                   string     `json:"id"`
	TenantID             string     `json:"tenantID"`
	ProjectID            string     `json:"projectID"`
	OwnerID              string     `json:"ownerID"`
	SessionID            string     `json:"sessionID"`
	Status               string     `json:"status"`
	RequiredSave         bool       `json:"requiredSave"`
	Reusable             bool       `json:"reusable"`
	PodUID               string     `json:"podUID"`
	WorkspaceUID         string     `json:"workspaceUID"`
	Generation           int64      `json:"generation"`
	CheckpointRetryCount int        `json:"checkpointRetryCount"`
	StoppedAt            *time.Time `json:"stoppedAt"`
	CreatedAt            time.Time  `json:"createdAt"`
	UpdatedAt            time.Time  `json:"updatedAt"`
}

type saveBlockedSandboxRow SaveBlockedSandboxItem

type SaveBlockedSandboxPage struct {
	Items      []SaveBlockedSandboxItem `json:"items"`
	NextCursor string                   `json:"nextCursor,omitempty"`
}

func (s *Store) ListSaveBlockedSandboxes(ctx context.Context, filter opsquery.Filter) (SaveBlockedSandboxPage, error) {
	ctx, cancel := context.WithTimeout(ctx, opsquery.QueryTimeout)
	defer cancel()

	const anchor = "COALESCE(stopped_at, created_at)"
	const columns = `id, tenant_id, project_id, owner_id, session_id, status, required_save, reusable,
		pod_uid, workspace_uid, generation, checkpoint_retry_count, stopped_at, created_at, updated_at`
	query := table.TenantQuery(ctx, s.db).Model(&Sandbox{}).Select(columns).Where("status = 'SaveBlocked'")
	var rows []saveBlockedSandboxRow
	if err := filter.Apply(query, anchor).Find(&rows).Error; err != nil {
		return SaveBlockedSandboxPage{}, err
	}
	items := make([]SaveBlockedSandboxItem, len(rows))
	for i, row := range rows {
		items[i] = SaveBlockedSandboxItem(row)
	}
	items, next := opsquery.Paginate(items, filter.Limit, func(row SaveBlockedSandboxItem) (time.Time, string) {
		if row.StoppedAt != nil {
			return *row.StoppedAt, row.ID
		}
		return row.CreatedAt, row.ID
	})
	return SaveBlockedSandboxPage{Items: items, NextCursor: next}, nil
}

func RegisterOpsRoutes(ops *core.RouterGroup, store *Store) {
	h := &storeController{store: store}
	ops.GET("/save-blocked-sandboxes", h.listSaveBlockedSandboxes)
}

// listSaveBlockedSandboxes 巡检必要保存滞留的沙箱。
// @Summary 巡检 SaveBlocked 沙箱
// @Tags Ops
// @Produce json
// @Security BearerAuth
// @Param tenantID query string false "租户 ID"
// @Param projectID query string false "项目 ID，须同时提供 tenantID"
// @Param ownerID query string false "Owner ID，须同时提供 tenantID"
// @Param minAgeSeconds query int false "最短滞留秒数" default(0) minimum(0) maximum(31536000)
// @Param cursor query string false "上一页返回的 nextCursor"
// @Param limit query int false "每页数量" default(50) minimum(1) maximum(100)
// @Success 200 {object} SaveBlockedSandboxPage "成功"
// @Failure 400 {object} serrors.Error "参数无效"
// @Failure 401 {object} serrors.Error "服务身份校验失败"
// @Failure 403 {object} serrors.Error "服务不在巡检白名单"
// @Failure 500 {object} serrors.Error "内部错误"
// @Router /internal/v1/ops/save-blocked-sandboxes [get]
func (h *storeController) listSaveBlockedSandboxes(c *core.Context) {
	filter, _, err := opsquery.Parse(c.Request.URL.RawQuery)
	if err != nil {
		serrors.Abort(c, http.StatusBadRequest, "InvalidParameter", "invalid inspection query")
		return
	}
	ctx := c.Request.Context()
	page, err := h.store.ListSaveBlockedSandboxes(ctx, filter)
	filter.Audit(ctx, auth.UserID(c), "save-blocked-sandboxes", len(page.Items), "failed", err != nil)
	if err != nil {
		serrors.Abort(c, http.StatusInternalServerError, "InternalError", "inspection query failed")
		return
	}
	c.JSON(http.StatusOK, page)
}
