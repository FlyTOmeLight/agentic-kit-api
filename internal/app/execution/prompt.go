package execution

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/FlyTOmeLight/prompt-studio/pkg/promptspec"
	lru "github.com/hashicorp/golang-lru/v2"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	execpkg "github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

const maxCachedPromptVersions = 1024

type promptCacheKey struct {
	TenantID, ProjectID, VersionURI string
}

// promptCache stores only immutable prompt versions in a bounded thread-safe LRU.
// Aliases are resolved on every new submission so an alias switch takes effect immediately.
type promptCache struct {
	once  sync.Once
	cache *lru.Cache[promptCacheKey, *client.ResolvedPrompt]
}

func (c *promptCache) init() {
	c.once.Do(func() {
		c.cache, _ = lru.New[promptCacheKey, *client.ResolvedPrompt](maxCachedPromptVersions)
	})
}

func (c *promptCache) get(key promptCacheKey) *client.ResolvedPrompt {
	c.init()
	if value, ok := c.cache.Get(key); ok {
		return value
	}
	return nil
}

func (c *promptCache) put(key promptCacheKey, prompt *client.ResolvedPrompt) {
	c.init()
	c.cache.Add(key, prompt)
}

func (s *Service) resolvePrompt(
	ctx context.Context,
	identity client.Identity,
	owner string,
	prompt *agent.PromptSpec,
	variables map[string]any,
	aliases map[string]*client.ResolvedPrompt,
) (context.Context, string, *execpkg.PromptManifest, error) {
	if err := agent.ValidatePromptSpec(prompt); err != nil {
		return ctx, "", nil, agent.ErrInvalid
	}
	if prompt.ArtifactURI == "" {
		if len(variables) > 0 {
			return ctx, "", nil, fmt.Errorf("%w: inline prompts do not accept variables", agent.ErrInvalid)
		}
		return ctx, prompt.Inline, nil, nil
	}
	ref, err := client.PromptURIInScope(identity, prompt.ArtifactURI)
	if err != nil {
		return ctx, "", nil, err
	}
	scope, verified := access.FromContext(ctx)
	if !verified || owner == "" || !matchesArtifactIdentity(identity, owner, scope) {
		return ctx, "", nil, memory.ErrForbidden
	}
	switch {
	case ref.ProjectID == "" && !access.HasTenantRead(ctx, owner, ref.TenantID):
		if s.tenantReadCheck == nil {
			return ctx, "", nil, memory.ErrForbidden
		}
		allowed, err := s.tenantReadCheck(ctx, owner, ref.TenantID)
		if err != nil {
			return ctx, "", nil, fmt.Errorf("%w: Forge tenant read check: %w", memory.ErrUnavailable, err)
		}
		if !allowed {
			return ctx, "", nil, memory.ErrForbidden
		}
		ctx = access.WithTenantRead(ctx, owner, ref.TenantID)
	case ref.ProjectID != "" && !access.HasProjectRead(ctx, owner, scope):
		ctx, err = s.authorizeProjectRecall(ctx, owner, scope)
		if err != nil {
			return ctx, "", nil, err
		}
	}
	key := promptCacheKey{TenantID: ref.TenantID, ProjectID: ref.ProjectID, VersionURI: prompt.ArtifactURI}
	resolved := aliases[prompt.ArtifactURI]
	if ref.VersionID != "" {
		resolved = s.prompts.get(key)
	}
	if resolved == nil {
		if s.artifact == nil {
			return ctx, "", nil, agent.ErrUnavailable
		}
		resolved, err = s.artifact.ResolvePrompt(ctx, identity, prompt.ArtifactURI)
		if err != nil {
			if errors.Is(err, agent.ErrNotFound) {
				return ctx, "", nil, fmt.Errorf(
					"%w: prompt version is missing or unreadable",
					agent.ErrInvalid,
				)
			}
			return ctx, "", nil, err
		}
		if ref.VersionID != "" {
			s.prompts.put(key, resolved)
		} else {
			aliases[prompt.ArtifactURI] = resolved
		}
	}
	rendered, manifest, err := promptspec.RenderText(resolved.Payload, prompt.Defaults, variables)
	if err != nil {
		return ctx, "", nil, fmt.Errorf("%w: %w", agent.ErrInvalid, err)
	}
	return ctx, rendered, &execpkg.PromptManifest{
		ArtifactID: resolved.ArtifactID, VersionURI: resolved.VersionURI, Version: resolved.Version,
		SnippetURIs: manifest.SnippetURIs, VariablesDigest: manifest.VariablesDigest,
	}, nil
}

func validateSubAgentPromptVariables(subAgents []agent.SubAgentSpec, variables map[string]map[string]any) error {
	names := make(map[string]bool, len(subAgents))
	for _, sub := range subAgents {
		names[sub.Name] = true
	}
	for name := range variables {
		if !names[name] {
			return fmt.Errorf("%w: unknown sub-agent name in subAgentPromptVariables", agent.ErrInvalid)
		}
	}
	return nil
}
