package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func (s *service) UpdateAgentRollout(
	ctx context.Context,
	identity client.Identity,
	owner string,
	req sdk.UpdateAgentRolloutRequest,
) (*sdk.AgentRolloutResponse, error) {
	if req.CanaryWeight < 0 || req.CanaryWeight > 100 ||
		req.ForceMigrateActiveSessions &&
			(req.CanaryWeight != 0 || req.PromoteCanary || req.CreateCanaryFromPublished) ||
		req.CreateCanaryFromPublished && req.CanaryVersion != nil ||
		!req.CreateCanaryFromPublished && (req.PromptOverride != nil || len(req.SubAgentPromptOverrides) > 0) {
		return nil, agent.ErrInvalid
	}
	db := s.db.WithContext(ctx)
	source, err := table.GetAgent(db, owner, req.ID)
	if err != nil {
		return nil, recordError(err)
	}
	if scope, ok := access.FromContext(ctx); ok && scope.ProjectID != source.ProjectID {
		return nil, agent.ErrNotFound
	}
	if source.PublishedVersion <= 0 || source.RolloutRevision != req.ExpectedRolloutRevision {
		return nil, agent.ErrConflict
	}
	if req.ForceMigrateActiveSessions && (source.CanaryVersion == nil ||
		req.CanaryVersion != nil && *req.CanaryVersion != *source.CanaryVersion) {
		return nil, agent.ErrInvalid
	}
	candidate := source.CanaryVersion
	if req.CanaryVersion != nil {
		candidate = req.CanaryVersion
	}
	activate := req.CanaryWeight > 0 || req.PromoteCanary
	if !req.CreateCanaryFromPublished {
		if candidate == nil && activate ||
			candidate != nil && (*candidate <= 0 || *candidate == source.PublishedVersion) {
			return nil, agent.ErrInvalid
		}
	}
	if req.CanaryVersion != nil {
		if _, err := table.GetVersion(db, source.ID, *candidate); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, agent.ErrInvalid
			}
			return nil, err
		}
	}

	// All remote reads and writes precede the lock. A losing CAS leaves only
	// unreferenced, content-keyed artifacts, never a partially installed pair.
	var versions []table.AgentVersion
	primary := source.PublishedVersion
	// A stored candidate may predate alias freezing. Recheck both versions
	// when enabling traffic or promoting, even for a weight-only request.
	if !req.ForceMigrateActiveSessions && (req.CreateCanaryFromPublished || req.CanaryVersion != nil || activate) {
		if !req.CreateCanaryFromPublished {
			req.CanaryVersion = candidate
		}
		versions, primary, candidate, err = s.prepareRollout(ctx, identity, source, req)
		if err != nil {
			return nil, err
		}
	}
	var out sdk.AgentRolloutResponse
	err = db.Transaction(func(tx *gorm.DB) error {
		row, err := table.LockAgent(tx, owner, req.ID)
		if err != nil {
			return recordError(err)
		}
		if row.RolloutRevision != source.RolloutRevision || row.PublishedVersion != source.PublishedVersion ||
			row.LatestVersion != source.LatestVersion ||
			row.ProjectID != source.ProjectID {
			return agent.ErrConflict
		}
		latest := max(row.LatestVersion, row.PublishedVersion)
		for i := range versions {
			if err = table.InsertVersion(tx, &versions[i]); err != nil {
				return recordError(err)
			}
			latest = versions[i].Number
		}
		weight := req.CanaryWeight
		if req.PromoteCanary {
			primary = *candidate
			candidate = nil
			weight = 0
		}
		changes := map[string]any{
			"published_version": primary,
			"latest_version":    latest,
			"canary_version":    candidate,
			"canary_weight":     weight,
			"rollout_revision":  row.RolloutRevision + 1,
		}
		// A rollout version no longer represents the last published draft.
		if primary != row.PublishedVersion {
			changes["published_revision"] = 0
		}
		if err = tx.Model(&row).Clauses(clause.Returning{}).Updates(changes).Error; err != nil {
			return err
		}
		if req.ForceMigrateActiveSessions {
			out.MigratedSessions, err = migrateCanarySessions(tx, row, *source.CanaryVersion)
			if err != nil {
				return err
			}
			audit := table.AgentRolloutAudit{
				TenantID: row.TenantID, ProjectID: row.ProjectID, AgentID: row.ID, ActorID: owner,
				RolloutRevision: row.RolloutRevision, FromCanaryVersion: *source.CanaryVersion,
				ToPublishedVersion: row.PublishedVersion, MigratedSessions: out.MigratedSessions,
			}
			if err := tx.Create(&audit).Error; err != nil {
				return err
			}
		}
		out.Agent = *agentFromRow(row)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

func rolloutOverride(override, source *agent.PromptSpec) *agent.PromptSpec {
	next := *override
	if next.ArtifactURI != "" && next.Defaults == nil && source != nil && len(source.Defaults) > 0 {
		next.Defaults = maps.Clone(source.Defaults)
	}
	return &next
}

func (s *service) prepareRollout(
	ctx context.Context,
	identity client.Identity,
	row table.Agent,
	req sdk.UpdateAgentRolloutRequest,
) ([]table.AgentVersion, int64, *int64, error) {
	primary, err := s.AgentVersion(ctx, identity, row.OwnerID, row.ID, row.PublishedVersion)
	if err != nil {
		return nil, 0, nil, err
	}
	candidate := primary.Config
	candidate.SubAgents = slices.Clone(candidate.SubAgents)
	if req.CanaryVersion != nil {
		existing, err := s.AgentVersion(ctx, identity, row.OwnerID, row.ID, *req.CanaryVersion)
		if err != nil {
			return nil, 0, nil, err
		}
		candidate = existing.Config
	}
	if req.PromptOverride != nil {
		candidate.Prompt = rolloutOverride(req.PromptOverride, primary.Config.Prompt)
	}
	resolved := newRolloutPrompts()
	matched := 0
	for i, sub := range candidate.SubAgents {
		override, ok := req.SubAgentPromptOverrides[sub.Name]
		if !ok {
			continue
		}
		if override == nil {
			return nil, 0, nil, agent.ErrInvalid
		}
		source := sub.Prompt
		if source == nil && override.ArtifactURI != "" && override.Defaults == nil {
			source, err = s.childPrompt(ctx, identity, row, sub, resolved)
			if err != nil {
				return nil, 0, nil, recordError(err)
			}
			if source == nil {
				return nil, 0, nil, agent.ErrConflict
			}
		}
		candidate.SubAgents[i].Prompt = rolloutOverride(override, source)
		matched++
	}
	if matched != len(req.SubAgentPromptOverrides) {
		return nil, 0, nil, agent.ErrInvalid
	}
	primaryChanged, err := s.lockRolloutPrompts(ctx, identity, row, &primary.Config, resolved)
	if err != nil {
		return nil, 0, nil, err
	}
	candidateChanged, err := s.lockRolloutPrompts(ctx, identity, row, &candidate, resolved)
	if err != nil {
		return nil, 0, nil, err
	}

	var versions []table.AgentVersion
	publish := func(config agent.AgentConfig) (int64, error) {
		payload, err := json.Marshal(config)
		if err != nil || len(payload) > maxPayloadBytes {
			return 0, agent.ErrInvalid
		}
		collection, err := s.collection(ctx, identity, row.ID)
		if err != nil {
			return 0, err
		}
		key := durable.Hash(
			[]byte(fmt.Sprintf("%s:rollout:%d:%s", row.ID, row.RolloutRevision, durable.Hash(payload))),
		)
		ref, err := s.artifact.PublishVersion(ctx, identity, collection, key, payload)
		if err != nil {
			return 0, err
		}
		number := max(row.LatestVersion, row.PublishedVersion) + int64(len(versions)) + 1
		versions = append(
			versions,
			table.AgentVersion{
				AgentID:            row.ID,
				Number:             number,
				ArtifactVersionID:  ref.ID,
				ArtifactVersionURI: ref.URI,
			},
		)
		return number, nil
	}
	number := req.CanaryVersion
	if req.CreateCanaryFromPublished || candidateChanged {
		n, err := publish(candidate)
		if err != nil {
			return nil, 0, nil, err
		}
		number = &n
	}
	if primaryChanged {
		primary.Number, err = publish(primary.Config)
		if err != nil {
			return nil, 0, nil, err
		}
	}
	return versions, primary.Number, number, nil
}

func (s *service) lockRolloutPrompts(
	ctx context.Context,
	identity client.Identity,
	row table.Agent,
	config *agent.AgentConfig,
	resolved *rolloutPrompts,
) (bool, error) {
	if err := s.validateConfig(*config); err != nil {
		return false, err
	}
	if err := validateSubAgentReferences(row.ID, *config); err != nil {
		return false, err
	}
	if err := s.preflightAgentPrompts(ctx, identity, row, *config, resolved); err != nil {
		return false, err
	}
	changed := false
	lock := func(p *agent.PromptSpec) *agent.PromptSpec {
		if p == nil || p.ArtifactURI == "" || resolved.versions[p.ArtifactURI].VersionURI == p.ArtifactURI {
			return p
		}
		fixed := *p
		fixed.ArtifactURI = resolved.versions[p.ArtifactURI].VersionURI
		changed = true
		return &fixed
	}
	config.Prompt = lock(config.Prompt)
	for i, sub := range config.SubAgents {
		config.SubAgents[i].Prompt = lock(sub.Prompt)
	}
	return changed, s.validateConfig(*config)
}

func migrateCanarySessions(tx *gorm.DB, row table.Agent, old int64) (int64, error) {
	// Lock before checking active runs so a concurrent submit that just
	// committed is visible to the UPDATE under READ COMMITTED.
	sessions := func() *gorm.DB {
		return tx.Model(&table.Session{}).Where(
			"tenant_id = ? AND project_id = ? AND owner_id = ? AND agent_id = ? AND pinned_agent_version = ? AND routing_bucket = 'canary'",
			row.TenantID, row.ProjectID, row.OwnerID, row.ID, old)
	}
	// Count on the server to avoid buffering IDs or exceeding the PostgreSQL parameter limit.
	locked := sessions().Select("id").Order("id").Clauses(clause.Locking{Strength: "UPDATE"})
	var count int64
	if err := tx.Table("(?) AS locked", locked).Count(&count).Error; err != nil || count == 0 {
		return 0, err
	}
	result := sessions().
		Where(`NOT EXISTS (SELECT 1 FROM durable_run r WHERE r.session_id = agent_session.id
 AND r.status NOT IN ('Completed','Failed','Canceled'))`).
		Where(`NOT EXISTS (SELECT 1 FROM durable_goal g WHERE g.session_id = agent_session.id AND g.status IN ('Active','Paused','Blocked'))`).
		Updates(map[string]any{"pinned_agent_version": row.PublishedVersion, "routing_bucket": "primary"})
	return result.RowsAffected, result.Error
}
