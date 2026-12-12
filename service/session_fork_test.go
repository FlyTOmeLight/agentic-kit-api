package service

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/FlyTOmeLight/server-go/constants"
	serrors "github.com/FlyTOmeLight/server-go/errors"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestSessionForkHTTPAndSDK(t *testing.T) {
	store := durableTestStore(t)
	router := NewRouter(t, store, nil, map[string]string{testToken: "owner"})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	newClient := func(project string) *sdk.Client {
		t.Helper()
		httpClient := &http.Client{
			Transport: scopeTransport{base: srv.Client().Transport, tenant: "tenant", project: project},
		}
		client, err := sdk.NewClient(srv.URL, testToken, httpClient)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}

	projClient := newClient("proj-1")
	createdAgent, err := projClient.Agents.Create(t.Context(), &sdk.CreateAgentRequest{
		Name: "fork-agent",
		Config: sdk.AgentConfig{
			Prompt:   &sdk.PromptSpec{Inline: "hello"},
			Model:    sdk.ModelSpec{Name: "m", BaseURL: "https://model.test/v1"},
			MaxTurns: 3,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := projClient.Agents.Publish(
		t.Context(),
		&sdk.PublishAgentRequest{ID: createdAgent.ID, Revision: 1},
	); err != nil {
		t.Fatal(err)
	}
	sess, err := projClient.Sessions.Create(t.Context(), &sdk.CreateSessionRequest{
		AgentID: createdAgent.ID, Title: "Main Chat",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Run 1: User (seq 1) -> Final (seq 2).
	sent, err := projClient.Sessions.SendMessage(t.Context(), &sdk.SendMessageRequest{
		SessionID: sess.ID, IdempotencyKey: "msg-1", Query: "hello world",
	})
	if err != nil || !sent.Created {
		t.Fatalf("SendMessage = %+v err=%v", sent, err)
	}
	claimed, err := store.Claim(t.Context(), "worker-1", 60_000_000_000)
	if err != nil || claimed.ID != sent.Run.ID {
		t.Fatalf("Claim err=%v", err)
	}
	if err := store.CommitBoundary(t.Context(), claimed.Lease(), durable.Boundary{
		Kind: durable.BoundaryComplete, State: json.RawMessage(`{}`), Output: "hi there",
	}); err != nil {
		t.Fatal(err)
	}

	// Cross-project fork -> 404 NotFound.
	otherProjClient := newClient("proj-2")
	_, err = otherProjClient.Sessions.Fork(t.Context(), &sdk.ForkSessionRequest{SessionID: sess.ID})
	var apiErr *serrors.Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("cross-project fork err=%v, want 404", err)
	}

	// Denied Forge project read -> 403 Forbidden.
	deniedClient := newClient("denied-proj")
	_, err = deniedClient.Sessions.Fork(t.Context(), &sdk.ForkSessionRequest{SessionID: sess.ID})
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("denied project fork err=%v, want 403", err)
	}

	// Mid-turn cutoff (seq 1 = User) -> 409 Conflict.
	seq1 := int64(1)
	_, err = projClient.Sessions.Fork(t.Context(), &sdk.ForkSessionRequest{
		SessionID: sess.ID, ThroughSeq: &seq1,
	})
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("mid-turn fork err=%v, want 409", err)
	}

	// Valid fork at default latest completed Final (seq 2) -> 201 Created.
	forked, err := projClient.Sessions.Fork(t.Context(), &sdk.ForkSessionRequest{SessionID: sess.ID})
	if err != nil {
		t.Fatalf("Fork err=%v", err)
	}
	if forked.Title != "Main Chat (1)" || forked.ParentSessionID != sess.ID ||
		forked.ForkedThroughSeq == nil || *forked.ForkedThroughSeq != 2 || forked.MessageSeq != 2 {
		t.Fatalf("forked = %+v", forked)
	}

	// Cross-project Get / List must NOT expose project-1's forked session or metadata!
	if _, err := otherProjClient.Sessions.Get(
		t.Context(),
		&sdk.GetSessionRequest{ID: forked.ID},
	); !errors.As(err, &apiErr) ||
		apiErr.Status != http.StatusNotFound {
		t.Fatalf("cross-project Get session err=%v, want 404", err)
	}
	otherList, err := otherProjClient.Sessions.List(t.Context(), &sdk.ListSessionsRequest{})
	if err != nil || len(otherList.Items) != 0 {
		t.Fatalf("cross-project List sessions = %+v err=%v, want empty", otherList, err)
	}

	// Empty chunked HTTP body (ContentLength == -1, 0 bytes) must succeed with 201 Created.
	chunkedReq, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		srv.URL+"/v1/sessions/"+sess.ID+"/fork",
		io.NopCloser(strings.NewReader("")),
	)
	if err != nil {
		t.Fatal(err)
	}
	chunkedReq.ContentLength = -1
	chunkedReq.Header.Set("Authorization", "Bearer "+testToken)
	chunkedReq.Header.Set(constants.HeaderTenantID, "tenant")
	chunkedReq.Header.Set(constants.HeaderProjectID, "proj-1")
	chunkedResp, err := srv.Client().Do(chunkedReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = chunkedResp.Body.Close() }()
	if chunkedResp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(chunkedResp.Body)
		t.Fatalf("empty chunked fork status=%d body=%s, want 201", chunkedResp.StatusCode, body)
	}

	// Normal session raw HTTP JSON MUST omit forkedThroughSeq; empty fork (throughSeq=0)
	// MUST explicitly serialize "forkedThroughSeq":0.
	rawGetReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/v1/sessions/"+sess.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	rawGetReq.Header.Set("Authorization", "Bearer "+testToken)
	rawGetReq.Header.Set(constants.HeaderTenantID, "tenant")
	rawGetReq.Header.Set(constants.HeaderProjectID, "proj-1")
	rawGetResp, err := srv.Client().Do(rawGetReq)
	if err != nil {
		t.Fatal(err)
	}
	rawGetBody, _ := io.ReadAll(rawGetResp.Body)
	_ = rawGetResp.Body.Close()
	if rawGetResp.StatusCode != http.StatusOK || strings.Contains(string(rawGetBody), `"forkedThroughSeq"`) {
		t.Fatalf(
			"normal session raw GET status=%d body=%s, want 200 without forkedThroughSeq",
			rawGetResp.StatusCode,
			rawGetBody,
		)
	}

	rawZeroReq, err := http.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		srv.URL+"/v1/sessions/"+sess.ID+"/fork",
		strings.NewReader(`{"throughSeq":0,"title":"Empty Branch"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	rawZeroReq.Header.Set("Authorization", "Bearer "+testToken)
	rawZeroReq.Header.Set("Content-Type", "application/json")
	rawZeroReq.Header.Set(constants.HeaderTenantID, "tenant")
	rawZeroReq.Header.Set(constants.HeaderProjectID, "proj-1")
	rawZeroResp, err := srv.Client().Do(rawZeroReq)
	if err != nil {
		t.Fatal(err)
	}
	rawZeroBody, _ := io.ReadAll(rawZeroResp.Body)
	_ = rawZeroResp.Body.Close()
	if rawZeroResp.StatusCode != http.StatusCreated ||
		!strings.Contains(string(rawZeroBody), `"forkedThroughSeq":0`) {
		t.Fatalf(
			"zero fork raw POST status=%d body=%s, want 201 with forkedThroughSeq:0",
			rawZeroResp.StatusCode,
			rawZeroBody,
		)
	}

	// Continuation on forked session works end-to-end.
	nextRun, err := projClient.Sessions.SendMessage(t.Context(), &sdk.SendMessageRequest{
		SessionID: forked.ID, IdempotencyKey: "fork-msg-1", Query: "explore option B",
	})
	if err != nil || !nextRun.Created || nextRun.Run.SessionID != forked.ID {
		t.Fatalf("SendMessage on fork = %+v err=%v", nextRun, err)
	}

	// Cross-project chat continuation AND idempotent replay with identical requestKey+query
	// MUST return 404 NotFound (never 200 replaying proj-1's run!).
	if _, err := otherProjClient.Sessions.SendMessage(t.Context(), &sdk.SendMessageRequest{
		SessionID: forked.ID, IdempotencyKey: "fork-msg-other-proj", Query: "explore option B",
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("cross-project SendMessage err=%v, want 404", err)
	}
	if _, err := otherProjClient.Sessions.SendMessage(t.Context(), &sdk.SendMessageRequest{
		SessionID: forked.ID, IdempotencyKey: "fork-msg-1", Query: "explore option B",
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("cross-project idempotent replay SendMessage err=%v, want 404", err)
	}

	msgs, err := projClient.Sessions.ListMessages(t.Context(), &sdk.ListMessagesRequest{SessionID: forked.ID})
	if err != nil || len(msgs.Items) != 3 || msgs.Items[2].Seq != 3 || msgs.Items[2].Content != "explore option B" {
		t.Fatalf("forked messages = %+v err=%v", msgs, err)
	}

	// When Authentication.ProjectRead is omitted (e.g. caller assembled via service.New without ProjectRead),
	// project-scoped Fork MUST fail closed with 403 Forbidden instead of bypassing Forge authorization.
	authNoProjectRead := newTestAuthentication(map[string]string{testToken: "owner"})
	authNoProjectRead.ProjectRead = nil
	noCheckRouter := newRouterWithAuthentication(t, store, nil, authNoProjectRead, config.CallbackConfig{}, nil)
	noCheckSrv := httptest.NewServer(noCheckRouter)
	t.Cleanup(noCheckSrv.Close)

	noCheckHTTP := &http.Client{
		Transport: scopeTransport{base: noCheckSrv.Client().Transport, tenant: "tenant", project: "proj-1"},
	}
	noCheckClient, err := sdk.NewClient(noCheckSrv.URL, testToken, noCheckHTTP)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = noCheckClient.Close() })
	if _, err := noCheckClient.Sessions.Fork(t.Context(), &sdk.ForkSessionRequest{
		SessionID: sess.ID,
	}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("fork without ProjectRead checker err=%v, want 403", err)
	}
}
