package agenticv1_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"testing"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestMemoryProposalRequests(t *testing.T) {
	const path = "/api/v1/memory-proposals"
	client := newClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("authorization header missing")
		}
		switch r.Method + " " + r.URL.Path {
		case "POST " + path:
			var body memory.ProposalInput
			if err := json.NewDecoder(r.Body).
				Decode(&body); err != nil || body.TargetEntryID != "memory-1" ||
				body.BaseRevision != 3 || body.Document.Summary != "candidate" || !body.AutoApply ||
				body.Rationale != "evidence" {
				t.Errorf("create request = %+v, %v", body, err)
			}
			if r.Header.Get("Idempotency-Key") != "submit-1" {
				t.Error("create idempotency key missing")
			}
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"mp_1","status":"PendingReview"}`)
		case "GET " + path:
			want := url.Values{
				"scopeKind": {
					"ProjectShared",
				},
				"status":        {"PendingReview"},
				"targetEntryID": {"memory-1"},
				"limit":         {"2"},
				"cursor":        {"page+1/2"},
			}
			if !reflect.DeepEqual(r.URL.Query(), want) {
				t.Errorf("list query = %v, want %v", r.URL.Query(), want)
			}
			io.WriteString(w, `{"items":[{"id":"mp_1"}],"nextCursor":"next"}`)
		case "GET " + path + "/mp_1":
			io.WriteString(w, `{"id":"mp_1","status":"PendingReview"}`)
		case "POST " + path + "/mp_1/approve", "POST " + path + "/mp_1/reject":
			var body map[string]string
			if err := json.NewDecoder(r.Body).
				Decode(&body); err != nil ||
				!reflect.DeepEqual(body, map[string]string{"note": "reviewed"}) {
				t.Errorf("review body = %v, %v", body, err)
			}
			if r.Header.Get("Idempotency-Key") != "review-1" {
				t.Error("review idempotency key missing")
			}
			io.WriteString(w, `{"id":"mp_1","reviewedBy":"alice","appliedOperationID":"op_1"}`)
		default:
			t.Errorf("unexpected route: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	api := client.MemoryProposals
	ctx := t.Context()
	proposal, err := api.Create(
		ctx,
		&sdk.CreateMemoryProposalRequest{IdempotencyKey: "submit-1", ProposalInput: memory.ProposalInput{
			Document: memory.Document{
				Summary: "candidate",
			},
			TargetEntryID: "memory-1",
			BaseRevision:  3,
			AutoApply:     true,
			Rationale:     "evidence",
		}},
	)
	if err != nil || proposal.ID != "mp_1" || proposal.Status != memory.ProposalPendingReview {
		t.Fatalf("create = %+v, %v", proposal, err)
	}
	proposal, err = api.Get(ctx, "mp_1")
	if err != nil || proposal.ID != "mp_1" {
		t.Fatalf("get = %+v, %v", proposal, err)
	}
	page, err := api.List(ctx, &sdk.ListMemoryProposalsOptions{
		Status:        memory.ProposalPendingReview,
		ScopeKind:     memory.ScopeProjectShared,
		TargetEntryID: "memory-1",
		Limit:         2,
		Cursor:        "page+1/2",
	})
	if err != nil || page.NextCursor != "next" || len(page.Items) != 1 || page.Items[0].ID != "mp_1" {
		t.Fatalf("list = %+v, %v", page, err)
	}
	review := sdk.ReviewMemoryProposalRequest{IdempotencyKey: "review-1", Note: "reviewed"}
	approved, err := api.Approve(ctx, "mp_1", &review)
	if err != nil || approved.AppliedOperationID != "op_1" {
		t.Fatalf("approve = %+v, %v", approved, err)
	}
	rejected, err := api.Reject(ctx, "mp_1", &review)
	if err != nil || rejected.ReviewedBy != "alice" {
		t.Fatalf("reject = %+v, %v", rejected, err)
	}
}
