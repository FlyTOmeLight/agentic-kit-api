package memory

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/FlyTOmeLight/server-go/constants"
	"github.com/gin-gonic/gin"

	appexecution "github.com/FlyTOmeLight/agentic-kit-api/internal/app/execution"
	runapp "github.com/FlyTOmeLight/agentic-kit-api/internal/app/run"
	sessionapp "github.com/FlyTOmeLight/agentic-kit-api/internal/app/session"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

type recallAgentArchive struct {
	client.ArtifactStore
	payload []byte
}

func (*recallAgentArchive) EnsureCollection(context.Context, client.Identity, string) (string, error) {
	return "agent-collection", nil
}

func (a *recallAgentArchive) GetPayload(context.Context, client.Identity, string, string) ([]byte, error) {
	return a.payload, nil
}

func TestProjectSharedRecallFromChatAndApplicationHTTP(t *testing.T) {
	memories, store := testService(t)
	memories.WithProjectWriteCheck(allowMemoryProject)
	ctx := sharedContext(t.Context())
	tenantCtx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant"})
	create := func(ctx context.Context, user, subject string, kind memory.ScopeKind, visibility memory.OutputVisibility) (*memory.Entry, memory.Document) {
		t.Helper()
		scope, _ := access.FromContext(ctx)
		doc := factDocument(
			memory.Scope{Kind: kind, Tenant: scope.TenantID, Project: scope.ProjectID},
			subject,
			"editor preference",
			"use tabs",
		)
		doc.OutputVisibility = visibility
		entry, err := memories.Create(ctx, user, user, subject, doc)
		if err != nil {
			t.Fatal(err)
		}
		return entry, doc
	}
	shared, doc := create(ctx, "alice", "shared", memory.ScopeProjectShared, "")
	shared, err := memories.Update(ctx, "alice", "alice", "shared-edit", shared.ID, shared.Revision, doc)
	if err != nil {
		t.Fatal(err)
	}
	chatPrivate, _ := create(ctx, "bob", "chat-private", memory.ScopeOwnerPrivate, memory.OutputPrivate)
	projectPublic, _ := create(ctx, "bob", "actor-public", memory.ScopeActorProject, memory.OutputProject)
	create(ctx, "bob", "actor-private", memory.ScopeActorProject, memory.OutputPrivate)
	tenantChat, _ := create(tenantCtx, "bob", "tenant-chat", memory.ScopeOwnerPrivate, memory.OutputPrivate)
	tenantApplication, _ := create(
		tenantCtx,
		"bob",
		"tenant-application",
		memory.ScopeActorPrivate,
		memory.OutputPrivate,
	)

	agentConfig := agent.AgentConfig{
		Prompt:   &agent.PromptSpec{Inline: "System instructions."},
		Model:    agent.ModelSpec{Name: "test", BaseURL: "http://model.test/v1"},
		MaxTurns: 5,
	}
	payload, err := json.Marshal(agentConfig)
	if err != nil {
		t.Fatal(err)
	}
	registerAgent := func(project string) string {
		t.Helper()
		row := table.Agent{
			ID: durable.NewID(), TenantID: "tenant", ProjectID: project, OwnerID: "bob",
			Name: "recall", Draft: agentConfig, Revision: 1, PublishedRevision: 1, PublishedVersion: 1,
		}
		if err := store.DB().Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		if err := store.DB().Create(&table.AgentVersion{
			AgentID: row.ID, Number: 1,
			ArtifactVersionID: "version", ArtifactVersionURI: "artifact://fixture/version",
		}).Error; err != nil {
			t.Fatal(err)
		}
		return row.ID
	}
	projectAgent, tenantAgent := registerAgent("project"), registerAgent("")

	router := gin.New()
	router.Use(func(c *gin.Context) {
		project := ""
		if c.GetHeader("Authorization") == "Bearer project" {
			project = "project"
		}
		c.Set(constants.KeyUserID, "bob")
		c.Set(constants.KeyTenantID, "tenant")
		c.Set(constants.KeyProjectID, project)
		c.Request = c.Request.WithContext(
			access.WithScope(c.Request.Context(), access.Scope{TenantID: "tenant", ProjectID: project}),
		)
	})
	executions := appexecution.NewService(store, &recallAgentArchive{payload: payload}).
		WithMemoryRecaller(memories).WithProjectReadCheck(allowMemoryProject)
	runapp.NewController(nil, executions, nil, config.CallbackConfig{}).RegisterExecutionRoutes(router)
	sessionapp.NewController(sessionapp.NewService(store, executions)).RegisterRoutes(router.Group("/v1"))
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	for _, path := range []struct {
		name                      string
		projectEntry, tenantEntry *memory.Entry
	}{
		{name: "chat", projectEntry: chatPrivate, tenantEntry: tenantChat},
		{name: "application", projectEntry: projectPublic, tenantEntry: tenantApplication},
	} {
		t.Run(path.name, func(t *testing.T) {
			for _, test := range []struct {
				name       string
				filter     *sdk.MemoryRecallFilter
				query      string
				tenantOnly bool
				want       []string
			}{
				{name: "default", want: []string{shared.ID, path.projectEntry.ID}},
				{name: "entry budget", filter: &sdk.MemoryRecallFilter{MaxEntries: 1}, want: []string{shared.ID}},
				{name: "byte budget", filter: &sdk.MemoryRecallFilter{MaxBytes: shared.MaterialBytes()}, want: []string{shared.ID}},
				{name: "exclude shared", filter: &sdk.MemoryRecallFilter{IncludeProjectShared: new(bool)}, want: []string{path.projectEntry.ID}},
				{name: "tenant only", tenantOnly: true, want: []string{path.tenantEntry.ID}},
				{
					name: "hybrid with tsquery punctuation", query: `which editor ' & | ! : ( ) < > * \`,
					filter: &sdk.MemoryRecallFilter{Mode: memory.RecallModeHybrid}, want: []string{shared.ID, path.projectEntry.ID},
				},
				{
					name: "exact with tsquery punctuation", query: `which editor ' & | ! : ( ) < > * \`,
					filter: &sdk.MemoryRecallFilter{Mode: memory.RecallModeExact},
				},
			} {
				t.Run(test.name, func(t *testing.T) {
					requestCtx, bearer, project, agentID := ctx, "project", "project", projectAgent
					if test.tenantOnly {
						requestCtx, bearer, project, agentID = tenantCtx, "tenant", "", tenantAgent
					}
					api, err := sdk.NewClient(server.URL, bearer, server.Client())
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = api.Close() })
					key := durable.NewID()
					query := test.query
					if query == "" {
						query = "editor"
					}
					var submit func(memory.Selection, *sdk.MemoryRecallFilter) (string, error)
					if path.name == "chat" {
						session, err := store.CreateSession(requestCtx, "bob", agentID, "")
						if err != nil {
							t.Fatal(err)
						}
						submit = func(selection memory.Selection, filter *sdk.MemoryRecallFilter) (string, error) {
							response, err := api.Sessions.SendMessage(
								requestCtx,
								&sdk.SendMessageRequest{
									SessionID:      session.ID,
									IdempotencyKey: key,
									Query:          query,
									Memory:         string(selection),
									MemoryFilter:   filter,
								},
							)
							if err != nil {
								return "", err
							}
							return response.ID, nil
						}
					} else {
						spec := sdk.ExecutionSpec{
							AgentID:      agentID,
							AgentVersion: 1,
							Query:        query,
							Scope: &sdk.Scope{
								TenantID:  "tenant",
								ProjectID: project,
								ActorID:   "bob",
								TaskID:    key,
								RoundID:   "round",
							},
						}
						submit = func(selection memory.Selection, filter *sdk.MemoryRecallFilter) (string, error) {
							response, err := api.Executions.Submit(
								requestCtx,
								&sdk.SubmitExecutionRequest{
									Spec:           spec,
									IdempotencyKey: key,
									TimeoutSeconds: 60,
									Memory:         string(selection),
									MemoryFilter:   filter,
								},
							)
							if err != nil {
								return "", err
							}
							return response.ID, nil
						}
					}
					id, err := submit(memory.SelectionRecall, test.filter)
					if err != nil {
						t.Fatal(err)
					}
					run, err := store.Get(requestCtx, "bob", id)
					if err != nil {
						t.Fatal(err)
					}
					snapshot, err := contextbuilder.DecodeSnapshot(
						contextbuilder.Envelope(run.ContextSnapshot),
					)
					if err != nil {
						t.Fatal(err)
					}
					var got []string
					for _, block := range snapshot.Materials.Memory {
						got = append(got, block.Source.ID)
					}
					wantMode := contextbuilder.MemoryRecall
					if len(test.want) == 0 {
						wantMode = contextbuilder.MemoryEmpty
					}
					if snapshot.MemoryMode != wantMode ||
						!slices.Equal(got, test.want) {
						t.Fatalf(
							"frozen memory: mode=%q, entries=%v, want %v",
							snapshot.MemoryMode,
							got,
							test.want,
						)
					}
					if test.name == "default" {
						filter := &sdk.MemoryRecallFilter{IncludeProjectShared: new(bool)}
						_, err := submit(memory.SelectionRecall, filter)
						assertSharedHTTPError(t, err, http.StatusConflict, "Conflict")
						_, err = submit(memory.SelectionOff, filter)
						assertSharedHTTPError(t, err, http.StatusBadRequest, "InvalidParameter")
					}
					mode := ""
					if test.filter != nil {
						mode = test.filter.Mode
					}
					for _, alternative := range []string{"", memory.RecallModeExact, memory.RecallModeHybrid} {
						if alternative != mode {
							_, err := submit(
								memory.SelectionRecall,
								&sdk.MemoryRecallFilter{Mode: alternative},
							)
							assertSharedHTTPError(t, err, http.StatusConflict, "Conflict")
						}
					}
					_, err = submit(memory.SelectionRecall, &sdk.MemoryRecallFilter{Mode: "vector"})
					assertSharedHTTPError(t, err, http.StatusBadRequest, "InvalidParameter")
					_, err = submit(
						memory.SelectionOff,
						&sdk.MemoryRecallFilter{Mode: memory.RecallModeHybrid},
					)
					assertSharedHTTPError(t, err, http.StatusBadRequest, "InvalidParameter")
				})
			}
		})
	}
}
