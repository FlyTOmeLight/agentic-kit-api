package sandboxcenter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
)

var (
	ErrForbidden    = errors.New("sandbox capability forbidden")
	ErrNotFound     = errors.New("not found")
	ErrConflict     = errors.New("conflict")
	ErrLeaseExpired = errors.New("lease expired")
	ErrLeaseClosed  = errors.New("lease closed")
	ErrInvalidInput = errors.New("invalid input")
	ErrNotReady     = errors.New("sandbox not ready")
	ErrSaveBlocked  = errors.New("required save is incomplete")
)

// Store executes durable sandbox-center transactions.
type Store struct {
	db             *gorm.DB
	browserEnabled bool
}

func NewStore(db *gorm.DB) *Store {
	return &Store{db: db}
}

// WithBrowserEnabled sets the admission gate before serving requests.
func (s *Store) WithBrowserEnabled(enabled bool) *Store {
	s.browserEnabled = enabled
	return s
}

// DB exposes the underlying session for integration tests.
func (s *Store) DB() *gorm.DB { return s.db }

const idleLifetimeMargin = time.Minute

// Acquire selects a workspace and persists its acquisition before any provider call.
func (s *Store) Acquire(ctx context.Context, in AcquireInput) (*Sandbox, *Lease, error) {
	if in.BrowserEnabled && !s.browserEnabled {
		return nil, nil, ErrForbidden
	}
	if in.OwnerID == "" || in.RequestKey == "" || in.ProfileID == "" || in.WorkerID == "" || in.RunID == "" {
		return nil, nil, fmt.Errorf("%w: missing required fields", ErrInvalidInput)
	}
	if in.HardExpiresAt.Before(time.Now()) {
		return nil, nil, fmt.Errorf("%w: hardExpiresAt in the past", ErrInvalidInput)
	}
	if in.IdleTTLSeconds < 0 || in.IdleTTLSeconds > 3600 || in.ReuseSession != (in.IdleTTLSeconds > 0) {
		return nil, nil, fmt.Errorf(
			"%w: reuseSession requires idleTTLSeconds between 1 and 3600",
			ErrInvalidInput,
		)
	}
	if in.RestoreFromSandboxID != "" && !in.RequiredSave {
		return nil, nil, fmt.Errorf("%w: restoreFromSandboxId requires requiredSave", ErrInvalidInput)
	}
	requestHash := hashRequest(in)
	var sb Sandbox
	var ls Lease
	var deferredErr error
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		auth, authErr := authorizeRun(ctx, tx, in.OwnerID, in.RunID, in.WorkerID, in.RunEpoch)
		if !s.browserEnabled && errors.Is(authErr, ErrLeaseClosed) {
			var hasBrowser bool
			if err := tx.Raw(`SELECT EXISTS (
				SELECT 1 FROM durable_run WHERE id = ? AND owner_id = ? AND jsonb_exists(spec->'toolsets', ?)
			)`, in.RunID, in.OwnerID, agent.ToolsetBrowser).Scan(&hasBrowser).Error; err != nil {
				return err
			}
			if hasBrowser {
				return ErrForbidden
			}
		}
		if !in.ReuseSession && errors.Is(authErr, ErrLeaseClosed) && in.RestoreFromSandboxID == "" {
			// Historical single-use receipts can be read after the original claim ended.
			found, err := replayColdAcquire(tx, in, requestHash, &sb, &ls)
			if err != nil || found {
				return err
			}
		}
		if authErr != nil {
			if in.ReuseSession && errors.Is(authErr, ErrLeaseClosed) {
				found, err := replaySessionAcquire(tx, in, requestHash, &sb, &ls)
				if err != nil {
					return err
				}
				if found && (sb.Status != SandboxStatusRebinding || sb.LeaseID != ls.ID) {
					return nil
				}
			}
			return authErr
		}
		hasBrowser := slices.Contains(auth.Toolsets, agent.ToolsetBrowser)
		if (!s.browserEnabled && hasBrowser) || (in.BrowserEnabled && (!hasBrowser ||
			auth.Filesystem == nil || auth.Filesystem.Provider != "Sandbox")) {
			return ErrForbidden
		}
		if (in.TenantID != "" && in.TenantID != auth.TenantID) ||
			(in.ProjectID != "" && in.ProjectID != auth.ProjectID) ||
			(in.SessionID != "" && in.SessionID != auth.SessionID) {
			return fmt.Errorf("%w: acquire scope differs from run", ErrConflict)
		}
		in.TenantID, in.ProjectID, in.SessionID = auth.TenantID, auth.ProjectID, auth.SessionID
		if err := authorizeRestore(auth.Filesystem, in); err != nil {
			return err
		}
		sessionWorkspace := in.ReuseSession ||
			(auth.ParentRunID == "" && auth.Filesystem != nil && auth.Filesystem.PersistWorkspace)
		if sessionWorkspace {
			if in.SessionID == "" || auth.ParentRunID != "" || (auth.GoalID != "" && !in.RequiredSave) {
				return fmt.Errorf("%w: run is not eligible for session reuse", ErrConflict)
			}
			if err := lockAcquireSession(tx, in); err != nil {
				return err
			}
			// The claim may have changed while waiting on the session lock.
			auth, authErr = authorizeRun(ctx, tx, in.OwnerID, in.RunID, in.WorkerID, in.RunEpoch)
			if authErr != nil {
				return authErr
			}
			found, err := replaySessionAcquire(tx, in, requestHash, &sb, &ls)
			if err != nil || found {
				return err
			}
		} else if auth.ParentRunID != "" {
			// Child runs have independent workspaces even within the parent session.
			in.SessionID = ""
		}
		if in.ReuseSession {
			// Before activation there is no lease receipt. The session lock
			// serializes creation and exact retries of this provisioning intent.
			err := sessionWorkspaces(tx, in).Where(
				"reusable AND status = ? AND request_key = ? AND request_hash = ?",
				SandboxStatusProvisioning, in.RequestKey, requestHash,
			).Take(&sb).Error
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
		} else {
			found, err := replayColdAcquire(tx, in, requestHash, &sb, &ls)
			if err != nil || found {
				return err
			}
		}

		var autoRestore string
		if sessionWorkspace {
			candidate, blocked, err := selectSessionWorkspace(tx, in)
			if err != nil {
				return err
			}
			if blocked != nil {
				// Preserve any expired Idle transition before reporting backpressure.
				deferredErr = blocked
				return nil
			}
			if candidate != nil {
				sb = *candidate
				sb.Status, sb.IdleExpiresAt = SandboxStatusRebinding, nil
				ls = bindNewLease(&sb, in.RunID, in.WorkerID, in.RunEpoch, in.HardExpiresAt, auth)
				ls.AcquireKey, ls.AcquireHash = in.RequestKey, requestHash
				if err := tx.Save(&sb).Error; err != nil {
					return err
				}
				return tx.Create(&ls).Error
			}
			if in.RequiredSave && in.RestoreFromSandboxID == "" {
				var source Sandbox
				err := sessionWorkspaces(
					tx,
					in,
				).Where("profile_id = ? AND status = ? AND saved_checkpoint <> ''", in.ProfileID, SandboxStatusDestroyed).
					Order("destroyed_at DESC NULLS LAST, id DESC").
					Take(&source).
					Error
				if err == nil {
					autoRestore = source.ID
				} else if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
			}
		}
		source := in
		if autoRestore != "" {
			source.RestoreFromSandboxID = autoRestore
		}
		checkpoint, directory, err := resolveRestoreCheckpoint(tx, source)
		if err != nil {
			return err
		}

		lifetime := in.maxLifetime
		if lifetime <= 0 {
			lifetime = DefaultMaxLifetime
		}
		createdAt := auth.CheckedAt.UTC()
		sb = Sandbox{
			ID:                       "sb-" + newID(),
			TenantID:                 in.TenantID,
			OwnerID:                  in.OwnerID,
			ProjectID:                in.ProjectID,
			SessionID:                in.SessionID,
			Reusable:                 in.ReuseSession,
			BrowserEnabled:           in.BrowserEnabled,
			RuntimeImage:             in.RuntimeImage,
			RequestKey:               in.RequestKey,
			RequestHash:              requestHash,
			ProfileID:                in.ProfileID,
			ProfileRevision:          in.ProfileRevision,
			Status:                   SandboxStatusProvisioning,
			RequiredSave:             in.RequiredSave,
			RestoreFromSandboxID:     in.RestoreFromSandboxID,
			AutoRestoreFromSandboxID: autoRestore,
			ResumeCheckpoint:         checkpoint,
			ResumeCheckpointDir:      directory,
			Version:                  1,
			CreatedAt:                createdAt,
			UpdatedAt:                createdAt,
		}
		if in.ReuseSession {
			maxExpiresAt := createdAt.Add(lifetime)
			sb.MaxExpiresAt = &maxExpiresAt
		}
		if in.ReuseSession {
			return tx.Create(&sb).Error
		}
		insert := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&sb)
		if insert.Error != nil || insert.RowsAffected != 0 {
			return insert.Error
		}
		sb = Sandbox{}
		found, err := replayColdAcquire(tx, in, requestHash, &sb, &ls)
		if err != nil || found {
			return err
		}
		return ErrConflict
	})
	if err != nil {
		return nil, nil, err
	}
	if deferredErr != nil {
		return nil, nil, deferredErr
	}
	return &sb, &ls, nil
}

func replaySessionAcquire(tx *gorm.DB, in AcquireInput, hash string, sb *Sandbox, lease *Lease) (bool, error) {
	err := tx.Where("holder_run_id = ? AND holder_run_epoch = ? AND acquire_key = ? AND acquire_key <> ''",
		in.RunID, in.RunEpoch, in.RequestKey).Take(lease).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if lease.AcquireHash != hash {
		return false, ErrConflict
	}
	return true, tx.Where("id = ?", lease.SandboxID).Take(sb).Error
}

func replayColdAcquire(tx *gorm.DB, in AcquireInput, hash string, sb *Sandbox, lease *Lease) (bool, error) {
	err := tx.Where("owner_id = ? AND request_key = ? AND NOT reusable", in.OwnerID, in.RequestKey).Take(sb).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if sb.RequestHash != hash {
		return false, ErrConflict
	}
	if sb.LeaseID != "" {
		if err := tx.Where("id = ?", sb.LeaseID).Take(lease).Error; err != nil {
			return false, err
		}
		if lease.HolderRunID != in.RunID || lease.HolderRunEpoch != in.RunEpoch {
			return false, ErrConflict
		}
	}
	return true, nil
}

func lockAcquireSession(tx *gorm.DB, in AcquireInput) error {
	var session table.Session
	err := tx.Select("id").Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = ? AND tenant_id = ? AND project_id = ? AND owner_id = ?", in.SessionID, in.TenantID, in.ProjectID, in.OwnerID).
		Take(&session).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrConflict
	}
	return err
}

func sessionWorkspaces(tx *gorm.DB, in AcquireInput) *gorm.DB {
	return tx.Model(&Sandbox{}).Where("tenant_id = ? AND project_id = ? AND owner_id = ? AND session_id = ?",
		in.TenantID, in.ProjectID, in.OwnerID, in.SessionID)
}

// selectSessionWorkspace runs with the session locked, including when it closes
// expired workspaces and defers a cold acquisition until the previous save.
func selectSessionWorkspace(tx *gorm.DB, in AcquireInput) (*Sandbox, error, error) {
	var rows []Sandbox
	err := sessionWorkspaces(tx, in).Where("status NOT IN ?", []string{SandboxStatusDestroyed, SandboxStatusLost}).
		Order("id").Clauses(clause.Locking{Strength: "UPDATE"}).Find(&rows).Error
	if err != nil {
		return nil, nil, err
	}
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return nil, nil, err
	}
	var candidate *Sandbox
	var blocked error
	for i := range rows {
		sb := &rows[i]
		if sb.Status == SandboxStatusIdle {
			expired := sb.IdleExpiresAt == nil || !sb.IdleExpiresAt.After(now) || sb.MaxExpiresAt == nil ||
				!sb.MaxExpiresAt.After(now.Add(idleLifetimeMargin))
			if !expired && in.ReuseSession && sb.Reusable && sb.RequiredSave == in.RequiredSave &&
				sb.ProfileID == in.ProfileID && sb.ProfileRevision == in.ProfileRevision && in.RestoreFromSandboxID == "" &&
				sb.BrowserEnabled == in.BrowserEnabled && (!in.BrowserEnabled || sb.RuntimeImage == in.RuntimeImage) {
				if candidate == nil {
					candidate = sb
				}
				continue
			}
			if err := markReleasing(tx, sb); err != nil {
				return nil, nil, err
			}
		}
		if sb.Status == SandboxStatusSaveBlocked || (sb.Status == SandboxStatusReleasing && sb.RequiredSave) {
			blocked = ErrSaveBlocked
		} else if blocked == nil {
			blocked = ErrNotReady
		}
	}
	return candidate, blocked, nil
}

// ActivateForRun binds a ready pod to a sandbox under the caller's run claim
// and clamps the lease deadline to the authoritative run validity window.
func (s *Store) ActivateForRun(
	ctx context.Context,
	intent Sandbox,
	podUID, runID, workerID string,
	runEpoch int64,
	hardExpiresAt time.Time,
) (*Lease, bool, error) {
	var ls Lease
	var replayed bool
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var sb Sandbox
		if err := lockSandbox(tx, intent.ID, &sb); err != nil {
			return err
		}
		if sb.RequestKey != intent.RequestKey || sb.RequestHash != intent.RequestHash {
			return fmt.Errorf("%w: provisioning request changed", ErrConflict)
		}
		if sb.Status != SandboxStatusProvisioning {
			if sb.PodUID != podUID || podUID == "" {
				return fmt.Errorf("%w: pod identity changed", ErrConflict)
			}
			err := tx.Where("sandbox_id = ? AND holder_run_id = ? AND holder_run_epoch = ? AND acquire_key = ?",
				sb.ID, runID, runEpoch, intent.RequestKey).
				Take(&ls).
				Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrConflict
			}
			if err != nil {
				return err
			}
			if ls.AcquireHash != intent.RequestHash || ls.WorkerID != workerID {
				return ErrConflict
			}
			replayed = true
			return nil
		}
		if sb.PodUID != "" && sb.PodUID != podUID {
			return fmt.Errorf("%w: pod identity changed", ErrConflict)
		}
		auth, err := authorizeRun(ctx, tx, sb.OwnerID, runID, workerID, runEpoch)
		if err != nil {
			return err
		}
		sb.Status = SandboxStatusActive
		if sb.Reusable {
			sb.Status = SandboxStatusRebinding
		}
		sb.PodUID = podUID
		ls = bindNewLease(&sb, runID, workerID, runEpoch, hardExpiresAt, auth)
		ls.AcquireKey, ls.AcquireHash = intent.RequestKey, intent.RequestHash
		ls.ResolvedRestoreSandboxID = sb.AutoRestoreFromSandboxID
		if err := tx.Save(&sb).Error; err != nil {
			return err
		}

		return tx.Clauses(clause.Returning{}).Create(&ls).Error
	})
	if err != nil {
		return nil, false, err
	}
	return &ls, replayed, nil
}

func bindNewLease(sb *Sandbox, runID, workerID string, epoch int64, requested time.Time, auth *RunAuthorization) Lease {
	now := auth.CheckedAt.UTC()
	sb.Generation++
	sb.LeaseID = "lease-" + newID()
	sb.Version++
	sb.UpdatedAt = now
	return Lease{
		ID: sb.LeaseID, SandboxID: sb.ID, SandboxGeneration: sb.Generation,
		HolderRunID: runID, HolderRunEpoch: epoch, WorkerID: workerID,
		Revision: 1, Status: LeaseStatusActive,
		HardExpiresAt: clampToSandboxLifetime(*sb, clampToRunAuth(requested, auth)),
		RenewedAt:     now, Version: 1, CreatedAt: now, UpdatedAt: now,
	}
}

func clampToSandboxLifetime(sb Sandbox, requested time.Time) time.Time {
	if sb.MaxExpiresAt != nil && requested.After(sb.MaxExpiresAt.Add(-idleLifetimeMargin)) {
		return sb.MaxExpiresAt.Add(-idleLifetimeMargin).UTC().Truncate(time.Microsecond)
	}
	return requested.UTC().Truncate(time.Microsecond)
}

func checkGeneration(sb Sandbox, leaseID string, generation int64) error {
	if sb.Reusable && (leaseID == "" || generation <= 0 || sb.LeaseID != leaseID || sb.Generation != generation) {
		return fmt.Errorf("%w: sandbox lease or generation does not match", ErrConflict)
	}
	return nil
}

// lockLeaseSandbox orders changes to a workspace before changes to its lease.
func lockLeaseSandbox(tx *gorm.DB, leaseID string) (Sandbox, error) {
	var sb Sandbox
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("id = (SELECT sandbox_id FROM sandbox_lease WHERE id = ?)", leaseID).Take(&sb).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = ErrNotFound
	}
	return sb, err
}

func lockActiveLeaseSandbox(tx *gorm.DB, leaseID string) (Sandbox, error) {
	sb, err := lockLeaseSandbox(tx, leaseID)
	if err == nil && sb.Reusable && (sb.Status != SandboxStatusActive || sb.LeaseID != leaseID) {
		err = ErrConflict
	}
	return sb, err
}

// Renew extends an active lease with monotonic revision. Same revision with
// same request key returns original receipt; different revision or params conflict.
func (s *Store) Renew(
	ctx context.Context,
	leaseID string,
	revision int64,
	requestKey string,
	requestHash string,
	hardExpiresAt time.Time,
) (*Lease, bool, error) {
	var ls Lease
	replayed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		sb, err := lockLeaseSandbox(tx, leaseID)
		if err != nil {
			return err
		}
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", leaseID).
			First(&ls).
			Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if err := checkGeneration(sb, ls.ID, ls.SandboxGeneration); err != nil {
			return err
		}
		if sb.Reusable && sb.Status != SandboxStatusActive {
			return ErrConflict
		}
		if ls.Status != LeaseStatusActive {
			return ErrLeaseClosed
		}
		var checkedAt time.Time
		if err := tx.Raw("SELECT clock_timestamp()").Scan(&checkedAt).Error; err != nil {
			return err
		}
		if !ls.HardExpiresAt.After(checkedAt) {
			return ErrLeaseExpired
		}
		if revision < ls.Revision {
			return fmt.Errorf("%w: old revision %d < current %d", ErrConflict, revision, ls.Revision)
		}
		if revision == ls.Revision {
			// Same revision: must be replay with identical request hash
			if requestHash == "" || requestHash != ls.RequestHash ||
				(sb.Reusable && requestKey != ls.RequestKey) {
				return fmt.Errorf("%w: same revision with different input", ErrConflict)
			}
			replayed = true
			return nil
		}
		auth, err := authorizeRun(ctx, tx, "", ls.HolderRunID, ls.WorkerID, ls.HolderRunEpoch)
		if errors.Is(err, ErrLeaseClosed) {
			_, auth, err = authorizeEvaluation(ctx, tx, &ls)
		}
		if err != nil {
			return err
		}
		hardExpiresAt = clampToSandboxLifetime(sb, clampToRunAuth(hardExpiresAt, auth))
		if !hardExpiresAt.After(auth.CheckedAt) {
			return ErrLeaseExpired
		}
		if sb.Reusable && hardExpiresAt.Before(ls.HardExpiresAt) {
			return fmt.Errorf("%w: renewal cannot shorten the accepted deadline", ErrConflict)
		}

		// New revision
		ls.Revision = revision
		ls.RequestHash = requestHash
		if sb.Reusable {
			ls.RequestKey = requestKey
		}
		ls.HardExpiresAt = hardExpiresAt
		ls.RenewedAt = auth.CheckedAt.UTC().Truncate(time.Microsecond)
		ls.Version++
		ls.UpdatedAt = ls.RenewedAt
		return tx.Clauses(clause.Returning{}).Save(&ls).Error
	})
	if err != nil {
		return nil, false, err
	}
	return &ls, replayed, nil
}

// GetLease reads back the accepted lease fact.
func (s *Store) GetLease(ctx context.Context, leaseID string) (*Lease, error) {
	var ls Lease
	err := s.db.WithContext(ctx).Where("id = ?", leaseID).First(&ls).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &ls, nil
}

// GetSandbox reads back one sandbox fact.
func (s *Store) GetSandbox(ctx context.Context, sandboxID string) (*Sandbox, error) {
	var sb Sandbox
	err := s.db.WithContext(ctx).Where("id = ?", sandboxID).First(&sb).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &sb, nil
}

// BeginOperation persists the intent before dispatch. Idempotent by (LeaseID, RequestKey).
func (s *Store) BeginOperation(
	ctx context.Context,
	leaseID, requestKey, kind, inputHash string,
	claims ...EvaluationClaim,
) (*Operation, error) {
	var op Operation
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		sb, err := lockActiveLeaseSandbox(tx, leaseID)
		if err != nil {
			return err
		}
		keys := []string{requestKey}
		if requestKey == "eval-"+leaseID || requestKey == "eval-"+sb.ID {
			keys = []string{"eval-" + leaseID, "eval-" + sb.ID}
		}
		// Replay of a non-pending receipt does not require the run claim or
		// sandbox lease to remain active: callers must always be able to read
		// back what already happened.
		err = tx.Where("lease_id = ? AND request_key IN ?", leaseID, keys).First(&op).Error
		if err == nil {
			if op.InputHash != inputHash || op.Kind != kind {
				return fmt.Errorf("%w: same request key with different input", ErrConflict)
			}
			if op.Status != OpStatusPending {
				return nil
			}
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		ls, err := authorizeOperation(ctx, tx, leaseID, requestKey, kind, inputHash, claims...)
		if err != nil {
			return err
		}
		if op.ID != "" {
			return nil
		}

		op = Operation{
			ID:          fmt.Sprintf("op-%s", newID()),
			LeaseID:     leaseID,
			SandboxID:   ls.SandboxID,
			RequestKey:  requestKey,
			RequestHash: inputHash,
			Kind:        kind,
			InputHash:   inputHash,
			Status:      OpStatusPending,
			Version:     1,
			CreatedAt:   time.Now().UTC(),
			UpdatedAt:   time.Now().UTC(),
		}
		return tx.Create(&op).Error
	})
	if err != nil {
		return nil, err
	}
	return &op, nil
}

// MarkDispatchStarted records that dispatch boundary was crossed.
func (s *Store) MarkDispatchStarted(
	ctx context.Context,
	operationID, executionID string,
	claims ...EvaluationClaim,
) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var op Operation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", operationID).
			First(&op).
			Error; err != nil {
			return err
		}
		if op.Status != OpStatusPending {
			return ErrOutcomeUnknown
		}
		if _, err := lockActiveLeaseSandbox(tx, op.LeaseID); err != nil {
			return err
		}
		if _, err := authorizeOperation(
			ctx,
			tx,
			op.LeaseID,
			op.RequestKey,
			op.Kind,
			op.InputHash,
			claims...); err != nil {
			return err
		}
		now := time.Now().UTC()
		op.Status = OpStatusDispatchStarted
		op.ExecutionID = executionID
		op.DispatchedAt = &now
		op.Version++
		op.UpdatedAt = now
		return tx.Save(&op).Error
	})
}

// CompleteOperation stores the terminal receipt. Storage failure returns error.
func (s *Store) CompleteOperation(ctx context.Context, operationID string, exitCode *int, output, errStr string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var op Operation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", operationID).
			First(&op).
			Error; err != nil {
			return err
		}
		if op.Status != OpStatusDispatchStarted {
			return fmt.Errorf("%w: operation not in DispatchStarted", ErrConflict)
		}
		now := time.Now().UTC()
		if errStr != "" || (exitCode != nil && *exitCode != 0) {
			op.Status = OpStatusFailed
			op.Error = errStr
		} else {
			op.Status = OpStatusSucceeded
		}
		op.ExitCode = exitCode
		op.Output = output
		op.CompletedAt = &now
		op.ReceiptStoredAt = &now
		op.Version++
		op.UpdatedAt = now
		return tx.Save(&op).Error
	})
}

// MarkOperationUnknown marks an operation Unknown without retry.
func (s *Store) MarkOperationUnknown(ctx context.Context, operationID string, reason string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var op Operation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", operationID).
			First(&op).
			Error; err != nil {
			return err
		}
		if op.Status == OpStatusSucceeded || op.Status == OpStatusFailed {
			return nil // already terminal
		}
		now := time.Now().UTC()
		op.Status = OpStatusUnknown
		op.Error = reason
		op.UpdatedAt = now
		op.Version++
		return tx.Save(&op).Error
	})
}

// GetOperation reads the durable receipt.
func (s *Store) GetOperation(ctx context.Context, operationID string) (*Operation, error) {
	var op Operation
	err := s.db.WithContext(ctx).Where("id = ?", operationID).First(&op).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &op, nil
}

// Release closes admission and marks a single-use sandbox for destruction.
func (s *Store) Release(ctx context.Context, sandboxID string) (*Sandbox, error) {
	sb, _, err := s.beginRelease(ctx, ReleaseSandboxRequest{ID: sandboxID})
	return sb, err
}

func (s *Store) beginRelease(ctx context.Context, req ReleaseSandboxRequest) (*Sandbox, *Lease, error) {
	if req.IdleTTLSeconds < 0 || req.IdleTTLSeconds > 3600 {
		return nil, nil, ErrInvalidInput
	}
	var sb Sandbox
	var lease Lease
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockSandbox(tx, req.ID, &sb); err != nil {
			return err
		}
		if err := checkGeneration(sb, req.LeaseID, req.Generation); err != nil {
			return err
		}
		switch sb.Status {
		case SandboxStatusDestroyed, SandboxStatusReleasing, SandboxStatusSaveBlocked:
			return nil
		case SandboxStatusLost:
			return ErrConflict
		case SandboxStatusRebinding:
			return ErrNotReady
		}
		if sb.Status == SandboxStatusIdle && req.IdleTTLSeconds > 0 && !req.ForceDestroy {
			return nil
		}
		if sb.Reusable && sb.Status == SandboxStatusIdling && req.IdleTTLSeconds > 0 && !req.ForceDestroy {
			return tx.Where("id = ?", sb.LeaseID).Take(&lease).Error
		}
		if sb.Reusable && sb.SessionID != "" && sb.Status == SandboxStatusActive && req.IdleTTLSeconds > 0 &&
			!req.ForceDestroy {
			if err := tx.Where("id = ? AND status = ?", sb.LeaseID, LeaseStatusActive).
				Take(&lease).
				Error; err != nil {
				return err
			}
			if err := authorizeIdleRelease(ctx, tx, sb, lease, req); err != nil {
				return err
			}
			var now time.Time
			if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
				return err
			}
			deadline := clampToSandboxLifetime(sb, now.Add(time.Duration(req.IdleTTLSeconds)*time.Second))
			if sb.MaxExpiresAt != nil && deadline.After(now) && lease.HardExpiresAt.After(now) {
				sb.Status, sb.IdleExpiresAt = SandboxStatusIdling, &deadline
				return storeReleaseIntent(tx, &sb)
			}
		}
		return markReleasing(tx, &sb)
	})
	if err != nil {
		return nil, nil, err
	}
	return &sb, &lease, nil
}

func lockSandbox(tx *gorm.DB, id string, sb *Sandbox) error {
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(sb).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}

func markReleasing(tx *gorm.DB, sb *Sandbox) error {
	sb.Status = SandboxStatusReleasing
	if sb.RequiredSave && sb.SavedCheckpoint == "" {
		sb.Status = SandboxStatusSaveBlocked
	}
	sb.IdleExpiresAt = nil
	return storeReleaseIntent(tx, sb)
}

func storeReleaseIntent(tx *gorm.DB, sb *Sandbox) error {
	sb.UpdatedAt = time.Now().UTC()
	sb.Version++
	if err := tx.Save(sb).Error; err != nil {
		return err
	}
	if sb.LeaseID == "" {
		return nil
	}
	return tx.Model(&Lease{}).Where("id = ? AND status = ?", sb.LeaseID, LeaseStatusActive).
		Updates(map[string]any{"status": LeaseStatusReleasing, "updated_at": sb.UpdatedAt, "version": gorm.Expr("version + 1")}).
		Error
}

// release reconciles a snapshot. Epoch and version prevent a delayed sweep
// from closing a sandbox after another caller has advanced its state.
func (s *Store) release(ctx context.Context, previous Sandbox) (*Sandbox, error) {
	var sb Sandbox
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockSandbox(tx, previous.ID, &sb); err != nil {
			return err
		}
		if sb.Status != previous.Status || sb.Generation != previous.Generation ||
			sb.Version != previous.Version {
			return ErrConflict
		}
		if sb.Status == SandboxStatusActive {
			var expired bool
			if err := tx.Raw("SELECT hard_expires_at <= clock_timestamp() FROM sandbox_lease WHERE id = ?", sb.LeaseID).
				Scan(&expired).
				Error; err != nil {
				return err
			}
			if !expired {
				return ErrConflict
			}
		}
		return markReleasing(tx, &sb)
	})
	if err != nil {
		return nil, err
	}
	return &sb, nil
}

func (s *Store) confirmIdle(ctx context.Context, sb Sandbox, lease Lease) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&Sandbox{}).
			Where("id = ? AND status = ? AND generation = ? AND version = ? AND lease_id = ?",
				sb.ID, SandboxStatusIdling, sb.Generation, sb.Version, lease.ID).
			Where("idle_expires_at > clock_timestamp()").
			Updates(map[string]any{"status": SandboxStatusIdle, "version": gorm.Expr("version + 1"), "updated_at": gorm.Expr("clock_timestamp()")})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrConflict
		}
		result = tx.Model(&Lease{}).Where("id = ? AND status = ?", lease.ID, LeaseStatusReleasing).
			Updates(map[string]any{"status": LeaseStatusClosed, "closed_at": gorm.Expr("clock_timestamp()"), "updated_at": gorm.Expr("clock_timestamp()"), "version": gorm.Expr("version + 1")})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrConflict
		}
		result = tx.Model(&table.RunEnvironment{}).
			Where("run_id = ? AND run_epoch = ? AND sandbox_id = ? AND generation = ? AND lease_id = ? AND status IN ?",
				lease.HolderRunID, lease.HolderRunEpoch, sb.ID, sb.Generation, lease.ID, []string{envStatusPreparing, envStatusActive}).
			Updates(map[string]any{"status": envStatusIdle, "updated_at": gorm.Expr("clock_timestamp()")})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return ErrConflict
		}
		return nil
	})
}

func (s *Store) confirmRebinding(ctx context.Context, sb Sandbox, lease Lease) error {
	result := s.db.WithContext(ctx).Model(&Sandbox{}).
		Where("id = ? AND status = ? AND generation = ? AND version = ? AND lease_id = ?", sb.ID, SandboxStatusRebinding, sb.Generation, sb.Version, lease.ID).
		Where(`EXISTS (
			SELECT 1 FROM sandbox_lease AS l
			JOIN durable_run AS r ON (r.id, r.epoch, r.worker_id) = (l.holder_run_id, l.holder_run_epoch, l.worker_id)
			WHERE l.id = ? AND l.status = ? AND l.hard_expires_at > clock_timestamp()
			  AND r.status = 'Running' AND r.lease_until > clock_timestamp() AND r.deadline > clock_timestamp()
		)`, lease.ID, LeaseStatusActive).
		Updates(map[string]any{"status": SandboxStatusActive, "version": gorm.Expr("version + 1"), "updated_at": gorm.Expr("clock_timestamp()")})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

// ConfirmDestroyed marks the sandbox destroyed after provider evidence.
func (s *Store) ConfirmDestroyed(ctx context.Context, sandboxID string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var sb Sandbox
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("id = ?", sandboxID).
			First(&sb).
			Error; err != nil {
			return err
		}
		if sb.RequiredSave && sb.SavedCheckpoint == "" {
			return ErrSaveBlocked
		}
		if sb.Status == SandboxStatusDestroyed {
			return nil
		}
		if sb.Status != SandboxStatusReleasing {
			return ErrConflict
		}
		now := time.Now().UTC()
		sb.Status = SandboxStatusDestroyed
		sb.DestroyedAt = &now
		sb.UpdatedAt = now
		sb.Version++
		if err := tx.Save(&sb).Error; err != nil {
			return err
		}
		if sb.LeaseID != "" {
			var ls Lease
			if err := tx.Where("id = ?", sb.LeaseID).First(&ls).Error; err == nil {
				if ls.Status != LeaseStatusClosed {
					ls.Status = LeaseStatusClosed
					ls.ClosedAt = &now
					ls.UpdatedAt = now
					ls.Version++
					if err := tx.Save(&ls).Error; err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}

// AcquireInput is the semantic request for idempotent acquisition.
type AcquireInput struct {
	BrowserEnabled       bool
	RuntimeImage         string
	ProjectID            string
	SessionID            string
	ReuseSession         bool
	IdleTTLSeconds       int64
	maxLifetime          time.Duration
	TenantID             string
	OwnerID              string
	RequestKey           string
	ProfileID            string
	ProfileRevision      int64
	WorkerID             string
	RunID                string
	RunEpoch             int64
	HardExpiresAt        time.Time
	WorkspaceSpec        string
	RequiredSave         bool
	RestoreFromSandboxID string
}

// markLost closes a Provisioning sandbox that never activated: the orphan pod
// has been deleted and no lease was ever issued for this record.
func (s *Store) markLost(ctx context.Context, sandboxID string) error {
	tag := s.db.WithContext(ctx).Model(&Sandbox{}).
		Where("id = ? AND status = ?", sandboxID, SandboxStatusProvisioning).
		Updates(map[string]any{
			"status":     SandboxStatusLost,
			"updated_at": gorm.Expr("clock_timestamp()"),
			"version":    gorm.Expr("version + 1"),
		})
	if tag.Error != nil {
		return tag.Error
	}
	if tag.RowsAffected != 1 {
		return ErrConflict
	}
	return nil
}

func hashRequest(in AcquireInput) string {
	fields := []string{
		in.TenantID, in.OwnerID, in.ProfileID,
		fmt.Sprint(in.ProfileRevision), in.WorkerID, in.RunID, fmt.Sprint(in.RunEpoch),
		in.WorkspaceSpec, fmt.Sprint(in.RequiredSave),
		in.RestoreFromSandboxID,
	}
	if in.ReuseSession || in.SessionID != "" || in.ProjectID != "" {
		fields = append(
			fields,
			in.ProjectID,
			in.SessionID,
			fmt.Sprint(in.ReuseSession),
			fmt.Sprint(in.IdleTTLSeconds),
		)
	}
	if in.BrowserEnabled {
		fields = append(fields, "browserEnabled=true", in.RuntimeImage)
	}
	return strings.Join(fields, "\x1F")
}

func hashRenew(ls Lease, revision int64) string {
	return strings.Join([]string{
		ls.ID, ls.SandboxID, ls.HolderRunID, ls.WorkerID,
		fmt.Sprint(ls.SandboxGeneration), fmt.Sprint(revision),
	}, "\x1F")
}

// PendingReconciliation lists sandboxes whose durable state may diverge from
// the cluster: provisioned pods whose activation failed (Provisioning past
// the grace window), sandboxes mid-release whose pod deletion was not
// confirmed, and active sandboxes past their hard lease deadline.
func (s *Store) PendingReconciliation(
	ctx context.Context,
	provisioningGrace time.Duration,
	limit int,
) ([]Sandbox, error) {
	if limit <= 0 {
		limit = 100
	}
	var out []Sandbox
	err := s.db.WithContext(ctx).
		Where(
			`status = ? AND created_at < clock_timestamp() - ?*interval '1 millisecond'`+
				` OR status = ?`+
				` OR status = ?`+
				` OR (status = ? AND lease_id IN (SELECT id FROM sandbox_lease WHERE status = ? AND hard_expires_at <= clock_timestamp()))`+
				` OR (status = ? AND (idle_expires_at <= clock_timestamp() OR max_expires_at <= clock_timestamp()))`+
				` OR (status IN ? AND (updated_at < clock_timestamp() - ?*interval '1 millisecond' OR lease_id IN (SELECT id FROM sandbox_lease WHERE hard_expires_at <= clock_timestamp())))`+
				` OR (status IN ? AND EXISTS (
					SELECT 1 FROM durable_run_environment env WHERE env.sandbox_id = sandbox.id AND (
						env.status IN ? OR (env.status = ? AND sandbox.status = ? AND (
							(env.generation = sandbox.generation AND env.saved_checkpoint = '' AND sandbox.saved_checkpoint <> '') OR
							(env.generation < sandbox.generation AND env.saved_checkpoint <> '')
						))
					)
				))`,
			SandboxStatusProvisioning, provisioningGrace.Milliseconds(),
			SandboxStatusReleasing,
			SandboxStatusSaveBlocked,
			SandboxStatusActive, LeaseStatusActive,
			SandboxStatusIdle,
			[]string{SandboxStatusIdling, SandboxStatusRebinding}, provisioningGrace.Milliseconds(),
			[]string{SandboxStatusDestroyed, SandboxStatusLost},
			[]string{
				envStatusPreparing,
				envStatusActive,
				envStatusIdle,
			}, envStatusReleased, SandboxStatusDestroyed,
		).
		Order("updated_at, id").
		Limit(limit).
		Find(&out).Error
	return out, err
}

func newID() string {
	return strconv.FormatInt(time.Now().UnixNano(), 10)
}
