package memory

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

func (s *Service) GetProposal(ctx context.Context, caller, id string) (*memory.Proposal, error) {
	scope, err := requireScope(ctx)
	if err != nil {
		return nil, err
	}
	if caller == "" || id == "" {
		return nil, memory.ErrInvalid
	}
	var row table.MemoryProposal
	if err := s.db.WithContext(ctx).
		Where("tenant_id = ? AND id = ?", scope.TenantID, id).
		Take(&row).
		Error; err != nil {
		return nil, mapError(err)
	}
	if row.ProjectID != scope.ProjectID {
		return nil, memory.ErrNotFound
	}
	if scope.ProjectID != "" {
		if err := s.authorizeProjectRead(ctx, caller, scope); err != nil {
			if errors.Is(err, memory.ErrForbidden) {
				return nil, memory.ErrNotFound
			}
			return nil, err
		}
	}
	if row.TargetScopeKind != memory.ScopeProjectShared && row.OwnerID != caller {
		return nil, memory.ErrNotFound
	}
	return row.ToDomain(), nil
}

type proposalCursor struct {
	CreatedAt time.Time `json:"createdAt"`
	ID        string    `json:"id"`
}

func (s *Service) ListProposals(
	ctx context.Context,
	caller string,
	filter memory.ProposalFilter,
) (*memory.ProposalPage, error) {
	scope, err := requireScope(ctx)
	if err != nil {
		return nil, err
	}
	if filter.Limit == 0 {
		filter.Limit = 50
	}
	if caller == "" || filter.Limit < 1 || filter.Limit > 100 {
		return nil, memory.ErrInvalid
	}
	switch filter.Status {
	case "", memory.ProposalPendingReview, memory.ProposalApplying, memory.ProposalApproved,
		memory.ProposalRejected, memory.ProposalExpired:
	default:
		return nil, memory.ErrInvalid
	}
	switch filter.ScopeKind {
	case "",
		memory.ScopeOwnerPrivate,
		memory.ScopeActorPrivate,
		memory.ScopeActorProject,
		memory.ScopeProjectShared:
	default:
		return nil, memory.ErrInvalid
	}
	var cursor proposalCursor
	if filter.Cursor != "" {
		data, err := base64.RawURLEncoding.DecodeString(filter.Cursor)
		if err != nil || json.Unmarshal(data, &cursor) != nil || cursor.ID == "" || cursor.CreatedAt.IsZero() {
			return nil, memory.ErrInvalid
		}
	}
	page := &memory.ProposalPage{Items: []memory.Proposal{}}
	if scope.ProjectID != "" {
		if err := s.authorizeProjectRead(ctx, caller, scope); err != nil {
			return nil, err
		}
	}
	query := s.db.WithContext(ctx).Where("tenant_id = ? AND project_id = ?", scope.TenantID, scope.ProjectID)
	switch {
	case filter.ScopeKind == memory.ScopeProjectShared:
		if scope.ProjectID == "" {
			return page, nil
		}
		query = query.Where("target_scope_kind = ?", memory.ScopeProjectShared)
	case scope.ProjectID != "" && filter.ScopeKind == "":
		query = query.Where(
			`((owner_id = ? AND target_scope_kind <> ?) OR target_scope_kind = ?)`,
			caller,
			memory.ScopeProjectShared,
			memory.ScopeProjectShared,
		)
	default:
		query = query.Where("owner_id = ? AND target_scope_kind <> ?", caller, memory.ScopeProjectShared)
		if filter.ScopeKind != "" {
			query = query.Where("target_scope_kind = ?", filter.ScopeKind)
		}
	}
	if filter.Status != "" {
		query = query.Where("status = ?", filter.Status)
		if filter.Status == memory.ProposalPendingReview {
			query = query.Where("expires_at IS NULL OR expires_at >= extract(epoch from clock_timestamp())")
		}
	}
	if filter.TargetEntryID != "" {
		query = query.Where("target_entry_id = ?", filter.TargetEntryID)
	}
	if cursor.ID != "" {
		query = query.Where(
			"created_at < ? OR (created_at = ? AND id > ?)",
			cursor.CreatedAt,
			cursor.CreatedAt,
			cursor.ID,
		)
	}
	var rows []table.MemoryProposal
	if err := query.Order("created_at DESC, id").Limit(filter.Limit + 1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) > filter.Limit {
		rows = rows[:filter.Limit]
		last := rows[len(rows)-1]
		page.NextCursor = base64.RawURLEncoding.EncodeToString(
			mustMarshal(proposalCursor{CreatedAt: last.CreatedAt, ID: last.ID}),
		)
	}
	for i := range rows {
		page.Items = append(page.Items, *rows[i].ToDomain())
	}
	return page, nil
}
