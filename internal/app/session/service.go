package session

import (
	"context"
	"time"

	appexec "github.com/FlyTOmeLight/agentic-kit-api/internal/app/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	execpkg "github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

// Service is the transactional behavior required by this HTTP module.
type Service interface {
	CreateSession(ctx context.Context, owner, agent, title string) (*execpkg.Session, error)
	Session(ctx context.Context, owner, id string) (*execpkg.Session, error)
	ForkSession(
		ctx context.Context,
		owner, sourceID string,
		opts execpkg.ForkSessionOptions,
	) (*execpkg.Session, error)
	ListSessions(ctx context.Context, filter durable.SessionListFilter) ([]execpkg.Session, error)
	Messages(ctx context.Context, owner, session string, after int64, limit int) ([]execpkg.SessionMessage, error)
	SessionRuns(ctx context.Context, owner, session, after string, limit int) ([]execpkg.Run, error)
	Submit(
		ctx context.Context,
		identity client.Identity,
		owner, session, key, query string,
		attachments []execpkg.Attachment,
		promptVariables map[string]any,
		subAgentPromptVariables map[string]map[string]any,
		ttl time.Duration,
		maxAttempts int,
		memory memory.Selection,
		filter memory.RecallFilter,
	) (*execpkg.Run, bool, error)
}

type service struct {
	store            *durable.Store
	exec             *appexec.Service
	projectReadCheck access.ProjectReadCheck
}

func NewService(store *durable.Store, exec *appexec.Service) Service {
	return &service{store: store, exec: exec}
}

func NewServiceWithProjectRead(
	store *durable.Store,
	exec *appexec.Service,
	projectReadCheck access.ProjectReadCheck,
) Service {
	return &service{store: store, exec: exec, projectReadCheck: projectReadCheck}
}

func (s *service) CreateSession(ctx context.Context, owner, agent, title string) (*execpkg.Session, error) {
	return s.store.CreateSession(ctx, owner, agent, title)
}

func (s *service) Session(ctx context.Context, owner, id string) (*execpkg.Session, error) {
	return s.store.Session(ctx, owner, id)
}

func (s *service) ForkSession(
	ctx context.Context,
	owner, sourceID string,
	opts execpkg.ForkSessionOptions,
) (*execpkg.Session, error) {
	if scope, ok := access.FromContext(ctx); ok && scope.ProjectID != "" {
		if owner == "" || s.projectReadCheck == nil {
			return nil, memory.ErrForbidden
		}
		allowed, err := s.projectReadCheck(ctx, owner, scope)
		if err != nil {
			return nil, memory.ErrUnavailable
		}
		if !allowed {
			return nil, memory.ErrForbidden
		}
	}
	return s.store.ForkSession(ctx, owner, sourceID, opts)
}

func (s *service) ListSessions(ctx context.Context, filter durable.SessionListFilter) ([]execpkg.Session, error) {
	return s.store.ListSessions(ctx, filter)
}

func (s *service) Messages(
	ctx context.Context,
	owner, session string,
	after int64,
	limit int,
) ([]execpkg.SessionMessage, error) {
	return s.store.Messages(ctx, owner, session, after, limit)
}

func (s *service) SessionRuns(ctx context.Context, owner, session, after string, limit int) ([]execpkg.Run, error) {
	return s.store.SessionRuns(ctx, owner, session, after, limit)
}

func (s *service) Submit(
	ctx context.Context,
	identity client.Identity,
	owner, session, key, query string,
	attachments []execpkg.Attachment,
	promptVariables map[string]any,
	subAgentPromptVariables map[string]map[string]any,
	ttl time.Duration,
	maxAttempts int,
	memory memory.Selection,
	filter memory.RecallFilter,
) (*execpkg.Run, bool, error) {
	return s.exec.SubmitChat(
		ctx,
		identity,
		owner,
		session,
		key,
		query,
		attachments,
		promptVariables,
		subAgentPromptVariables,
		ttl,
		maxAttempts,
		memory,
		filter,
	)
}
