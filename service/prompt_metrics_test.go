package service

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	executionapp "github.com/FlyTOmeLight/agentic-kit-api/internal/app/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestPromptMetricsScopeAndAggregation(t *testing.T) {
	store := integrationStore(t)
	ctx := t.Context()
	router := NewRouter(t, store, nil, map[string]string{testToken: "owner"})
	srv := httptest.NewServer(router)
	defer srv.Close()
	clientFor := func(project string) *sdk.Client {
		t.Helper()
		httpClient := &http.Client{
			Transport: scopeTransport{base: srv.Client().Transport, tenant: "tenant", project: project},
		}
		c, err := sdk.NewClient(srv.URL, testToken, httpClient)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	seed := func(tenant, project, status, bucket, artifact, version, agentVersion string, ms int) {
		t.Helper()
		run := createDurableRun(t, store)
		if err := store.DB().Exec(`UPDATE durable_run SET tenant_id=?,project_id=?,status=?,routing_bucket=?,
 created_at=?,updated_at=?,tokens_used=12,cost_usd=0.25,
 spec=jsonb_build_object('agentID','root','configVersion',?::text,'promptManifest',jsonb_build_object('artifactID',?::text,'version',?::text)) WHERE id=?`,
			tenant, project, status, bucket, start, start.Add(time.Duration(ms)*time.Millisecond), agentVersion, artifact, version, run.ID).
			Error; err != nil {
			t.Fatal(err)
		}
	}
	for i, status := range []string{"Completed", "Failed", "Canceled", "Queued"} {
		seed("tenant", "p", status, "canary", "a", "v1", "2", (i+1)*100)
	}
	seed("tenant", "p", "Completed", "primary", "a", "v1", "2", 42)
	seed("tenant", "p", "Completed", "canary", "a", "v1", "3", 42)
	seed("tenant", "p", "Completed", "canary", "a", "v2", "2", 42)
	seed("tenant", "q", "Completed", "canary", "a", "v1", "2", 42)
	seed("other", "p", "Completed", "canary", "a", "v1", "2", 42)
	seed("tenant", "p", "Completed", "canary", "", "v1", "2", 42)
	createDurableRun(t, store)
	tenant, project := clientFor(""), clientFor("p")
	query := sdk.GetPromptMetricsRequest{
		AgentID:    "root",
		ArtifactID: "a",
		Since:      start.Format(time.RFC3339),
		Until:      start.Add(time.Second).Format(time.RFC3339),
	}
	result, err := project.Executions.GetPromptMetrics(ctx, &query)
	if err != nil || len(result.Items) != 4 {
		t.Fatalf("project metrics: %+v %v", result, err)
	}
	want := sdk.PromptMetrics{
		ArtifactID: "a", AgentID: "root", AgentVersion: "2", PromptVersion: "v1", RoutingBucket: "canary",
		RunCount: 4, CompletedCount: 1, CanceledCount: 1, FailedCount: 1, SuccessRate: 1.0 / 3,
		P50DurationMs: 200, P95DurationMs: 290, TotalTokens: 48, TotalCostUSD: 1,
	}
	if got := result.Items[0]; got != want {
		t.Fatalf("aggregation: %+v, want %+v", got, want)
	}
	result, err = tenant.Executions.GetPromptMetrics(ctx, &sdk.GetPromptMetricsRequest{})
	if err != nil || len(result.Items) != 4 || result.Items[0].RunCount != 5 {
		t.Fatalf("tenant metrics: %+v %v", result, err)
	}
	query.ProjectID = "q"
	if _, err = project.Executions.GetPromptMetrics(ctx, &query); err == nil {
		t.Fatal("project override succeeded")
	}
	result, err = tenant.Executions.GetPromptMetrics(ctx, &query)
	if err != nil || len(result.Items) != 1 || result.Items[0].RunCount != 1 {
		t.Fatalf("tenant override: %+v %v", result, err)
	}
	for _, filter := range []sdk.GetPromptMetricsRequest{{AgentID: "foreign"}, {ArtifactID: "foreign"}, {Until: start.Format(time.RFC3339)}} {
		result, err = tenant.Executions.GetPromptMetrics(ctx, &filter)
		if err != nil || len(result.Items) != 0 {
			t.Fatalf("filter: %+v %v", result, err)
		}
	}
	const path = "/internal/v1/metrics/prompts"
	assertError(t, request(router, "GET", path, "", "", ""), 403, "Forbidden")
	assertError(t, request(router, "GET", path+"?since=invalid", "", testToken, ""), 400, "InvalidParameter")
}

func TestRunBucketMetricBoundedLabels(t *testing.T) {
	store := integrationStore(t)
	first := createDurableRun(t, store)
	createDurableRun(t, store)
	if err := store.DB().
		Exec("UPDATE durable_run SET routing_bucket='unbounded-identifier' WHERE id=?", first.ID).
		Error; err != nil {
		t.Fatal(err)
	}
	registry := prometheus.NewPedanticRegistry()
	metrics, err := NewMetrics(registry)
	if err != nil {
		t.Fatal(err)
	}
	api := &API{store: store, metrics: metrics}
	if err = api.RefreshQueueMetrics(t.Context()); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != "agentic_runs_by_bucket" {
			continue
		}
		if len(f.Metric) != 1 || len(f.Metric[0].Label) != 3 || f.Metric[0].GetGauge().GetValue() != 1 {
			t.Fatalf("unbounded series: %v", f)
		}
		labels := map[string]string{"mode": "chat", "routing_bucket": "direct", "status": "Queued"}
		for _, label := range f.Metric[0].Label {
			if labels[label.GetName()] != label.GetValue() {
				t.Fatalf("unsafe label: %v", label)
			}
		}
		return
	}
	t.Fatal("missing bucket metric")
}

func TestPromptDurationStableAcrossEvaluationRenewals(t *testing.T) {
	store := integrationStore(t)
	db := store.DB()
	run := createDurableRun(t, store)
	bindCommandGoal(t, store, run)
	completeRolloutRun(t, store, run.ID)
	// Supply the command evaluation window normally opened by an active sandbox.
	if err := db.Exec(`UPDATE durable_run SET evaluation_deadline=deadline,
        spec=jsonb_set(spec,'{promptManifest}','{"artifactID":"prompt","version":"v1"}') WHERE id=?`, run.ID).Error; err != nil {
		t.Fatal(err)
	}
	ctx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant"})
	svc := executionapp.NewService(store, nil)
	snapshot := func() (table.Run, sdk.PromptMetrics) {
		t.Helper()
		var row table.Run
		if err := db.Where("id = ?", run.ID).Take(&row).Error; err != nil {
			t.Fatal(err)
		}
		metrics, err := svc.GetPromptMetrics(ctx, sdk.GetPromptMetricsRequest{ArtifactID: "prompt"})
		if err != nil || len(metrics.Items) != 1 {
			t.Fatalf("metrics: %+v %v", metrics, err)
		}
		return row, metrics.Items[0]
	}
	before, want := snapshot()
	if before.FinishedAt == nil || !before.FinishedAt.After(before.CreatedAt) || want.P50DurationMs <= 0 ||
		want.P50DurationMs != want.P95DurationMs {
		t.Fatalf("finished_at=%v metrics=%+v", before.FinishedAt, want)
	}
	claim, err := store.ClaimEvaluation(ctx, "evaluator", time.Minute, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated := before.UpdatedAt
	for range 2 {
		if err := store.RenewEvaluation(ctx, claim, time.Minute); err != nil {
			t.Fatal(err)
		}
		after, got := snapshot()
		if !after.UpdatedAt.After(updated) || after.FinishedAt == nil ||
			!after.FinishedAt.Equal(*before.FinishedAt) ||
			got != want {
			t.Fatalf(
				"renewal: updated=%v finished=%v metrics=%+v, want %+v",
				after.UpdatedAt,
				after.FinishedAt,
				got,
				want,
			)
		}
		updated = after.UpdatedAt
	}
	// A pre-migration row has no finished_at. Preserve its fallback on renewal.
	if err := db.Exec(
		"UPDATE durable_run SET finished_at=NULL,updated_at=created_at+interval '2 seconds' WHERE id=?",
		run.ID,
	).Error; err != nil {
		t.Fatal(err)
	}
	if err := store.RenewEvaluation(ctx, claim, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, got := snapshot(); got.P50DurationMs != 2000 || got.P95DurationMs != 2000 {
		t.Fatalf("legacy sample: %+v", got)
	}
}
