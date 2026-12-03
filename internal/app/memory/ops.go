package memory

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/FlyTOmeLight/server-go/auth"
	serrors "github.com/FlyTOmeLight/server-go/errors"
	core "github.com/FlyTOmeLight/server-go/pkg"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/opsquery"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

type StalledMemoryOperationItem struct {
	ID               string     `json:"id"`
	TenantID         string     `json:"tenantID"`
	OwnerID          string     `json:"ownerID"`
	ActorID          string     `json:"actorID"`
	RequestKey       string     `json:"requestKey"`
	ProposalID       string     `json:"proposalID"`
	OpType           string     `json:"opType"`
	EntryID          string     `json:"entryID"`
	ExpectedRevision int64      `json:"expectedRevision"`
	Status           string     `json:"status"`
	ErrorReason      string     `json:"errorReason"`
	ArchiveClaimed   bool       `json:"archiveClaimed"`
	ArchiveUntil     *time.Time `json:"archiveUntil"`
	CreatedAt        time.Time  `json:"createdAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
}

type StalledMemoryOperationPage struct {
	Items      []StalledMemoryOperationItem `json:"items"`
	NextCursor string                       `json:"nextCursor,omitempty"`
}

func (s *Service) ListStalledOperations(
	ctx context.Context,
	filter opsquery.Filter,
	status, opType string,
) (StalledMemoryOperationPage, error) {
	if filter.ProjectID != "" {
		return StalledMemoryOperationPage{}, opsquery.ErrInvalid
	}
	// Keep Pending literal so PostgreSQL can use the partial index with a prepared plan.
	var predicate string
	switch status {
	case "Pending":
		predicate = "status = 'Pending'"
	case "Rejected", "Pending,Rejected":
		if filter.TenantID == "" {
			return StalledMemoryOperationPage{}, opsquery.ErrInvalid
		}
		predicate = "status = 'Rejected'"
		if status == "Pending,Rejected" {
			predicate = "status IN ('Pending', 'Rejected')"
		}
	default:
		return StalledMemoryOperationPage{}, opsquery.ErrInvalid
	}
	switch opType {
	case "", "Create", "Update", "Restore", "Retire":
	default:
		return StalledMemoryOperationPage{}, opsquery.ErrInvalid
	}

	ctx, cancel := context.WithTimeout(ctx, opsquery.QueryTimeout)
	defer cancel()

	const columns = `id, tenant_id, owner_id, actor_id, request_key, proposal_id, op_type, entry_id,
		expected_revision, status, error_reason, (archive_claim <> '') AS archive_claimed,
		archive_until, created_at, updated_at`
	query := table.TenantQuery(ctx, s.db).Model(&table.MemoryOperation{}).Select(columns).Where(predicate)
	if opType != "" {
		query = query.Where("op_type = ?", opType)
	}
	items := make([]StalledMemoryOperationItem, 0)
	if err := filter.Apply(query, "created_at").Find(&items).Error; err != nil {
		return StalledMemoryOperationPage{}, err
	}
	for i := range items {
		items[i].ErrorReason = opsquery.SanitizeError(items[i].ErrorReason)
	}
	items, next := opsquery.Paginate(items, filter.Limit, func(row StalledMemoryOperationItem) (time.Time, string) {
		return row.CreatedAt, row.ID
	})
	return StalledMemoryOperationPage{Items: items, NextCursor: next}, nil
}

func (h *Controller) RegisterOpsRoutes(ops *core.RouterGroup) {
	ops.GET("/memory-operations", h.listStalledOperations)
}

// listStalledOperations 巡检滞留的 Memory 操作回执。
// @Summary 巡检 Memory 操作回执
// @Tags Ops
// @Produce json
// @Security BearerAuth
// @Param tenantID query string false "租户 ID，查询 Rejected 时必填"
// @Param ownerID query string false "Owner ID，须同时提供 tenantID"
// @Param status query string false "Pending、Rejected 或 Pending,Rejected" default(Pending)
// @Param opType query string false "操作类型" Enums(Create, Update, Restore, Retire)
// @Param minAgeSeconds query int false "最短滞留秒数" default(0) minimum(0) maximum(31536000)
// @Param cursor query string false "上一页返回的 nextCursor"
// @Param limit query int false "每页数量" default(50) minimum(1) maximum(100)
// @Success 200 {object} StalledMemoryOperationPage "成功"
// @Failure 400 {object} serrors.Error "参数无效"
// @Failure 401 {object} serrors.Error "服务身份校验失败"
// @Failure 403 {object} serrors.Error "服务不在巡检白名单"
// @Failure 500 {object} serrors.Error "内部错误"
// @Router /internal/v1/ops/memory-operations [get]
func (h *Controller) listStalledOperations(c *core.Context) {
	filter, values, err := opsquery.Parse(c.Request.URL.RawQuery, "status", "opType")
	if err != nil || len(values["status"]) > 1 ||
		(values.Has("opType") && values.Get("opType") == "") {
		serrors.Abort(c, http.StatusBadRequest, "InvalidParameter", "invalid inspection query")
		return
	}
	status := "Pending"
	if values.Has("status") {
		status = values.Get("status")
	}
	opType := values.Get("opType")
	ctx := c.Request.Context()
	page, err := h.service.ListStalledOperations(ctx, filter, status, opType)
	if errors.Is(err, opsquery.ErrInvalid) {
		serrors.Abort(c, http.StatusBadRequest, "InvalidParameter", "invalid inspection query")
		return
	}
	filter.Audit(ctx, auth.UserID(c), "memory-operations", len(page.Items),
		"status", status, "opType", opType, "failed", err != nil)
	if err != nil {
		serrors.Abort(c, http.StatusInternalServerError, "InternalError", "inspection query failed")
		return
	}
	c.JSON(http.StatusOK, page)
}
