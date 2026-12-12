package durable

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

// Defer releases the current claim while waiting for a workspace, without
// charging the next claim another execution attempt.
func (s *Store) Defer(ctx context.Context, l Lease, state json.RawMessage, detail string, delay time.Duration) error {
	if !json.Valid(state) || delay < 0 {
		return ErrInvalid
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var binding table.Run
		if err := table.TenantQuery(ctx, tx).
			Select("tenant_id", "parent_run_id").
			Where("id = ?", l.RunID).Take(&binding).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrLeaseLost
			}
			return err
		}
		if err := lockParentRun(ctx, tx, binding); err != nil {
			return err
		}
		// A still-owned claim can record deadline failure even after deadline.
		run, err := readRun(table.TenantQuery(ctx, tx).
			Where("id = ? AND worker_id = ? AND epoch = ? AND status = ? AND lease_until > clock_timestamp()",
				l.RunID, l.WorkerID, l.Epoch, Running).
			Clauses(clause.Locking{Strength: "UPDATE"}))
		if errors.Is(err, ErrNotFound) {
			return ErrLeaseLost
		}
		if err != nil {
			return err
		}
		var availableAt time.Time
		if err := tx.Raw("SELECT clock_timestamp() + ? * interval '1 microsecond'", delay.Microseconds()).
			Scan(&availableAt).Error; err != nil {
			return err
		}
		status, event, reason := Queued, "RunDeferred", detail
		attempt := run.Attempt
		payload := map[string]any{"detail": detail}
		if availableAt.Before(run.Deadline) {
			attempt = max(0, run.Attempt-1)
		} else {
			status, event, reason = Failed, "RunFailed", "execution deadline exceeded"
			payload["error"] = reason
		}
		payload["status"] = status
		updates := map[string]any{
			"state":                string(state),
			"status":               status,
			"attempt":              attempt,
			"error":                reason,
			"lease_until":          nil,
			"worker_id":            "",
			"available_at":         availableAt,
			"waiting_step":         "",
			"waiting_kind":         "",
			"waiting_external_ref": "",
			"updated_at":           gorm.Expr("clock_timestamp()"),
		}
		if status.Terminal() {
			updates["finished_at"] = gorm.Expr("clock_timestamp()")
		}
		var stored table.Run
		if err := table.TenantQuery(ctx, tx.Model(&stored)).Where("id = ?", run.ID).
			Clauses(clause.Returning{}).Updates(updates).Error; err != nil {
			return err
		}
		if err := emit(ctx, tx, run.ID, event, payload); err != nil {
			return err
		}
		if status == Failed {
			return finishTerminalRun(ctx, tx, &stored)
		}
		return nil
	})
}

func (s *Store) Retry(ctx context.Context, l Lease, state json.RawMessage, reason string, delay time.Duration) error {
	if !json.Valid(state) {
		return ErrInvalid
	}
	tx := s.db.WithContext(ctx).Begin()
	if err := tx.Error; err != nil {
		return err
	}
	defer tx.Rollback()
	var binding table.Run
	if err := table.TenantQuery(ctx, tx).
		Select("tenant_id", "parent_run_id", "attempt", "max_attempts").
		Where("id = ? AND worker_id = ? AND epoch = ?", l.RunID, l.WorkerID, l.Epoch).
		Take(&binding).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrLeaseLost
		}
		return err
	}
	if binding.ParentRunID != "" && binding.Attempt >= binding.MaxAttempts {
		if err := lockParentRun(ctx, tx, binding); err != nil {
			return err
		}
	}
	r, err := lockLease(ctx, table.TenantQuery(ctx, tx), l)
	if err != nil {
		return err
	}
	status := Queued
	if r.Attempt >= r.MaxAttempts {
		status = Failed
	}
	updates := map[string]any{
		"state":       string(state),
		"status":      status,
		"error":       reason,
		"lease_until": nil,
		"worker_id":   "",
		"available_at": gorm.Expr(
			"clock_timestamp()+?*interval '1 millisecond'",
			delay.Milliseconds(),
		),
		"waiting_step":         "",
		"waiting_kind":         "",
		"waiting_external_ref": "",
	}
	if status.Terminal() {
		updates["finished_at"] = gorm.Expr("clock_timestamp()")
	}
	var stored table.Run
	err = table.TenantQuery(ctx, tx.Model(&stored)).
		Where("id = ?", l.RunID).
		Clauses(clause.Returning{}).
		Updates(updates).
		Error
	if err != nil {
		return err
	}
	if err = emit(ctx, tx, l.RunID, "RunRetry", map[string]any{"status": status, "detail": reason}); err != nil {
		return err
	}
	if status.Terminal() {
		if err = finishTerminalRun(ctx, tx, &stored); err != nil {
			return err
		}
	}
	return tx.Commit().Error
}
