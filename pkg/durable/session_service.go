package durable

import (
	"context"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
)

func sessionFromRow(r table.Session) *Session {
	var forkedThrough *int64
	if r.ParentSessionID != "" {
		seq := r.ForkedThroughSeq
		forkedThrough = &seq
	}
	return &Session{
		PinnedAgentVersion:   r.PinnedAgentVersion,
		RoutingBucket:        primaryIfEmpty(r.RoutingBucket),
		ID:                   r.ID,
		AgentID:              r.AgentID,
		Title:                r.Title,
		MessageSeq:           r.MessageSeq,
		ParentSessionID:      r.ParentSessionID,
		ForkedThroughSeq:     forkedThrough,
		RestoreFromSandboxID: r.RestoreFromSandboxID,
		CreatedAt:            r.CreatedAt.UTC(),
		UpdatedAt:            r.UpdatedAt.UTC(),
	}
}

func (s *Store) CreateSession(ctx context.Context, owner, agent, title string) (*Session, error) {
	title = strings.TrimSpace(title)
	if len(title) > 200 {
		return nil, ErrInvalid
	}
	var r table.Session
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		query := tx.Clauses(clause.Locking{Strength: "SHARE"})
		if scope, ok := access.FromContext(ctx); ok {
			query = query.Where("project_id = ?", scope.ProjectID)
		}
		agentRow, err := table.GetAgent(query, owner, agent)
		if err != nil {
			return recordError(err)
		}
		if agentRow.PublishedVersion == 0 {
			return ErrConflict
		}
		r = table.Session{
			ID:        NewID(),
			OwnerID:   owner,
			AgentID:   agent,
			Title:     title,
			TenantID:  agentRow.TenantID,
			ProjectID: agentRow.ProjectID,
		}
		r.PinnedAgentVersion, r.RoutingBucket = agentRow.RouteSession(r.ID)
		return tx.Create(&r).Error
	})
	if err != nil {
		return nil, err
	}
	return sessionFromRow(r), nil
}

func (s *Store) Session(ctx context.Context, owner, id string) (*Session, error) {
	var r table.Session
	q := table.TenantQuery(ctx, s.db).Where("owner_id = ? AND id = ?", owner, id)
	if scope, scoped := access.FromContext(ctx); scoped {
		q = q.Where("project_id = ?", scope.ProjectID)
	}
	if err := q.Take(&r).Error; err != nil {
		return nil, recordError(err)
	}
	return sessionFromRow(r), nil
}

func (s *Store) Sessions(ctx context.Context, owner, agent, after string, limit int) ([]Session, error) {
	return s.ListSessions(ctx, SessionListFilter{Owner: owner, AgentID: agent, After: after, Limit: limit})
}

// SessionListFilter narrows the owner-scoped session list.
type SessionListFilter struct {
	Owner, AgentID, Query, After string
	Limit                        int
}

var sessionTitleEscape = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func (s *Store) ListSessions(ctx context.Context, filter SessionListFilter) ([]Session, error) {
	if filter.Limit < 1 || filter.Limit > 100 || !utf8.ValidString(filter.Query) ||
		strings.ContainsRune(filter.Query, 0) {
		return nil, ErrInvalid
	}
	keyword := strings.TrimSpace(filter.Query)
	if utf8.RuneCountInString(keyword) > 200 {
		return nil, ErrInvalid
	}
	q := table.TenantQuery(ctx, s.db).Where("owner_id = ? AND id > ?", filter.Owner, filter.After)
	if scope, scoped := access.FromContext(ctx); scoped {
		q = q.Where("project_id = ?", scope.ProjectID)
	}
	if filter.AgentID != "" {
		q = q.Where("agent_id = ?", filter.AgentID)
	}
	if keyword != "" {
		q = q.Where(`title ILIKE ? ESCAPE '\'`, "%"+sessionTitleEscape.Replace(keyword)+"%")
	}
	var records []table.Session
	err := q.Order("id").Limit(filter.Limit).Find(&records).Error
	out := make([]Session, len(records))
	for i, r := range records {
		out[i] = *sessionFromRow(r)
	}
	return out, err
}

func (s *Store) Messages(ctx context.Context, owner, session string, after int64, limit int) ([]SessionMessage, error) {
	if after < 0 || limit < 1 || limit > 200 {
		return nil, ErrInvalid
	}
	if _, err := s.Session(ctx, owner, session); err != nil {
		return nil, err
	}
	var records []table.Message
	err := s.db.WithContext(ctx).
		Where("session_id = ? AND seq > ?", session, after).
		Order("seq").
		Limit(limit).
		Find(&records).
		Error
	out := make([]SessionMessage, len(records))
	for i, r := range records {
		out[i] = SessionMessage{
			SessionID: r.SessionID,
			Seq:       r.Seq,
			RunID:     r.RunID,
			Kind:      r.Kind,
			Message:   r.Message,
			CreatedAt: r.CreatedAt.UTC(),
		}
	}
	return out, err
}

func (s *Store) SessionRuns(ctx context.Context, owner, session, after string, limit int) ([]Run, error) {
	if limit < 1 || limit > 100 {
		return nil, ErrInvalid
	}
	if _, err := s.Session(ctx, owner, session); err != nil {
		return nil, err
	}
	var records []table.Run
	err := table.TenantQuery(ctx, s.db).
		Where("owner_id = ? AND session_id = ? AND id > ?", owner, session, after).
		Order("id").
		Limit(limit).
		Find(&records).
		Error
	out := make([]Run, len(records))
	for i, r := range records {
		out[i] = *runFromRow(r)
	}
	return out, err
}

func primaryIfEmpty(bucket string) string {
	if bucket == "" {
		return "primary"
	}
	return bucket
}
