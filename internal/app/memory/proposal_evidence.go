package memory

import (
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

const (
	maxProposalEvidence = 10
	maxEvidenceSummary  = 500
)

func validEvidenceReference(ref memory.SourceEvidence) bool {
	return ref.RunID != "" &&
		(ref.MessageID == "" || ref.StepID == "" && ref.EventID == "") &&
		(ref.StepID == "" || ref.EventID == "")
}

func verifyProposalEvidence(tx *gorm.DB, owner string, doc *memory.Document) error {
	for i, ref := range doc.Source.Evidence {
		var run table.Run
		if err := tx.Select("id", "session_id", "spec", "output").
			Where("id = ? AND tenant_id = ? AND project_id = ? AND owner_id = ?",
				ref.RunID, doc.Scope.Tenant, doc.Scope.Project, owner).
			Take(&run).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return memory.ErrForbidden
			}
			return err
		}
		if doc.Scope.Kind == memory.ScopeProjectShared &&
			(run.Spec.Scope == nil || run.Spec.Scope.ProjectID != doc.Scope.Project || run.Spec.Scope.ActorID == "") {
			return memory.ErrForbidden
		}
		text, err := evidenceText(tx, &run, ref)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return memory.ErrInvalid
		}
		if err != nil {
			return err
		}
		if len(text) > maxEvidenceSummary {
			end := maxEvidenceSummary
			for !utf8.RuneStart(text[end]) {
				end--
			}
			text = text[:end]
		}
		doc.Source.Evidence[i].Summary = text
	}
	return nil
}

func evidenceText(tx *gorm.DB, run *table.Run, ref memory.SourceEvidence) (string, error) {
	switch {
	case ref.MessageID != "":
		seq, err := evidenceSequence(ref.MessageID, run.SessionID)
		if err != nil {
			return "", err
		}
		var row table.Message
		err = tx.Select("message").
			Where("session_id = ? AND seq = ? AND run_id = ?", run.SessionID, seq, run.ID).
			Take(&row).
			Error
		return row.Message.Content, err
	case ref.StepID != "":
		var row table.Step
		// durable_step.result contains the authoritative step output.
		err := tx.Select("result").Where("run_id = ? AND step_id = ?", run.ID, ref.StepID).Take(&row).Error
		return row.Result, err
	case ref.EventID != "":
		seq, err := evidenceSequence(ref.EventID, run.ID)
		if err != nil {
			return "", err
		}
		var row table.Event
		err = tx.Select("payload").Where("run_id = ? AND seq = ?", run.ID, seq).Take(&row).Error
		return string(row.Payload), err
	default:
		return run.Output, nil
	}
}

func evidenceSequence(value, parentID string) (int64, error) {
	if prefix, suffix, qualified := strings.Cut(value, ":"); qualified {
		if prefix != parentID || parentID == "" {
			return 0, memory.ErrInvalid
		}
		value = suffix
	}
	seq, err := strconv.ParseInt(value, 10, 64)
	if err != nil || seq < 1 {
		return 0, memory.ErrInvalid
	}
	return seq, nil
}
