package service

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var allowedObservabilityMetrics = map[string]struct{}{
	"agentic_queue_depth": {},
	"agentic_queue_metrics_last_success_timestamp_seconds": {},
	"agentic_queue_metrics_scrape_errors_total":            {},
	"agentic_outbox_pending_events":                        {},
	"agentic_outbox_oldest_pending_age_seconds":            {},
	"agentic_outbox_publish_total":                         {},
	"agentic_outbox_publish_duration_seconds_bucket":       {},
	"agentic_layerfs_save_total":                           {},
	"agentic_layerfs_save_duration_seconds_bucket":         {},
	"agentic_worker_model_tokens_total":                    {},
	"agentic_worker_active_runs":                           {},
	"agentic_worker_run_duration_seconds_bucket":           {},
	"agentic_worker_run_duration_seconds_count":            {},
	"agentic_worker_claim_total":                           {},
	"agentic_worker_claim_duration_seconds_bucket":         {},
	"agentic_worker_lease_renew_total":                     {},
	"agentic_worker_lease_renew_duration_seconds_bucket":   {},
	"agentic_worker_model_retry_total":                     {},
}

var allowedRunbookMetricNames = map[string]struct{}{
	"agentic_outbox_publish_duration_seconds":     {},
	"agentic_layerfs_save_duration_seconds":       {},
	"agentic_worker_run_duration_seconds":         {},
	"agentic_worker_claim_duration_seconds":       {},
	"agentic_worker_lease_renew_duration_seconds": {},
}

func isAllowedObservabilityMetric(name string, allowBaseHistogram bool) bool {
	if _, ok := allowedObservabilityMetrics[name]; ok {
		return true
	}
	if allowBaseHistogram {
		_, ok := allowedRunbookMetricNames[name]
		return ok
	}
	return false
}

var (
	agenticMetricNameRe = regexp.MustCompile(`\bagentic_[a-z0-9_]+\b`)
	alertRuleNameRe     = regexp.MustCompile(`(?m)^\s*-\s+alert:\s*([A-Za-z0-9_]+)\s*$`)
)

func TestObservabilityTemplatesAndChartSync(t *testing.T) {
	repoRoot := filepath.Join("..")

	// 1. Validate Grafana dashboard JSON, grid layout, instant stat cards, and metric allowlist.
	dashBytes, err := os.ReadFile(filepath.Join(repoRoot, "docs", "observability", "grafana-dashboard.json"))
	if err != nil {
		t.Fatalf("read grafana-dashboard.json: %v", err)
	}
	var dash struct {
		Panels []struct {
			ID      int    `json:"id"`
			Type    string `json:"type"`
			GridPos struct {
				X int `json:"x"`
				Y int `json:"y"`
				W int `json:"w"`
				H int `json:"h"`
			} `json:"gridPos"`
			Targets []struct {
				Expr    string `json:"expr"`
				Instant bool   `json:"instant"`
			} `json:"targets"`
		} `json:"panels"`
		Templating struct {
			List []struct {
				Name       string `json:"name"`
				Definition string `json:"definition"`
			} `json:"list"`
		} `json:"templating"`
	}
	if err := json.Unmarshal(dashBytes, &dash); err != nil {
		t.Fatalf("parse grafana-dashboard.json: %v", err)
	}
	type rect struct{ id, x, y, w, h int }
	seenIDs := make(map[int]struct{}, len(dash.Panels))
	var boxes []rect
	usedMetrics := make(map[string]struct{})
	for _, p := range dash.Panels {
		if _, dup := seenIDs[p.ID]; dup {
			t.Fatalf("duplicate dashboard panel id %d", p.ID)
		}
		seenIDs[p.ID] = struct{}{}
		g := p.GridPos
		if g.X < 0 || g.X+g.W > 24 || g.W <= 0 || g.H <= 0 {
			t.Fatalf("panel %d gridPos out of bounds: %+v", p.ID, g)
		}
		for _, prev := range boxes {
			if !(g.X+g.W <= prev.x || prev.x+prev.w <= g.X || g.Y+g.H <= prev.y || prev.y+prev.h <= g.Y) {
				t.Fatalf("panels %d and %d overlap", prev.id, p.ID)
			}
		}
		boxes = append(boxes, rect{id: p.ID, x: g.X, y: g.Y, w: g.W, h: g.H})
		for _, tgt := range p.Targets {
			if p.Type == "stat" && !tgt.Instant {
				t.Fatalf("stat panel %d must use instant:true", p.ID)
			}
			for _, m := range agenticMetricNameRe.FindAllString(tgt.Expr, -1) {
				if !isAllowedObservabilityMetric(m, false) {
					t.Fatalf("unknown metric %q in dashboard panel %d", m, p.ID)
				}
				usedMetrics[m] = struct{}{}
			}
		}
	}
	for _, v := range dash.Templating.List {
		for _, m := range agenticMetricNameRe.FindAllString(v.Definition, -1) {
			if !isAllowedObservabilityMetric(m, false) {
				t.Fatalf("unknown metric %q in templating var %s", m, v.Name)
			}
		}
	}
	if len(usedMetrics) != len(allowedObservabilityMetrics) {
		t.Fatalf("dashboard references %d/%d metrics", len(usedMetrics), len(allowedObservabilityMetrics))
	}

	// 2. Validate standalone prometheus-alerts.yaml metrics and collect full groups block.
	alertsBytes, err := os.ReadFile(filepath.Join(repoRoot, "docs", "observability", "prometheus-alerts.yaml"))
	if err != nil {
		t.Fatalf("read prometheus-alerts.yaml: %v", err)
	}
	docAlertNames := extractAlertNames(string(alertsBytes))
	if len(docAlertNames) != 13 {
		t.Fatalf("prometheus-alerts.yaml alert count = %d, want 13", len(docAlertNames))
	}
	for _, m := range agenticMetricNameRe.FindAllString(string(alertsBytes), -1) {
		if !isAllowedObservabilityMetric(m, true) {
			t.Fatalf("unknown metric %q in prometheus-alerts.yaml", m)
		}
	}

	// 3. Validate Helm chart monitoring templates when helm is installed.
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed; skipping chart template verification")
	}
	chartDir := filepath.Join(repoRoot, "charts", "agentic-kit-api")

	// 3a. Default values must emit zero monitoring resources.
	defaultOut, err := runHelmTemplate("demo", chartDir,
		"--set", "existingSecret=app-sec",
		"--set", "database.existingSecret=db-sec",
	)
	if err != nil {
		t.Fatalf("default helm template failed: %v\n%s", err, defaultOut)
	}
	for _, forbidden := range []string{"kind: ServiceMonitor", "kind: PrometheusRule", "demo-api-metrics"} {
		if strings.Contains(defaultOut, forbidden) {
			t.Fatalf("default chart unexpectedly rendered %q", forbidden)
		}
	}

	// 3b. Legacy upgrade (--reuse-values with old values lacking metrics.service/serviceMonitor/prometheusRule
	// and with legacy metrics.adminListen=127.0.0.1:0 when monitoring is disabled) must render cleanly.
	legacyOut, err := runHelmTemplate("demo", chartDir,
		"--set", "existingSecret=app-sec",
		"--set", "database.existingSecret=db-sec",
		"--set", "metrics.service=null",
		"--set", "metrics.serviceMonitor=null",
		"--set", "metrics.prometheusRule=null",
		"--set", "metrics.adminListen=127.0.0.1:0",
	)
	if err != nil {
		t.Fatalf("legacy reuse-values render failed: %v\n%s", err, legacyOut)
	}
	if !strings.Contains(legacyOut, `value: "127.0.0.1:0"`) {
		t.Fatalf("legacy adminListen env was lost:\n%s", legacyOut)
	}

	// 3c. Full monitoring enabled: verify Service <-> ServiceMonitor wiring and exact rule-by-rule
	// structural parity with docs/observability/prometheus-alerts.yaml (not just rule names).
	monOut, err := runHelmTemplate("demo", chartDir,
		"--set", "existingSecret=app-sec",
		"--set", "database.existingSecret=db-sec",
		"--set", "metrics.enabled=true",
		"--set", "metrics.adminListen=:9090",
		"--set", "metrics.serviceMonitor.enabled=true",
		"--set", "metrics.prometheusRule.enabled=true",
	)
	if err != nil {
		t.Fatalf("monitoring helm template failed: %v\n%s", err, monOut)
	}
	docs := splitYAMLDocuments(monOut)
	deployDoc := findYAMLDoc(docs, "Deployment", "demo-api")
	if deployDoc == "" || !hasNamedContainerPort(deployDoc, "metrics", "9090") {
		t.Fatalf("Deployment missing named metrics containerPort 9090:\n%s", deployDoc)
	}
	metricsSvc := findYAMLDoc(docs, "Service", "demo-api-metrics")
	if metricsSvc == "" {
		t.Fatalf("missing Service demo-api-metrics")
	}
	if !strings.Contains(metricsSvc, "app: demo-api-metrics") ||
		!strings.Contains(metricsSvc, "name: metrics") ||
		!strings.Contains(metricsSvc, "targetPort: metrics") {
		t.Fatalf("unexpected metrics Service:\n%s", metricsSvc)
	}
	extSvc := findYAMLDoc(docs, "Service", "demo")
	if extSvc == "" || strings.Contains(extSvc, "9090") || strings.Contains(extSvc, "metrics") {
		t.Fatalf("external Service unexpectedly exposed metrics:\n%s", extSvc)
	}
	smDoc := findYAMLDoc(docs, "ServiceMonitor", "demo-api")
	if smDoc == "" ||
		!strings.Contains(smDoc, "app: demo-api-metrics") ||
		!strings.Contains(smDoc, "- port: metrics") ||
		!strings.Contains(smDoc, "path: /metrics") {
		t.Fatalf("ServiceMonitor does not match metrics Service:\n%s", smDoc)
	}
	prDoc := findYAMLDoc(docs, "PrometheusRule", "demo-alerts")
	if prDoc == "" {
		t.Fatalf("missing PrometheusRule demo-alerts")
	}
	if !strings.Contains(prDoc, `up{job=~"^demo-api-metrics$"} == 1`) {
		t.Fatalf("PrometheusRule missing default apiJobRegex:\n%s", prDoc)
	}
	docGroups := normalizeGroupsBlock(extractGroupsBlock(string(alertsBytes)))
	chartGroups := normalizeGroupsBlock(
		strings.ReplaceAll(extractGroupsBlock(prDoc), `"^demo-api-metrics$"`, `"agentic-kit-api.*"`),
	)
	if docGroups != chartGroups {
		t.Fatalf(
			"chart PrometheusRule groups drifted from docs/observability/prometheus-alerts.yaml:\n--- DOC ---\n%s\n--- CHART ---\n%s",
			docGroups,
			chartGroups,
		)
	}

	// 3d. Existing-Secret admin port migration via explicit numeric targetPort must succeed.
	targetPortOut, err := runHelmTemplate("demo", chartDir,
		"--set", "existingSecret=app-sec",
		"--set", "database.existingSecret=db-sec",
		"--set", "metrics.serviceMonitor.enabled=true",
		"--set", "metrics.service.targetPort=9090",
	)
	if err != nil {
		t.Fatalf("explicit targetPort migration failed: %v\n%s", err, targetPortOut)
	}
	if svc := findYAMLDoc(
		splitYAMLDocuments(targetPortOut),
		"Service",
		"demo-api-metrics",
	); !strings.Contains(
		svc,
		"targetPort: 9090",
	) {
		t.Fatalf("expected targetPort: 9090 in metrics Service:\n%s", svc)
	}

	// 3e. Long 53-char Helm release names sharing a 51-char prefix must produce distinct <= 63-char names.
	longA := strings.Repeat("a", 51) + "qa"
	longB := strings.Repeat("a", 51) + "qb"
	longOutA, err := runHelmTemplate(longA, chartDir,
		"--set", "existingSecret=app-sec",
		"--set", "database.existingSecret=db-sec",
		"--set", "metrics.enabled=true",
		"--set", "metrics.adminListen=:9090",
		"--set", "metrics.serviceMonitor.enabled=true",
		"--set", "metrics.prometheusRule.enabled=true",
	)
	if err != nil {
		t.Fatalf("53-char release A render failed: %v\n%s", err, longOutA)
	}
	longOutB, err := runHelmTemplate(longB, chartDir,
		"--set", "existingSecret=app-sec",
		"--set", "database.existingSecret=db-sec",
		"--set", "metrics.enabled=true",
		"--set", "metrics.adminListen=:9090",
		"--set", "metrics.serviceMonitor.enabled=true",
		"--set", "metrics.prometheusRule.enabled=true",
	)
	if err != nil {
		t.Fatalf("53-char release B render failed: %v\n%s", err, longOutB)
	}
	svcNameA := findMetricsServiceName(longOutA)
	svcNameB := findMetricsServiceName(longOutB)
	if svcNameA == "" || svcNameB == "" || svcNameA == svcNameB {
		t.Fatalf("long release metrics Service names collided or missing: A=%q B=%q", svcNameA, svcNameB)
	}
	for _, outText := range []string{longOutA, longOutB} {
		for _, line := range strings.Split(outText, "\n") {
			trimmed := strings.TrimSpace(line)
			for _, prefix := range []string{"name: ", "app: "} {
				if after, ok := strings.CutPrefix(
					trimmed,
					prefix,
				); ok &&
					strings.Contains(after, "aaa") {
					val := strings.Trim(after, `"'`)
					if len(val) > 63 || strings.HasSuffix(val, "-") {
						t.Fatalf(
							"K8s name/label exceeds 63 chars or has trailing dash: %q (len=%d)",
							val,
							len(val),
						)
					}
				}
			}
		}
	}

	// 3f. Fail-fast guards: missing adminListen+targetPort, port 8080, loopback variants, invalid IPv6, leading zeros, disabled metrics.
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{
			name: "missing adminListen and targetPort",
			args: []string{"--set", "metrics.enabled=true", "--set", "metrics.serviceMonitor.enabled=true"},
			want: "external API Service",
		},
		{
			name: "metrics.enabled=true with targetPort only still requires adminListen",
			args: []string{"--set", "metrics.enabled=true", "--set", "metrics.serviceMonitor.enabled=true", "--set", "metrics.service.targetPort=9090"},
			want: "metrics.adminListen",
		},
		{
			name: "targetPort 8080 rejected",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.service.targetPort=8080"},
			want: "8080",
		},
		{
			name: "adminListen 8080 rejected",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=:8080"},
			want: "8080",
		},
		{
			name: "loopback 127.0.0.1",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=127.0.0.1:9090"},
			want: "binds loopback",
		},
		{
			name: "loopback 127.0.0.2",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=127.0.0.2:9090"},
			want: "binds loopback",
		},
		{
			name: "expanded IPv6 loopback",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=[0:0:0:0:0:0:0:1]:9090"},
			want: "binds loopback",
		},
		{
			name: "hex IPv4-mapped IPv6 loopback",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=[::ffff:7f00:1]:9090"},
			want: "binds loopback",
		},
		{
			name: "expanded IPv4-mapped IPv6 loopback",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=[0:0:0:0:0:ffff:7f00:1]:9090"},
			want: "binds loopback",
		},
		{
			name: "zero-padded IPv4-mapped IPv6 loopback",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=[::0:ffff:7f00:1]:9090"},
			want: "binds loopback",
		},
		{
			name: "unbracketed IPv6",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=::9090"},
			want: "valid host:port",
		},
		{
			name: "leading zero octal port 01000",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=:01000"},
			want: "without leading zeros",
		},
		{
			name: "leading zero port 09090",
			args: []string{"--set", "metrics.service.enabled=true", "--set", "metrics.adminListen=:09090"},
			want: "without leading zeros",
		},
		{
			name: "metrics disabled with serviceMonitor",
			args: []string{"--set", "metrics.enabled=false", "--set", "metrics.adminListen=:9090", "--set", "metrics.serviceMonitor.enabled=true"},
			want: "must not be false",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{
				"--set", "existingSecret=app-sec",
				"--set", "database.existingSecret=db-sec",
			}, tc.args...)
			out, err := runHelmTemplate("demo", chartDir, args...)
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("expected failure containing %q, err=%v out=%s", tc.want, err, out)
			}
		})
	}
}

func extractAlertNames(yamlText string) []string {
	matches := alertRuleNameRe.FindAllStringSubmatch(yamlText, -1)
	names := make([]string, 0, len(matches))
	for _, m := range matches {
		names = append(names, m[1])
	}
	return names
}

func splitYAMLDocuments(text string) []string {
	return strings.Split(text, "\n---")
}

func findYAMLDoc(docs []string, kind, name string) string {
	wantKind := "kind: " + kind
	wantName := "name: " + name
	for _, d := range docs {
		hasKind, hasName := false, false
		for _, line := range strings.Split(d, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == wantKind {
				hasKind = true
			}
			if trimmed == wantName {
				hasName = true
			}
		}
		if hasKind && hasName {
			return d
		}
	}
	return ""
}

func extractGroupsBlock(yamlText string) string {
	lines := strings.Split(yamlText, "\n")
	start := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "groups:" {
			start = i
			break
		}
	}
	if start < 0 {
		return ""
	}
	return strings.Join(lines[start:], "\n")
}

func normalizeGroupsBlock(block string) string {
	lines := strings.Split(block, "\n")
	baseIndent := -1
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if baseIndent < 0 {
			baseIndent = indent
		}
		if indent >= baseIndent {
			line = line[baseIndent:]
		}
		out = append(out, strings.TrimRight(line, " \t"))
	}
	return strings.Join(out, "\n")
}

func hasNamedContainerPort(deployDoc, portName, portNumber string) bool {
	lines := strings.Split(deployDoc, "\n")
	wantName := "- name: " + portName
	wantPort := "containerPort: " + portNumber
	for i := 0; i < len(lines)-1; i++ {
		if strings.TrimSpace(lines[i]) == wantName && strings.TrimSpace(lines[i+1]) == wantPort {
			return true
		}
	}
	return false
}

func findMetricsServiceName(rendered string) string {
	for _, doc := range splitYAMLDocuments(rendered) {
		if !strings.Contains(doc, "kind: Service\n") ||
			!strings.Contains(doc, "app.kubernetes.io/component: api-metrics") {
			continue
		}
		for _, line := range strings.Split(doc, "\n") {
			if after, ok := strings.CutPrefix(strings.TrimSpace(line), "name: "); ok {
				return strings.Trim(after, `"'`)
			}
		}
	}
	return ""
}

func runHelmTemplate(release, chartDir string, extraArgs ...string) (string, error) {
	args := append([]string{"template", release, chartDir}, extraArgs...)
	out, err := exec.Command("helm", args...).CombinedOutput()
	return string(out), err
}
