package durable

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/telemetry"
)

// PrepareSubmission compiles a run snapshot inside the caller transaction.
type PrepareSubmission func(context.Context, *gorm.DB, execution.SubmissionFacts) (execution.PreparedSubmission, error)

func validateSubmitCommand(cmd execution.SubmitCommand) error {
	if cmd.Owner == "" || strings.TrimSpace(cmd.RequestKey) == "" || len(cmd.RequestKey) > 128 ||
		cmd.RequestHash == "" || cmd.TTL <= 0 || cmd.MaxAttempts < 1 {
		return ErrInvalid
	}
	switch cmd.Kind {
	case execution.SubmitChat:
		if cmd.SessionID == "" || strings.TrimSpace(cmd.Query) == "" {
			return ErrInvalid
		}
	case execution.SubmitApplication:
		input := cmd.ExecutionSpec
		if input.Scope == nil || input.Scope.TenantID == "" || input.Scope.ActorID == "" ||
			input.Scope.TaskID == "" || input.Scope.RoundID == "" ||
			strings.TrimSpace(input.Query) == "" ||
			cmd.TTL < time.Second || cmd.TTL > 24*time.Hour ||
			input.AgentID == "" || input.AgentVersion < 0 {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}

// Submit accepts a run inside the borrowed transaction.
func (tx *Tx) Submit(
	ctx context.Context,
	cmd execution.SubmitCommand,
	prepare PrepareSubmission,
) (result execution.Submission, err error) {
	ctx, span := startSubmitSpan(ctx)
	defer func() { endSubmitSpan(span, result.Run, err) }()
	return tx.submit(ctx, cmd, prepare, "")
}

func (tx *Tx) submit(
	ctx context.Context,
	cmd execution.SubmitCommand,
	prepare PrepareSubmission,
	policyVersion string,
) (execution.Submission, error) {
	if err := validateSubmitCommand(cmd); err != nil {
		return execution.Submission{}, err
	}
	if prepare == nil {
		return execution.Submission{}, ErrInvalid
	}
	scope, scoped := access.FromContext(ctx)
	if scoped && (scope.TenantID == "" || (cmd.Kind == execution.SubmitApplication &&
		(cmd.ExecutionSpec.Scope.TenantID != scope.TenantID || cmd.ExecutionSpec.Scope.ProjectID != scope.ProjectID))) {
		return execution.Submission{}, ErrInvalid
	}
	var run *Run
	created := false
	err := func() error {
		lockTenant := scope.TenantID
		if !scoped && cmd.Kind == execution.SubmitApplication {
			lockTenant = cmd.ExecutionSpec.Scope.TenantID
		}
		if err := tx.db.Exec(
			`SELECT pg_advisory_xact_lock(hashtextextended(?,0))`,
			lockTenant+":"+cmd.Owner+":"+cmd.RequestKey,
		).Error; err != nil {
			return err
		}
		var existing table.Run
		replayQuery := table.TenantQuery(ctx, tx.db).
			Where("owner_id = ? AND request_key = ?", cmd.Owner, cmd.RequestKey)
		if !scoped && cmd.Kind == execution.SubmitApplication {
			replayQuery = replayQuery.Where("tenant_id = ?", cmd.ExecutionSpec.Scope.TenantID)
		}
		err := replayQuery.Take(&existing).Error
		if err == nil {
			if cmd.Kind == execution.SubmitApplication &&
				(existing.TenantID != cmd.ExecutionSpec.Scope.TenantID ||
					existing.ProjectID != cmd.ExecutionSpec.Scope.ProjectID) {
				if strings.TrimSpace(cmd.ExecutionSpec.SessionID) != "" &&
					existing.SessionID == cmd.ExecutionSpec.SessionID {
					return ErrNotFound
				}
				return ErrConflict
			}
			if scoped && existing.ProjectID != scope.ProjectID {
				if cmd.Kind == execution.SubmitChat && existing.SessionID == cmd.SessionID {
					return ErrNotFound
				}
				return ErrConflict
			}
			if existing.RequestHash != cmd.RequestHash {
				return ErrConflict
			}
			run = runFromRow(existing)
			return nil
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		sessionRow, err := lockSubmitSession(ctx, tx.db, cmd)
		if err != nil {
			return err
		}
		sessionID, sessionAgentID := sessionRow.ID, sessionRow.AgentID
		if cmd.Kind == execution.SubmitApplication && cmd.ExecutionSpec.AgentVersion > 0 {
			if sessionRow.PinnedAgentVersion > 0 &&
				sessionRow.PinnedAgentVersion != cmd.ExecutionSpec.AgentVersion {
				return ErrConflict
			}
		} else if sessionRow.PinnedAgentVersion > 0 && cmd.ExpectedAgentVersion != 0 {
			if sessionRow.PinnedAgentVersion != cmd.ExpectedAgentVersion {
				return &RouteChangedError{
					Version: sessionRow.PinnedAgentVersion,
					Bucket:  primaryIfEmpty(sessionRow.RoutingBucket),
				}
			}
			// A promotion can change the bucket without changing the version.
			cmd.RoutingBucket = primaryIfEmpty(sessionRow.RoutingBucket)
		}
		if cmd.RoutingBucket == "" {
			cmd.RoutingBucket = "direct"
		}
		if err = ensureNoActiveRun(table.TenantQuery(ctx, tx.db), cmd.Owner, sessionID); err != nil {
			return err
		}
		version, err := resolveContextPolicy(policyVersion)
		if err != nil {
			return err
		}
		prepared, err := prepare(ctx, tx.db, execution.SubmissionFacts{
			ContextPolicyVersion: version,
			SystemInstruction:    cmd.SystemInstruction,
			PromptManifest:       execution.ClonePromptManifest(cmd.PromptManifest),
			PricingSnapshot:      cmd.PricingSnapshot,
			Skills:               cmd.Skills,
			SubAgents:            cmd.SubAgents,
			Owner:                cmd.Owner,
			SessionID:            sessionID,
			SessionAgentID:       sessionAgentID,
			GoalID:               cmd.GoalID,
			Kind:                 cmd.Kind,
			Query:                cmd.Query,
			ExecutionSpec:        cmd.ExecutionSpec,
			Attachments:          cmd.Attachments,
			Memory:               cmd.Memory,
			MemoryFilter:         cmd.MemoryFilter,
		})
		if err != nil {
			return err
		}
		// Older callers supply the version only through PrepareSubmission.
		if sessionRow.PinnedAgentVersion > 0 &&
			prepared.Spec.ConfigVersion != strconv.FormatInt(sessionRow.PinnedAgentVersion, 10) {
			return &RouteChangedError{
				Version: sessionRow.PinnedAgentVersion,
				Bucket:  primaryIfEmpty(sessionRow.RoutingBucket),
			}
		}
		if err = execution.ValidateAttachments(prepared.Spec.Attachments); err != nil {
			return err
		}
		if err = execution.ValidateAttachments(prepared.UserMessage.Attachments); err != nil {
			return err
		}
		if err = validateContextSnapshot(prepared.ContextSnapshot); err != nil {
			return err
		}
		snapshotData, err := json.Marshal(prepared.ContextSnapshot)
		if err != nil {
			return err
		}
		data, err := json.Marshal(prepared.Spec)
		if err != nil {
			return err
		}
		if cmd.GoalID != "" {
			var goalRow table.Goal
			if err = table.TenantQuery(ctx, tx.db).
				Where("owner_id = ? AND id = ? AND session_id = ? AND status = ?", cmd.Owner, cmd.GoalID, sessionID, GoalActive).
				Take(&goalRow).
				Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					return ErrNotFound
				}
				return err
			}
		}
		id := NewID()
		if err = tx.db.Model(&table.Run{}).Create(map[string]any{
			"id":               id,
			"owner_id":         cmd.Owner,
			"tenant_id":        sessionRow.TenantID,
			"project_id":       sessionRow.ProjectID,
			"session_id":       sessionID,
			"request_key":      cmd.RequestKey,
			"request_hash":     cmd.RequestHash,
			"trace_parent":     telemetry.ExtractTraceParent(ctx),
			"routing_bucket":   cmd.RoutingBucket,
			"spec":             string(data),
			"context_snapshot": string(snapshotData),
			"status":           Queued,
			"deadline": gorm.Expr(
				"clock_timestamp()+?*interval '1 millisecond'",
				cmd.TTL.Milliseconds(),
			),
			"max_attempts": cmd.MaxAttempts,
			"goal_id":      cmd.GoalID,
		}).Error; err != nil {
			return recordError(err)
		}
		if cmd.GoalID != "" {
			tag := table.TenantQuery(ctx, tx.db).Model(&table.Goal{}).
				Where("owner_id = ? AND id = ? AND status = ?", cmd.Owner, cmd.GoalID, GoalActive).
				Update("active_run_id", id)
			if tag.Error != nil {
				return tag.Error
			}
			if tag.RowsAffected != 1 {
				return ErrConflict
			}
		}
		run, err = readRun(tx.db.Where("id = ?", id))
		if err != nil {
			return err
		}
		if err = appendMessage(tx.db, run, "User", prepared.UserMessage); err != nil {
			return err
		}
		if err = emit(ctx, tx.db, id, "RunQueued", map[string]any{"status": Queued}); err != nil {
			return err
		}
		run.EventSeq = 1
		created = true
		return nil
	}()
	if err != nil {
		return execution.Submission{}, err
	}
	return execution.Submission{Run: run, Created: created}, nil
}

// RouteChangedError asks the caller to restart preparation outside the transaction.
type RouteChangedError struct {
	Version int64
	Bucket  string
}

func (*RouteChangedError) Error() string { return "session route changed during submission" }

func (*RouteChangedError) Unwrap() error { return ErrConflict }

// ApplicationSessionID is shared by speculative preparation and locked acceptance.
func ApplicationSessionID(owner string, input execution.ExecutionSpec) string {
	if strings.TrimSpace(input.SessionID) != "" {
		return input.SessionID
	}
	identity, _ := json.Marshal([]string{owner, input.Scope.TenantID, input.Scope.ProjectID, input.Scope.TaskID})
	return "application_" + Hash(identity)
}

func lockSubmitSession(ctx context.Context, tx *gorm.DB, cmd execution.SubmitCommand) (table.Session, error) {
	input := cmd.ExecutionSpec
	application := cmd.Kind == execution.SubmitApplication
	sessionID := cmd.SessionID
	implicit := application && strings.TrimSpace(input.SessionID) == ""
	if application {
		sessionID = ApplicationSessionID(cmd.Owner, input)
		if implicit {
			if err := tx.Exec(
				"SELECT pg_advisory_xact_lock(hashtextextended(?,0))",
				sessionID,
			).Error; err != nil {
				return table.Session{}, err
			}
		}
	}
	var session table.Session
	q := table.TenantQuery(ctx, tx).Where("owner_id = ? AND id = ?", cmd.Owner, sessionID)
	if scope, scoped := access.FromContext(ctx); scoped {
		q = q.Where("project_id = ?", scope.ProjectID)
	}
	err := q.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&session).Error
	if implicit && errors.Is(err, gorm.ErrRecordNotFound) {
		version, bucket := input.AgentVersion, "direct"
		if version == 0 {
			row, err := table.GetAgent(
				tx.Clauses(clause.Locking{Strength: "SHARE"}),
				cmd.Owner,
				input.AgentID,
			)
			if err != nil {
				return session, recordError(err)
			}
			if row.PublishedVersion <= 0 {
				return session, ErrConflict
			}
			version, bucket = row.RouteSession(sessionID)
		}
		session = table.Session{
			ID:                 sessionID,
			OwnerID:            cmd.Owner,
			TenantID:           input.Scope.TenantID,
			ProjectID:          input.Scope.ProjectID,
			AgentID:            input.AgentID,
			Title:              input.Scope.TaskID,
			PinnedAgentVersion: version,
			RoutingBucket:      bucket,
		}
		err = tx.Create(&session).Error
	}
	if err != nil {
		return session, recordError(err)
	}
	if application {
		if session.TenantID != input.Scope.TenantID || session.ProjectID != input.Scope.ProjectID {
			return session, ErrNotFound
		}
		// Explicit application sessions must be forks, never arbitrary chat sessions.
		if (!implicit && session.ParentSessionID == "") || session.AgentID != input.AgentID {
			return session, ErrConflict
		}
	}
	return session, nil
}

func ensureNoActiveRun(tx *gorm.DB, owner, sessionID string) error {
	var active int64
	if err := tx.Model(&table.Run{}).
		Where("owner_id = ? AND session_id = ? AND status IN ?", owner, sessionID, []Status{
			Queued, Running, WaitingClarification, NeedsReview, WaitingExternal,
		}).
		Count(&active).
		Error; err != nil {
		return err
	}
	if active > 0 {
		return ErrConflict
	}
	return nil
}

// Accept runs the unified submit algorithm in a new store-owned transaction.
func (s *Store) Accept(
	ctx context.Context,
	cmd execution.SubmitCommand,
	prepare PrepareSubmission,
) (*Run, bool, error) {
	return s.accept(ctx, cmd, prepare)
}

func (s *Store) accept(
	ctx context.Context,
	cmd execution.SubmitCommand,
	prepare PrepareSubmission,
) (_ *Run, _ bool, err error) {
	ctx, span := startSubmitSpan(ctx)
	var result execution.Submission
	defer func() { endSubmitSpan(span, result.Run, err) }()
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var submitErr error
		result, submitErr = BindTransaction(tx).submit(ctx, cmd, prepare, s.contextPolicyVersion)
		return submitErr
	})
	if err != nil {
		return nil, false, err
	}
	return result.Run, result.Created, nil
}

func startSubmitSpan(ctx context.Context) (context.Context, trace.Span) {
	return otel.Tracer("github.com/FlyTOmeLight/agentic-kit-api/pkg/durable").Start(
		ctx, "durable.submit", trace.WithSpanKind(trace.SpanKindProducer),
	)
}

func endSubmitSpan(span trace.Span, run *Run, err error) {
	if run != nil {
		span.SetAttributes(
			attribute.String("run.id", run.ID),
			attribute.String("session.id", run.SessionID),
			attribute.String("agent.version", run.Spec.ConfigVersion),
			attribute.String("agent.routing_bucket", run.RoutingBucket),
		)
		if manifest := run.Spec.PromptManifest; manifest != nil {
			attrs := []attribute.KeyValue{
				attribute.String("prompt.artifact_id", manifest.ArtifactID),
				attribute.String("prompt.id", manifest.ArtifactID),
				attribute.String("prompt.version_uri", manifest.VersionURI),
				attribute.String("prompt.version", manifest.Version),
				attribute.String("prompt.variables_digest", manifest.VariablesDigest),
			}
			if versionNumber, parseErr := strconv.ParseInt(manifest.Version, 10, 64); parseErr == nil {
				attrs = append(attrs, attribute.Int64("prompt.version_number", versionNumber))
			} else {
				attrs = append(attrs, attribute.String("prompt.version_number", manifest.Version))
			}
			span.SetAttributes(attrs...)
		}
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "submission failed")
	}
	span.End()
}
