package sandboxcenter

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

func TestBrowserPodScreenshotMount(t *testing.T) {
	p, err := NewProvider(K8sConfig{Context: "test", Namespace: "sandbox", GuardImage: "guard:test"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, checkpoint, prepareMount, preparePath, subPath string
	}{
		{name: "new", checkpoint: "", prepareMount: "/workspace", preparePath: "/workspace/.browser-screenshots", subPath: ".browser-screenshots"},
		{name: "restored", checkpoint: "checkpoint", prepareMount: "/volume", preparePath: "/volume/workspace/.browser-screenshots", subPath: "workspace/.browser-screenshots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := p.podManifest(Sandbox{
				ID:               "browser",
				BrowserEnabled:   true,
				RuntimeImage:     "browser:test",
				ResumeCheckpoint: tc.checkpoint,
			}, admissionRequest{})
			spec := pod["spec"].(map[string]any)
			inits := spec["initContainers"].([]any)
			if tc.checkpoint != "" && inits[0].(map[string]any)["name"] != "restore" {
				t.Fatal("restore must precede prepare")
			}
			prepare := inits[len(inits)-1].(map[string]any)
			wantMount := map[string]any{"name": "workspace", "mountPath": tc.prepareMount}
			hasVolume := false
			for _, mount := range prepare["volumeMounts"].([]any) {
				if reflect.DeepEqual(mount, wantMount) {
					hasVolume = true
				}
			}
			cmd := prepare["command"].([]string)[2]
			for _, step := range []string{
				"shot_dir=" + tc.preparePath, `test ! -L "$shot_dir"`, `mkdir -p "$shot_dir"`,
				`chown 0:65534 "$shot_dir"`, `chmod 0750 "$shot_dir"`,
			} {
				if !strings.Contains(cmd, step) {
					t.Fatalf("prepare command missing %q: %s", step, cmd)
				}
			}
			guard := spec["containers"].([]any)[0].(map[string]any)
			want := map[string]any{
				"name":      "workspace",
				"mountPath": browserpolicy.ScreenshotDir,
				"subPath":   tc.subPath,
			}
			mounts := guard["volumeMounts"].([]any)
			if !hasVolume || !reflect.DeepEqual(mounts[len(mounts)-1], want) {
				t.Fatalf(
					"prepare workspace mount=%v, Guard mounts=%v, want %v",
					hasVolume,
					mounts,
					want,
				)
			}
		})
	}
}

func TestBrowserPodExternalProxySecret(t *testing.T) {
	cfg := K8sConfig{
		Context: "test", Namespace: "sandbox", GuardImage: "guard:test",
		BrowserExternalProxyURL:        "https://user:test-password@proxy.test:8443",
		BrowserExternalProxySecretName: "browser-proxy",
	}
	if _, err := NewProvider(cfg); err == nil || strings.Contains(err.Error(), "test-password") {
		t.Fatalf("invalid proxy userinfo: %v", err)
	}
	cfg.BrowserExternalProxyURL = "https://proxy.test:8443"
	for _, key := range []string{"", "credentials"} {
		cfg.BrowserExternalProxySecretKey = key
		p, err := NewProvider(cfg)
		if err != nil {
			t.Fatal(err)
		}
		pod := p.podManifest(
			Sandbox{ID: "browser", BrowserEnabled: true, RuntimeImage: "browser:test"},
			admissionRequest{},
		)
		data, err := json.Marshal(pod)
		if err != nil {
			t.Fatal(err)
		}
		wantKey := key
		if wantKey == "" {
			wantKey = "proxy-auth"
		}
		want := `"name":"SANDBOX_BROWSER_EXTERNAL_PROXY_AUTH","valueFrom":{"secretKeyRef":{"key":"` +
			wantKey + `","name":"browser-proxy"}}`
		if !bytes.Contains(data, []byte(want)) || bytes.Contains(data, []byte("test-password")) {
			t.Fatalf("proxy credentials must use only the Secret reference: %s", data)
		}
		data, err = json.Marshal(p.podManifest(Sandbox{ID: "shell"}, admissionRequest{}))
		if err != nil || bytes.Contains(data, []byte("SANDBOX_BROWSER_EXTERNAL_PROXY")) {
			t.Fatalf("ordinary Pod contains browser proxy environment: %s (%v)", data, err)
		}
	}
}

func setBrowserClaim(t *testing.T, store *Store, runID, workspace string) {
	t.Helper()
	if err := store.db.Exec(`UPDATE durable_run SET spec = spec || jsonb_build_object(
		'toolsets', '["browser"]'::jsonb,
		'filesystem', COALESCE(spec->'filesystem', '{}'::jsonb) || jsonb_build_object('provider','Sandbox','workspace',?::text),
		'browser', '{"maxTimeoutSec":99,"allowedDomains":["Example.COM."]}'::jsonb) WHERE id = ?`, workspace, runID).Error; err != nil {
		t.Fatal(err)
	}
}

func TestBrowserAcquisitionHashCompatibility(t *testing.T) {
	in := AcquireInput{
		TenantID: "tenant", OwnerID: "owner", ProfileID: "coding", ProfileRevision: 2,
		WorkerID: "worker", RunID: "run", RunEpoch: 4, WorkspaceSpec: "workspace", RuntimeImage: "ignored",
	}
	want := "tenant\x1fowner\x1fcoding\x1f2\x1fworker\x1frun\x1f4\x1fworkspace\x1ffalse\x1f"
	if got := hashRequest(in); got != want {
		t.Fatalf("old cold request hash = %q, want %q", got, want)
	}
	in.SessionID, in.ProjectID, in.ReuseSession, in.IdleTTLSeconds = "session", "project", true, 5
	want += "\x1fproject\x1fsession\x1ftrue\x1f5"
	if got := hashRequest(in); got != want {
		t.Fatalf("old reusable request hash = %q, want %q", got, want)
	}
	in.BrowserEnabled, in.RuntimeImage = true, "browser:test"
	if got := hashRequest(in); got != want+"\x1fbrowserEnabled=true\x1fbrowser:test" {
		t.Fatalf("browser request hash = %q", got)
	}
}

func TestBrowserAuthorizationAndReceipts(t *testing.T) {
	for _, reusable := range []bool{false, true} {
		name := "cold"
		if reusable {
			name = "reusable"
		}
		t.Run(name, func(t *testing.T) {
			store := testStore(t)
			router, _ := reuseRouter(t, store)
			log := filepath.Join(t.TempDir(), "browser-dispatch")
			t.Setenv("TEST_BROWSER_DISPATCH_LOG", log)
			acquire := acquireRequest{
				BrowserEnabled: true,
				TenantID:       "tenant",
				OwnerID:        "owner",
				WorkerID:       "worker",
				RunID:          "run",
				RunEpoch:       1,
				RequestKey:     "acquire",
				ProfileID:      "coding",
				ReuseSession:   reusable,
			}
			if reusable {
				base := newSessionAcquire(t, store)
				workspaceClaim(t, store, base, acquire.RunID)
				acquire.SessionID, acquire.ProjectID, acquire.IdleTTLSeconds, acquire.RequiredSave = base.SessionID, base.ProjectID, base.IdleTTLSeconds, true
			} else {
				createRunClaim(t, store, acquire.input())
			}
			sandboxRequest(t, router, http.MethodPost, "/v1/sandboxes", acquire, 403)
			store.WithBrowserEnabled(true)
			sandboxRequest(t, router, http.MethodPost, "/v1/sandboxes", acquire, 403)
			setBrowserClaim(t, store, acquire.RunID, "/workspace/sub")
			var view sandboxView
			if err := json.Unmarshal(
				sandboxRequest(t, router, http.MethodPost, "/v1/sandboxes", acquire, 200),
				&view,
			); err != nil || view.Sandbox == nil ||
				view.Lease == nil {
				t.Fatalf("acquire response: %+v %v", view, err)
			}
			path := "/v1/sandboxes/" + view.Sandbox.ID
			if !view.Sandbox.BrowserEnabled || view.Sandbox.RuntimeImage != "browser:test" ||
				view.Sandbox.Reusable != reusable {
				t.Fatalf("acquire did not freeze runtime: %+v", view.Sandbox)
			}
			sandboxRequest(t, router, http.MethodPost, path+"/operations", execRequest{
				LeaseID:    view.Lease.ID,
				Generation: view.Lease.SandboxGeneration,
				RequestKey: "shell",
				Script:     "true",
			}, 403)
			req := BrowserActionRequest{RequestKey: "snapshot", ActionRequest: browserpolicy.ActionRequest{
				LeaseID:        view.Lease.ID,
				Generation:     view.Lease.SandboxGeneration,
				Action:         "snapshot",
				TimeoutSeconds: 120,
				Params:         json.RawMessage(`{"b":2,"a":1}`),
			}}
			wrong := req
			wrong.LeaseID = "stale"
			sandboxRequest(t, router, http.MethodPost, path+"/browser", wrong, 409)
			wrong = req
			wrong.Generation++
			sandboxRequest(t, router, http.MethodPost, path+"/browser", wrong, 409)
			store.WithBrowserEnabled(false)
			sandboxRequest(t, router, http.MethodPost, path+"/browser", req, 403)
			acquire.BrowserEnabled = false
			sandboxRequest(t, router, http.MethodPost, "/v1/sandboxes", acquire, 403)
			store.WithBrowserEnabled(true)
			if err := store.db.Exec(
				`UPDATE durable_run SET spec = spec - 'toolsets' WHERE id = ?`,
				acquire.RunID,
			).Error; err != nil {
				t.Fatal(err)
			}
			sandboxRequest(t, router, http.MethodPost, path+"/browser", req, 403)
			setBrowserClaim(t, store, acquire.RunID, "/workspace/sub")
			first := sandboxRequest(t, router, http.MethodPost, path+"/browser", req, 200)
			req.Params = json.RawMessage(`{"a":1,"b":2}`)
			replay := sandboxRequest(t, router, http.MethodPost, path+"/browser", req, 200)
			if !bytes.Equal(first, replay) {
				t.Fatalf("replay differs: %s %s", first, replay)
			}
			var result BrowserActionResponse
			if err := json.Unmarshal(
				first,
				&result,
			); err != nil || result.Operation == nil ||
				result.BrowserSessionID != "session-1" {
				t.Fatalf("browser receipt = %s, %v", first, err)
			}
			opPath := path + "/operations/"
			var op Operation
			if err := json.Unmarshal(
				sandboxRequest(t, router, http.MethodGet, opPath+result.Operation.ID, nil, 200),
				&op,
			); err != nil ||
				op.Status != OpStatusSucceeded || op.Kind != "browser:snapshot" ||
				!strings.Contains(op.Output, `"text":"hello"`) {
				t.Fatalf("durable receipt = %+v, %v", op, err)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			var dispatched browserpolicy.GuardRequest
			if err := json.Unmarshal(data, &dispatched); err != nil || dispatched.TimeoutSeconds != 99 ||
				dispatched.Policy.AllowedDomains[0] != "example.com" || dispatched.Workspace != "/workspace/sub" ||
				dispatched.OperationID != op.ID {
				t.Fatalf("guard dispatch did not use frozen facts once: %s %v", data, err)
			}
			req.Action, req.RequestKey = "navigate", "navigate"
			body, _ := json.Marshal(req)
			httpReq := httptest.NewRequest(http.MethodPost, path+"/browser", bytes.NewReader(body))
			httpReq.Header.Set("Content-Type", "application/json")
			out := httptest.NewRecorder()
			router.ServeHTTP(out, httpReq)
			unknownID := out.Header().Get("X-Sandbox-Operation-ID")
			if out.Code != 502 || unknownID == "" {
				t.Fatalf("unknown response = %d %q", out.Code, out.Body)
			}
			sandboxRequest(t, router, http.MethodPost, path+"/browser", req, 502)
			if err := json.Unmarshal(
				sandboxRequest(t, router, http.MethodGet, opPath+unknownID, nil, 200),
				&op,
			); err != nil ||
				op.Status != OpStatusUnknown {
				t.Fatalf("unknown durable receipt = %+v %v", op, err)
			}
			data, err = os.ReadFile(log)
			if err != nil || bytes.Count(data, []byte("\n")) != 2 {
				t.Fatalf("replay caused a new dispatch: %s %v", data, err)
			}
		})
	}
}
