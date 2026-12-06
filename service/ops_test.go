package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/FlyTOmeLight/server-go/app"
	"github.com/FlyTOmeLight/server-go/logger"
	frameworkredis "github.com/FlyTOmeLight/server-go/redis"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/opsquery"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
)

const (
	opsPrefix         = "/internal/v1/ops/"
	opsToken          = "allowed-ops-service-credential-32-chars"
	otherServiceToken = "other-forge-service-credential-32-chars"
	opsUserToken      = "valid-forge-user-credential-32-chars"
)

var opsEndpoints = []string{"blocked-runs", "save-blocked-sandboxes", "memory-operations"}

type unusedOpsCache struct{ frameworkredis.Redis }

func TestOpsAssemblyGuard(t *testing.T) {
	t.Setenv("TENANT_ENDPOINT", "https://tenant.example.test")
	t.Setenv("TENANT_SERVICE_API_KEY", strings.Repeat("k", 32))
	cfg, err := config.Load("../conf/server/config.toml")
	if err != nil {
		t.Fatal(err)
	}
	log, err := logger.NewLogger(&logger.Config{Outputs: []logger.Output{{Type: "Console", Level: "Error"}}})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	artifactServer, _ := newFakeArtifact(t)
	store := &durable.Store{}
	artifact := newArtifactClient(t, artifactServer)
	auth := newTestAuthentication(nil)
	cfg.Ops.AllowedServices = []string{"ops-inspector"}
	if _, err := New(cfg, log, store, unusedOpsCache{}, artifact, nil, auth); err == nil ||
		!strings.Contains(err.Error(), "requires configured ops service authentication") {
		t.Fatalf("configured Ops without handlers: %v", err)
	}

	auth.Ops = []gin.HandlerFunc{func(c *gin.Context) {
		t.Error("disabled Ops executed the injected handler")
		c.AbortWithStatus(http.StatusTeapot)
	}}
	cfg.Ops.AllowedServices = nil
	api, err := NewWithSandbox(cfg, log, store, unusedOpsCache{}, artifact, nil, nil, auth)
	if err != nil {
		t.Fatal(err)
	}
	if api.routes.authentication.Ops != nil {
		t.Fatal("disabled Ops retained injected handlers")
	}
	router := gin.New()
	if err := api.RegisterRoutes(router.Group("")); err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range opsEndpoints {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, opsPrefix+endpoint, nil))
		if res.Code != http.StatusNotFound {
			t.Errorf("%s = HTTP %d, want 404", endpoint, res.Code)
		}
	}
}

func TestOpsHTTP(t *testing.T) {
	store := durableTestStore(t)
	redisURL := os.Getenv("TEST_REDIS_URL")
	if redisURL == "" {
		t.Skip("TEST_REDIS_URL required for standalone Ops integration tests")
	}
	seedOpsRows(t, store.DB())
	redisURI, err := url.Parse(redisURL)
	if err != nil {
		t.Fatal(err)
	}
	var schemaName string
	if err := store.DB().Raw("SELECT current_schema()").Scan(&schemaName).Error; err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	dsnQuery := dsn.Query()
	dsnQuery.Set("search_path", schemaName)
	dsn.RawQuery = dsnQuery.Encode()

	tenantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch req.URL.Path {
		case "/internal/v1/service/self":
			switch req.Header.Get("Authorization") {
			case "Bearer " + opsToken:
				_, _ = io.WriteString(w, "{\"service\":\"ops-inspector\"}")
			case "Bearer " + otherServiceToken:
				_, _ = io.WriteString(w, "{\"service\":\"another-service\"}")
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		case "/internal/v1/scope/resolve":
			var proof struct {
				APIKey   string `json:"api_key"`
				TenantID string `json:"tenant_id"`
			}
			if err := json.NewDecoder(req.Body).Decode(&proof); err != nil ||
				proof.APIKey != opsUserToken || proof.TenantID != "tenant" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = io.WriteString(
				w,
				"{\"principal\":{\"id\":\"owner\"},\"user_id\":\"owner\",\"tenant_id\":\"tenant\",\"ownership_state\":\"active\",\"project_id\":null}",
			)
		default:
			t.Errorf("unexpected Forge route %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tenantServer.Close()
	artifactServer, _ := newFakeArtifact(t)
	t.Setenv("DATABASE_URL", dsn.String())
	t.Setenv("REDIS_ADDR", redisURI.Host)
	t.Setenv("TENANT_ENDPOINT", tenantServer.URL)
	t.Setenv("TENANT_SERVICE_API_KEY", strings.Repeat("s", 32))
	t.Setenv("AGENT_ARTIFACT_ENDPOINT", artifactServer.URL)
	t.Setenv("SANDBOX_K8S_CONTEXT", "")
	t.Setenv("SANDBOX_CHECKPOINT_IMAGE", "")
	t.Setenv("SANDBOX_CHECKPOINT_STORE_HOST_PATH", "")
	t.Setenv("SANDBOX_CHECKPOINT_STORE_PVC", "")
	t.Setenv("TELEMETRY_ENABLED", "false")

	t.Run("default startup", func(t *testing.T) {
		client := startOpsAPI(t, false)
		for _, endpoint := range opsEndpoints {
			client.checkResponse(t, opsPrefix+endpoint, opsToken, http.StatusNotFound)
		}
	})
	t.Run("service auth and queries", func(t *testing.T) {
		client := startOpsAPI(t, true)
		client.checkResponse(t, "/v1/sessions", opsUserToken, http.StatusOK)
		for _, endpoint := range opsEndpoints {
			path := opsPrefix + endpoint
			client.checkResponse(t, path, "", http.StatusUnauthorized)
			client.checkResponse(t, path, otherServiceToken, http.StatusForbidden)
			client.checkResponse(t, path, opsUserToken, http.StatusUnauthorized)
			client.checkResponse(t, path, opsToken, http.StatusOK)
		}
		client.checkInvalidQueries(t)
		client.testPages(t)
	})
	t.Run("scoped durable reads", func(t *testing.T) {
		ctx := access.WithScope(t.Context(), access.Scope{TenantID: "other"})
		rows, err := store.ListBlockedRuns(ctx, opsquery.Filter{Limit: 50})
		if err != nil || len(rows) != 1 || rows[0].ID != "run-other" {
			t.Fatalf("tenant scope yielded %+v, %v", rows, err)
		}
		rows, err = store.ListBlockedRuns(ctx, opsquery.Filter{TenantID: "tenant", Limit: 50})
		if err != nil || len(rows) != 0 {
			t.Fatalf("tenant filter widened context scope: %+v, %v", rows, err)
		}
	})
}

type opsTestClient struct {
	base string
	http *http.Client
}

func startOpsAPI(t *testing.T, enabled bool) opsTestClient {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LISTEN_ADDR", address)
	cfgPath := "../conf/server/config.toml"
	if enabled {
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		cfgPath = filepath.Join(t.TempDir(), "ops.toml")
		data = append(data, "\n[Ops]\nAllowedServices = [\"ops-inspector\"]\n"...)
		if err := os.WriteFile(cfgPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan error, 1)
	go func() {
		finished <- app.Run(ctx, app.Options{
			ConfigPath: cfgPath, Setup: SetupHTTP,
			LogConfig: &logger.Config{Outputs: []logger.Output{{Type: "Console", Level: "Error"}}},
		}, Build)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-finished:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(6 * time.Second):
			t.Error("Ops HTTP host did not stop")
		}
	})
	// Keep one connection per host and close idle sockets before server shutdown
	// (t.Cleanup runs LIFO) so Go's http.Transport cannot leave a speculative
	// StateNew socket parked across net/http.Server.Shutdown's 5s grace window.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxConnsPerHost = 1
	t.Cleanup(transport.CloseIdleConnections)
	client := opsTestClient{base: "http://" + address, http: &http.Client{Transport: transport}}
	waitForObservation(t, func() bool {
		probeCtx, probeCancel := context.WithTimeout(t.Context(), time.Second)
		defer probeCancel()
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, client.base+"/healthz", nil)
		if err != nil {
			return false
		}
		response, err := client.http.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		return response.StatusCode == http.StatusOK
	})
	return client
}

func (c opsTestClient) checkResponse(t *testing.T, path, token string, want int) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	endpoint := c.base + path
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("x-forge-tenant-id", "tenant")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := c.http.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != want {
		t.Fatalf("%s returned %d, want %d: %s", endpoint, response.StatusCode, want, data)
	}
	return data
}

func (c opsTestClient) checkInvalidQueries(t *testing.T) {
	t.Helper()
	for _, endpoint := range opsEndpoints {
		path := opsPrefix + endpoint + "?"
		for _, query := range []string{
			"limit=0", "limit=101", "minAgeSeconds=-1",
			"minAgeSeconds=31536001", "projectID=project", "ownerID=owner",
		} {
			c.checkResponse(t, path+query, opsToken, http.StatusBadRequest)
		}
		for _, invalid := range []string{"no-separator", "abc|id", "-1000|id", "1|id", "1000|"} {
			c.checkResponse(t, path+"cursor="+base64.RawURLEncoding.EncodeToString([]byte(invalid)),
				opsToken, http.StatusBadRequest)
		}
		for _, invalid := range []string{"!", strings.Repeat("a", 257)} {
			c.checkResponse(t, path+"cursor="+url.QueryEscape(invalid), opsToken, http.StatusBadRequest)
		}
	}
	path := opsPrefix + "memory-operations?"
	for _, query := range []string{
		"status=Rejected", "status=Pending%2CRejected", "status=", "status=Applied",
		"status=Unknown", "status=Pending%2CPending", "status=Pending&status=Pending", "opType=Unknown",
	} {
		c.checkResponse(t, path+query, opsToken, http.StatusBadRequest)
	}
}

type inspectionPage struct {
	Items      []map[string]any `json:"items"`
	NextCursor string           `json:"nextCursor"`
}

func (c opsTestClient) readInspectionPage(t *testing.T, path string, wantIDs ...string) inspectionPage {
	t.Helper()
	data := c.checkResponse(t, path, opsToken, http.StatusOK)
	var page inspectionPage
	if err := json.Unmarshal(data, &page); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(page.Items))
	for _, item := range page.Items {
		id, _ := item["id"].(string)
		ids = append(ids, id)
	}
	if page.Items == nil || !slices.Equal(ids, wantIDs) {
		t.Fatalf("%s yielded %v, want %v: %s", c.base+path, ids, wantIDs, data)
	}
	if (page.NextCursor != "") != strings.Contains(string(data), "\"nextCursor\"") {
		t.Fatalf("empty nextCursor must be omitted: %s", data)
	}
	if strings.Contains(string(data), "secret-") {
		t.Fatalf("private fixture data leaked: %s", data)
	}
	return page
}

func (c opsTestClient) testPages(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		path, idPrefix, filter, anchor, keys string
	}{
		{
			path: "blocked-runs", idPrefix: "run", filter: "&projectID=project", anchor: "updatedAt",
			keys: "id tenantID projectID ownerID sessionID goalID parentRunID epoch attempt maxAttempts error inflightKind inflightSequence deadline createdAt updatedAt",
		},
		{
			path: "save-blocked-sandboxes", idPrefix: "sandbox", filter: "&projectID=project", anchor: "stoppedAt",
			keys: "id tenantID projectID ownerID sessionID status requiredSave reusable podUID workspaceUID generation checkpointRetryCount stoppedAt createdAt updatedAt",
		},
		{
			path: "memory-operations", idPrefix: "memory", anchor: "createdAt",
			keys: "id tenantID ownerID actorID requestKey proposalID opType entryID expectedRevision status errorReason archiveClaimed archiveUntil createdAt updatedAt",
		},
	} {
		t.Run(tc.path, func(t *testing.T) {
			path := opsPrefix + tc.path + "?tenantID=tenant&ownerID=owner&minAgeSeconds=3600" + tc.filter
			firstID, secondID := tc.idPrefix+"-a", tc.idPrefix+"-b"
			page := c.readInspectionPage(t, path+"&limit=1", firstID)
			item := page.Items[0]
			wantKeys := strings.Fields(tc.keys)
			if len(item) != len(wantKeys) {
				t.Fatalf("unexpected response fields: %v", item)
			}
			for _, key := range wantKeys {
				if _, ok := item[key]; !ok {
					t.Fatalf("missing %s in %v", key, item)
				}
			}
			stamp, err := time.Parse(time.RFC3339Nano, fmt.Sprint(item[tc.anchor]))
			if err != nil {
				t.Fatal(err)
			}
			cursor, err := opsquery.DecodeCursor(page.NextCursor)
			if err != nil || cursor.ID != firstID || !cursor.Time.Equal(stamp) {
				t.Fatalf(
					"cursor %v, %v does not point to first item %s/%s",
					cursor,
					err,
					stamp,
					firstID,
				)
			}
			next := c.readInspectionPage(t, path+"&limit=1&cursor="+page.NextCursor, secondID)
			if next.NextCursor != "" ||
				c.readInspectionPage(t, path+"&limit=2", firstID, secondID).NextCursor != "" {
				t.Fatal("last or exact-limit page unexpectedly has a cursor")
			}
			switch tc.path {
			case "blocked-runs":
				message := fmt.Sprint(item["error"])
				if !strings.Contains(message, "?[redacted] Bearer [redacted]") ||
					!strings.HasSuffix(message, "...") ||
					utf8.RuneCountInString(message) != 512 ||
					item["inflightKind"] != "model" ||
					item["inflightSequence"] != float64(0) {
					t.Fatalf("unexpected blocked run projection: %v", item)
				}
				if _, exists := next.Items[0]["inflightSequence"]; exists {
					t.Fatal("missing inflight marker should be omitted")
				}
			case "save-blocked-sandboxes":
				if item["podUID"] != "pod" || item["workspaceUID"] != "workspace" ||
					item["checkpointRetryCount"] != float64(
						3,
					) || next.Items[0]["stoppedAt"] != nil {
					t.Fatalf("unexpected sandbox projection: %v / %v", item, next.Items[0])
				}
			case "memory-operations":
				if item["archiveClaimed"] != true || next.Items[0]["archiveClaimed"] != false ||
					item["opType"] != "Retire" || next.Items[0]["opType"] != "Create" ||
					item["status"] != "Pending" || next.Items[0]["status"] != "Pending" {
					t.Fatalf("unexpected memory projection: %v / %v", item, next.Items[0])
				}
			}
		})
	}
	memory := opsPrefix + "memory-operations?tenantID=tenant&minAgeSeconds=3600"
	c.readInspectionPage(t, memory+"&status=Rejected", "memory-rejected")
	c.readInspectionPage(t, memory+"&status=Pending%2CRejected", "memory-a", "memory-b", "memory-rejected")
	c.readInspectionPage(t, memory+"&opType=Retire", "memory-a")
	c.readInspectionPage(t, opsPrefix+"memory-operations?tenantID=missing")
}

func seedOpsRows(t *testing.T, db *gorm.DB) {
	t.Helper()
	statements := []struct {
		sql  string
		args []any
	}{
		{
			sql: `INSERT INTO durable_run
				(id, tenant_id, owner_id, project_id, session_id, request_key, request_hash,
				spec, context_snapshot, state, output, error, status, deadline, max_attempts, updated_at)
				SELECT id, tenant, 'owner', 'project', 'session', id, 'hash', '{"secret-spec":true}',
					'{"secret-context":true}', marker, 'secret-output', error, status,
					statement_timestamp() + interval '1 day', 3,
					date_trunc('second', statement_timestamp()) - age
				FROM (VALUES
					('run-a','tenant','Blocked',interval '2 hours',
					 '{"private":"secret-state","inflightModel":{"kind":"model","sequence":0,"providerRef":"secret-provider"}}'::jsonb, ?),
					('run-b','tenant','Blocked',interval '2 hours','{}'::jsonb,''),
					('run-fresh','tenant','Blocked',interval '0 seconds','{}'::jsonb,''),
					('run-other','other','Blocked',interval '2 hours','{}'::jsonb,''),
					('run-queued','tenant','Queued',interval '2 hours','{}'::jsonb,'')
				) AS r(id, tenant, status, age, marker, error)`,
			args: []any{
				"https://example.test/api?key=secret-query Bearer secret-bearer " + strings.Repeat(
					"字",
					600,
				),
			},
		},
		{
			sql: `INSERT INTO sandbox
				(id, tenant_id, owner_id, project_id, session_id, status, request_key, request_hash,
				 profile_id, profile_revision, lease_id, checkpoint_attempt, resume_checkpoint,
				 saved_checkpoint, restore_from_sandbox_id, pod_uid, workspace_uid, required_save,
				 generation, checkpoint_retry_count, created_at, stopped_at, updated_at)
				SELECT id, 'tenant', 'owner', 'project', 'session', status, 'secret-' || id,
					'hash', 'secret-profile', 1, 'secret-lease', 'secret-attempt', 'secret-resume',
					'secret-saved', 'secret-restore', 'pod', 'workspace', true, 2, 3,
					date_trunc('second', statement_timestamp()) - interval '2 hours',
					date_trunc('second', statement_timestamp()) - stop_age, statement_timestamp()
				FROM (VALUES
					('sandbox-a','SaveBlocked',interval '2 hours'),
					('sandbox-b','SaveBlocked',NULL),
					('sandbox-fresh','SaveBlocked',interval '0 seconds'),
					('sandbox-active','Active',interval '2 hours')
				) AS s(id, status, stop_age)`,
		},
		{
			sql: `INSERT INTO memory_operation
				(id, tenant_id, owner_id, actor_id, request_key, intent_digest, op_type, entry_id,
				expected_revision, document, binding, version_ref, status, archive_claim, archive_until,
				created_at, updated_at)
				SELECT id, 'tenant', 'owner', 'actor', id, 'digest', op, 'entry', 2,
					'{"private":"secret-document"}'::jsonb, binding, binding, status, claim,
					CASE WHEN claim <> '' THEN statement_timestamp() + interval '1 minute' END,
					date_trunc('second', statement_timestamp()) - age, statement_timestamp()
				FROM (VALUES
					('memory-a','Retire','Pending',interval '2 hours','secret-claim','{"private":"secret-binding"}'::jsonb),
					('memory-b','Create','Pending',interval '2 hours','',NULL),
					('memory-fresh','Create','Pending',interval '0 seconds','',NULL),
					('memory-rejected','Update','Rejected',interval '2 hours','',NULL),
					('memory-applied','Restore','Applied',interval '2 hours','',NULL)
				) AS m(id, op, status, age, claim, binding)`,
		},
	}
	for _, stmt := range statements {
		if err := db.Exec(stmt.sql, stmt.args...).Error; err != nil {
			t.Fatal(err)
		}
	}
}
