package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

const (
	sdkReferencePDF = "artifact://tenant/artifacts/demo/aliases/latest/files/source.pdf"
	sdkFrozenPDF    = "artifact://tenant/artifacts/demo/versions/v1/files/source.pdf"
)

func TestSDKReferenceEndToEndWorkflow(t *testing.T) {
	store := integrationStore(t)
	cache := eventRedis(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	var resolutions atomic.Int32
	installSDKReferencePDF(t, &resolutions)
	auth := sdkReferenceAuthentication(t)
	// Use the same router harness as NewRouter, with the independent Ops allowlist injected.
	server := httptest.NewServer(newRouterWithAuthentication(t, store, cache, auth, config.CallbackConfig{}, nil))
	t.Cleanup(server.Close)
	userHTTP := &http.Client{Transport: scopeTransport{base: server.Client().Transport, tenant: "tenant"}}
	api, err := sdk.NewClient(server.URL, opsUserToken, userHTTP)
	must(err)
	defer api.Close()

	agent, err := api.Agents.Create(ctx, &sdk.CreateAgentRequest{
		Name: "SDK Reference", Config: sdk.AgentConfig{
			Prompt:   &sdk.PromptSpec{Inline: "System instructions."},
			MaxTurns: 8,
			Model: sdk.ModelSpec{
				Name:            "reference-multimodal",
				BaseURL:         "https://model.example.test/v1",
				Stream:          new(true),
				InputModalities: []string{"text", "image", "document"},
			},
		},
	})
	must(err)
	version, err := api.Agents.Publish(ctx, &sdk.PublishAgentRequest{ID: agent.ID, Revision: agent.Revision})
	must(err)
	if version.Number != 1 || !version.Config.Model.Streaming() ||
		!version.Config.Model.SupportsInputModality("document") {
		t.Fatalf("published model: %+v", version)
	}
	session, err := api.Sessions.Create(
		ctx,
		&sdk.CreateSessionRequest{AgentID: agent.ID, Title: "Reference PDF Review"},
	)
	must(err)
	image := sdk.Attachment{
		Kind:      sdk.AttachmentImage,
		Name:      "diagram.png",
		URI:       "https://media.example.test/diagram.png",
		MediaType: "image/png",
	}
	send := &sdk.SendMessageRequest{
		SessionID: session.ID, IdempotencyKey: "reference-pdf", Query: "Compare the source PDF and the image.",
		Attachments: []sdk.Attachment{
			{
				Kind:        sdk.AttachmentDocument,
				ArtifactURI: sdkReferencePDF,
				MediaType:   "application/pdf",
			},
			image,
		},
	}
	first, err := api.Sessions.SendMessage(ctx, send)
	must(err)
	replay, err := api.Sessions.SendMessage(ctx, send)
	must(err)
	if !first.Created || replay.Created || first.ID != replay.ID || resolutions.Load() != 1 {
		t.Fatalf("send/replay: created=%v/%v IDs=%s/%s resolves=%d",
			first.Created, replay.Created, first.ID, replay.ID, resolutions.Load())
	}
	cleanupStreams := func(runID string) {
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
			defer stop()
			if err := cache.Del(cleanup, durable.StreamKey(runID), durable.LiveStreamKey(runID)).
				Err(); err != nil {
				t.Error(err)
			}
		})
	}
	cleanupStreams(first.ID)

	// Drive the worker-side lease and checkpoint boundaries without an external model.
	claim := func(runID string) durable.Lease {
		t.Helper()
		claimed, err := store.Claim(ctx, "sdk-reference-worker", time.Minute)
		if err != nil || claimed == nil || claimed.ID != runID {
			t.Fatalf("claim %s: %+v, %v", runID, claimed, err)
		}
		return claimed.Lease()
	}
	publish := func(wantKinds ...string) {
		t.Helper()
		published := 0
		for {
			sent, err := publishOutbox(ctx, store, cache, DefaultMetrics())
			must(err)
			if !sent {
				break
			}
			published++
		}
		if published == 0 {
			t.Fatal("expected outbox relay to publish durable events to Redis stream")
		}
		checkStream(t, ctx, cache, first.ID, len(wantKinds))
		entries, err := cache.XRange(ctx, durable.StreamKey(first.ID), "-", "+").Result()
		must(err)
		for i, wantKind := range wantKinds {
			raw, ok := entries[i].Values["event"].(string)
			if !ok {
				t.Fatalf("stream entry %s missing event payload: %+v", entries[i].ID, entries[i].Values)
			}
			var event sdk.Event
			must(json.Unmarshal([]byte(raw), &event))
			if event.RunID != first.ID || event.Seq != int64(i+1) || event.Kind != wantKind {
				t.Fatalf(
					"stream entry %s: got %+v, want run=%s seq=%d kind=%s",
					entries[i].ID,
					event,
					first.ID,
					i+1,
					wantKind,
				)
			}
		}
	}
	state := json.RawMessage(`{}`)
	lease := claim(first.ID)
	must(
		store.CommitBoundary(
			ctx,
			lease,
			durable.Boundary{Kind: durable.BoundaryModelStarted, State: state, Turn: new(int64(0))},
		),
	)
	body, err := api.Runs.OpenEvents(ctx, &sdk.OpenRunEventsRequest{ID: first.ID})
	must(err)
	reader := sdk.NewRunEventReader(body)
	defer reader.Close()
	var seq int64
	nextEvent := func(reader *sdk.RunEventReader, kind string) {
		t.Helper()
		item, err := reader.Next()
		must(err)
		seq++
		wantID := fmt.Sprintf("%s:%d", first.ID, seq)
		if item.Event == nil || item.Delta != nil || item.EventType != kind || item.Event.Kind != kind ||
			item.Event.Seq != seq || item.Event.RunID != first.ID || item.ID != wantID || reader.LastEventID() != wantID {
			t.Fatalf(
				"expected %s with %s, got %+v (%+v), cursor=%q",
				kind,
				wantID,
				item,
				item.Event,
				reader.LastEventID(),
			)
		}
	}
	nextEvent(reader, "RunQueued")
	nextEvent(reader, "RunStarted")
	nextEvent(reader, "ModelStarted")
	liveKey := durable.LiveStreamKey(first.ID)
	lastDurable := reader.LastEventID()
	for _, delta := range []sdk.StreamDelta{
		{Kind: sdk.EventModelReasoningDelta, Delta: "Identify the audience"},
		{Kind: sdk.EventModelContentDelta, Delta: "Which audience?"},
	} {
		delta.RunID, delta.Epoch, delta.CreatedAt = first.ID, lease.Epoch, time.Now().UTC()
		data, err := durable.EncodeStreamDelta(delta)
		must(err)
		must(cache.Eval(ctx, durable.PublishLiveDeltaLua, []string{liveKey}, durable.LiveStreamMaxLen,
			string(data), int64(durable.LiveStreamTTL/time.Second)).Err())
		item, err := reader.Next()
		must(err)
		if item.Delta == nil || item.Event != nil || item.ID != "" || item.EventType != delta.Kind ||
			item.Delta.Delta != delta.Delta || item.Delta.RunID != delta.RunID || item.Delta.Epoch != delta.Epoch ||
			reader.LastEventID() != lastDurable {
			t.Fatalf(
				"expected %s delta, got %+v (%+v), cursor=%q",
				delta.Kind,
				item,
				item.Delta,
				reader.LastEventID(),
			)
		}
	}
	must(store.RecordUsage(ctx, lease, 0, "model", 12, state))
	clarification := durable.ToolCall{
		ID:        "ask",
		Name:      "ask_for_clarification",
		Arguments: `{"question":"Which audience?"}`,
	}
	must(
		store.RecordDecision(
			ctx,
			lease,
			state,
			durable.Message{Role: "assistant", ToolCalls: []durable.ToolCall{clarification}},
		),
	)
	_, err = store.BeginStep(
		ctx,
		lease,
		durable.StepIntent{ID: clarification.ID, Input: clarification.Arguments, Policy: durable.ReadOnly},
	)
	must(err)
	must(store.CommitBoundary(ctx, lease, durable.Boundary{
		Kind:        durable.BoundaryAwaitClarification,
		State:       state,
		Detail:      "Which audience?",
		WaitingStep: clarification.ID,
	}))
	firstPhaseKinds := []string{
		"RunQueued", "RunStarted", "ModelStarted",
		"UsageRecorded", "ModelCompleted", "ToolStarted", "ClarificationRequested",
	}
	publish(firstPhaseKinds...)
	nextEvent(reader, "UsageRecorded")
	nextEvent(reader, "ModelCompleted")
	nextEvent(reader, "ToolStarted")
	nextEvent(reader, "ClarificationRequested")
	after := reader.LastEventID()
	must(reader.Close())
	resumedBody, err := api.Runs.OpenEvents(ctx, &sdk.OpenRunEventsRequest{ID: first.ID, LastEventID: after})
	must(err)
	resumed := sdk.NewRunEventReader(resumedBody)
	defer resumed.Close()

	getRun := func(runID string, status sdk.Status) *sdk.Run {
		t.Helper()
		run, err := api.Runs.Get(ctx, &sdk.GetRunRequest{ID: runID})
		if err != nil || run == nil || run.Status != status {
			t.Fatalf("run %s: want %s, got %+v, %v", runID, status, run, err)
		}
		return run
	}
	waiting := getRun(first.ID, sdk.WaitingClarification)
	if waiting.WaitingStep != clarification.ID || waiting.WaitingKind != sdk.InteractionClarification {
		t.Fatalf("waiting for clarification: %+v", waiting)
	}
	must(api.Runs.Answer(ctx, &sdk.AnswerRunRequest{
		ID:                  first.ID,
		SupplyResultRequest: sdk.SupplyResultRequest{StepID: waiting.WaitingStep, Result: "Engineers"},
	}))
	lease = claim(first.ID)
	write := durable.ToolCall{ID: "write", Name: "write_file", Arguments: `{"file_path":"/workspace/review.txt"}`}
	review := durable.ToolCall{ID: "review", Name: "submit_summary", Arguments: `{"summary":"Draft"}`}
	must(
		store.RecordDecision(
			ctx,
			lease,
			state,
			durable.Message{Role: "assistant", ToolCalls: []durable.ToolCall{write, review}},
		),
	)
	_, err = store.BeginStep(
		ctx,
		lease,
		durable.StepIntent{ID: write.ID, Input: write.Arguments, Policy: durable.Idempotent},
	)
	must(err)
	file := sdk.FileArtifact{
		Path:      "/workspace/review.txt",
		Action:    "written",
		Provider:  "Sandbox",
		MediaType: "text/plain",
	}
	must(store.FinishStepWithArtifacts(ctx, lease, write.ID, "Draft written", []sdk.FileArtifact{file}, state))
	_, err = store.BeginStep(
		ctx,
		lease,
		durable.StepIntent{ID: review.ID, Input: review.Arguments, Policy: durable.Unsafe},
	)
	must(err)
	must(store.CommitBoundary(ctx, lease, durable.Boundary{
		Kind: durable.BoundaryAwaitReview, State: state, Detail: "Confirm the draft", WaitingStep: review.ID,
	}))
	waiting = getRun(first.ID, sdk.NeedsReview)
	if waiting.WaitingStep != review.ID || waiting.WaitingKind != sdk.InteractionReview {
		t.Fatalf("waiting for review: %+v", waiting)
	}
	must(api.Runs.Resolve(ctx, &sdk.ResolveRunRequest{
		ID:                  first.ID,
		SupplyResultRequest: sdk.SupplyResultRequest{StepID: waiting.WaitingStep, Result: "Approved"},
	}))
	lease = claim(first.ID)
	const final = "The PDF and diagram were reviewed for engineers."
	must(
		store.CommitBoundary(
			ctx,
			lease,
			durable.Boundary{Kind: durable.BoundaryComplete, State: state, Output: final},
		),
	)
	secondPhaseKinds := []string{
		"RunResumed",
		"RunStarted",
		"ModelCompleted",
		"ToolStarted",
		"ToolCompleted",
		"ToolStarted",
		"RunNeedsReview",
		"RunResumed",
		"RunStarted",
		"RunCompleted",
	}
	publish(append(slices.Clone(firstPhaseKinds), secondPhaseKinds...)...)
	for _, kind := range secondPhaseKinds {
		nextEvent(resumed, kind)
	}
	if _, err := resumed.Next(); err != io.EOF {
		t.Fatalf("expected completion to close SSE: %v", err)
	}
	if completed := getRun(first.ID, sdk.Completed); completed.EventSeq != seq || completed.Output != final {
		t.Fatalf("completed run: %+v", completed)
	}

	messages, err := api.Sessions.ListMessages(ctx, &sdk.ListMessagesRequest{SessionID: session.ID})
	must(err)
	wantPDF := sdk.Attachment{
		ID: "pdf-file-1", Kind: sdk.AttachmentDocument, Name: "source.pdf", MediaType: "application/pdf",
		URI: sdkFrozenPDF, ArtifactURI: sdkFrozenPDF, SizeBytes: 42,
	}
	if len(messages.Items) != 7 || messages.Items[0].Kind != "User" ||
		!slices.Equal(messages.Items[0].Attachments, []sdk.Attachment{wantPDF, image}) {
		t.Fatalf("expected frozen input on the single user message: %+v", messages.Items)
	}
	assistant, tool := messages.Items[3], messages.Items[4]
	if assistant.Kind != "Assistant" || !slices.Contains(assistant.ToolCalls, write) || tool.Kind != "Tool" ||
		tool.ToolCallID != write.ID || !slices.Equal(tool.Artifacts, []sdk.FileArtifact{file}) ||
		messages.Items[2].Kind != "ClarificationAnswer" || messages.Items[2].Content != "Engineers" ||
		messages.Items[5].Kind != "ReviewResult" || messages.Items[5].Content != "Approved" ||
		messages.Items[6].Kind != "Final" || messages.Items[6].Content != final {
		t.Fatalf("missing tool artifact or interaction history: %+v", messages.Items)
	}
	matched, err := api.Sessions.List(ctx, &sdk.ListSessionsRequest{
		ListSessionsOptions: sdk.ListSessionsOptions{Query: "PDF Review"},
	})
	must(err)
	if len(matched.Items) != 1 || matched.Items[0].ID != session.ID {
		t.Fatalf("session title search: %+v", matched)
	}
	fork, err := api.Sessions.Fork(ctx, &sdk.ForkSessionRequest{SessionID: session.ID, Title: "Reference branch"})
	must(err)
	if fork.ID == session.ID || fork.ParentSessionID != session.ID || fork.ForkedThroughSeq == nil ||
		*fork.ForkedThroughSeq != messages.Items[len(messages.Items)-1].Seq {
		t.Fatalf("incorrect fork metadata: %+v", fork)
	}
	copied, err := api.Sessions.ListMessages(ctx, &sdk.ListMessagesRequest{SessionID: fork.ID})
	must(err)
	if !slices.EqualFunc(messages.Items, copied.Items, func(original, branched sdk.SessionMessage) bool {
		if branched.SessionID != fork.ID {
			return false
		}
		original.SessionID = fork.ID
		return reflect.DeepEqual(original, branched)
	}) {
		t.Fatalf("fork history differs: %+v", copied.Items)
	}

	second, err := api.Sessions.SendMessage(ctx, &sdk.SendMessageRequest{
		SessionID: session.ID, IdempotencyKey: "reference-blocked", Query: "Check unknown model consumption.",
	})
	must(err)
	cleanupStreams(second.ID)
	blocked := claim(second.ID)
	must(store.CommitBoundary(ctx, blocked, durable.Boundary{
		Kind: durable.BoundaryBlock, Detail: "unknown model consumption",
		State: json.RawMessage(`{"version":3,"turn":0,"inflightModel":{"kind":"model","sequence":0}}`),
	}))
	getRun(second.ID, sdk.Blocked)
	inspect := opsTestClient{base: server.URL, http: server.Client()}
	path := opsPrefix + "blocked-runs?" + url.Values{"tenantID": {"tenant"}}.Encode()
	inspect.checkResponse(t, path, opsUserToken, http.StatusUnauthorized)
	page := inspect.readInspectionPage(t, path, second.ID)
	epoch, ok := page.Items[0]["epoch"].(float64)
	if !ok || epoch != float64(blocked.Epoch) || page.Items[0]["tenantID"] != "tenant" {
		t.Fatalf("incorrect blocked run inspection: %+v", page.Items[0])
	}
	must(
		api.Runs.Unblock(
			ctx,
			&sdk.UnblockRunRequest{ID: second.ID, Epoch: int64(epoch), Reason: "Verified model outcome"},
		),
	)
	if run := getRun(second.ID, sdk.Queued); run.Epoch != blocked.Epoch+1 {
		t.Fatalf("unblock did not advance the lease epoch: %+v", run)
	}
}

func installSDKReferencePDF(t *testing.T, resolutions *atomic.Int32) {
	t.Helper()
	_, artifact := newFakeArtifact(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/resolve" {
			artifact.serve(w, r)
			return
		}
		var req struct {
			URI string `json:"uri"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.URI != sdkReferencePDF {
			t.Errorf("resolve PDF: %+v, %v", req, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		resolutions.Add(1)
		writeFakeJSON(w, http.StatusOK, map[string]any{
			"artifact": map[string]string{"type": "media"},
			"version":  map[string]string{"state": "ready"},
			"file": map[string]any{
				"fileID":      "pdf-file-1",
				"fileURI":     sdkFrozenPDF,
				"path":        "source.pdf",
				"contentType": "application/pdf",
				"size":        42,
			},
		})
	}))
	t.Cleanup(server.Close)
	fakeArtifacts.Store(t, fakeArtifactEntry{server: server, fake: artifact})
}

func sdkReferenceAuthentication(t *testing.T) Authentication {
	t.Helper()
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/internal/v1/service/self":
			if r.Header.Get("Authorization") == "Bearer "+opsToken {
				_, _ = io.WriteString(w, `{"service":"ops-inspector"}`)
				return
			}
		case "/internal/v1/scope/resolve":
			var proof struct {
				APIKey   string `json:"api_key"`
				TenantID string `json:"tenant_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&proof); err == nil &&
				proof.APIKey == opsUserToken && proof.TenantID == "tenant" {
				_, _ = io.WriteString(
					w,
					`{"principal":{"id":"owner"},"user_id":"owner","tenant_id":"tenant","ownership_state":"active","project_id":null}`,
				)
				return
			}
		default:
			t.Errorf("unexpected Forge route %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(forge.Close)
	tenant, err := client.NewTenant(forge.URL, strings.Repeat("s", 32), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tenant.Close() })
	auth := Authentication{User: tenant.User()}
	auth.Ops, err = tenant.Service([]string{"ops-inspector"})
	if err != nil {
		t.Fatal(err)
	}
	return auth
}
