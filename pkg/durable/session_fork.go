package durable

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
)

const maxForkMessages = 5000

// ForkSession creates an independent branch session copied from sourceSessionID
// up to opts.ThroughSeq (or the latest cleanly completed turn when nil) inside
// a single PostgreSQL transaction.
func (s *Store) ForkSession(
	ctx context.Context,
	owner, sourceSessionID string,
	opts ForkSessionOptions,
) (*Session, error) {
	if owner == "" || sourceSessionID == "" {
		return nil, ErrInvalid
	}
	title := strings.TrimSpace(opts.Title)
	if len(title) > 200 {
		return nil, ErrInvalid
	}
	if opts.ThroughSeq != nil && *opts.ThroughSeq < 0 {
		return nil, ErrInvalid
	}

	var forked *Session
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Match forced rollback's agent -> session lock order. Otherwise the
		// fork insert acquires its FK key-share lock while holding the session.
		sourceQuery := func() *gorm.DB {
			q := table.TenantQuery(ctx, tx).Where("owner_id = ? AND id = ?", owner, sourceSessionID)
			if scope, ok := access.FromContext(ctx); ok {
				q = q.Where("project_id = ?", scope.ProjectID)
			}
			return q
		}
		var binding table.Session
		if err := sourceQuery().Select("agent_id").Take(&binding).Error; err != nil {
			return recordError(err)
		}
		if err := tx.Select("id").Where("id = ?", binding.AgentID).
			Clauses(clause.Locking{Strength: "KEY SHARE"}).Take(&table.Agent{}).Error; err != nil {
			return recordError(err)
		}
		var source table.Session
		if err := sourceQuery().Clauses(clause.Locking{Strength: "UPDATE"}).Take(&source).Error; err != nil {
			return recordError(err)
		}
		if source.AgentID != binding.AgentID {
			return ErrConflict
		}

		// Sub-agent runs own internal child sessions that cannot be forked.
		var childRunCount int64
		if err := tx.Model(&table.Run{}).
			Where("session_id = ? AND parent_run_id <> ''", source.ID).
			Count(&childRunCount).Error; err != nil {
			return err
		}
		if childRunCount > 0 {
			return ErrConflict
		}

		cutoff, err := resolveForkCutoff(tx, source, opts.ThroughSeq)
		if err != nil {
			return err
		}

		var compactedSummary string
		var compactedThroughSeq int64
		var restoreSandboxID, restoreProfileID string
		if cutoff > 0 {
			var copiedCount int64
			if err := tx.Model(&table.Message{}).
				Where("session_id = ? AND seq <= ?", source.ID, cutoff).
				Count(&copiedCount).Error; err != nil {
				return err
			}
			if copiedCount > maxForkMessages {
				return ErrInvalid
			}
			compactedSummary, compactedThroughSeq, err = deriveForkCompaction(tx, source.ID, cutoff)
			if err != nil {
				return err
			}
			restoreSandboxID, restoreProfileID, err = resolveForkCheckpoint(tx, source.ID, cutoff)
			if err != nil {
				return err
			}
		}

		var updatedSource table.Session
		res := tx.Model(&updatedSource).
			Where("id = ? AND owner_id = ?", source.ID, owner).
			Clauses(clause.Returning{Columns: []clause.Column{{Name: "fork_count"}}}).
			Update("fork_count", gorm.Expr("fork_count + 1"))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrNotFound
		}

		if title == "" {
			title = formatForkTitle(source.Title, updatedSource.ForkCount)
		}

		forkRow := table.Session{
			PinnedAgentVersion:   source.PinnedAgentVersion,
			RoutingBucket:        primaryIfEmpty(source.RoutingBucket),
			ID:                   NewID(),
			TenantID:             source.TenantID,
			ProjectID:            source.ProjectID,
			OwnerID:              source.OwnerID,
			AgentID:              source.AgentID,
			Title:                title,
			MessageSeq:           cutoff,
			CompactedSummary:     compactedSummary,
			CompactedThroughSeq:  compactedThroughSeq,
			ParentSessionID:      source.ID,
			ForkedThroughSeq:     cutoff,
			RestoreFromSandboxID: restoreSandboxID,
			RestoreFromProfileID: restoreProfileID,
		}
		if err := tx.Create(&forkRow).Error; err != nil {
			return err
		}
		if cutoff > 0 {
			if err := tx.Exec(
				`INSERT INTO agent_message (session_id, seq, run_id, kind, message, created_at)
				 SELECT ?, seq, run_id, kind, message, created_at
				 FROM agent_message
				 WHERE session_id = ? AND seq <= ?
				 ORDER BY seq`,
				forkRow.ID, source.ID, cutoff,
			).Error; err != nil {
				return err
			}
		}
		forked = sessionFromRow(forkRow)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return forked, nil
}

func resolveForkCutoff(tx *gorm.DB, source table.Session, requested *int64) (int64, error) {
	if requested != nil {
		cutoff := *requested
		if cutoff > source.MessageSeq {
			return 0, ErrNotFound
		}
		if cutoff == 0 {
			return 0, nil
		}
		if err := validateForkCutoff(tx, source.ID, cutoff); err != nil {
			return 0, err
		}
		return cutoff, nil
	}

	if source.MessageSeq == 0 {
		var unfinished int64
		if err := tx.Model(&table.Run{}).
			Where("session_id = ? AND status NOT IN ?", source.ID, []Status{Completed, Failed, Canceled}).
			Count(&unfinished).Error; err != nil {
			return 0, err
		}
		if unfinished > 0 {
			return 0, ErrConflict
		}
		return 0, nil
	}

	var candidates []int64
	if err := tx.Raw(
		`WITH run_bounds AS (
			SELECT m.run_id,
			       MIN(m.seq) AS min_seq,
			       MAX(m.seq) AS max_seq,
			       r.status
			FROM agent_message AS m
			JOIN durable_run AS r ON r.id = m.run_id
			WHERE m.session_id = ?
			GROUP BY m.run_id, r.status
		)
		SELECT m.seq
		FROM agent_message AS m
		JOIN durable_run AS r ON r.id = m.run_id
		WHERE m.session_id = ?
		  AND m.kind = 'Final'
		  AND r.status = ?
		  AND NOT EXISTS (
			SELECT 1
			FROM run_bounds AS rb
			WHERE rb.min_seq <= m.seq
			  AND (rb.max_seq > m.seq OR rb.status NOT IN ?)
		  )
		ORDER BY m.seq DESC
		LIMIT 1`,
		source.ID, source.ID, Completed, []Status{Completed, Failed, Canceled},
	).Scan(&candidates).Error; err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return 0, ErrConflict
	}
	return candidates[0], nil
}

// validateForkCutoff verifies that cutoff lands cleanly on the Final message of
// a Completed run, and that EVERY run with messages at seq <= cutoff is already
// terminal (Completed/Failed/Canceled) with no messages after cutoff (guarding
// against interleaved messages from an unblocked Blocked run).
func validateForkCutoff(tx *gorm.DB, sessionID string, cutoff int64) error {
	var msg table.Message
	if err := tx.Select("seq", "run_id", "kind").
		Where("session_id = ? AND seq = ?", sessionID, cutoff).
		Take(&msg).Error; err != nil {
		return recordError(err)
	}
	if msg.Kind != "Final" {
		return ErrConflict
	}
	var cutoffRun table.Run
	if err := tx.Select("status").Where("id = ?", msg.RunID).Take(&cutoffRun).Error; err != nil {
		return recordError(err)
	}
	if cutoffRun.Status != Completed {
		return ErrConflict
	}

	var splitRuns int64
	if err := tx.Raw(
		`SELECT COUNT(*)
		 FROM (
			SELECT DISTINCT run_id FROM agent_message WHERE session_id = ? AND seq <= ?
		 ) AS before_runs
		 WHERE EXISTS (
			SELECT 1 FROM agent_message AS after_msg
			WHERE after_msg.session_id = ? AND after_msg.run_id = before_runs.run_id AND after_msg.seq > ?
		 )`,
		sessionID, cutoff, sessionID, cutoff,
	).Scan(&splitRuns).Error; err != nil {
		return err
	}
	if splitRuns > 0 {
		return ErrConflict
	}

	var nonTerminal int64
	if err := tx.Raw(
		`SELECT COUNT(*)
		 FROM (
			SELECT DISTINCT run_id FROM agent_message WHERE session_id = ? AND seq <= ?
		 ) AS before_runs
		 JOIN durable_run AS r ON r.id = before_runs.run_id
		 WHERE r.status NOT IN ?`,
		sessionID, cutoff, []Status{Completed, Failed, Canceled},
	).Scan(&nonTerminal).Error; err != nil {
		return err
	}
	if nonTerminal > 0 {
		return ErrConflict
	}
	return nil
}

// deriveForkCompaction selects the latest valid compaction watermark produced
// strictly by copied Completed runs within [1..cutoff].
func deriveForkCompaction(tx *gorm.DB, sessionID string, cutoff int64) (string, int64, error) {
	var row struct {
		CompactedSummary string
		FirstKeptSeq     int64
	}
	err := tx.Raw(
		`SELECT r.compacted_summary, r.first_kept_seq
		 FROM durable_run AS r
		 WHERE r.id IN (
			SELECT DISTINCT run_id FROM agent_message WHERE session_id = ? AND seq <= ?
		 )
		   AND r.status = ?
		   AND r.compacted_summary <> ''
		   AND r.first_kept_seq > 0
		   AND r.first_kept_seq - 1 <= ?
		 ORDER BY r.first_kept_seq DESC, r.id DESC
		 LIMIT 1`,
		sessionID, cutoff, Completed, cutoff,
	).Scan(&row).Error
	if err != nil {
		return "", 0, err
	}
	if row.CompactedSummary == "" || row.FirstKeptSeq <= 0 {
		return "", 0, nil
	}
	return row.CompactedSummary, row.FirstKeptSeq - 1, nil
}

// resolveForkCheckpoint inspects the latest sandbox-backed Completed run up to
// cutoff. A live workspace or a generation overwritten by reuse cannot serve
// as a historical checkpoint.
func resolveForkCheckpoint(tx *gorm.DB, sessionID string, cutoff int64) (string, string, error) {
	var candidate struct {
		ID               string
		Epoch            int64
		FSProvider       string
		FSProfile        string
		PersistWorkspace bool
	}
	err := tx.Raw(
		`SELECT r.id, r.epoch,
			COALESCE(r.spec->'filesystem'->>'provider', '') AS fs_provider,
			COALESCE(r.spec->'filesystem'->>'profileId', '') AS fs_profile,
			(COALESCE(r.spec->'filesystem'->'persistWorkspace' = 'true'::jsonb, false)
			 OR COALESCE(r.spec->'filesystem'->>'restoreFromSandboxId', '') <> ''
			 OR r.goal_id <> '') AS persist_workspace
		 FROM durable_run AS r
		 JOIN (
			SELECT run_id, MAX(seq) AS max_seq
			FROM agent_message
			WHERE session_id = ? AND seq <= ?
			GROUP BY run_id
		 ) AS m ON m.run_id = r.id
		 WHERE r.status = ?
		   AND EXISTS (
			SELECT 1 FROM durable_run_environment AS e
			WHERE e.run_id = r.id AND e.run_epoch = r.epoch
		   )
		 ORDER BY m.max_seq DESC, r.id DESC
		 LIMIT 1`,
		sessionID, cutoff, Completed,
	).Scan(&candidate).Error
	if err != nil {
		return "", "", err
	}
	if candidate.ID == "" {
		return "", "", nil
	}

	var envs []table.RunEnvironment
	if err := tx.Where("run_id = ? AND run_epoch = ?", candidate.ID, candidate.Epoch).
		Find(&envs).Error; err != nil {
		return "", "", err
	}
	expectedProfile := ""
	if candidate.FSProvider == "Sandbox" {
		expectedProfile = candidate.FSProfile
		if expectedProfile == "" {
			expectedProfile = "coding"
		}
	}
	var saved []table.RunEnvironment
	for _, env := range envs {
		if env.Status == EnvironmentPreparing || env.Status == EnvironmentActive ||
			env.Status == EnvironmentIdle {
			return "", "", ErrConflict
		}
		if env.Status == EnvironmentReleased && env.SavedCheckpoint == "" {
			if candidate.PersistWorkspace {
				return "", "", ErrConflict
			}
			if env.SandboxID != "" {
				var reused bool
				if err := tx.Raw(
					`SELECT EXISTS (
						SELECT 1 FROM durable_run_environment WHERE sandbox_id = ? AND generation > ?
					) OR EXISTS (
						SELECT 1 FROM sandbox WHERE id = ? AND generation > ?
					) OR EXISTS (
						SELECT 1 FROM sandbox_lease WHERE sandbox_id = ? AND sandbox_generation > ?
					)`,
					env.SandboxID, env.Generation,
					env.SandboxID, env.Generation,
					env.SandboxID, env.Generation,
				).Scan(&reused).Error; err != nil {
					return "", "", err
				}
				if reused {
					return "", "", ErrConflict
				}
			}
		}
		if env.Status == EnvironmentReleased && env.SavedCheckpoint != "" && env.SandboxID != "" {
			if expectedProfile == "" || env.ProfileID == expectedProfile {
				saved = append(saved, env)
			}
		}
	}
	if len(saved) != 1 {
		return "", "", nil
	}
	return saved[0].SandboxID, saved[0].ProfileID, nil
}

func formatForkTitle(base string, count int64) string {
	base = strings.TrimSpace(base)
	if base == "" {
		base = "Fork"
	}
	suffix := fmt.Sprintf(" (%d)", count)
	maxBaseBytes := 200 - len(suffix)
	if maxBaseBytes <= 0 {
		if len(suffix) > 200 {
			return suffix[:200]
		}
		return strings.TrimSpace(suffix)
	}
	if len(base) > maxBaseBytes {
		end := maxBaseBytes
		for end > 0 && !utf8.RuneStart(base[end]) {
			end--
		}
		base = strings.TrimSpace(base[:end])
	}
	return base + suffix
}
