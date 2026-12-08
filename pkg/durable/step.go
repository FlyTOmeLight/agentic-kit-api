package durable

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

// ReadStepResult restores a completed tool result for the current run or a
// qualified step in its visible session history.
func (s *Store) ReadStepResult(ctx context.Context, l Lease, stepID string) (string, error) {
	return s.readStepResult(ctx, l, "", stepID)
}

// ReadStepResultByRun resolves a raw step ID in the specified Run. An empty
// targetRunID uses the legacy single-string lookup.
func (s *Store) ReadStepResultByRun(ctx context.Context, l Lease, targetRunID, stepID string) (string, error) {
	if targetRunID == "" {
		return s.ReadStepResult(ctx, l, stepID)
	}
	return s.readStepResult(ctx, l, targetRunID, stepID)
}

func (s *Store) readStepResult(ctx context.Context, l Lease, targetRunID, stepID string) (string, error) {
	if stepID == "" {
		return "", ErrInvalid
	}
	tx := s.db.WithContext(ctx).Begin()
	if err := tx.Error; err != nil {
		return "", err
	}
	defer tx.Rollback()
	run, err := table.LockRunLease(table.TenantQuery(ctx, tx), l)
	if err != nil {
		return "", err
	}
	var result string
	if targetRunID == "" {
		result, err = completedStepResult(tx, run.ID, stepID)
		if errors.Is(err, ErrNotFound) {
			runID, rawStepID, qualified := strings.Cut(stepID, ":")
			if !qualified || runID == "" || rawStepID == "" {
				return "", ErrNotFound
			}
			result, err = stepResultFromRun(tx, run, runID, rawStepID)
		}
	} else {
		result, err = stepResultFromRun(tx, run, targetRunID, stepID)
	}
	if err != nil {
		return "", err
	}
	if err := tx.Commit().Error; err != nil {
		return "", err
	}
	return result, nil
}

func stepResultFromRun(tx *gorm.DB, run *table.Run, targetRunID, stepID string) (string, error) {
	if targetRunID != run.ID {
		start, err := currentRunStartSeq(tx, run)
		if err != nil {
			return "", err
		}
		var visible struct{ Seq int64 }
		err = visibleSessionHistory(tx, run, start).Select("m.seq").
			Where("m.run_id = ? AND m.kind IN ? AND m.message->>'toolCallID' = ?", targetRunID, historyResultKinds, stepID).
			Take(&visible).Error
		if err != nil {
			return "", recordError(err)
		}
	}
	return completedStepResult(tx, targetRunID, stepID)
}

func completedStepResult(tx *gorm.DB, runID, stepID string) (string, error) {
	var step table.Step
	if err := tx.Select("result").
		Where("run_id = ? AND step_id = ? AND status = ?", runID, stepID, "Completed").
		Take(&step).Error; err != nil {
		return "", recordError(err)
	}
	return step.Result, nil
}

// BeginStep records intent BEFORE invoking a remote tool. A repeated Unsafe
// step whose outcome is unknown returns StepUncertain so the executor pauses
// for review instead of repeating the call.
func (s *Store) BeginStep(ctx context.Context, l Lease, intent StepIntent) (StepDecision, error) {
	if strings.HasPrefix(intent.ExternalRef, childExternalRefPrefix) {
		return StepDecision{}, ErrInvalid
	}
	if err := intent.Validate(); err != nil {
		return StepDecision{}, err
	}
	tx := s.db.WithContext(ctx).Begin()
	if err := tx.Error; err != nil {
		return StepDecision{}, err
	}
	defer tx.Rollback()
	if _, err := lockLease(ctx, tx, l); err != nil {
		return StepDecision{}, err
	}
	var step table.Step
	err := tx.Model(&table.Step{}).Where("run_id = ? AND step_id = ?", l.RunID, intent.ID).Take(&step).Error
	if err == nil {
		if step.InputHash != Hash([]byte(intent.Input)) || intent.Policy != step.Policy {
			return StepDecision{}, ErrConflict
		}
		if step.Status == "Completed" {
			return StepDecision{Outcome: StepReplay, Result: step.Result}, nil
		}
		if intent.ExternalRef != "" && step.Status == "Started" && step.ExternalRef == intent.ExternalRef {
			return StepDecision{Outcome: StepExternalWait}, nil
		}
		if intent.Policy == Unsafe {
			return StepDecision{Outcome: StepUncertain}, nil
		}
		return StepDecision{Outcome: StepExecute}, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return StepDecision{}, err
	}
	err = tx.Create(
		&table.Step{
			RunID:       l.RunID,
			StepID:      intent.ID,
			InputHash:   Hash([]byte(intent.Input)),
			Policy:      intent.Policy,
			Status:      "Started",
			ExternalRef: intent.ExternalRef,
		},
	).Error
	if err != nil {
		return StepDecision{}, err
	}
	if err = emit(
		ctx,
		tx,
		l.RunID,
		"ToolStarted",
		map[string]any{"stepID": intent.ID, "policy": intent.Policy},
	); err != nil {
		return StepDecision{}, err
	}
	if intent.ExternalRef != "" {
		return StepDecision{Outcome: StepExternalWait}, tx.Commit().Error
	}
	return StepDecision{Outcome: StepExecute}, tx.Commit().Error
}

func (s *Store) FinishStep(ctx context.Context, l Lease, id, result string, state json.RawMessage) error {
	return s.FinishStepWithArtifacts(ctx, l, id, result, nil, state)
}

// FinishStepWithArtifacts commits the tool result, its files and the checkpoint together.
func (s *Store) FinishStepWithArtifacts(
	ctx context.Context,
	l Lease,
	id, result string,
	artifacts []FileArtifact,
	state json.RawMessage,
) error {
	if !json.Valid(state) {
		return ErrInvalid
	}
	if err := execution.ValidateFileArtifacts(artifacts); err != nil {
		return err
	}
	tx := s.db.WithContext(ctx).Begin()
	if err := tx.Error; err != nil {
		return err
	}
	defer tx.Rollback()
	run, err := lockLease(ctx, tx, l)
	if err != nil {
		return err
	}
	tag := tx.Model(&table.Step{}).
		Where("run_id = ? AND step_id = ? AND status = ?", l.RunID, id, "Started").
		Updates(map[string]any{"status": "Completed", "result": result})
	if tag.Error != nil {
		return tag.Error
	}
	if tag.RowsAffected != 1 {
		return ErrConflict
	}
	if err = tx.Model(&table.Run{}).Where("id = ?", l.RunID).Update("state", string(state)).Error; err != nil {
		return err
	}
	if err = appendMessage(
		tx,
		run,
		"Tool",
		Message{Role: "tool", Content: result, ToolCallID: id, Artifacts: artifacts},
	); err != nil {
		return err
	}
	if err = emit(ctx, tx, l.RunID, "ToolCompleted", map[string]any{"stepID": id, "result": result}); err != nil {
		return err
	}
	return tx.Commit().Error
}
