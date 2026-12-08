package table

import (
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

// LockRunLease locks the persisted Run before checking the database clock.
// A lease can expire while the transaction waits for the row lock.
func LockRunLease(tx *gorm.DB, lease execution.Lease) (*Run, error) {
	var run Run
	if err := tx.Where("id = ?", lease.RunID).
		Clauses(clause.Locking{Strength: "UPDATE"}).Take(&run).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, execution.ErrLeaseLost
		}
		return nil, err
	}
	if run.WorkerID != lease.WorkerID || run.Epoch != lease.Epoch ||
		run.Status != execution.Running || run.LeaseUntil == nil {
		return nil, execution.ErrLeaseLost
	}
	if err := CheckRunLeaseTime(tx, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// CheckRunLeaseTime checks a locked Run against the current database clock.
func CheckRunLeaseTime(tx *gorm.DB, run *Run) error {
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return err
	}
	if !run.LeaseUntil.After(now) || !run.Deadline.After(now) {
		return execution.ErrLeaseLost
	}
	return nil
}
