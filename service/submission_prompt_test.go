package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tenantv1 "github.com/FlyTOmeLight/forge-tenant-api/sdk/go/tenantv1"
	"github.com/FlyTOmeLight/prompt-studio/pkg/promptspec"
	"github.com/FlyTOmeLight/server-go/constants"
	"github.com/gin-gonic/gin"

	appagent "github.com/FlyTOmeLight/agentic-kit-api/internal/app/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestInternalSubmissionRejectsRevokedTenantPromptRead(t *testing.T) {
	const tenant, project, owner = "tenant", "project", "owner"
	const hot = "artifact://tenant/artifacts/prompt/p1/versions/v1"
	const cold = "artifact://tenant/artifacts/prompt/p2/versions/v2"
	const alias = "artifact://tenant/artifacts/prompt/p1/aliases/production"
	const text = "Shared instructions"
	payload, err := promptspec.CompilePrompt(promptspec.PromptSourcePayload{
		SchemaVersion:  promptspec.PromptSchemaVersion,
		PromptType:     promptspec.TypeText,
		TemplateSyntax: promptspec.TemplateSyntax,
		Body: promptspec.PromptBody{
			Template: text,
		},
		VariablesSchema: map[string]any{"type": "object"},
	}, nil, promptspec.CompileOptions{TenantID: tenant})
	if err != nil {
		t.Fatal(err)
	}
	store := durableTestStore(t)
	var revoked atomic.Bool
	var tenantChecks, projectChecks atomic.Int32
	serviceKey, callerKey := strings.Repeat("k", 32), strings.Repeat("s", 32)
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/internal/v1/service/self":
			if req.Header.Get("Authorization") != "Bearer "+callerKey {
				t.Error("unexpected propagation credential")
			}
			writeFakeJSON(w, http.StatusOK, map[string]string{"service": "caller"})
		case "/internal/v1/access/check":
			var check tenantv1.CheckAccessRequest
			if err := json.NewDecoder(req.Body).Decode(&check); err != nil ||
				req.Header.Get("Authorization") != "Bearer "+serviceKey ||
				check.UserID != owner || check.TenantID != tenant || check.Action != tenantv1.AccessRead {
				t.Errorf("unexpected Forge access request: %+v (%v)", check, err)
			}
			allowed := false
			if check.ProjectID == "" {
				tenantChecks.Add(1)
				allowed = !revoked.Load()
			} else {
				projectChecks.Add(1)
			}
			writeFakeJSON(w, http.StatusOK, tenantv1.CheckAccessResponse{
				Allowed: allowed, Read: allowed, TenantID: tenant, ProjectID: check.ProjectID,
			})
		default:
			t.Errorf("unexpected Forge endpoint: %s", req.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(forge.Close)
	tenantClient, err := client.NewTenant(forge.URL, serviceKey, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tenantClient.Close() })
	propagation, err := tenantClient.Propagation([]string{"caller"})
	if err != nil {
		t.Fatal(err)
	}

	artifactServer, _ := newFakeArtifact(t)
	artifact := &countedPromptResolver{
		ArtifactOperations: newArtifactClient(t, artifactServer),
		prompts: map[string]*client.ResolvedPrompt{
			hot:   {ArtifactID: "p1", VersionURI: hot, Version: "1", Payload: payload},
			cold:  {ArtifactID: "p2", VersionURI: cold, Version: "2", Payload: payload},
			alias: {ArtifactID: "p1", VersionURI: hot, Version: "1", Payload: payload},
		},
	}
	router := gin.New()
	newRoutes(store, nil, artifact, nil, nil, nil, config.CallbackConfig{}, Authentication{
		Propagation: propagation,
		TenantRead:  tenantClient.CanReadTenant,
		ProjectRead: tenantClient.CanReadProject,
	}, execution.PricingCatalog{}).register(router.Group(""))
	agents := appagent.NewService(
		store.DB(),
		artifact,
		false,
		tenantClient.CanReadProject,
		tenantClient.CanReadTenant,
	)
	ctx := access.WithScope(t.Context(), access.Scope{TenantID: tenant, ProjectID: project})
	identity := client.Identity{TenantID: tenant, ProjectID: new(project), PropagatedUserID: owner}
	publish := func(uri string) *agent.AgentVersion {
		t.Helper()
		draft, err := agents.CreateAgent(ctx, owner, uri, agent.AgentConfig{
			Prompt: &agent.PromptSpec{ArtifactURI: uri},
			Model:  agent.ModelSpec{Name: "test", BaseURL: "http://model.test/v1"}, MaxTurns: 5,
		})
		if err != nil {
			t.Fatal(err)
		}
		version, err := agents.PublishAgent(ctx, identity, owner, draft.ID, draft.Revision)
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	submit := func(version *agent.AgentVersion, key string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(sdk.SubmitExecutionRequest{
			Spec: sdk.ExecutionSpec{
				AgentID:      version.AgentID,
				AgentVersion: version.Number,
				Query:        "review",
				Scope: &sdk.Scope{
					TenantID:  tenant,
					ProjectID: project,
					ActorID:   owner,
					TaskID:    key,
					RoundID:   "round",
				},
			},
			TimeoutSeconds: 60,
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/internal/v1/executions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		req.Header.Set("Authorization", "Bearer "+callerKey)
		req.Header.Set(constants.HeaderImpersonateTenantID, tenant)
		req.Header.Set(constants.HeaderImpersonateProjectID, project)
		req.Header.Set(constants.HeaderImpersonateUserID, owner)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, req)
		return response
	}

	warmAgent, coldAgent, aliasAgent := publish(hot), publish(cold), publish(alias)
	prior := artifact.resolves
	for _, key := range []string{"prime", "reuse"} {
		response := submit(warmAgent, key)
		var accepted execution.Run
		if response.Code != http.StatusAccepted || json.Unmarshal(response.Body.Bytes(), &accepted) != nil {
			t.Fatalf("submit with only tenant read (%s): HTTP %d %s", key, response.Code, response.Body)
		}
		run, err := store.Get(ctx, owner, accepted.ID)
		if err != nil || run.Spec.SystemPrompt != text || run.Spec.PromptManifest == nil ||
			run.Spec.PromptManifest.VersionURI != hot {
			t.Fatalf("frozen tenant prompt (%s): run=%+v err=%v", key, run, err)
		}
	}
	if artifact.resolves != prior+1 {
		t.Fatalf("two submissions of the fixed version resolved %d times, want 1", artifact.resolves-prior)
	}

	revoked.Store(true)
	for _, test := range []struct {
		name    string
		version *agent.AgentVersion
	}{
		{name: "fixed version with warm cache", version: warmAgent},
		{name: "fixed version with cold cache", version: coldAgent},
		{name: "alias", version: aliasAgent},
	} {
		t.Run(test.name, func(t *testing.T) {
			key := "revoked-" + strings.ReplaceAll(test.name, " ", "-")
			resolves, checks := artifact.resolves, tenantChecks.Load()
			response := submit(test.version, key)
			if response.Code != http.StatusForbidden {
				t.Fatalf("submit after revocation: HTTP %d %s", response.Code, response.Body)
			}
			if artifact.resolves != resolves || tenantChecks.Load() != checks+1 {
				t.Fatalf("revoked submission made %d prompt resolves and %d tenant checks",
					artifact.resolves-resolves, tenantChecks.Load()-checks)
			}
			var count int64
			if err := store.DB().
				Model(&table.Run{}).
				Where("request_key = ?", key).
				Count(&count).
				Error; err != nil ||
				count != 0 {
				t.Fatalf("revoked submission persisted %d runs: %v", count, err)
			}
		})
	}
	if projectChecks.Load() != 0 {
		t.Fatalf("tenant-only Prompts required %d project checks", projectChecks.Load())
	}
}

type countedPromptResolver struct {
	client.ArtifactOperations
	prompts  map[string]*client.ResolvedPrompt
	resolves int
}

func (a *countedPromptResolver) ResolvePrompt(
	_ context.Context, _ client.Identity, uri string,
) (*client.ResolvedPrompt, error) {
	a.resolves++
	if prompt := a.prompts[uri]; prompt != nil {
		return prompt, nil
	}
	return nil, agent.ErrNotFound
}
