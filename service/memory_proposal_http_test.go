package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	serrors "github.com/FlyTOmeLight/server-go/errors"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestMemoryProposalsHTTPAndSDK(t *testing.T) {
	store := integrationStore(t)
	const writerToken = "writer-bearer-token-at-least-24-chars"
	auth := newTestAuthentication(map[string]string{testToken: "reader", writerToken: "writer"})
	auth.ProjectWrite = func(_ context.Context, caller string, scope access.Scope) (bool, error) {
		return caller == "writer" && scope.ProjectID == "project", nil
	}
	router := newRouterWithAuthentication(t, store, nil, auth, config.CallbackConfig{}, nil)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	newSDK := func(token string) *sdk.Client {
		t.Helper()
		httpClient := &http.Client{
			Transport: scopeTransport{
				base:    server.Client().Transport,
				tenant:  "tenant",
				project: "project",
			},
		}
		client, err := sdk.NewClient(server.URL, token, httpClient)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	reader, writer := newSDK(testToken), newSDK(writerToken)
	ctx := t.Context()
	doc := memory.Document{
		Scope: memory.Scope{Kind: memory.ScopeProjectShared, Tenant: "tenant", Project: "project"},
		Kind:  memory.KindFact, Summary: "a proposed memory", Body: json.RawMessage(`{"value":"fact"}`),
		Source: memory.Source{Class: memory.SourceHumanConfirmed},
	}
	badKey := "proposal:reserved"
	assertStatus := func(err error, want int) {
		t.Helper()
		var apiError *serrors.Error
		if !errors.As(err, &apiError) || apiError.Status != want {
			t.Fatalf("API error=%v, want HTTP %d", err, want)
		}
	}

	_, err := writer.Memories.Create(ctx, &sdk.CreateMemoryRequest{IdempotencyKey: badKey, Document: doc})
	assertStatus(err, http.StatusBadRequest)
	_, err = writer.Memories.Update(
		ctx,
		"missing",
		&sdk.UpdateMemoryRequest{IdempotencyKey: badKey, ExpectedRevision: 1, Document: doc},
	)
	assertStatus(err, http.StatusBadRequest)
	_, err = writer.Memories.Retire(
		ctx,
		"missing",
		&sdk.RetireMemoryRequest{IdempotencyKey: badKey, ExpectedRevision: 1},
	)
	assertStatus(err, http.StatusBadRequest)
	for _, source := range []memory.Source{
		{Class: memory.SourceProposal},
		{Class: memory.SourceHumanConfirmed, Proposer: "forged"},
		{Class: memory.SourceHumanConfirmed, ProposalID: "mp_forged"},
		{Class: memory.SourceHumanConfirmed, Evidence: []memory.SourceEvidence{{RunID: "fake"}}},
	} {
		manual := doc
		manual.Source = source
		_, err := writer.Memories.Create(
			ctx,
			&sdk.CreateMemoryRequest{IdempotencyKey: "manual", Document: manual},
		)
		assertStatus(err, http.StatusBadRequest)
	}

	create := sdk.CreateMemoryProposalRequest{
		IdempotencyKey: "first",
		ProposalInput:  memory.ProposalInput{Document: doc, AutoApply: true},
	}
	first, err := reader.MemoryProposals.Create(ctx, &create)
	if err != nil || first.Owner != "reader" || first.Status != memory.ProposalPendingReview || first.AutoApply {
		t.Fatalf("create = %+v, %v", first, err)
	}
	create.IdempotencyKey = "second"
	second, err := reader.MemoryProposals.Create(ctx, &create)
	if err != nil || second.ID == first.ID {
		t.Fatalf("create second = %+v, %v", second, err)
	}
	create.IdempotencyKey = badKey
	_, err = reader.MemoryProposals.Create(ctx, &create)
	assertStatus(err, http.StatusBadRequest)
	filter := sdk.ListMemoryProposalsOptions{
		Status:    memory.ProposalPendingReview,
		ScopeKind: memory.ScopeProjectShared,
		Limit:     1,
	}
	page, err := writer.MemoryProposals.List(ctx, &filter)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != second.ID || page.NextCursor == "" {
		t.Fatalf("list first page = %+v, %v", page, err)
	}
	filter.Cursor = page.NextCursor
	page, err = writer.MemoryProposals.List(ctx, &filter)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != first.ID || page.NextCursor != "" {
		t.Fatalf("list second page = %+v, %v", page, err)
	}
	view, err := writer.MemoryProposals.Get(ctx, first.ID)
	if err != nil || view.ID != first.ID {
		t.Fatalf("get = %+v, %v", view, err)
	}
	review := sdk.ReviewMemoryProposalRequest{IdempotencyKey: "review", Note: "reviewed"}
	_, err = reader.MemoryProposals.Approve(ctx, first.ID, &review)
	assertStatus(err, http.StatusForbidden)
	reservedReview := sdk.ReviewMemoryProposalRequest{IdempotencyKey: badKey}
	_, err = writer.MemoryProposals.Approve(ctx, first.ID, &reservedReview)
	assertStatus(err, http.StatusBadRequest)
	_, err = reader.MemoryProposals.Reject(ctx, second.ID, &reservedReview)
	assertStatus(err, http.StatusBadRequest)
	approved, err := writer.MemoryProposals.Approve(ctx, first.ID, &review)
	if err != nil || approved.Status != memory.ProposalApproved || approved.ReviewedBy != "writer" {
		t.Fatalf("approve = %+v, %v", approved, err)
	}
	rejected, err := reader.MemoryProposals.Reject(ctx, second.ID, &review)
	if err != nil || rejected.Status != memory.ProposalRejected || rejected.ReviewedBy != "reader" {
		t.Fatalf("reject = %+v, %v", rejected, err)
	}
	entry, err := reader.Memories.Get(ctx, approved.AppliedEntryID)
	if err != nil || entry.Source.ProposalID != first.ID || entry.Source.Proposer != "reader" {
		t.Fatalf("applied entry = %+v, %v", entry, err)
	}
	create.IdempotencyKey = "update"
	create.TargetEntryID, create.BaseRevision = entry.ID, entry.Revision
	update, err := reader.MemoryProposals.Create(ctx, &create)
	if err != nil {
		t.Fatal(err)
	}
	page, err = writer.MemoryProposals.List(ctx, &sdk.ListMemoryProposalsOptions{TargetEntryID: entry.ID})
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != update.ID {
		t.Fatalf("list by target = %+v, %v", page, err)
	}
	assertError(
		t,
		request(router, http.MethodGet, "/v1/memory-proposals", "", "", ""),
		http.StatusForbidden,
		"Forbidden",
	)
}
