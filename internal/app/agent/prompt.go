package agent

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

func promptURIs(config agent.AgentConfig) []string {
	var uris []string
	if config.Prompt != nil && config.Prompt.ArtifactURI != "" {
		uris = append(uris, config.Prompt.ArtifactURI)
	}
	for _, sub := range config.SubAgents {
		if sub.Prompt != nil && sub.Prompt.ArtifactURI != "" {
			uris = append(uris, sub.Prompt.ArtifactURI)
		}
	}
	return uris
}

func (s *service) preflightDraftPrompts(ctx context.Context, row table.Agent) error {
	identity := client.Identity{TenantID: row.TenantID, ProjectID: &row.ProjectID, PropagatedUserID: row.OwnerID}
	return s.preflightPrompts(ctx, identity, row.OwnerID, row.TenantID, row.ProjectID, promptURIs(row.Draft))
}

func (s *service) preflightAgentPrompts(ctx context.Context, identity client.Identity, row table.Agent) error {
	uris := promptURIs(row.Draft)
	for _, sub := range row.Draft.SubAgents {
		if sub.Prompt != nil {
			continue
		}
		child, err := table.GetAgent(
			s.db.WithContext(ctx).Where("tenant_id = ?", row.TenantID),
			row.OwnerID,
			sub.AgentID,
		)
		// Forward references may be saved and published before the child exists.
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return recordError(err)
		}
		version := sub.Version
		if version == 0 {
			version = child.PublishedVersion
		}
		if version == 0 {
			continue
		}
		resolved, err := s.AgentVersion(ctx, identity, row.OwnerID, child.ID, version)
		if err != nil {
			return err
		}
		if err := agent.ValidatePromptSpec(resolved.Config.Prompt); err != nil {
			return agent.ErrInvalid
		}
		if resolved.Config.Prompt.ArtifactURI != "" {
			uris = append(uris, resolved.Config.Prompt.ArtifactURI)
		}
	}
	return s.preflightPrompts(ctx, identity, row.OwnerID, row.TenantID, row.ProjectID, uris)
}

func (s *service) preflightPrompts(
	ctx context.Context, identity client.Identity, owner, tenantID, projectID string, uris []string,
) error {
	if len(uris) == 0 {
		return nil
	}
	scope := access.Scope{TenantID: tenantID, ProjectID: projectID}
	verified, ok := access.FromContext(ctx)
	if !ok || verified.TenantID != tenantID || tenantID != identity.TenantID ||
		owner == "" || owner != identity.PropagatedUserID {
		return agent.ErrInvalid
	}
	var requiresTenantRead, requiresProjectRead bool
	for _, uri := range uris {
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
	seen := make(map[string]bool, len(uris))
	for _, uri := range uris {
		if seen[uri] {
			continue
		}
		seen[uri] = true
		if _, err := s.artifact.ResolvePrompt(ctx, identity, uri); err != nil {
			if errors.Is(err, agent.ErrNotFound) {
				return fmt.Errorf("%w: prompt version is missing or unreadable", agent.ErrInvalid)
			}
			return err
		}
	}
	return nil
}
