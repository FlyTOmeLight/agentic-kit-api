package service

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	serrors "github.com/FlyTOmeLight/server-go/errors"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestAgentCanaryRollout(t *testing.T) {
	ctx := t.Context()
	store := integrationStore(t)
	router := NewRouter(t, store, nil, map[string]string{testToken: "owner", "peer": "peer"})
	srv := httptest.NewServer(router)
	defer srv.Close()
	client, err := sdk.NewClient(srv.URL, testToken, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	first := createHTTPConversation(t, router)
	id := first.AgentID
	path := "/v1/agents/" + id + "/rollout"
	for _, body := range []string{
		`{"canaryWeight":-1}`, `{"canaryWeight":101}`, `{"canaryWeight":1}`,
		`{"canaryVersion":1,"canaryWeight":0}`, `{"forceMigrateActiveSessions":true}`,
		`{"canaryVersion":99}`, `{"canaryVersion":1,"canaryWeight":10}`,
		`{"promoteCanary":true}`, `{"forceMigrateActiveSessions":true,"canaryWeight":50}`,
		`{"forceMigrateActiveSessions":true,"promoteCanary":true}`,
		`{"createCanaryFromPublished":true,"subAgentPromptOverrides":{"missing":{"inline":"oops"}}}`,
	} {
		assertError(t, request(router, "PUT", path, body, testToken, ""), 400, "InvalidParameter")
	}
	assertError(t, request(router, "PUT", path, "{}", "peer", ""), 404, "NotFound")
	draft, err := client.Agents.Get(ctx, &sdk.GetAgentRequest{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	draft.Draft.Prompt.Inline = "private draft"
	draft.Draft.MaxTurns = 8
	_, err = client.Agents.Update(
		ctx,
		&sdk.UpdateAgentRequest{ID: id, Name: draft.Name, Config: draft.Draft, Revision: 1},
	)
	if err != nil {
		t.Fatal(err)
	}
	var revision int64
	rollout := func(req sdk.UpdateAgentRolloutRequest) *sdk.AgentRolloutResponse {
		t.Helper()
		req.ID = id
		req.ExpectedRolloutRevision = revision
		res, err := client.Agents.UpdateAgentRollout(ctx, &req)
		revision++
		if err != nil || res.Agent.RolloutRevision != revision || res.Agent.Revision != 2 ||
			res.Agent.Draft.Prompt.Inline != "private draft" {
			t.Fatalf("rollout %+v: %+v %v", req, res, err)
		}
		return res
	}
	started := rollout(
		sdk.UpdateAgentRolloutRequest{
			CreateCanaryFromPublished: true,
			CanaryWeight:              10,
			PromptOverride:            &sdk.PromptSpec{Inline: "canary"},
		},
	)
	if started.Agent.PublishedVersion != 1 || started.Agent.LatestVersion != 2 ||
		*started.Agent.CanaryVersion != 2 ||
		started.Agent.CanaryWeight != 10 {
		t.Fatalf("started: %+v", started)
	}
	assertError(
		t,
		request(router, "PUT", path, `{"expectedRolloutRevision":0,"canaryWeight":50}`, testToken, ""),
		409,
		"Conflict",
	)
	for _, weight := range []int{50, 100} {
		if got := rollout(
			sdk.UpdateAgentRolloutRequest{CanaryWeight: weight},
		); got.Agent.CanaryWeight != weight {
			t.Fatal(got)
		}
	}
	session, err := client.Sessions.Create(ctx, &sdk.CreateSessionRequest{AgentID: id})
	if err != nil || session.PinnedAgentVersion != 2 || session.RoutingBucket != "canary" {
		t.Fatalf("session: %+v %v", session, err)
	}
	send := func(key string) {
		t.Helper()
		sent, err := client.Sessions.SendMessage(
			ctx,
			&sdk.SendMessageRequest{SessionID: session.ID, IdempotencyKey: key, Query: "test"},
		)
		if err != nil {
			t.Fatal(err)
		}
		run, err := store.Get(ctx, "owner", sent.Run.ID)
		if err != nil || run.Spec.SystemPrompt != "canary" || run.Spec.MaxTurns != 5 ||
			run.ConfigVersion != "2" ||
			run.RoutingBucket != "canary" {
			t.Fatalf("sticky chat: %+v %v", run, err)
		}
	}
	send("one")
	claimed, err := store.Claim(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.CommitBoundary(
		ctx,
		claimed.Lease(),
		durable.Boundary{Kind: durable.BoundaryComplete, State: json.RawMessage(`{}`), Output: "ok"},
	); err != nil {
		t.Fatal(err)
	}
	rollout(sdk.UpdateAgentRolloutRequest{})
	fork, err := client.Sessions.Fork(ctx, &sdk.ForkSessionRequest{SessionID: session.ID})
	if err != nil || fork.PinnedAgentVersion != 2 || fork.RoutingBucket != "canary" {
		t.Fatalf("fork: %+v %v", fork, err)
	}
	primary, err := client.Sessions.Create(ctx, &sdk.CreateSessionRequest{AgentID: id})
	if err != nil || primary.PinnedAgentVersion != 1 || primary.RoutingBucket != "primary" {
		t.Fatalf("rollback: %+v %v", primary, err)
	}
	send("two")
	migrated := rollout(sdk.UpdateAgentRolloutRequest{ForceMigrateActiveSessions: true})
	if migrated.MigratedSessions != 1 {
		t.Fatalf("migration: %+v", migrated)
	}
	for _, want := range []struct {
		id      string
		version int64
		bucket  string
	}{{id: fork.ID, version: 1, bucket: "primary"}, {id: session.ID, version: 2, bucket: "canary"}} {
		got, err := store.Session(ctx, "owner", want.id)
		if err != nil || got.PinnedAgentVersion != want.version || got.RoutingBucket != want.bucket {
			t.Fatalf("migration: %+v %v", got, err)
		}
	}

	for _, req := range []sdk.UpdateAgentRolloutRequest{
		{ForceMigrateActiveSessions: true, CreateCanaryFromPublished: true},
		{ForceMigrateActiveSessions: true, CanaryVersion: new(int64(1))},
	} {
		req.ID = id
		req.ExpectedRolloutRevision = revision
		var apiErr *serrors.Error
		if _, err := client.Agents.UpdateAgentRollout(
			ctx,
			&req,
		); !errors.As(err, &apiErr) ||
			apiErr.Status != 400 {
			t.Fatalf("invalid rollback %+v: %v", req, err)
		}
	}
	active, err := store.Claim(ctx, "worker", time.Minute)
	if err != nil || active.SessionID != session.ID {
		t.Fatalf("claim active run: %+v %v", active, err)
	}
	if err := store.Cancel(ctx, "owner", active.ID); err != nil {
		t.Fatal(err)
	}
	retry := rollout(sdk.UpdateAgentRolloutRequest{ForceMigrateActiveSessions: true, CanaryVersion: new(int64(2))})
	if retry.MigratedSessions != 1 || retry.Agent.CanaryWeight != 0 || *retry.Agent.CanaryVersion != 2 {
		t.Fatalf("zero-weight retry: %+v", retry)
	}
	rollout(sdk.UpdateAgentRolloutRequest{CanaryWeight: 100})
	spec := sdk.ExecutionSpec{
		AgentID: id,
		Query:   "test",
		Scope:   &sdk.Scope{TenantID: "tenant", ActorID: "owner", TaskID: "task", RoundID: "round"},
	}
	submit := func(key string) (*sdk.SubmitExecutionResponse, error) {
		return client.Executions.Submit(
			ctx,
			&sdk.SubmitExecutionRequest{Spec: spec, TimeoutSeconds: 60, IdempotencyKey: key},
		)
	}
	app, err := submit("auto")
	if err != nil || !app.Created || app.Run.ConfigVersion != "2" {
		t.Fatalf("auto: %+v %v", app, err)
	}
	appSession, err := store.Session(ctx, "owner", app.Run.SessionID)
	if err != nil || appSession.PinnedAgentVersion != 2 || appSession.RoutingBucket != "canary" {
		t.Fatalf("auto session: %+v %v", appSession, err)
	}
	rollout(sdk.UpdateAgentRolloutRequest{})
	replay, err := submit("auto")
	if err != nil || replay.Created || replay.Run.ID != app.Run.ID {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	if err = store.Cancel(ctx, "owner", app.Run.ID); err != nil {
		t.Fatal(err)
	}
	spec.AgentVersion = 1
	var apiErr *serrors.Error
	if _, err = submit("explicit"); !errors.As(err, &apiErr) || apiErr.Status != 409 {
		t.Fatalf("explicit mismatch: %v", err)
	}
	spec.AgentVersion = -1
	if _, err = submit("negative"); !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("negative: %v", err)
	}
	spec.AgentVersion = 0
	next, err := submit("next")
	if err != nil || next.Run.ConfigVersion != "2" || next.Run.SessionID != app.Run.SessionID {
		t.Fatalf("sticky application: %+v %v", next, err)
	}
	spec.Scope.TaskID = "direct"
	spec.AgentVersion = 1
	direct, err := submit("direct")
	if err != nil {
		t.Fatal(err)
	}
	directSession, err := store.Session(ctx, "owner", direct.Run.SessionID)
	if err != nil || directSession.PinnedAgentVersion != 1 || directSession.RoutingBucket != "direct" {
		t.Fatalf("explicit session: %+v %v", directSession, err)
	}
	directRun, err := store.Get(ctx, "owner", direct.Run.ID)
	if err != nil || directRun.RoutingBucket != "direct" {
		t.Fatalf("explicit run: %+v %v", directRun, err)
	}
	promoted := rollout(sdk.UpdateAgentRolloutRequest{PromoteCanary: true, CanaryWeight: 100})
	if promoted.Agent.PublishedVersion != 2 || promoted.Agent.CanaryVersion != nil ||
		promoted.Agent.CanaryWeight != 0 {
		t.Fatalf("promotion: %+v", promoted)
	}
	rollout(sdk.UpdateAgentRolloutRequest{CanaryVersion: new(int64(1)), PromoteCanary: true})
	published, err := client.Agents.Publish(ctx, &sdk.PublishAgentRequest{ID: id, Revision: 2})
	if err != nil || published.Number != 3 || published.Config.Prompt.Inline != "private draft" {
		t.Fatalf("next version: %+v %v", published, err)
	}
}
