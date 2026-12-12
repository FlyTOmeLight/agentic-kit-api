package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	execpkg "github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

// Service accepts chat and application runs through the shared durable algorithm.
type Service struct {
	store            *durable.Store
	artifact         client.ArtifactOperations
	attachments      config.AttachmentsConfig
	recaller         durable.MemoryRecaller
	pricing          execpkg.PricingCatalog
	tenantReadCheck  access.TenantReadCheck
	projectReadCheck access.ProjectReadCheck
	browserEnabled   bool

	collections sync.Map // agentID → artifact collection ID
	prompts     promptCache
}

func NewService(store *durable.Store, artifact client.ArtifactOperations) *Service {
	return &Service{store: store, artifact: artifact}
}

func (s *Service) WithAttachments(cfg config.AttachmentsConfig) *Service {
	s.attachments = cfg
	return s
}

func (s *Service) WithBrowserEnabled(enabled bool) *Service {
	s.browserEnabled = enabled
	return s
}

func (s *Service) validateBrowserGate(config agent.AgentConfig) error {
	if !s.browserEnabled && (config.Browser != nil || slices.Contains(config.Toolsets, agent.ToolsetBrowser)) {
		return agent.ErrInvalid
	}
	return nil
}

func (s *Service) WithPricing(catalog execpkg.PricingCatalog) *Service {
	s.pricing = catalog
	return s
}

// WithMemoryRecaller wires recall memory into the accept transaction when a
// submission selects Recall. Call it during construction, before serving.
func (s *Service) WithMemoryRecaller(recaller durable.MemoryRecaller) *Service {
	s.recaller = recaller
	return s
}

func (s *Service) WithTenantReadCheck(check access.TenantReadCheck) *Service {
	s.tenantReadCheck = check
	return s
}

func (s *Service) WithProjectReadCheck(check access.ProjectReadCheck) *Service {
	s.projectReadCheck = check
	return s
}

func (s *Service) SubmitChat(
	ctx context.Context,
	identity client.Identity,
	owner, session, key, query string,
	attachments []execpkg.Attachment,
	promptVariables map[string]any,
	subAgentPromptVariables map[string]map[string]any,
	ttl time.Duration,
	maxAttempts int,
	memorySelection memory.Selection,
	filter memory.RecallFilter,
) (*execpkg.Run, bool, error) {
	var changed *durable.RouteChangedError
	for attempt := 0; ; attempt++ {
		preparedCtx, cmd, prepare, replay, err := s.prepareChat(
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
			memorySelection,
			filter,
			changed,
		)
		if err != nil || replay != nil {
			return replay, false, err
		}
		run, created, err := s.store.Accept(preparedCtx, cmd, prepare)
		if attempt >= 1 || !errors.As(err, &changed) {
			return run, created, err
		}
	}
}

func (s *Service) prepareChat(
	ctx context.Context,
	identity client.Identity,
	owner, session, key, query string,
	attachments []execpkg.Attachment,
	promptVariables map[string]any,
	subAgentPromptVariables map[string]map[string]any,
	ttl time.Duration,
	maxAttempts int,
	memorySelection memory.Selection,
	filter memory.RecallFilter,
	changed *durable.RouteChangedError,
) (context.Context, execpkg.SubmitCommand, durable.PrepareSubmission, *execpkg.Run, error) {
	if err := validateRecallFilter(memorySelection, filter); err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, err
	}
	needsArtifact := hasArtifactAttachments(attachments)
	needsProjectCheck := needsArtifact || memorySelection == memory.SelectionRecall
	scope, verified := access.FromContext(ctx)
	if needsProjectCheck && (!verified || scope.TenantID == "" || owner == "" ||
		(needsArtifact && !matchesArtifactIdentity(identity, owner, scope))) {
		return ctx, execpkg.SubmitCommand{}, nil, nil, memory.ErrForbidden
	}
	if err := execpkg.ValidateSubmittedAttachments(attachments); err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, err
	}
	conversation, sessionErr := table.GetSession(s.store.DB().WithContext(ctx), owner, session)
	hash := chatRequestHash(
		session,
		query,
		memorySelection,
		filter,
		promptVariables,
		subAgentPromptVariables,
		attachments...)
	replay, replayErr := s.replay(ctx, owner, key, hash)
	if needsProjectCheck {
		// Attachments and Recall require a current grant even on replay.
		var err error
		ctx, err = s.authorizeProjectRecall(ctx, owner, scope)
		if err != nil {
			return ctx, execpkg.SubmitCommand{}, nil, nil, err
		}
	}
	if sessionErr != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, recordError(sessionErr)
	}
	if verified && conversation.ProjectID != scope.ProjectID {
		if needsProjectCheck {
			return ctx, execpkg.SubmitCommand{}, nil, nil, memory.ErrForbidden
		}
		return ctx, execpkg.SubmitCommand{}, nil, nil, durable.ErrNotFound
	}
	if replayErr != nil || replay != nil {
		return ctx, execpkg.SubmitCommand{}, nil, replay, replayErr
	}
	attachments, err := s.resolveAttachments(ctx, identity, attachments)
	if err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, err
	}
	agentRow, err := table.GetAgent(s.store.DB().WithContext(ctx), owner, conversation.AgentID)
	if err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, recordError(err)
	}
	if agentRow.PublishedVersion == 0 {
		return ctx, execpkg.SubmitCommand{}, nil, nil, agent.ErrConflict
	}
	version, bucket := conversation.PinnedAgentVersion, conversation.RoutingBucket
	if changed != nil {
		version, bucket = changed.Version, changed.Bucket
	}
	if version <= 0 {
		version = agentRow.PublishedVersion
	}
	if bucket == "" {
		bucket = "primary"
	}
	config, err := s.publishedConfig(ctx, identity, agentRow.ID, version)
	if err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, err
	}
	if err := s.validateBrowserGate(config); err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, err
	}
	if err := validateSubAgentPromptVariables(config.SubAgents, subAgentPromptVariables); err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, err
	}
	cmd := execpkg.SubmitCommand{
		ExecutionSpec: execpkg.ExecutionSpec{
			DirectArtifactAttachments: s.attachments.ArtifactDirectEnabled,
		},
		Owner:                owner,
		RequestKey:           key,
		RequestHash:          hash,
		TTL:                  ttl,
		MaxAttempts:          maxAttempts,
		Kind:                 execpkg.SubmitChat,
		ExpectedAgentVersion: version,
		RoutingBucket:        bucket,
		Attachments:          attachments,
		SessionID:            session,
		Query:                query,
		Memory:               normalizeMemorySelection(memorySelection),
		MemoryFilter:         filter,
	}
	aliases := make(map[string]*client.ResolvedPrompt)
	ctx, cmd.SystemInstruction, cmd.PromptManifest, err = s.resolvePrompt(
		ctx,
		identity,
		owner,
		config.Prompt,
		promptVariables,
		aliases,
	)
	if err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, err
	}
	cmd.PricingSnapshot, err = s.pricing.Freeze(config.Model)
	if err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, err
	}
	if len(config.Skills) > 0 {
		ctx, err = s.authorizeSkillAccess(ctx, identity, owner)
		if err != nil {
			return ctx, execpkg.SubmitCommand{}, nil, nil, err
		}
		if scope, ok := access.FromContext(ctx); ok && conversation.ProjectID != scope.ProjectID {
			return ctx, execpkg.SubmitCommand{}, nil, nil, memory.ErrForbidden
		}
		cmd.Skills, err = s.resolveSkills(ctx, identity, config.Skills)
		if err != nil {
			return ctx, execpkg.SubmitCommand{}, nil, nil, err
		}
	}
	remainingSkillBudget := maxTotalRunSkills - len(cmd.Skills)
	cmd.SubAgents, err = s.freezeSubAgents(
		ctx,
		identity,
		owner,
		agentRow,
		config.SubAgents,
		subAgentPromptVariables,
		aliases,
		remainingSkillBudget,
	)
	if err != nil {
		return ctx, execpkg.SubmitCommand{}, nil, nil, err
	}
	return ctx, cmd, durable.PrepareChatSubmission(
		config,
		agentRow.ID,
		version,
		s.recaller,
	), nil, nil
}

func (s *Service) SubmitApplication(
	ctx context.Context,
	identity client.Identity,
	owner, key string,
	spec execpkg.ExecutionSpec,
	ttl time.Duration,
	memorySelection memory.Selection,
	filter memory.RecallFilter,
) (*execpkg.Run, bool, error) {
	if err := validateRecallFilter(memorySelection, filter); err != nil {
		return nil, false, err
	}
	scope, verified := access.FromContext(ctx)
	needsArtifact := hasArtifactAttachments(spec.Attachments)
	if verified && (scope.TenantID == "" || spec.Scope == nil ||
		spec.Scope.TenantID != scope.TenantID || spec.Scope.ProjectID != scope.ProjectID) {
		if needsArtifact {
			return nil, false, memory.ErrForbidden
		}
		return nil, false, agent.ErrInvalid
	}
	needsProjectCheck := needsArtifact || memorySelection == memory.SelectionRecall
	if needsProjectCheck && (!verified || spec.Scope == nil || owner == "" || spec.Scope.ActorID != owner ||
		(needsArtifact && !matchesArtifactIdentity(identity, owner, scope))) {
		return nil, false, memory.ErrForbidden
	}
	if err := execpkg.ValidateSubmittedAttachments(spec.Attachments); err != nil {
		return nil, false, err
	}
	if spec.AgentVersion < 0 || spec.Scope == nil {
		return nil, false, agent.ErrInvalid
	}
	// The server-owned gate does not participate in the caller's request hash.
	spec.DirectArtifactAttachments = false
	hash := applicationRequestHash(spec, ttl, memorySelection, filter)
	replay, replayErr := s.replay(ctx, owner, key, hash)
	if needsProjectCheck {
		var err error
		ctx, err = s.authorizeProjectRecall(ctx, owner, scope)
		if err != nil {
			return nil, false, err
		}
	}
	if replayErr != nil || replay != nil {
		return replay, false, replayErr
	}
	db := s.store.DB().WithContext(ctx)
	agentRow, err := table.GetAgent(db, owner, spec.AgentID)
	if err != nil {
		return nil, false, recordError(err)
	}
	sessionID := durable.ApplicationSessionID(owner, spec)
	session, err := table.GetSession(db, owner, sessionID)
	version, bucket := spec.AgentVersion, "direct"
	if err == nil {
		if session.TenantID != spec.Scope.TenantID || session.ProjectID != spec.Scope.ProjectID {
			return nil, false, durable.ErrNotFound
		}
		if session.AgentID != spec.AgentID ||
			(strings.TrimSpace(spec.SessionID) != "" && session.ParentSessionID == "") {
			return nil, false, durable.ErrConflict
		}
		if version > 0 && session.PinnedAgentVersion > 0 && session.PinnedAgentVersion != version {
			return nil, false, durable.ErrConflict
		}
		if version == 0 {
			version, bucket = session.PinnedAgentVersion, session.RoutingBucket
			if version <= 0 {
				version = agentRow.PublishedVersion
			}
			if bucket == "" {
				bucket = "primary"
			}
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) || strings.TrimSpace(spec.SessionID) != "" {
		return nil, false, recordError(err)
	} else if version == 0 {
		version, bucket = agentRow.RouteSession(sessionID)
	}
	if version <= 0 {
		return nil, false, durable.ErrConflict
	}
	attachments, err := s.resolveAttachments(ctx, identity, spec.Attachments)
	if err != nil {
		return nil, false, err
	}
	spec.Attachments = attachments
	spec.DirectArtifactAttachments = s.attachments.ArtifactDirectEnabled
	for attempt := 0; ; attempt++ {
		run, created, err := s.acceptApplication(ctx, identity, agentRow, execpkg.SubmitCommand{
			Owner:                owner,
			RequestKey:           key,
			RequestHash:          hash,
			TTL:                  ttl,
			MaxAttempts:          5,
			Kind:                 execpkg.SubmitApplication,
			ExecutionSpec:        spec,
			Attachments:          attachments,
			GoalID:               spec.GoalID,
			Query:                spec.Query,
			Memory:               normalizeMemorySelection(memorySelection),
			MemoryFilter:         filter,
			ExpectedAgentVersion: version,
			RoutingBucket:        bucket,
		})
		var changed *durable.RouteChangedError
		if attempt >= 2 || !errors.As(err, &changed) {
			return run, created, err
		}
		version, bucket = changed.Version, changed.Bucket
	}
}

func (s *Service) acceptApplication(
	ctx context.Context,
	identity client.Identity,
	agentRow table.Agent,
	cmd execpkg.SubmitCommand,
) (*execpkg.Run, bool, error) {
	spec, owner := cmd.ExecutionSpec, cmd.Owner
	config, err := s.publishedConfig(ctx, identity, spec.AgentID, cmd.ExpectedAgentVersion)
	if err != nil {
		return nil, false, err
	}
	if err := s.validateBrowserGate(config); err != nil {
		return nil, false, err
	}
	if err := validateSubAgentPromptVariables(config.SubAgents, spec.SubAgentPromptVariables); err != nil {
		return nil, false, err
	}
	aliases := make(map[string]*client.ResolvedPrompt)
	ctx, cmd.SystemInstruction, cmd.PromptManifest, err = s.resolvePrompt(
		ctx,
		identity,
		owner,
		config.Prompt,
		spec.PromptVariables,
		aliases,
	)
	if err != nil {
		return nil, false, err
	}
	cmd.PricingSnapshot, err = s.pricing.Freeze(config.Model)
	if err != nil {
		return nil, false, err
	}
	if len(config.Skills) > 0 {
		if spec.Scope == nil || spec.Scope.ActorID != owner {
			return nil, false, memory.ErrForbidden
		}
		ctx, err = s.authorizeSkillAccess(ctx, identity, owner)
		if err != nil {
			return nil, false, err
		}
		cmd.Skills, err = s.resolveSkills(ctx, identity, config.Skills)
		if err != nil {
			return nil, false, err
		}
	}
	remainingSkillBudget := maxTotalRunSkills - len(cmd.Skills)
	cmd.SubAgents, err = s.freezeSubAgents(
		ctx,
		identity,
		owner,
		agentRow,
		config.SubAgents,
		spec.SubAgentPromptVariables,
		aliases,
		remainingSkillBudget,
	)
	if err != nil {
		return nil, false, err
	}
	return s.store.Accept(
		ctx,
		cmd,
		durable.PrepareApplicationSubmission(config, agentRow.ID, cmd.ExpectedAgentVersion, s.recaller),
	)
}

func (s *Service) freezeSubAgents(
	ctx context.Context,
	identity client.Identity,
	owner string,
	parent table.Agent,
	subAgents []agent.SubAgentSpec,
	promptVariables map[string]map[string]any,
	aliases map[string]*client.ResolvedPrompt,
	remainingSkillBudget int,
) ([]execpkg.SubAgentSnapshot, error) {
	var snapshots []execpkg.SubAgentSnapshot
	db := s.store.DB().WithContext(ctx)
	for _, sub := range subAgents {
		row, err := table.GetAgent(db.Where("tenant_id = ?", parent.TenantID), parent.OwnerID, sub.AgentID)
		if err != nil {
			return nil, recordError(err)
		}
		if row.ID == parent.ID {
			return nil, agent.ErrInvalid
		}
		version := sub.Version
		if version == 0 {
			if row.PublishedVersion <= 0 {
				return nil, agent.ErrConflict
			}
			version = row.PublishedVersion
		}
		config, err := s.publishedConfig(ctx, identity, row.ID, version)
		if err != nil {
			return nil, err
		}
		if err = agent.ValidateAgentConfig(config); err != nil {
			return nil, agent.ErrInvalid
		}
		if err = s.validateBrowserGate(config); err != nil {
			return nil, err
		}
		prompt := config.Prompt
		if sub.Prompt != nil {
			prompt = sub.Prompt
		}
		var systemInstruction string
		var manifest *execpkg.PromptManifest
		ctx, systemInstruction, manifest, err = s.resolvePrompt(
			ctx,
			identity,
			owner,
			prompt,
			promptVariables[sub.Name],
			aliases,
		)
		if err != nil {
			return nil, err
		}
		pricing, err := s.pricing.Freeze(config.Model)
		if err != nil {
			return nil, err
		}
		var skills []execpkg.SkillSnapshot
		if len(config.Skills) > 0 {
			if len(config.Skills) > remainingSkillBudget {
				return nil, agent.ErrInvalid
			}
			ctx, err = s.authorizeSkillAccess(ctx, identity, owner)
			if err != nil {
				return nil, err
			}
			skills, err = s.resolveSkills(ctx, identity, config.Skills)
			if err != nil {
				return nil, err
			}
			remainingSkillBudget -= len(skills)
		}
		spec := execpkg.CompileRunSpec(config, row.ID, version, "", systemInstruction, manifest, nil, nil)
		snapshots = append(snapshots, execpkg.SubAgentSnapshot{
			Name:            sub.Name,
			Description:     sub.Description,
			AgentID:         spec.AgentID,
			ConfigVersion:   spec.ConfigVersion,
			PricingFrozen:   spec.PricingFrozen,
			PricingSnapshot: pricing,
			Toolsets:        spec.Toolsets,
			Browser:         spec.Browser,
			SystemPrompt:    spec.SystemPrompt,
			PromptManifest:  spec.PromptManifest,
			Model:           spec.Model,
			Tools:           spec.Tools,
			MCPServers:      spec.MCPServers,
			Skills:          skills,
			MaxTurns:        spec.MaxTurns,
		})
	}
	return snapshots, nil
}

func (s *Service) authorizeProjectRecall(
	ctx context.Context,
	owner string,
	scope access.Scope,
) (context.Context, error) {
	if scope.ProjectID == "" {
		return ctx, nil
	}
	if owner == "" || s.projectReadCheck == nil {
		return nil, memory.ErrForbidden
	}
	allowed, err := s.projectReadCheck(ctx, owner, scope)
	if err != nil {
		return nil, fmt.Errorf("%w: Forge project read check: %w", memory.ErrUnavailable, err)
	}
	if !allowed {
		return nil, memory.ErrForbidden
	}
	return access.WithProjectRead(ctx, owner, scope), nil
}

func normalizeMemorySelection(selection memory.Selection) memory.Selection {
	if selection == "" {
		return memory.SelectionOff
	}
	return selection
}

func emptyRecallFilter(filter memory.RecallFilter) bool {
	return len(filter.Terms) == 0 && len(filter.Tags) == 0 &&
		filter.MaxEntries == 0 && filter.MaxBytes == 0 && filter.IncludeProjectShared == nil &&
		filter.Mode == ""
}

func validateRecallFilter(selection memory.Selection, filter memory.RecallFilter) error {
	if !filter.ValidMode() ||
		normalizeMemorySelection(selection) == memory.SelectionOff && !emptyRecallFilter(filter) {
		return memory.ErrInvalid
	}
	return nil
}

func chatRequestHash(
	session, query string,
	selection memory.Selection,
	filter memory.RecallFilter,
	promptVariables map[string]any,
	subAgentPromptVariables map[string]map[string]any,
	attachments ...execpkg.Attachment,
) string {
	selection = normalizeMemorySelection(selection)
	var recallFilter *memory.RecallFilter
	if selection != memory.SelectionOff || !emptyRecallFilter(filter) {
		recallFilter = &filter
	} else {
		selection = ""
	}
	input, _ := json.Marshal(struct {
		Session                 string
		Query                   string
		Memory                  memory.Selection          `json:",omitempty"`
		Filter                  *memory.RecallFilter      `json:",omitempty"`
		Attachments             []execpkg.Attachment      `json:",omitempty"`
		PromptVariables         map[string]any            `json:",omitempty"`
		SubAgentPromptVariables map[string]map[string]any `json:",omitempty"`
	}{
		Session:                 session,
		Query:                   query,
		Memory:                  selection,
		Filter:                  recallFilter,
		Attachments:             attachments,
		PromptVariables:         promptVariables,
		SubAgentPromptVariables: normalizeSubAgentPromptVariables(subAgentPromptVariables),
	})
	return durable.Hash(input)
}

func applicationRequestHash(
	spec execpkg.ExecutionSpec,
	ttl time.Duration,
	selection memory.Selection,
	filter memory.RecallFilter,
) string {
	spec.SubAgentPromptVariables = normalizeSubAgentPromptVariables(spec.SubAgentPromptVariables)
	selection = normalizeMemorySelection(selection)
	if selection == memory.SelectionOff && emptyRecallFilter(filter) {
		input, _ := json.Marshal(struct {
			Spec execpkg.ExecutionSpec
			TTL  time.Duration
		}{Spec: spec, TTL: ttl})
		return durable.Hash(input)
	}
	input, _ := json.Marshal(struct {
		Spec   execpkg.ExecutionSpec
		TTL    time.Duration
		Memory memory.Selection
		Filter memory.RecallFilter
	}{Spec: spec, TTL: ttl, Memory: selection, Filter: filter})
	return durable.Hash(input)
}

// Preserve the name of an explicitly supplied empty map so unknown names are
// still rejected, while hashing nil and empty values for that name identically.
func normalizeSubAgentPromptVariables(variables map[string]map[string]any) map[string]map[string]any {
	if len(variables) == 0 {
		return nil
	}
	normalized := make(map[string]map[string]any, len(variables))
	for name, values := range variables {
		if len(values) == 0 {
			values = nil
		}
		normalized[name] = values
	}
	return normalized
}

// replay returns the accepted run for an idempotent retry without touching
// the artifact store; the authoritative in-transaction recheck still runs.
func (s *Service) replay(ctx context.Context, owner, key, hash string) (*execpkg.Run, error) {
	var row table.Run
	err := table.TenantQuery(ctx, s.store.DB()).
		Where("owner_id = ? AND request_key = ?", owner, key).
		Take(&row).
		Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if scope, scoped := access.FromContext(ctx); scoped && row.ProjectID != scope.ProjectID {
		return nil, durable.ErrConflict
	}
	if row.RequestHash != hash {
		return nil, durable.ErrConflict
	}
	if !s.browserEnabled && execpkg.Spec(row.Spec).UsesBrowser() {
		return nil, agent.ErrInvalid
	}
	return durable.RunFromRow(row), nil
}

// publishedConfig resolves the immutable version body through the local
// pointer and the artifact store.
func (s *Service) publishedConfig(
	ctx context.Context,
	identity client.Identity,
	agentID string,
	number int64,
) (agent.AgentConfig, error) {
	version, err := table.GetVersion(s.store.DB().WithContext(ctx), agentID, number)
	if err != nil {
		return agent.AgentConfig{}, recordError(err)
	}
	artifactID, err := s.collection(ctx, identity, agentID)
	if err != nil {
		return agent.AgentConfig{}, err
	}
	payload, err := s.artifact.GetPayload(ctx, identity, artifactID, version.ArtifactVersionID)
	if err != nil {
		return agent.AgentConfig{}, err
	}
	config, err := agent.DecodeStoredConfig(payload)
	if err != nil {
		return agent.AgentConfig{}, err
	}
	return config, nil
}

func (s *Service) collection(ctx context.Context, identity client.Identity, agentID string) (string, error) {
	if cached, ok := s.collections.Load(agentID); ok {
		return cached.(string), nil
	}
	id, err := s.artifact.EnsureCollection(ctx, identity, agentID)
	if err != nil {
		return "", err
	}
	cached, _ := s.collections.LoadOrStore(agentID, id)
	return cached.(string), nil
}

func recordError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return agent.ErrNotFound
	}
	return err
}

func (s *Service) CheckExecutionLease(ctx context.Context, owner, id string, epoch int64) (bool, error) {
	return s.store.CheckExecutionLease(ctx, owner, id, epoch)
}

func (s *Service) AuthorizeExecution(
	ctx context.Context,
	owner, id, workerID string,
	epoch int64,
) (*execpkg.RunAuthorization, error) {
	return s.store.AuthorizeExecution(ctx, owner, id, workerID, epoch)
}
