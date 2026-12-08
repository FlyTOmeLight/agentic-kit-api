package service

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

type disconnectAfterWorkerProposal struct{ base http.RoundTripper }

func (transport disconnectAfterWorkerProposal) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := transport.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp, nil
	}
	_ = resp.Body.Close()
	return nil, io.ErrUnexpectedEOF
}

func TestWorkerMemoryProposalRouteAndSDK(t *testing.T) {
	store := durableTestStore(t)
	ctx := t.Context()
	const workerToken = "trusted-worker-service-key-000000000000"
	const otherToken = "another-valid-service-key-000000000000"
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/service/self" {
			t.Errorf("unexpected Forge route: %s", r.URL.Path)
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
	handler := newRouterWithAuthentication(t, store, nil, auth, config.CallbackConfig{}, nil)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	control, err := sdk.NewClient(server.URL, workerToken, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = control.Close() })
	var api sdk.WorkerMemoryProposalAPI = control

	const childID = "child"
	queued := createDurableRun(t, store)
	var persisted table.Run
	if err := store.DB().Where("id = ?", queued.ID).Take(&persisted).Error; err != nil {
		t.Fatal(err)
	}
	persisted.Spec.Toolsets = []string{durable.ToolsetMemory}
	if err := store.DB().Model(&persisted).Select("spec").Updates(&persisted).Error; err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Claim(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	startStep := func(id, name, args string, policy durable.Policy) {
		t.Helper()
		if err := store.RecordDecision(ctx, claimed.Lease(), json.RawMessage(`{}`), durable.Message{
			Role: "assistant", ToolCalls: []durable.ToolCall{{ID: id, Name: name, Arguments: args}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.BeginStep(ctx, claimed.Lease(), durable.StepIntent{
			ID: id, Input: name + "\x00" + args, Policy: policy,
		}); err != nil {
			t.Fatal(err)
		}
	}
	child := table.Run{
		ID: childID, TenantID: persisted.TenantID, OwnerID: persisted.OwnerID, ParentRunID: persisted.ID,
		SessionID: durable.NewID(), RequestKey: durable.NewID(), Status: execution.Completed,
		Spec: persisted.Spec, Deadline: persisted.Deadline, MaxAttempts: 1,
	}
	if err := store.DB().Create(&child).Error; err != nil {
		t.Fatal(err)
	}
	input := sdk.CreateWorkerMemoryProposalRequest{
		ID: claimed.ID, WorkerID: claimed.WorkerID, Epoch: claimed.Epoch, StepID: "call",
		ScopeKind: memory.ScopeOwnerPrivate, Document: memory.Document{
			Kind: memory.KindFact, Summary: "memory fixture", Body: json.RawMessage(`{"value":"tabs"}`),
		},
	}
	const sensitive = "sk-test-0123456789abcdefghij"
	const call = `{"scope_kind":"OwnerPrivate","kind":"Fact","summary":"memory fixture","body":{"value":"tabs"}}`
	const sensitiveCall = `{"scope_kind":"OwnerPrivate","kind":"Fact","summary":"memory fixture","body":{"value":"tabs"},"rationale":"` + sensitive + `"}`
	startStep("call", durable.ProposeMemoryToolName, call, durable.Idempotent)
	startStep("other-tool", "read_file", call, durable.Idempotent)
	startStep("wrong-policy", durable.ProposeMemoryToolName, call, durable.ReadOnly)
	startStep("sensitive", durable.ProposeMemoryToolName, sensitiveCall, durable.Idempotent)
	startStep("lost-response", durable.ProposeMemoryToolName, call, durable.Idempotent)
	for _, tc := range []struct {
		name, token, code string
		status            int
		edit              func(*sdk.CreateWorkerMemoryProposalRequest)
	}{
		{name: "missing service token", status: 401},
		{name: "service not allowlisted", token: otherToken, status: 403, code: "Forbidden"},
		{name: "invalid request", token: workerToken, status: 400, edit: func(r *sdk.CreateWorkerMemoryProposalRequest) { r.StepID = "" }},
		{name: "stale epoch", token: workerToken, status: 409, code: "LeaseLost", edit: func(r *sdk.CreateWorkerMemoryProposalRequest) { r.Epoch++ }},
		{name: "forged step", token: workerToken, status: 409, code: "Conflict", edit: func(r *sdk.CreateWorkerMemoryProposalRequest) { r.StepID = "unknown" }},
		{name: "other tool", token: workerToken, status: 403, code: "Forbidden", edit: func(r *sdk.CreateWorkerMemoryProposalRequest) { r.StepID = "other-tool" }},
		{name: "wrong policy", token: workerToken, status: 409, code: "Conflict", edit: func(r *sdk.CreateWorkerMemoryProposalRequest) { r.StepID = "wrong-policy" }},
		{name: "tampered body", token: workerToken, status: 403, code: "Forbidden", edit: func(r *sdk.CreateWorkerMemoryProposalRequest) {
			r.Document.Body = json.RawMessage(`{"value":"spaces"}`)
		}},
		{name: "caller-supplied expiration", token: workerToken, status: 400, code: "InvalidParameter", edit: func(r *sdk.CreateWorkerMemoryProposalRequest) {
			validUntil := time.Now().Add(time.Hour).Unix()
			r.Document.ValidUntil = &validUntil
		}},
		{name: "project shared", token: workerToken, status: 403, code: "Forbidden", edit: func(r *sdk.CreateWorkerMemoryProposalRequest) { r.ScopeKind = memory.ScopeProjectShared }},
		{name: "child Run", token: workerToken, status: 403, code: "Forbidden", edit: func(r *sdk.CreateWorkerMemoryProposalRequest) { r.ID = childID }},
		{name: "sensitive documents", token: workerToken, status: 400, code: "InvalidParameter", edit: func(r *sdk.CreateWorkerMemoryProposalRequest) {
			r.StepID, r.Rationale = "sensitive", sensitive
		}},
		{name: "accepted", token: workerToken, status: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := input
			if tc.edit != nil {
				tc.edit(&input)
			}
			body, err := json.Marshal(input)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(
				http.MethodPost,
				"/internal/v1/worker/runs/"+input.ID+"/memory-proposals",
				bytes.NewReader(body),
			)
			req.Header.Set("Content-Type", "application/json")
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, req)
			if res.Code != tc.status || res.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf(
					"HTTP %d cache=%q, response %s",
					res.Code,
					res.Header().Get("Cache-Control"),
					res.Body,
				)
			}
			if tc.code != "" && !strings.Contains(res.Body.String(), tc.code) {
				t.Fatalf("expected error code %s: %s", tc.code, res.Body)
			}
			if input.Rationale != "" &&
				(!strings.Contains(res.Body.String(), "memory content contains disallowed sensitive information") ||
					strings.Contains(res.Body.String(), sensitive)) {
				t.Fatalf("sensitive error not redacted: %s", res.Body)
			}
			if res.Code == http.StatusOK {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(res.Body.Bytes(), &fields); err != nil || len(fields) != 3 ||
					fields["id"] == nil || fields["status"] == nil || fields["scopeKind"] == nil {
					t.Fatalf("receipt fields = %v, %v", fields, err)
				}
			}
		})
	}
	receipt, err := api.CreateWorkerMemoryProposal(ctx, &input)
	if err != nil || receipt.ID == "" || receipt.Status != memory.ProposalPendingReview ||
		receipt.ScopeKind != memory.ScopeOwnerPrivate {
		t.Fatalf("SDK replay = %+v, %v", receipt, err)
	}

	disconnected, err := sdk.NewClient(server.URL, workerToken, &http.Client{
		Transport: disconnectAfterWorkerProposal{base: server.Client().Transport},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = disconnected.Close() })
	input.StepID = "lost-response"
	if result, err := disconnected.CreateWorkerMemoryProposal(ctx, &input); err == nil || result != nil {
		t.Fatalf("simulated disconnect = %+v, %v", result, err)
	}
	var persistedAfterDisconnect table.MemoryProposal
	if err := store.DB().Where("request_key = ?", "proposal:worker:"+claimed.ID+":lost-response").
		Take(&persistedAfterDisconnect).Error; err != nil {
		t.Fatal(err)
	}
	recovered, err := api.CreateWorkerMemoryProposal(ctx, &input)
	if err != nil || recovered.ID != persistedAfterDisconnect.ID ||
		recovered.Status != memory.ProposalPendingReview {
		t.Fatalf("SDK replay after disconnect = %+v, %v", recovered, err)
	}
}
