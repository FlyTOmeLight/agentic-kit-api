package sandboxcenter

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
)

func newSessionAcquire(t *testing.T, store *Store) AcquireInput {
	t.Helper()
	if err := store.db.Create(&table.Agent{
		ID:        "agent-reuse",
		TenantID:  "tenant",
		ProjectID: "project-1",
		OwnerID:   "owner",
		Name:      "coder",
		Revision:  1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.db.Create(&table.Session{
		ID:        "session",
		TenantID:  "tenant",
		ProjectID: "project-1",
		OwnerID:   "owner",
		AgentID:   "agent-reuse",
		Title:     "Coding",
	}).Error; err != nil {
		t.Fatal(err)
	}
	return AcquireInput{
		TenantID: "tenant", ProjectID: "project-1", SessionID: "session", OwnerID: "owner", WorkerID: "worker",
		ProfileID: "coding", ProfileRevision: 1, RunEpoch: 1, RequiredSave: true, ReuseSession: true,
		IdleTTLSeconds: 120, HardExpiresAt: databaseNow(t, store).Add(time.Hour), maxLifetime: 10 * time.Minute,
	}
}

func workspaceClaim(t *testing.T, store *Store, in AcquireInput, runID string) AcquireInput {
	t.Helper()
	in.RunID, in.RequestKey = runID, "environment-"+runID
	createRunClaim(t, store, in)
	if err := store.db.Exec(
		`UPDATE durable_run SET session_id = ?, spec = ?::jsonb WHERE id = ?`,
		in.SessionID,
		fmt.Sprintf(
			`{"toolsets":["filesystem"],"filesystem":{"provider":"Sandbox","workspace":"/workspace","idleTTLSeconds":%d,"persistWorkspace":%t}}`,
			in.IdleTTLSeconds,
			in.RequiredSave,
		),
		in.RunID,
	).Error; err != nil {
		t.Fatal(err)
	}
	return in
}

func bindWorkspace(t *testing.T, store *Store, in AcquireInput, sb *Sandbox, lease *Lease) (*Sandbox, *Lease) {
	t.Helper()
	ctx := t.Context()
	if sb.Status == SandboxStatusProvisioning {
		if err := store.recordPhysicalIdentity(ctx, sb.ID, "pod-uid", "workspace-uid"); err != nil {
			t.Fatal(err)
		}
		var err error
		lease, _, err = store.ActivateForRun(
			ctx,
			*sb,
			"pod-uid",
			in.RunID,
			in.WorkerID,
			in.RunEpoch,
			in.HardExpiresAt,
		)
		if err != nil {
			t.Fatal(err)
		}
	}
	current, err := store.GetSandbox(ctx, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Status != SandboxStatusRebinding ||
		!lease.HardExpiresAt.Equal(current.MaxExpiresAt.Add(-idleLifetimeMargin)) {
		t.Fatalf("binding did not retain original lifetime: sandbox=%+v lease=%+v", current, lease)
	}
	return current, lease
}

func completeWorkspaceRun(t *testing.T, store *Store, sb *Sandbox, lease *Lease) {
	t.Helper()
	if err := store.db.Create(&table.RunEnvironment{
		ID: lease.ID, RunID: lease.HolderRunID, RunEpoch: lease.HolderRunEpoch, RequestKey: lease.AcquireKey,
		ProfileID: sb.ProfileID, ProfileRevision: sb.ProfileRevision, SandboxID: sb.ID, LeaseID: lease.ID,
		Generation: lease.SandboxGeneration, Status: envStatusActive,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.db.Model(&table.Run{}).
		Where("id = ?", lease.HolderRunID).
		Update("status", "Completed").
		Error; err != nil {
		t.Fatal(err)
	}
}

func releaseOptions(sb *Sandbox, lease *Lease) ReleaseSandboxRequest {
	return ReleaseSandboxRequest{
		ID: sb.ID, LeaseID: lease.ID, Generation: lease.SandboxGeneration,
		IdleTTLSeconds: 120, RunID: lease.HolderRunID, RunEpoch: lease.HolderRunEpoch, WorkerID: lease.WorkerID,
	}
}

func reuseRouter(t *testing.T, store *Store) (*gin.Engine, *Service) {
	t.Helper()
	// The provider still encodes commands and verifies the Guard identity receipt.
	dir := t.TempDir()
	const kubectl = `#!/bin/sh
case "$6:${14}" in
  exec:/browser)
    payload="$(cat)"
    printf '%s\n' "$payload" >> "$TEST_BROWSER_DISPATCH_LOG"
    [ "$7" = -i ] && [ "${12}" = --timeout ] || exit 1
    case "$payload" in
      *'"action":"navigate"'*) exit 1 ;;
      *) printf '200 {"result":{"text":"hello"},"browserSessionId":"session-1"}\n' ;;
    esac ;;
  exec:/command)
    if [ -n "$TEST_DISPATCH_LOG" ]; then printf "dispatch\n" >> "$TEST_DISPATCH_LOG"; fi
    exit 1 ;;
  exec:/idle)
    if [ "$TEST_REJECT_IDLE" = true ]; then printf '409 rejected\n'; exit 1; fi
    payload="$(cat)"
    printf '200 %s,"idle":true}\n' "${payload%?}" ;;
  exec:/admission)
    if [ "$TEST_REJECT_ADMISSION" = true ]; then printf '409 rejected\n'; exit 1; fi
    payload="$(cat)"
    printf '200 %s,"podUid":"%s","accepted":true}\n' "${payload%?}" "${TEST_POD_UID:-pod-uid}" ;;
  apply:*)
    case "$(cat)" in
      *'"kind":"PersistentVolumeClaim"'*) printf '{"metadata":{"uid":"new-workspace-uid"}}\n' ;;
      *'"name":"restore"'*) printf '{"metadata":{"uid":"new-pod-uid"}}\n' ;;
      *'"kind":"Pod"'*) printf '{"metadata":{"uid":"pod-uid"}}\n' ;;
      *) exit 1 ;;
    esac ;;
  wait:*)
    if [ -n "$TEST_READY_BARRIER" ]; then
      touch "$TEST_READY_BARRIER/ready-$$"
      for i in $(seq 1 500); do
        if [ -f "$TEST_READY_BARRIER/activate" ]; then exit 0; fi
        sleep 0.02
      done
      exit 1
    fi ;;
  get:*) printf '{"metadata":{"uid":"pod-uid"},"status":{"containerStatuses":[{"name":"guard","state":{"terminated":{}}}]}}\n' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	provider, err := NewProvider(
		K8sConfig{
			Context:      "test",
			Namespace:    "test",
			GuardImage:   "test",
			BrowserImage: "browser:test",
			MaxLifetime:  10 * time.Minute,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(store, provider)
	router := gin.New()
	NewController(service).RegisterRoutes(router.Group("/v1"))
	return router, service
}

func sandboxRequest(t *testing.T, router *gin.Engine, method, path string, payload any, want int) []byte {
	t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	out := httptest.NewRecorder()
	router.ServeHTTP(out, req)
	if out.Code != want {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, out.Code, want, out.Body.String())
	}
	return out.Body.Bytes()
}

func TestSessionWorkspaceReuseAndGenerationFencing(t *testing.T) {
	store := testStore(t)
	router, service := reuseRouter(t, store)
	ctx := t.Context()
	base := newSessionAcquire(t, store)
	first := workspaceClaim(t, store, base, "run-1")
	sb, lease, err := store.Acquire(ctx, first)
	if err != nil || sb.Status != SandboxStatusProvisioning {
		t.Fatalf("first acquisition: %+v %v", sb, err)
	}
	sb, lease = bindWorkspace(t, store, first, sb, lease)
	sb, err = service.finishRebinding(ctx, *sb, *lease)
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/sandboxes/" + sb.ID
	for range 2 {
		sandboxRequest(t, router, http.MethodPost, path+"/renew", renewRequest{
			LeaseID: lease.ID, Generation: 1, Revision: 2, RequestKey: "renew-2", TTLSeconds: 3600,
		}, http.StatusOK)
	}
	sandboxRequest(t, router, http.MethodPost, path+"/renew", renewRequest{
		LeaseID: lease.ID, Generation: 1, Revision: 2, RequestKey: "changed-key", TTLSeconds: 3600,
	}, http.StatusConflict)
	previousOperation, err := store.BeginOperation(ctx, lease.ID, "read", "command", "hash")
	if err != nil {
		t.Fatal(err)
	}
	completeWorkspaceRun(t, store, sb, lease)
	if _, replay, err := store.Acquire(ctx, first); err != nil || replay.ID != lease.ID {
		t.Fatalf("completed run lost its acquire receipt before release: %+v %v", replay, err)
	}
	second := workspaceClaim(t, store, base, "run-2")
	second.RequestKey = first.RequestKey
	if _, _, err := store.Acquire(ctx, second); !errors.Is(err, ErrNotReady) {
		t.Fatalf("active workspace did not block acquisition: %v", err)
	}
	options := releaseOptions(sb, lease)
	for range 2 {
		var idle Sandbox
		if err := json.Unmarshal(
			sandboxRequest(t, router, http.MethodPost, path+"/release", options, http.StatusOK),
			&idle,
		); err != nil {
			t.Fatal(err)
		}
		if idle.Status != SandboxStatusIdle || idle.LeaseID != lease.ID || idle.IdleExpiresAt == nil ||
			!idle.IdleExpiresAt.Before(*idle.MaxExpiresAt) {
			t.Fatalf("invalid idle receipt: %+v", idle)
		}
	}
	var env table.RunEnvironment
	closed, err := store.GetLease(ctx, lease.ID)
	if err != nil || closed.Status != LeaseStatusClosed {
		t.Fatalf("idle lease: %+v %v", closed, err)
	}
	if err := store.db.Take(&env, "id = ?", lease.ID).Error; err != nil || env.Status != envStatusIdle {
		t.Fatalf("idle environment: %+v %v", env, err)
	}
	// Simultaneous replays must all bind or return the exact same new lease.
	type receipt struct {
		sandbox *Sandbox
		lease   *Lease
		err     error
	}
	start, results := make(chan struct{}), make(chan receipt, 3)
	for range cap(results) {
		go func() {
			<-start
			sandbox, lease, err := store.Acquire(ctx, second)
			results <- receipt{sandbox: sandbox, lease: lease, err: err}
		}()
	}
	close(start)
	var rebound *Sandbox
	var nextLease *Lease
	for range cap(results) {
		got := <-results
		if got.err != nil || got.sandbox.ID != sb.ID || got.sandbox.Status != SandboxStatusRebinding ||
			got.lease.SandboxGeneration != 2 || got.lease.ID == lease.ID || !got.sandbox.MaxExpiresAt.Equal(*sb.MaxExpiresAt) {
			t.Fatalf("hot acquisition: %+v %+v %v", got.sandbox, got.lease, got.err)
		}
		if nextLease != nil && nextLease.ID != got.lease.ID {
			t.Fatalf("replay bound another lease: %s vs %s", got.lease.ID, nextLease.ID)
		}
		rebound, nextLease = got.sandbox, got.lease
	}
	if _, err := service.finishRebinding(ctx, *rebound, *nextLease); err != nil {
		t.Fatal(err)
	}
	if old, replay, err := store.Acquire(
		ctx,
		first,
	); err != nil || old.ID != sb.ID || replay.ID != lease.ID ||
		replay.Status != LeaseStatusClosed {
		t.Fatalf("old acquire replay picked up a different lease: %+v %+v %v", old, replay, err)
	}
	for _, request := range []struct {
		method, suffix string
		body           any
	}{
		{method: http.MethodPost, suffix: "/renew", body: renewRequest{LeaseID: lease.ID, Generation: 1, Revision: 3, RequestKey: "late"}},
		{method: http.MethodPost, suffix: "/operations", body: execRequest{LeaseID: lease.ID, Generation: 1, RequestKey: "late", Script: "echo late"}},
		{method: http.MethodPost, suffix: "/release", body: options},
		{method: http.MethodDelete, suffix: "?leaseId=" + lease.ID + "&generation=1", body: nil},
		{method: http.MethodDelete, suffix: "", body: nil},
		{method: http.MethodPost, suffix: "/renew", body: renewRequest{LeaseID: nextLease.ID, Generation: 1, Revision: 3, RequestKey: "wrong-generation"}},
	} {
		body := sandboxRequest(
			t,
			router,
			request.method,
			path+request.suffix,
			request.body,
			http.StatusConflict,
		)
		if !strings.Contains(string(body), `"Conflict"`) {
			t.Fatalf("expected generation conflict: %s", body)
		}
	}
	sandboxRequest(t, router, http.MethodGet, path+"/operations/"+previousOperation.ID, nil, http.StatusOK)
	sandboxRequest(
		t,
		router,
		http.MethodGet,
		"/v1/sandboxes/another/operations/"+previousOperation.ID,
		nil,
		http.StatusNotFound,
	)
}

func activeSessionWorkspace(t *testing.T, service *Service, in AcquireInput) (*Sandbox, *Lease) {
	t.Helper()
	sb, lease, err := service.store.Acquire(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	sb, lease = bindWorkspace(t, service.store, in, sb, lease)
	sb, err = service.finishRebinding(t.Context(), *sb, *lease)
	if err != nil {
		t.Fatal(err)
	}
	return sb, lease
}

func TestSessionWorkspaceTransitionalFailure(t *testing.T) {
	for _, state := range []string{SandboxStatusIdling, SandboxStatusRebinding} {
		for _, recovery := range []string{"guard failure", "reconciler"} {
			t.Run(state+"/"+recovery, func(t *testing.T) {
				store := testStore(t)
				_, service := reuseRouter(t, store)
				ctx := t.Context()
				base := newSessionAcquire(t, store)
				first := workspaceClaim(t, store, base, "run-1")
				sb, lease := activeSessionWorkspace(t, service, first)
				completeWorkspaceRun(t, store, sb, lease)
				second := workspaceClaim(t, store, base, "run-2")
				var err error
				if state == SandboxStatusIdling {
					sb, lease, err = store.beginRelease(ctx, releaseOptions(sb, lease))
					if err != nil || sb.Status != state {
						t.Fatalf("enter %s: %+v %v", state, sb, err)
					}
					if _, _, err := store.Acquire(ctx, second); !errors.Is(err, ErrNotReady) {
						t.Fatalf("workspace bound before idle confirmation: %v", err)
					}
				} else {
					if _, err := service.ReleaseWithOptions(
						ctx,
						releaseOptions(sb, lease),
					); err != nil {
						t.Fatal(err)
					}
					sb, lease, err = store.Acquire(ctx, second)
					if err != nil || sb.Status != state {
						t.Fatalf("enter %s: %+v %v", state, sb, err)
					}
				}
				if recovery == "reconciler" {
					if err := store.db.Model(&Sandbox{}).Where("id = ?", sb.ID).
						UpdateColumn("updated_at", databaseNow(t, store).Add(-time.Minute)).
						Error; err != nil {
						t.Fatal(err)
					}
					NewReconciler(
						store,
						service.provider,
						ReconcilerConfig{ProvisioningGrace: time.Second},
						nil,
					).Sweep(ctx)
				} else if state == SandboxStatusIdling {
					t.Setenv("TEST_REJECT_IDLE", "true")
					if _, err := service.ReleaseWithOptions(
						ctx,
						releaseOptions(sb, lease),
					); err != nil {
						t.Fatal(err)
					}
				} else {
					t.Setenv("TEST_REJECT_ADMISSION", "true")
					if _, err := service.finishRebinding(
						ctx,
						*sb,
						*lease,
					); !errors.Is(
						err,
						ErrNotReady,
					) {
						t.Fatalf("admission rejection: %v", err)
					}
				}
				blocked, err := store.GetSandbox(ctx, sb.ID)
				if err != nil || blocked.Status != SandboxStatusSaveBlocked ||
					blocked.IdleExpiresAt != nil {
					t.Fatalf("failed %s did not converge: %+v %v", state, blocked, err)
				}
				if state == SandboxStatusIdling {
					err = store.confirmIdle(ctx, *sb, *lease)
				} else {
					err = store.confirmRebinding(ctx, *sb, *lease)
				}
				if !errors.Is(err, ErrConflict) {
					t.Fatalf("late confirmation overrode recovery: %v", err)
				}
			})
		}
	}
}

func TestExpiredSessionWorkspaceRestoresOnlyTheSavedGeneration(t *testing.T) {
	t.Run("expired", func(t *testing.T) { assertWorkspaceRestore(t, false) })
	t.Run("browser capability changed", func(t *testing.T) { assertWorkspaceRestore(t, true) })
}

func assertWorkspaceRestore(t *testing.T, browser bool) {
	store := testStore(t).WithBrowserEnabled(browser)
	_, service := reuseRouter(t, store)
	ctx := t.Context()
	base := newSessionAcquire(t, store)
	first := workspaceClaim(t, store, base, "run-1")
	sb, lease := activeSessionWorkspace(t, service, first)
	firstLease := lease.ID
	completeWorkspaceRun(t, store, sb, lease)
	if _, err := service.ReleaseWithOptions(ctx, releaseOptions(sb, lease)); err != nil {
		t.Fatal(err)
	}
	second := workspaceClaim(t, store, base, "run-2")
	sb, lease = activeSessionWorkspace(t, service, second)
	if sb.Generation != 2 {
		t.Fatalf("generation = %d, want 2", sb.Generation)
	}
	completeWorkspaceRun(t, store, sb, lease)
	idle, err := service.ReleaseWithOptions(ctx, releaseOptions(sb, lease))
	if err != nil || idle.Status != SandboxStatusIdle {
		t.Fatalf("second idle: %+v %v", idle, err)
	}
	if !browser {
		if err := store.db.Exec(
			"UPDATE sandbox SET idle_expires_at = clock_timestamp() - interval '1 second' WHERE id = ?",
			sb.ID,
		).Error; err != nil {
			t.Fatal(err)
		}
	}
	third := workspaceClaim(t, store, base, "run-3")
	third.RequestKey = first.RequestKey
	if browser {
		third.BrowserEnabled, third.RuntimeImage = true, "browser:test"
		setBrowserClaim(t, store, third.RunID, "/workspace")
	}
	for range 2 {
		if _, _, err := store.Acquire(ctx, third); !errors.Is(err, ErrSaveBlocked) {
			t.Fatalf("acquired before expired workspace saved: %v", err)
		}
	}
	blocked, err := store.GetSandbox(ctx, sb.ID)
	if err != nil || blocked.Status != SandboxStatusSaveBlocked {
		t.Fatalf("acquire did not commit save intent: %+v %v", blocked, err)
	}
	if err := store.confirmStopped(ctx, *blocked); err != nil {
		t.Fatal(err)
	}
	blocked, err = store.GetSandbox(ctx, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	const checkpoint = "sha256:0000000000000000000000000000000000000000000000000000000000000001:0000000000000000000000000000000000000000000000000000000000000002"
	if err := store.db.Model(&table.RunEnvironment{}).Where("id = ?", firstLease).
		Updates(map[string]any{"status": envStatusReleased, "saved_checkpoint": checkpoint}).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.confirmRequiredSave(
		ctx,
		sb.ID,
		blocked.Generation,
		blocked.Version,
		checkpoint,
	); err != nil {
		t.Fatal(err)
	}
	if err := store.ConfirmDestroyed(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingReconciliation(ctx, time.Minute, 10)
	if err != nil || len(pending) != 1 || pending[0].ID != sb.ID {
		t.Fatalf("destroyed sandbox with idle environments not rescanned: %+v %v", pending, err)
	}
	NewReconciler(store, service.provider, ReconcilerConfig{}, nil).Sweep(ctx)
	for id, want := range map[string]string{firstLease: "", lease.ID: checkpoint} {
		var env table.RunEnvironment
		if err := store.db.Take(
			&env,
			"id = ?",
			id,
		).Error; err != nil || env.Status != envStatusReleased ||
			env.SavedCheckpoint != want {
			t.Fatalf("wrong checkpoint for %s: %+v %v", id, env, err)
		}
	}
	if pending, err := store.PendingReconciliation(ctx, time.Minute, 10); err != nil || len(pending) != 0 {
		t.Fatalf("settled workspace still pending: %+v %v", pending, err)
	}
	cold, coldLease, err := store.Acquire(ctx, third)
	if err != nil || cold.ID == sb.ID || cold.Status != SandboxStatusProvisioning ||
		cold.RestoreFromSandboxID != "" || cold.AutoRestoreFromSandboxID != sb.ID || cold.ResumeCheckpoint != checkpoint ||
		cold.BrowserEnabled != browser || cold.RuntimeImage != third.RuntimeImage {
		t.Fatalf("automatic cold restore: %+v %v", cold, err)
	}
	service.WithCheckpoints(CheckpointConfig{Image: "test-checkpoint", StorePVC: "test-store"})
	t.Setenv("TEST_POD_UID", "new-pod-uid")
	if _, err := service.provision(ctx, cold, acquireRequest{
		RunID:      third.RunID,
		RunEpoch:   third.RunEpoch,
		WorkerID:   third.WorkerID,
		RequestKey: third.RequestKey,
		TTLSeconds: 3600,
	}); err != nil {
		t.Fatal(err)
	}
	cold, coldLease, err = store.Acquire(ctx, third)
	if err != nil || cold.PodUID != "new-pod-uid" || cold.WorkspaceUID != "new-workspace-uid" ||
		cold.Status != SandboxStatusRebinding {
		t.Fatalf("cold restore did not provision a new workspace: %+v %v", cold, err)
	}
	if _, err := service.finishRebinding(ctx, *cold, *coldLease); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		fresh, replay, err := store.Acquire(ctx, third)
		if err != nil || fresh.ID != cold.ID || replay.ID != coldLease.ID ||
			acquiredView(fresh, replay).ResolvedRestoreSandboxID != sb.ID {
			t.Fatalf("restored source missing from acquire receipt: %+v %+v %v", fresh, replay, err)
		}
	}
	old, replay, err := store.Acquire(ctx, first)
	if err != nil || old.ID != sb.ID || replay.ID != firstLease ||
		acquiredView(old, replay).ResolvedRestoreSandboxID != "" {
		t.Fatalf("old receipt changed after automatic restore: %+v %+v %v", old, replay, err)
	}
}

func TestSessionWorkspaceEvaluationKeysAreLeaseScoped(t *testing.T) {
	store := testStore(t)
	_, service := reuseRouter(t, store)
	ctx := t.Context()
	base := newSessionAcquire(t, store)

	var sandboxID string
	operationIDs := make(map[string]bool)
	for generation, runID := range []string{"eval-run-1", "eval-run-2", "eval-run-3"} {
		in := workspaceClaim(t, store, base, runID)
		sb, lease := activeSessionWorkspace(t, service, in)
		if generation == 0 {
			sandboxID = sb.ID
		}
		if sb.ID != sandboxID || sb.Generation != int64(generation+1) {
			t.Fatalf("evaluation did not reuse the workspace: %+v", sb)
		}
		createEvaluationBinding(t, store, lease, in.OwnerID, "false")
		if err := store.db.Exec(
			`UPDATE durable_run SET status = 'Completed', lease_until = NULL, worker_id = '',
			evaluation_worker_id = ?, evaluation_deadline = clock_timestamp() + interval '1 minute'
			WHERE id = ?`,
			lease.WorkerID,
			runID,
		).Error; err != nil {
			t.Fatal(err)
		}
		key := "eval-" + sandboxID
		if generation == 2 {
			key = "eval-" + lease.ID
		}
		claim := EvaluationClaim{WorkerID: lease.WorkerID, Epoch: 1}
		op, err := store.BeginOperation(ctx, lease.ID, key, "command", payloadHashOf("false"), claim)
		if err != nil || op.LeaseID != lease.ID || operationIDs[op.ID] {
			t.Fatalf("evaluation operation for generation %d: %+v %v", sb.Generation, op, err)
		}
		operationIDs[op.ID] = true
		if err := store.MarkDispatchStarted(ctx, op.ID, "guard:"+sb.PodUID, claim); err != nil {
			t.Fatal(err)
		}
		if err := store.CompleteOperation(ctx, op.ID, nil, "", ""); err != nil {
			t.Fatal(err)
		}
		for _, replayKey := range []string{"eval-" + sandboxID, "eval-" + lease.ID} {
			replay, err := store.BeginOperation(
				ctx,
				lease.ID,
				replayKey,
				"command",
				payloadHashOf("false"),
				claim,
			)
			if err != nil || replay.ID != op.ID || replay.Status != OpStatusSucceeded {
				t.Fatalf("evaluation replay with %s: %+v %v", replayKey, replay, err)
			}
		}
		release := releaseOptions(sb, lease)
		release.EvaluationWorkerID, release.EvaluationEpoch = claim.WorkerID, claim.Epoch
		idle, err := service.ReleaseWithOptions(ctx, release)
		if err != nil || idle.Status != SandboxStatusIdle {
			t.Fatalf("idle after evaluation: %+v %v", idle, err)
		}
	}
}

func TestSingleUseWorkspaceReleaseWithoutLeaseOptions(t *testing.T) {
	store := testStore(t)
	router, _ := reuseRouter(t, store)
	ctx := t.Context()
	for _, method := range []string{http.MethodDelete, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			in := AcquireInput{
				OwnerID:       "owner",
				TenantID:      "tenant",
				RequestKey:    "single-" + method,
				ProfileID:     "coding",
				WorkerID:      "worker",
				RunID:         "run-" + method,
				RunEpoch:      1,
				RequiredSave:  true,
				HardExpiresAt: databaseNow(t, store).Add(time.Hour),
			}
			createRunClaim(t, store, in)
			sb, _, err := store.Acquire(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.recordPhysicalIdentity(ctx, sb.ID, "pod-uid", "workspace-uid"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.ActivateForRun(
				ctx,
				*sb,
				"pod-uid",
				in.RunID,
				in.WorkerID,
				in.RunEpoch,
				in.HardExpiresAt,
			); err != nil {
				t.Fatal(err)
			}
			path := "/v1/sandboxes/" + sb.ID
			var payload any
			if method == http.MethodPost {
				path += "/release"
				payload = ReleaseSandboxRequest{}
			}
			var blocked Sandbox
			if err := json.Unmarshal(
				sandboxRequest(t, router, method, path, payload, http.StatusOK),
				&blocked,
			); err != nil {
				t.Fatal(err)
			}
			if blocked.Status != SandboxStatusSaveBlocked || blocked.StoppedAt == nil {
				t.Fatalf("single-use save intent: %+v", blocked)
			}
		})
	}
}

func workspaceAcquireRequest(in AcquireInput) acquireRequest {
	return acquireRequest{
		TenantID: in.TenantID, ProjectID: in.ProjectID, SessionID: in.SessionID,
		OwnerID: in.OwnerID, ProfileID: in.ProfileID, RequiredSave: in.RequiredSave,
		RunID: in.RunID, RunEpoch: in.RunEpoch, WorkerID: in.WorkerID, RequestKey: in.RequestKey,
		ReuseSession: in.ReuseSession, IdleTTLSeconds: in.IdleTTLSeconds, TTLSeconds: 3600,
	}
}

func TestSingleUseEvaluationKeyUpgradeReplaysReceipt(t *testing.T) {
	for _, status := range []string{OpStatusSucceeded, OpStatusUnknown, OpStatusDispatchStarted, OpStatusFailed, OpStatusPending} {
		t.Run(status, func(t *testing.T) {
			store := testStore(t)
			router, service := reuseRouter(t, store)
			dispatchLog := filepath.Join(t.TempDir(), "dispatch")
			t.Setenv("TEST_DISPATCH_LOG", dispatchLog)
			base := newSessionAcquire(t, store)
			base.RequiredSave, base.ReuseSession, base.IdleTTLSeconds = false, false, 0
			in := workspaceClaim(t, store, base, "legacy")
			var view sandboxView
			if err := json.Unmarshal(sandboxRequest(t, router, http.MethodPost, "/v1/sandboxes",
				workspaceAcquireRequest(in), http.StatusOK), &view); err != nil {
				t.Fatal(err)
			}
			if view.Sandbox.Reusable {
				t.Fatal("unexpected view.Sandbox.Reusable")
			}
			lease := view.Lease
			createEvaluationBinding(t, store, lease, in.OwnerID, "false")
			if err := store.db.Exec(
				`UPDATE durable_run SET status = 'Completed', worker_id = '', lease_until = NULL,
				evaluation_worker_id = ?, evaluation_deadline = clock_timestamp() + interval '1 minute' WHERE id = ?`,
				in.WorkerID,
				in.RunID,
			).Error; err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			claim := EvaluationClaim{WorkerID: in.WorkerID, Epoch: 1}
			op, err := store.BeginOperation(
				ctx,
				lease.ID,
				"eval-"+view.Sandbox.ID,
				"command",
				payloadHashOf("false"),
				claim,
			)
			if err := err; err != nil {
				t.Fatal(err)
			}
			if status != OpStatusPending {
				if err := store.MarkDispatchStarted(
					ctx,
					op.ID,
					"guard:"+view.Sandbox.PodUID,
					claim,
				); err != nil {
					t.Fatal(err)
				}
			}
			switch status {
			case OpStatusSucceeded:
				if err := store.CompleteOperation(ctx, op.ID, nil, "legacy result", ""); err != nil {
					t.Fatal(err)
				}
			case OpStatusFailed:
				exit := 1
				if err := store.CompleteOperation(ctx, op.ID, &exit, "", "command failed"); err != nil {
					t.Fatal(err)
				}
			case OpStatusUnknown:
				if err := store.MarkOperationUnknown(ctx, op.ID, "lost response"); err != nil {
					t.Fatal(err)
				}
			}
			key := "eval-" + lease.ID
			var replay *Operation
			if status == OpStatusPending {
				replay, err = store.BeginOperation(
					ctx,
					lease.ID,
					key,
					"command",
					payloadHashOf("false"),
					claim,
				)
			} else {
				replay, err = service.ExecCommand(ctx, view.Sandbox.ID, key, "false", claim)
			}
			if status == OpStatusUnknown || status == OpStatusDispatchStarted {
				if !errors.Is(err, ErrOutcomeUnknown) {
					t.Fatalf("error = %v, want %v", err, ErrOutcomeUnknown)
				}
			} else {
				if err := err; err != nil {
					t.Fatal(err)
				}
			}
			if replay == nil {
				t.Fatal("missing replay")
			}
			if replay.ID != op.ID {
				t.Fatalf("got %v, want %v", replay.ID, op.ID)
			}
			if replay.Status != status {
				t.Fatalf("got %v, want %v", replay.Status, status)
			}
			var count int64
			if err := store.db.Model(&Operation{}).
				Where("lease_id = ?", lease.ID).
				Count(&count).
				Error; err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("got %v, want %v", count, 1)
			}
			_, err = os.Stat(dispatchLog)
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("error = %v, want %v", err, os.ErrNotExist)
			}
		})
	}
}

func TestIdleReleaseRequiresCompletedRun(t *testing.T) {
	store := testStore(t)
	router, service := reuseRouter(t, store)
	in := workspaceClaim(t, store, newSessionAcquire(t, store), "idle-release")
	sb, lease := activeSessionWorkspace(t, service, in)
	options := releaseOptions(sb, lease)
	options.IdleTTLSeconds = 300
	for _, status := range []string{"Failed", "Canceled", "Blocked", "Running"} {
		t.Run(status, func(t *testing.T) {
			if err := store.db.Model(&table.Run{}).
				Where("id = ?", in.RunID).
				Update("status", status).
				Error; err != nil {
				t.Fatal(err)
			}
			body := sandboxRequest(
				t,
				router,
				http.MethodPost,
				"/v1/sandboxes/"+sb.ID+"/release",
				options,
				http.StatusConflict,
			)
			if !strings.Contains(string(body), "Conflict") {
				t.Fatalf("unexpected response: %s", string(body))
			}
			current, err := store.GetSandbox(t.Context(), sb.ID)
			if err := err; err != nil {
				t.Fatal(err)
			}
			if current.Status != SandboxStatusActive {
				t.Fatalf("got %v, want %v", current.Status, SandboxStatusActive)
			}
		})
	}
}

func TestConcurrentColdAcquireReplaysOriginalLease(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reuse=%t", reuse), func(t *testing.T) {
			store := testStore(t)
			router, _ := reuseRouter(t, store)
			barrier := t.TempDir()
			t.Setenv("TEST_READY_BARRIER", barrier)
			base := newSessionAcquire(t, store)
			if !reuse {
				base.ReuseSession, base.IdleTTLSeconds, base.RequiredSave = false, 0, false
			}
			in := workspaceClaim(t, store, base, "concurrent-cold")
			body, err := json.Marshal(workspaceAcquireRequest(in))
			if err := err; err != nil {
				t.Fatal(err)
			}
			responses := make(chan *httptest.ResponseRecorder, 2)
			for range 2 {
				go func() {
					req := httptest.NewRequestWithContext(
						t.Context(),
						http.MethodPost,
						"/v1/sandboxes",
						bytes.NewReader(body),
					)
					req.Header.Set("Content-Type", "application/json")
					out := httptest.NewRecorder()
					router.ServeHTTP(out, req)
					responses <- out
				}()
			}
			ready := false
			for until := time.Now().Add(5 * time.Second); time.Now().Before(until); time.Sleep(10 * time.Millisecond) {
				waiters, _ := filepath.Glob(filepath.Join(barrier, "ready-*"))
				if len(waiters) == 2 {
					ready = true
					break
				}
			}
			if err := os.WriteFile(filepath.Join(barrier, "activate"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			first, second := <-responses, <-responses
			if first.Code != http.StatusOK {
				t.Fatal(first.Body.String())
			}
			if second.Code != http.StatusOK {
				t.Fatal(second.Body.String())
			}
			if !ready {
				t.Fatal("both requests must reach the provisioning readiness check")
			}
			if second.Body.String() != first.Body.String() {
				t.Fatalf("got %v, want %v", second.Body.String(), first.Body.String())
			}
			var view sandboxView
			if err := json.Unmarshal(first.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			if view.Sandbox.Status != SandboxStatusActive {
				t.Fatalf("got %v, want %v", view.Sandbox.Status, SandboxStatusActive)
			}
			if view.Lease.ID == "" {
				t.Fatal("empty view.Lease.ID")
			}
			var count int64
			if err := store.db.Model(&Lease{}).
				Where("holder_run_id = ?", in.RunID).
				Count(&count).
				Error; err != nil {
				t.Fatal(err)
			}
			if count != 1 {
				t.Fatalf("got %v, want %v", count, 1)
			}
		})
	}
}

func TestTemporarySessionWorkspaceStaysHotAcrossRuns(t *testing.T) {
	store := testStore(t)
	router, _ := reuseRouter(t, store)
	base := newSessionAcquire(t, store)
	base.RequiredSave, base.IdleTTLSeconds = false, 300
	first := workspaceClaim(t, store, base, "temporary-first")
	var previous sandboxView
	if err := json.Unmarshal(sandboxRequest(t, router, http.MethodPost, "/v1/sandboxes",
		workspaceAcquireRequest(first), http.StatusOK), &previous); err != nil {
		t.Fatal(err)
	}
	completeWorkspaceRun(t, store, previous.Sandbox, previous.Lease)
	options := releaseOptions(previous.Sandbox, previous.Lease)
	options.IdleTTLSeconds = 300
	sandboxRequest(
		t,
		router,
		http.MethodPost,
		"/v1/sandboxes/"+previous.Sandbox.ID+"/release",
		options,
		http.StatusOK,
	)
	second := workspaceClaim(t, store, base, "temporary-second")
	var current sandboxView
	if err := json.Unmarshal(sandboxRequest(t, router, http.MethodPost, "/v1/sandboxes",
		workspaceAcquireRequest(second), http.StatusOK), &current); err != nil {
		t.Fatal(err)
	}
	if !current.Reused {
		t.Fatal("unexpected current.Reused")
	}
	if current.Sandbox.RequiredSave {
		t.Fatal("unexpected current.Sandbox.RequiredSave")
	}
	if current.Sandbox.ID != previous.Sandbox.ID {
		t.Fatalf("got %v, want %v", current.Sandbox.ID, previous.Sandbox.ID)
	}
	if current.Sandbox.PodUID != previous.Sandbox.PodUID {
		t.Fatalf("got %v, want %v", current.Sandbox.PodUID, previous.Sandbox.PodUID)
	}
	if current.Lease.ID == previous.Lease.ID {
		t.Fatalf("the new generation reused lease %s", current.Lease.ID)
	}
	if current.Lease.SandboxGeneration != 2 {
		t.Fatalf("got %v, want %v", current.Lease.SandboxGeneration, 2)
	}
}

func TestProvisionAndWorkspaceHandleAlreadyExists(t *testing.T) {
	dir := t.TempDir()
	const kubectl = `#!/bin/sh
case "$6" in
  apply)
    body="$(cat)"
    case "$body" in
      *'"kind":"PersistentVolumeClaim"'*)
        printf 'Error from server (AlreadyExists): persistentvolumeclaims "workspace-sb-race" already exists\n' >&2
        exit 1 ;;
      *'"kind":"Pod"'*)
        printf 'Error from server (AlreadyExists): pods "sandbox-sb-race" already exists\n' >&2
        exit 1 ;;
    esac
    exit 1 ;;
  get)
    if [ "$TEST_GET_EMPTY" = true ]; then exit 0; fi
    case "$7" in
      persistentvolumeclaims)
        printf '{"metadata":{"uid":"pvc-existing-uid","labels":{"sandbox-center/id":"%s","app.kubernetes.io/managed-by":"sandbox-center"}}}\n' "${TEST_LABEL_ID:-sb-race}" ;;
      pods)
        printf '{"metadata":{"uid":"pod-existing-uid","labels":{"sandbox-center/id":"%s","app.kubernetes.io/managed-by":"sandbox-center"}}}\n' "${TEST_LABEL_ID:-sb-race}" ;;
      *) exit 1 ;;
    esac ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	provider, err := NewProvider(K8sConfig{Context: "test", Namespace: "test", GuardImage: "test"})
	if err != nil {
		t.Fatal(err)
	}
	sb := Sandbox{ID: "sb-race", RequiredSave: true, ProfileID: "coding"}
	adm := admissionRequest{
		SandboxID: "sb-race", RunID: "run-1", WorkerID: "w-1", Epoch: 1,
		LeaseID: "pending", FencingToken: 1, AdmissionEpoch: 1, Generation: 1,
		RuntimeBootID: "sb-race", Revision: 1, Deadline: time.Now().Add(time.Minute), RequestKey: "rk-1",
	}
	pvcUID, err := provider.ensureWorkspace(t.Context(), sb)
	if err != nil || pvcUID != "pvc-existing-uid" {
		t.Fatalf("ensureWorkspace AlreadyExists = %q, err = %v", pvcUID, err)
	}
	podUID, err := provider.Provision(t.Context(), sb, adm, CheckpointConfig{})
	if err != nil || podUID != "pod-existing-uid" {
		t.Fatalf("Provision AlreadyExists = %q, err = %v", podUID, err)
	}
	// Ownership label mismatch MUST still be rejected.
	t.Setenv("TEST_LABEL_ID", "sb-other")
	if _, err := provider.Provision(t.Context(), sb, adm, CheckpointConfig{}); err == nil {
		t.Fatal("expected error when AlreadyExists pod belongs to another sandbox")
	}
	// If the object disappeared between AlreadyExists and GET (empty output),
	// MUST NOT return a stale prior PodUID/WorkspaceUID as newly observed success.
	t.Setenv("TEST_LABEL_ID", "sb-race")
	t.Setenv("TEST_GET_EMPTY", "true")
	sbWithPriorUID := sb
	sbWithPriorUID.PodUID = "previous-pod"
	sbWithPriorUID.WorkspaceUID = "previous-pvc"
	if uid, err := provider.ensureWorkspace(t.Context(), sbWithPriorUID); err == nil {
		t.Fatalf("ensureWorkspace returned stale uid %q when PVC disappeared", uid)
	}
	if uid, err := provider.Provision(t.Context(), sbWithPriorUID, adm, CheckpointConfig{}); err == nil {
		t.Fatalf("Provision returned stale uid %q when Pod disappeared", uid)
	}
}

func TestReusableRenewReplayPreservesMicrosecondDeadline(t *testing.T) {
	store := testStore(t)
	dir := t.TempDir()
	deadlineLog := filepath.Join(dir, "deadlines.log")
	const kubectl = `#!/bin/sh
case "$6:${14}" in
  exec:/admission)
    payload="$(cat)"
    rev="$(printf '%s' "$payload" | sed -n 's/.*"revision":\([0-9]*\).*/\1/p')"
    dl="$(printf '%s' "$payload" | sed -n 's/.*"deadline":"\([^"]*\)".*/\1/p')"
    if [ "$rev" = "2" ]; then
      if [ -f "$TEST_DEADLINE_LOG" ]; then
        prev="$(cat "$TEST_DEADLINE_LOG")"
        if [ "$prev" != "$dl" ]; then
          printf '409 same revision with different parameters: prev=%s got=%s\n' "$prev" "$dl"
          exit 1
        fi
      else
        printf '%s' "$dl" > "$TEST_DEADLINE_LOG"
      fi
    fi
    printf '200 %s,"podUid":"pod-uid","accepted":true}\n' "${payload%?}" ;;
  apply:*)
    case "$(cat)" in
      *'"kind":"PersistentVolumeClaim"'*) printf '{"metadata":{"uid":"ws-uid"}}\n' ;;
      *'"kind":"Pod"'*) printf '{"metadata":{"uid":"pod-uid"}}\n' ;;
      *) exit 1 ;;
    esac ;;
  wait:*) exit 0 ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_DEADLINE_LOG", deadlineLog)
	provider, err := NewProvider(
		K8sConfig{
			Context:      "test",
			Namespace:    "test",
			GuardImage:   "test",
			BrowserImage: "browser:test",
			MaxLifetime:  time.Hour,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(store, provider)
	router := gin.New()
	NewController(service).RegisterRoutes(router.Group("/v1"))

	base := newSessionAcquire(t, store)
	base.RequiredSave, base.IdleTTLSeconds = false, 300
	first := workspaceClaim(t, store, base, "renew-precision")
	acqReq := workspaceAcquireRequest(first)
	acqReq.TTLSeconds = 60
	var view sandboxView
	if err := json.Unmarshal(sandboxRequest(t, router, http.MethodPost, "/v1/sandboxes",
		acqReq, http.StatusOK), &view); err != nil {
		t.Fatal(err)
	}
	renewBody := renewRequest{
		LeaseID: view.Lease.ID, Generation: view.Sandbox.Generation,
		Revision: 2, RequestKey: "renew-2", TTLSeconds: 180,
	}
	var firstRenew, replayRenew Lease
	if err := json.Unmarshal(sandboxRequest(t, router, http.MethodPost,
		"/v1/sandboxes/"+view.Sandbox.ID+"/renew", renewBody, http.StatusOK), &firstRenew); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(sandboxRequest(t, router, http.MethodPost,
		"/v1/sandboxes/"+view.Sandbox.ID+"/renew", renewBody, http.StatusOK), &replayRenew); err != nil {
		t.Fatal(err)
	}
	if !firstRenew.HardExpiresAt.Equal(replayRenew.HardExpiresAt) {
		t.Fatalf("renew replay deadline drifted: first=%v replay=%v",
			firstRenew.HardExpiresAt, replayRenew.HardExpiresAt)
	}
}
