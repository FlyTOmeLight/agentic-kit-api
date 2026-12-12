package execution

import (
	"context"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func (s *Service) GetPromptMetrics(
	ctx context.Context,
	req sdk.GetPromptMetricsRequest,
) (*sdk.PromptMetricsResponse, error) {
	scope, ok := access.FromContext(ctx)
	if !ok || scope.TenantID == "" {
		return nil, memory.ErrForbidden
	}
	if scope.ProjectID != "" {
		if req.ProjectID != "" && req.ProjectID != scope.ProjectID {
			return nil, memory.ErrForbidden
		}
		req.ProjectID = scope.ProjectID
	}
	until := time.Now()
	since := until.Add(-7 * 24 * time.Hour)
	var err error
	if req.Since != "" {
		since, err = time.Parse(time.RFC3339, req.Since)
		if err != nil {
			return nil, durable.ErrInvalid
		}
	}
	if req.Until != "" {
		until, err = time.Parse(time.RFC3339, req.Until)
		if err != nil {
			return nil, durable.ErrInvalid
		}
	}
	if !since.Before(until) {
		return nil, durable.ErrInvalid
	}

	query := s.store.DB().WithContext(ctx).Table("durable_run").
		Where("tenant_id = ? AND created_at >= ? AND created_at < ?", scope.TenantID, since, until).
		Where("spec->'promptManifest'->>'artifactID' <> ''")
	if req.ProjectID != "" {
		query = query.Where("project_id = ?", req.ProjectID)
	}
	if req.ArtifactID != "" {
		query = query.Where("spec->'promptManifest'->>'artifactID' = ?", req.ArtifactID)
	}
	if req.AgentID != "" {
		query = query.Where("spec->>'agentID' = ?", req.AgentID)
	}
	result := &sdk.PromptMetricsResponse{Items: []sdk.PromptMetrics{}}
	err = query.Select(`
 spec->'promptManifest'->>'artifactID' AS artifact_id,
 spec->'promptManifest'->>'version' AS prompt_version,
 spec->>'agentID' AS agent_id, spec->>'configVersion' AS agent_version, routing_bucket,
 count(*) AS run_count,
 count(*) FILTER (WHERE status='Completed') AS completed_count,
 count(*) FILTER (WHERE status='Failed') AS failed_count,
 count(*) FILTER (WHERE status='Canceled') AS canceled_count,
 coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM (coalesce(finished_at, updated_at) - created_at))*1000)
 FILTER (WHERE status IN ('Completed','Failed','Canceled')),0) AS p50_duration_ms,
 coalesce(percentile_cont(0.95) WITHIN GROUP (ORDER BY extract(epoch FROM (coalesce(finished_at, updated_at) - created_at))*1000)
 FILTER (WHERE status IN ('Completed','Failed','Canceled')),0) AS p95_duration_ms,
 sum(tokens_used) AS total_tokens, sum(cost_usd) AS total_cost_usd`).
		Group("1,2,3,4,5").Order("1,2,3,4,5").Scan(&result.Items).Error
	if err != nil {
		return nil, err
	}
	for i := range result.Items {
		m := &result.Items[i]
		if terminal := m.CompletedCount + m.FailedCount + m.CanceledCount; terminal > 0 {
			m.SuccessRate = float64(m.CompletedCount) / float64(terminal)
		}
	}
	return result, nil
}
