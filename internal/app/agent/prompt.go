package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/FlyTOmeLight/prompt-studio/pkg/promptspec"
	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

func artifactPrompts(config agent.AgentConfig) []*agent.PromptSpec {
	var prompts []*agent.PromptSpec
	if config.Prompt != nil && config.Prompt.ArtifactURI != "" {
		prompts = append(prompts, config.Prompt)
	}
	for _, sub := range config.SubAgents {
		if sub.Prompt != nil && sub.Prompt.ArtifactURI != "" {
			prompts = append(prompts, sub.Prompt)
		}
	}
	return prompts
}

func (s *service) preflightDraftPrompts(ctx context.Context, row table.Agent) error {
	identity := client.Identity{TenantID: row.TenantID, ProjectID: &row.ProjectID, PropagatedUserID: row.OwnerID}
	return s.preflightPrompts(
		ctx,
		identity,
		row,
		artifactPrompts(row.Draft),
		map[string]*client.ResolvedPrompt{},
		false,
	)
}

type childPromptKey struct {
	id      string
	version int64
}

// Keep floating child versions and aliases consistent across both sides of a rollout.
type rolloutPrompts struct {
	children map[childPromptKey]*agent.PromptSpec
	versions map[string]*client.ResolvedPrompt
}

func newRolloutPrompts() *rolloutPrompts {
	return &rolloutPrompts{
		children: make(map[childPromptKey]*agent.PromptSpec),
		versions: make(map[string]*client.ResolvedPrompt),
	}
}

func (s *service) childPrompt(
	ctx context.Context,
	identity client.Identity,
	row table.Agent,
	sub agent.SubAgentSpec,
	resolved *rolloutPrompts,
) (*agent.PromptSpec, error) {
	key := childPromptKey{id: sub.AgentID, version: sub.Version}
	if resolved != nil && resolved.children[key] != nil {
		return resolved.children[key], nil
	}
	child, err := table.GetAgent(
		s.db.WithContext(ctx).Where("tenant_id = ?", row.TenantID),
		row.OwnerID,
		sub.AgentID,
	)
	if err != nil {
		return nil, err
	}
	version := sub.Version
	if version == 0 {
		version = child.PublishedVersion
		if version <= 0 {
			return nil, nil
		}
	}
	v, err := s.AgentVersion(ctx, identity, row.OwnerID, child.ID, version)
	if err != nil {
		return nil, err
	}
	if err := agent.ValidatePromptSpec(v.Config.Prompt); err != nil {
		return nil, agent.ErrInvalid
	}
	if resolved != nil {
		resolved.children[key] = v.Config.Prompt
	}
	return v.Config.Prompt, nil
}

func (s *service) preflightAgentPrompts(
	ctx context.Context,
	identity client.Identity,
	row table.Agent,
	config agent.AgentConfig,
	resolved *rolloutPrompts,
) error {
	prompts := artifactPrompts(config)
	for i, sub := range config.SubAgents {
		if sub.Prompt != nil {
			continue
		}
		prompt, err := s.childPrompt(ctx, identity, row, sub, resolved)
		// Forward references may be saved and published before the child exists.
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return recordError(err)
		}
		if prompt != nil && prompt.ArtifactURI != "" {
			prompts = append(prompts, prompt)
			if resolved != nil && strings.Contains(prompt.ArtifactURI, "/aliases/") {
				config.SubAgents[i].Prompt = prompt
			}
		}
	}
	var versions map[string]*client.ResolvedPrompt
	if resolved != nil {
		versions = resolved.versions
	} else {
		versions = make(map[string]*client.ResolvedPrompt, len(prompts))
	}
	if err := s.preflightPrompts(ctx, identity, row, prompts, versions, resolved != nil); err != nil {
		return err
	}
	// A URI can be shared by different mounts with different defaults.
	for _, p := range prompts {
		if len(p.Defaults) == 0 {
			continue
		}
		if err := validatePromptDefaults(
			versions[p.ArtifactURI].Payload.VariablesSchema,
			p.Defaults,
		); err != nil {
			return err
		}
	}
	return nil
}

func (s *service) preflightPrompts(
	ctx context.Context,
	identity client.Identity,
	row table.Agent,
	prompts []*agent.PromptSpec,
	versions map[string]*client.ResolvedPrompt,
	lock bool,
) error {
	if len(prompts) == 0 {
		return nil
	}
	owner, tenantID, projectID := row.OwnerID, row.TenantID, row.ProjectID
	scope := access.Scope{TenantID: tenantID, ProjectID: projectID}
	verified, ok := access.FromContext(ctx)
	if !ok || verified.TenantID != tenantID || tenantID != identity.TenantID ||
		owner == "" || owner != identity.PropagatedUserID {
		return agent.ErrInvalid
	}
	var requiresTenantRead, requiresProjectRead bool
	for _, p := range prompts {
		uri := p.ArtifactURI
		ref, err := client.PromptURIInScope(identity, uri)
		if err != nil {
			return err
		}
		if ref.ProjectID == "" {
			requiresTenantRead = true
		} else {
			if scope != verified || ref.ProjectID != projectID {
				return agent.ErrInvalid
			}
			requiresProjectRead = true
		}
	}
	if requiresTenantRead && !access.HasTenantRead(ctx, owner, tenantID) {
		if s.tenantRead == nil {
			return memory.ErrForbidden
		}
		allowed, err := s.tenantRead(ctx, owner, tenantID)
		if err != nil {
			return fmt.Errorf("%w: Forge tenant read check: %w", agent.ErrUnavailable, err)
		}
		if !allowed {
			return memory.ErrForbidden
		}
		ctx = access.WithTenantRead(ctx, owner, tenantID)
	}
	if requiresProjectRead && !access.HasProjectRead(ctx, owner, scope) {
		if s.projectRead == nil {
			return memory.ErrForbidden
		}
		allowed, err := s.projectRead(ctx, owner, scope)
		if err != nil {
			return fmt.Errorf("%w: Forge project read check: %w", agent.ErrUnavailable, err)
		}
		if !allowed {
			return memory.ErrForbidden
		}
	}
	for _, p := range prompts {
		uri := p.ArtifactURI
		if versions[uri] != nil {
			continue
		}
		prompt, err := s.artifact.ResolvePrompt(ctx, identity, uri)
		if err != nil {
			if errors.Is(err, agent.ErrNotFound) {
				return fmt.Errorf("%w: prompt version is missing or unreadable", agent.ErrInvalid)
			}
			return err
		}
		if prompt == nil {
			return agent.ErrInvalid
		}
		if lock {
			fixed, err := client.PromptURIInScope(identity, prompt.VersionURI)
			ref, _ := client.PromptURIInScope(identity, uri)
			if err != nil || fixed.VersionID == "" || fixed.ArtifactID != ref.ArtifactID ||
				fixed.ProjectID != ref.ProjectID ||
				ref.VersionID != "" && ref.VersionID != fixed.VersionID {
				return agent.ErrInvalid
			}
		}
		versions[uri] = prompt
	}
	return nil
}

// Required values may still be supplied by the caller at submission time.
func validatePromptDefaults(schema, defaults map[string]any) error {
	relaxed := maps.Clone(schema)
	delete(relaxed, "required")
	if _, err := promptspec.MergeVariables(relaxed, defaults, nil); err != nil {
		return fmt.Errorf("%w: incompatible prompt defaults: %w", agent.ErrInvalid, err)
	}
	return nil
}
