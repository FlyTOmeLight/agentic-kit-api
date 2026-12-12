// Package schema initializes the target table models and backfills version counters.
package schema

import (
	"context"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/sandboxcenter"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

// Init creates or completes the target models. It is safe to run repeatedly on
// the same schema; concurrent initializers are serialized by an advisory lock.
func Init(ctx context.Context, db *gorm.DB) error {
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(
			"SELECT pg_advisory_xact_lock(7412101, hashtext(coalesce(current_schema(), '')))",
		).Error; err != nil {
			return err
		}
		if err := tx.AutoMigrate(
			&table.Agent{},
			&table.AgentVersion{},
			&table.AgentRolloutAudit{},
			&table.Session{},
			&table.Run{},
			&table.Goal{},
			&table.Evaluation{},
			&table.Step{},
			&table.Event{},
			&table.Message{},
			&table.RunEnvironment{},
			&table.Usage{},
			&sandboxcenter.Sandbox{},
			&sandboxcenter.Lease{},
			&sandboxcenter.Operation{},
			&table.MemoryEntry{},
			&table.MemoryOperation{},
			&table.MemoryProposal{},
		); err != nil {
			return err
		}
		if err := tx.Exec(
			"UPDATE agent SET latest_version = published_version WHERE latest_version < published_version",
		).Error; err != nil {
			return err
		}
		for _, index := range []string{
			table.MemoryEntrySubjectUnique, table.MemoryEntryProjectActive, table.MemoryOperationEntryRevision,
			table.MemoryOperationProposalIndex, table.MemoryProposalIndexes, table.MemoryEntrySearchVectorGIN,
			table.RunBlockedIndex, sandboxcenter.SandboxSaveBlockedIndex, table.MemoryOperationPendingIndex,
		} {
			if err := tx.Exec(index).Error; err != nil {
				return err
			}
		}
		return nil
	})
}
