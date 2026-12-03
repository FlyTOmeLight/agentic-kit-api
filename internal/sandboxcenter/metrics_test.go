package sandboxcenter

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestSaveMetricsCommittedSuccessAndReplay(t *testing.T) {
	for _, mode := range []string{"hostpath", "pvc"} {
		t.Run(mode, func(t *testing.T) {
			store := testStore(t)
			ctx := t.Context()
			service, metrics, registry, sandbox, dir := saveMetricsFixture(t, store, mode)
			checkpoint := fmt.Sprintf("sha256:%064x:%064x", 1, 2)
			writeSavePod(t, dir, sandbox, "saver", "Succeeded", "")
			writeSavePod(t, dir, sandbox, "verify", "Succeeded", "checkpoint: "+checkpoint)
			writeSaveResult(t, dir, "checkpoint: "+checkpoint)

			if err := store.db.Exec(
				`CREATE FUNCTION reject_save_metrics() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN RAISE EXCEPTION 'forced save commit failure'; END $$`,
			).Error; err != nil {
				t.Fatal(err)
			}
			dropTrigger := func() error {
				return store.db.Exec("DROP FUNCTION IF EXISTS reject_save_metrics() CASCADE").Error
			}
			t.Cleanup(func() {
				if err := dropTrigger(); err != nil {
					t.Error(err)
				}
			})
			if err := store.db.Exec(`CREATE CONSTRAINT TRIGGER reject_save_metrics AFTER UPDATE ON sandbox
				DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.saved_checkpoint <> '')
				EXECUTE FUNCTION reject_save_metrics()`).Error; err != nil {
				t.Fatal(err)
			}
			succeeded := metrics.total.WithLabelValues(mode, "succeeded")
			if err := service.save(
				ctx,
				sandbox,
				metrics,
			); err == nil ||
				!strings.Contains(err.Error(), "forced save commit failure") {
				t.Fatalf("expected forced rollback, got %v", err)
			}
			if testutil.ToFloat64(succeeded) != 0 || saveHistogramCount(t, registry, mode, 0) != 0 {
				t.Fatal("rolled-back confirmation counted as saved")
			}
			assertSaveStillBlocked(t, store, sandbox.ID)
			if err := dropTrigger(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := service.save(ctx, sandbox, metrics); err != nil {
					t.Fatal(err)
				}
			}
			if testutil.ToFloat64(succeeded) != 1 || saveHistogramCount(t, registry, mode, 5) != 1 {
				t.Fatal("commit and replay of a save should count exactly once")
			}
		})
	}
}

func TestHostPathSaveMetricsRejectMalformedSuccess(t *testing.T) {
	for _, tc := range []struct {
		name, logs string
		wantErr    error
	}{
		{name: "missing checkpoint", logs: "packed workspace", wantErr: ErrNotReady},
		{name: "invalid checkpoint", logs: "checkpoint: sha256:invalid:invalid", wantErr: ErrInvalidInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := testStore(t)
			service, metrics, registry, sandbox, dir := saveMetricsFixture(t, store, "hostpath")
			writeSavePod(t, dir, sandbox, "saver", "Succeeded", "")
			writeSaveResult(t, dir, tc.logs)
			for range 2 {
				if err := service.save(t.Context(), sandbox, metrics); !errors.Is(err, tc.wantErr) {
					t.Fatalf("save result = %v, want %v", err, tc.wantErr)
				}
				assertSaveStillBlocked(t, store, sandbox.ID)
			}
			if got := testutil.ToFloat64(
				metrics.total.WithLabelValues("hostpath", "failed_attempt"),
			); got != 1 {
				t.Fatalf("failed_attempt = %v, want 1 for two passes over the same Pod", got)
			}
			if saveHistogramCount(t, registry, "hostpath", 0) != 0 {
				t.Fatal("malformed checkpoint was counted as a successful save")
			}
		})
	}
}

func TestSaveMetricsFailuresAndRetries(t *testing.T) {
	for _, mode := range []string{"hostpath", "pvc"} {
		t.Run(mode, func(t *testing.T) {
			store := testStore(t)
			ctx := t.Context()
			service, metrics, _, sandbox, dir := saveMetricsFixture(t, store, mode)
			writeSavePod(t, dir, sandbox, "saver", "Failed", "")
			writeSavePod(t, dir, sandbox, "verify", "Failed", "")
			writeSaveResult(t, dir, "could not save checkpoint")
			for range 2 {
				if err := service.save(ctx, sandbox, metrics); !errors.Is(err, ErrConflict) {
					t.Fatalf("expected save failure, got %v", err)
				}
				assertSaveStillBlocked(t, store, sandbox.ID)
			}
			failures := metrics.total.WithLabelValues(mode, "failed_attempt")
			retries := metrics.total.WithLabelValues(mode, "retry")
			if testutil.ToFloat64(failures) != 1 || testutil.ToFloat64(retries) != 0 {
				t.Fatal("the same failed pod must count as one failed attempt")
			}
			if mode == "hostpath" {
				return
			}
			for i := range maxCheckpointRetries + 1 {
				writeSavePod(t, dir, sandbox, "saver", "Succeeded", "")
				writeSavePod(t, dir, sandbox, "verify", "Succeeded", "incomplete")
				err := service.save(ctx, sandbox, metrics)
				current := assertSaveStillBlocked(t, store, sandbox.ID)
				if i < maxCheckpointRetries {
					if !errors.Is(err, ErrNotReady) ||
						current.CheckpointAttempt == sandbox.CheckpointAttempt ||
						testutil.ToFloat64(retries) != float64(i+1) {
						t.Fatalf(
							"retry %d did not commit a new attempt: %+v %v",
							i,
							current,
							err,
						)
					}
				} else if !errors.Is(err, ErrConflict) || current.CheckpointAttempt != sandbox.CheckpointAttempt {
					t.Fatalf("retry limit did not preserve the last attempt: %+v %v", current, err)
				}
				sandbox = *current
			}
			if err := service.save(ctx, sandbox, metrics); !errors.Is(err, ErrConflict) {
				t.Fatalf("expected the repeated retry limit failure, got %v", err)
			}
			if testutil.ToFloat64(retries) != maxCheckpointRetries || testutil.ToFloat64(failures) != 2 {
				t.Fatal("retry limit was counted as another retry or repeated failure")
			}
		})
	}
}

func saveMetricsFixture(
	t *testing.T,
	store *Store,
	mode string,
) (*Service, *SaveMetrics, *prometheus.Registry, Sandbox, string) {
	t.Helper()
	stoppedAt := time.Now().Add(-5 * time.Second)
	sandbox := Sandbox{
		ID:           "save-metrics-" + mode,
		OwnerID:      "owner",
		RequestKey:   "save-metrics-" + mode,
		Status:       SandboxStatusSaveBlocked,
		RequiredSave: true,
		StoppedAt:    &stoppedAt,
		Generation:   1,
		WorkspaceUID: "workspace-uid",
	}
	config := CheckpointConfig{Image: "saver:test", StoreHostPath: "/tmp/checkpoints"}
	if mode == "pvc" {
		config = CheckpointConfig{Image: "saver:test", StorePVC: "checkpoints"}
		sandbox.CheckpointAttempt = "first-attempt"
	}
	if err := store.db.Create(&sandbox).Error; err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// Keep the Kubernetes boundary deterministic. The real PostgreSQL transaction,
	// checkpoint reconciliation, and metrics registration run unchanged.
	script := `#!/bin/sh
shift 5
case "$1:$2:$5" in
  get:pod:json) cat "$SAVE_TEST_KUBECTL_DIR/$3.json" ;;
  get:pods:-o) ;;
  logs:*) cat "$SAVE_TEST_KUBECTL_DIR/logs" ;;
  *) echo "unexpected kubectl command: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SAVE_TEST_KUBECTL_DIR", dir)
	service := NewService(store, &Provider{cfg: K8sConfig{Namespace: "test"}}).WithCheckpoints(config)
	registry := prometheus.NewRegistry()
	metrics, err := NewSaveMetrics(registry)
	if err != nil {
		t.Fatal(err)
	}
	return service, metrics, registry, sandbox, dir
}

func writeSavePod(t *testing.T, dir string, sandbox Sandbox, role, phase, message string) {
	t.Helper()
	uid := role + "-" + sandbox.CheckpointAttempt
	var pod checkpointPod
	pod.Metadata.UID = uid
	pod.Metadata.Labels = map[string]string{
		"sandbox-center/id":            sandbox.ID,
		"app.kubernetes.io/managed-by": "sandbox-center",
		"app.kubernetes.io/component":  role,
		"sandbox-center/sandbox-generation": fmt.Sprint(
			sandbox.Generation,
		),
		"sandbox-center/checkpoint-attempt": sandbox.CheckpointAttempt,
	}
	pod.Metadata.Annotations = map[string]string{"sandbox-center/saver-uid": "saver-" + sandbox.CheckpointAttempt}
	pod.Status.Phase = phase
	if role == "verify" {
		if err := json.Unmarshal(
			fmt.Appendf(
				nil,
				`{"status":{"phase":%q,"containerStatuses":[{"name":"verify","state":{"terminated":{"message":%q}}}]}}`,
				phase,
				message,
			),
			&pod,
		); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, role+"-"+sandbox.ID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeSaveResult(t *testing.T, dir, result string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "logs"), []byte(result), 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertSaveStillBlocked(t *testing.T, store *Store, id string) *Sandbox {
	t.Helper()
	current, err := store.GetSandbox(t.Context(), id)
	if err != nil || current.Status != SandboxStatusSaveBlocked || current.SavedCheckpoint != "" {
		t.Fatalf("unconfirmed save no longer protected: %+v %v", current, err)
	}
	return current
}

func saveHistogramCount(t *testing.T, registry *prometheus.Registry, mode string, minSum float64) uint64 {
	t.Helper()
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "agentic_layerfs_save_duration_seconds" {
			continue
		}
		for _, metric := range family.Metric {
			for _, label := range metric.Label {
				if label.GetName() == "mode" && label.GetValue() == mode {
					h := metric.GetHistogram()
					if h.GetSampleSum() < minSum {
						t.Fatalf("save duration sum %f < %f seconds", h.GetSampleSum(), minSum)
					}
					return h.GetSampleCount()
				}
			}
		}
	}
	t.Fatalf("no save histogram for mode %s", mode)
	return 0
}
