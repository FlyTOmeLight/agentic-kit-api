package durable

import (
	"context"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/opsquery"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

// BlockedRun is the metadata projection for inspecting a blocked run.
type BlockedRun struct {
	ID               string
	TenantID         string
	ProjectID        string
	OwnerID          string
	SessionID        string
	GoalID           string
	ParentRunID      string
	Epoch            int64
	Attempt          int
	MaxAttempts      int
	Error            string
	InflightKind     string
	InflightSequence *int64
	Deadline         time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// ListBlockedRuns returns a page plus a lookahead row for the next cursor.
func (s *Store) ListBlockedRuns(ctx context.Context, filter opsquery.Filter) ([]BlockedRun, error) {
	ctx, cancel := context.WithTimeout(ctx, opsquery.QueryTimeout)
	defer cancel()

	const columns = `id, tenant_id, project_id, owner_id, session_id, goal_id, parent_run_id,
		epoch, attempt, max_attempts, error, deadline, created_at, updated_at,
		COALESCE(state->'inflightModel'->>'kind', '') AS inflight_kind,
		(state->'inflightModel'->>'sequence')::bigint AS inflight_sequence`
	query := table.TenantQuery(ctx, s.db).Model(&table.Run{}).Select(columns).Where("status = 'Blocked'")
	var rows []BlockedRun
	err := filter.Apply(query, "updated_at").Find(&rows).Error
	return rows, err
}
