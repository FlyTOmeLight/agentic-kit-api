package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

type workerAttachmentArtifact struct {
	stubWorkerSkillArtifact
	access func(client.Identity, client.AttachmentAccessRequest) client.AttachmentAccessResult
}

func (a *workerAttachmentArtifact) AccessAttachment(
	_ context.Context,
	identity client.Identity,
	req client.AttachmentAccessRequest,
) (client.AttachmentAccessResult, error) {
	return a.access(identity, req), nil
}

func TestWorkerAttachmentAccessRoute(t *testing.T) {
	store := durableTestStore(t)
	const workerToken = "trusted-worker-service-key-000000000000"
	const otherToken = "another-valid-service-key-000000000000"
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/service/self" {
			t.Errorf("unexpected Forge request: %s", r.URL.Path)
		}
		var service string
		switch r.Header.Get("Authorization") {
		case "Bearer " + workerToken:
			service = "worker-service"
		case "Bearer " + otherToken:
			service = "other-service"
		default:
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"service": service})
	}))
	t.Cleanup(forge.Close)
	tenant, err := client.NewTenant(forge.URL, strings.Repeat("c", 32), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tenant.Close() })
	auth := newTestAuthentication(nil)
	auth.Worker, err = tenant.Service([]string{"worker-service"})
	if err != nil {
		t.Fatal(err)
	}
	const uri = "artifact://tenant/artifacts/media/versions/v1/files/image.png"
	const data = "\x89PNG\r\n\x1a\nfile"
	const name = "图片 #1.png"
	const signed = "https://s3.example.test/image.png?sig=short-lived"
	now := time.Now()
	lease := now.Add(time.Minute)
	attachment := execution.Attachment{
		ID: "file-1", Kind: execution.AttachmentImage, Name: name, MediaType: "image/png",
		URI: uri, ArtifactURI: uri, SizeBytes: int64(len(data)),
	}
	row := table.Run{
		ID:          durable.NewID(),
		TenantID:    "run-tenant",
		ProjectID:   "run-project",
		OwnerID:     "run-owner",
		SessionID:   durable.NewID(),
		RequestKey:  durable.NewID(),
		RequestHash: "hash",
		MaxAttempts: 3,
		Status:      execution.Running,
		WorkerID:    "worker-1",
		Epoch:       1,
		Deadline:    now.Add(2 * time.Minute),
		LeaseUntil:  &lease,
		Spec: table.ExecutionSnapshot{
			DirectArtifactAttachments: true,
			Attachments:               []execution.Attachment{attachment},
		},
	}
	if err := store.DB().Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	calls := 0
	artifact := &workerAttachmentArtifact{
		access: func(identity client.Identity, req client.AttachmentAccessRequest) client.AttachmentAccessResult {
			calls++
			if identity.TenantID != row.TenantID || identity.ProjectID == nil ||
				*identity.ProjectID != row.ProjectID ||
				identity.PropagatedUserID != row.OwnerID ||
				req.Attachment != attachment ||
				req.Now.IsZero() ||
				req.PresignTTL != 55*time.Second ||
				len(req.PresignedPublicOrigins) != 1 {
				t.Errorf("grant request did not use Run scope or server config: %+v %+v", identity, req)
			}
			if req.Mode == "inline" {
				return client.AttachmentAccessResult{Delivery: "inline", Data: []byte(data)}
			}
			return client.AttachmentAccessResult{
				Delivery:  "url",
				URL:       signed,
				ExpiresAt: req.LeaseUntil.Add(-5 * time.Second),
			}
		},
	}
	makeHandler := func(enabled bool) http.Handler {
		router := gin.New()
		options := routeOptions{attachments: config.AttachmentsConfig{
			ArtifactDirectEnabled:  enabled,
			PresignTTLSeconds:      55,
			PresignedPublicOrigins: []string{"https://s3.example.test"},
		}}
		newRoutes(
			store,
			nil,
			artifact,
			nil,
			nil,
			nil,
			config.CallbackConfig{},
			auth,
			execution.PricingCatalog{},
			options,
		).
			register(router.Group(""))
		return router
	}
	path := "/internal/v1/worker/runs/" + row.ID + "/attachments/access"
	handler := makeHandler(true)
	for _, tc := range []struct {
		name, token, workerID, artifactURI, mode string
		status                                   int
		disabled                                 bool
	}{
		{name: "disabled", disabled: true, status: 404},
		{name: "no service credential", status: 401},
		{name: "wrong service", token: otherToken, status: 403},
		{name: "invalid mode", token: workerToken, mode: "redirect", status: 400},
		{name: "wrong worker", token: workerToken, workerID: "worker-2", status: 409},
		{name: "unfrozen URI", token: workerToken, artifactURI: uri + "-other", status: 404},
		{name: "inline", token: workerToken, mode: "inline", status: 200},
		{name: "url", token: workerToken, status: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker, fileURI := tc.workerID, tc.artifactURI
			if worker == "" {
				worker = row.WorkerID
			}
			if fileURI == "" {
				fileURI = uri
			}
			body, err := json.Marshal(sdk.AccessRunAttachmentRequest{
				WorkerID: worker, Epoch: 1, ArtifactURI: fileURI, Mode: tc.mode,
			})
			if err != nil {
				t.Fatal(err)
			}
			router := handler
			if tc.disabled {
				router = makeHandler(false)
			}
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tc.token)
			req.Header.Set("X-Impersonate-Target-Tenant-Id", "ignored")
			req.Header.Set("X-Impersonate-Target-User-Id", "ignored")
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			if resp.Code != tc.status || resp.Header().Get("Location") != "" ||
				resp.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("response = %d %s", resp.Code, resp.Body)
			}
			if tc.status != http.StatusOK {
				return
			}
			if tc.mode == "inline" {
				for header, want := range map[string]string{
					"Content-Type": "application/octet-stream", "X-Attachment-Delivery": "inline",
					"X-Attachment-Media-Type": attachment.MediaType, "X-Attachment-Name": url.PathEscape(name),
					"X-Attachment-Size-Bytes": strconv.Itoa(len(data)), "Content-Length": strconv.Itoa(len(data)),
				} {
					if got := resp.Header().Get(header); got != want {
						t.Errorf("%s = %q, want %q", header, got, want)
					}
				}
				if resp.Body.String() != data {
					t.Fatal("inline body changed")
				}
				return
			}
			var result sdk.RunAttachmentAccess
			if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil ||
				result.Delivery != "url" || result.URL != signed || result.ExpiresAt.IsZero() ||
				result.MediaType != attachment.MediaType || result.Name != name || result.SizeBytes != int64(len(data)) ||
				!strings.HasPrefix(resp.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("URL response = %+v, %v", result, err)
			}
		})
	}
	if calls != 2 {
		t.Fatalf("Artifact received %d calls, want 2", calls)
	}
	// P2-5: query parameters must never override JSON body fields such as mode="inline".
	t.Run("query cannot override json mode", func(t *testing.T) {
		body, err := json.Marshal(sdk.AccessRunAttachmentRequest{
			WorkerID: row.WorkerID, Epoch: 1, ArtifactURI: uri, Mode: "inline",
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(
			http.MethodPost,
			path+"?mode=auto&workerID=other-worker",
			strings.NewReader(string(body)),
		)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+workerToken)
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK ||
			resp.Header().Get("Content-Type") != "application/octet-stream" ||
			resp.Header().Get("X-Attachment-Delivery") != "inline" ||
			resp.Body.String() != data {
			t.Fatalf(
				"query overrode JSON inline mode: status=%d headers=%v body=%q",
				resp.Code,
				resp.Header(),
				resp.Body.String(),
			)
		}
	})
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "unknown field", body: `{"workerID":"worker-1","epoch":1,"artifactURI":"` + uri + `","extra":true}`},
		{name: "trailing json", body: `{"workerID":"worker-1","epoch":1,"artifactURI":"` + uri + `"} {}`},
		{name: "oversized body", body: `{"workerID":"` + strings.Repeat("a", 20<<10) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+workerToken)
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("expected 400 for %s, got %d %s", tc.name, resp.Code, resp.Body.String())
			}
		})
	}
}
