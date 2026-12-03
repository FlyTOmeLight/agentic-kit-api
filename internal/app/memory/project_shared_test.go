package memory

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FlyTOmeLight/server-go/constants"
	serrors "github.com/FlyTOmeLight/server-go/errors"
	"github.com/gin-gonic/gin"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func sharedFact() memory.Document {
	return factDocument(memory.Scope{Kind: memory.ScopeProjectShared, Tenant: "tenant", Project: "project"},
		"editor", "editor preference", "use tabs")
}

func sharedContext(ctx context.Context) context.Context {
	return access.WithScope(ctx, access.Scope{TenantID: "tenant", ProjectID: "project"})
}

func TestProjectSharedConcurrentCreateAndSDK(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectReadCheck(allowMemoryProject).WithProjectWriteCheck(allowMemoryProject)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(constants.KeyUserID, strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer "))
		c.Request = c.Request.WithContext(sharedContext(c.Request.Context()))
	})
	NewController(svc).RegisterRoutes(router.Group("/v1"))
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	newClient := func(user string) *sdk.Client {
		t.Helper()
		client, err := sdk.NewClient(server.URL, user, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	clients := map[string]*sdk.Client{"alice": newClient("alice"), "bob": newClient("bob")}
	ctx := t.Context()
	doc := sharedFact()
	doc.Scope.Owner = "ignored-owner"
	req := sdk.CreateMemoryRequest{IdempotencyKey: "same-key", Document: doc}
	type result struct {
		user  string
		entry *memory.Entry
		err   error
	}
	start := make(chan struct{})
	results := make(chan result, len(clients))
	for user, client := range clients {
		go func() {
			<-start
			entry, err := client.Memories.Create(ctx, &req)
			results <- result{user: user, entry: entry, err: err}
		}()
	}
	close(start)
	var winner, loser result
	successes := 0
	for range clients {
		got := <-results
		if got.err == nil {
			winner = got
			successes++
		} else {
			loser = got
		}
	}
	if successes != 1 || winner.entry.Scope.Owner != "project:project" || winner.entry.Scope.Actor != "" ||
		winner.entry.Source.Actor != winner.user || winner.entry.OutputVisibility != memory.OutputProject {
		t.Fatalf("unexpected concurrent create: successes=%d winner=%+v loser=%+v", successes, winner, loser)
	}
	assertSharedHTTPError(t, loser.err, http.StatusConflict, "SubjectConflict")
	replayed, err := clients[winner.user].Memories.Create(ctx, &req)
	if err != nil || replayed.ID != winner.entry.ID || replayed.Scope != winner.entry.Scope {
		t.Fatalf("winning replay: %+v, %v", replayed, err)
	}
	_, err = clients[loser.user].Memories.Create(ctx, &req)
	assertSharedHTTPError(t, err, http.StatusConflict, "SubjectConflict")

	var receipts []table.MemoryOperation
	if err := store.DB().Where("tenant_id = ? AND request_key = ?", doc.Scope.Tenant, req.IdempotencyKey).
		Find(&receipts).Error; err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 2 {
		t.Fatalf("receipts: %+v", receipts)
	}
	for _, receipt := range receipts {
		op := receipt.ToDomain()
		if op.ActorID != op.OwnerID || (op.OwnerID == winner.user && op.Status != memory.OperationApplied) ||
			(op.OwnerID == loser.user && (op.Status != memory.OperationRejected || op.ErrorReason != "SubjectConflict")) ||
			(op.OwnerID != winner.user && op.OwnerID != loser.user) {
			t.Fatalf("unexpected receipt: %+v", op)
		}
	}
	var count int64
	if err := store.DB().Model(&table.MemoryEntry{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("entry count=%d, err=%v", count, err)
	}

	bob := clients["bob"].Memories
	privateDoc := doc
	privateDoc.Scope.Kind = memory.ScopeOwnerPrivate
	if _, err := bob.Create(
		ctx,
		&sdk.CreateMemoryRequest{IdempotencyKey: "private", Document: privateDoc},
	); err != nil {
		t.Fatal(err)
	}
	all, err := bob.List(ctx, nil)
	if err != nil || len(all.Items) != 2 {
		t.Fatalf("unfiltered list: %+v, %v", all, err)
	}
	shared, err := bob.List(ctx, &sdk.ListMemoriesOptions{ScopeKind: memory.ScopeProjectShared})
	if err != nil || len(shared.Items) != 1 || shared.Items[0].ID != winner.entry.ID {
		t.Fatalf("shared list: %+v, %v", shared, err)
	}
	entry, err := bob.Get(ctx, winner.entry.ID)
	if err != nil || entry.Scope != winner.entry.Scope {
		t.Fatalf("shared get: %+v, %v", entry, err)
	}
	_, err = bob.List(ctx, &sdk.ListMemoriesOptions{ScopeKind: "invalid"})
	assertSharedHTTPError(t, err, http.StatusBadRequest, "")
	doc.OutputVisibility = memory.OutputPrivate
	_, err = bob.Create(ctx, &sdk.CreateMemoryRequest{IdempotencyKey: "bad-visibility", Document: doc})
	assertSharedHTTPError(t, err, http.StatusBadRequest, "")
	doc.OutputVisibility = memory.OutputProject
	doc.Scope.Actor = "bob"
	_, err = bob.Create(ctx, &sdk.CreateMemoryRequest{IdempotencyKey: "bad-actor", Document: doc})
	assertSharedHTTPError(t, err, http.StatusForbidden, "")
}

func assertSharedHTTPError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var apiError *serrors.Error
	if !errors.As(err, &apiError) || apiError.Status != status || (code != "" && apiError.Code != code) {
		t.Fatalf("error=%+v, want status %d code %q", err, status, code)
	}
}

func TestProjectSharedPendingRecoveryChecksActor(t *testing.T) {
	archive := &fakeArchiver{failPublish: memory.ErrUnavailable}
	svc, store := testServiceWithArchive(t, archive)
	ctx := sharedContext(t.Context())
	allowed := true
	svc.WithProjectWriteCheck(func(_ context.Context, user string, scope access.Scope) (bool, error) {
		return scope == (access.Scope{TenantID: "tenant", ProjectID: "project"}) &&
			(user == "alice" || user == "bob" && allowed), nil
	})
	// Alice retains a write grant; Bob is the real operator of this receipt.
	if _, err := svc.Create(ctx, "alice", "bob", "pending", sharedFact()); !errors.Is(err, memory.ErrUnavailable) {
		t.Fatalf("initial create: %v", err)
	}
	allowed = false
	archive.failPublish = nil
	before := archive.publishes.Load()
	if resumed, err := svc.ResumePending(t.Context(), 10); resumed != 0 || !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("resumed=%d, err=%v", resumed, err)
	}
	var receipt table.MemoryOperation
	if err := store.DB().
		Where("owner_id = ? AND request_key = ?", "alice", "pending").
		Take(&receipt).
		Error; err != nil {
		t.Fatal(err)
	}
	op := receipt.ToDomain()
	var count int64
	if err := store.DB().Model(&table.MemoryEntry{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if op.ActorID != "bob" || op.Status != memory.OperationPending || count != 0 ||
		archive.publishes.Load() != before {
		t.Fatalf("revoked operation advanced: %+v entries=%d publishes=%d", op, count, archive.publishes.Load())
	}
}

func TestProjectSharedDirectRecallGrantAndFilters(t *testing.T) {
	svc, store := testService(t)
	svc.WithProjectReadCheck(allowMemoryProject).WithProjectWriteCheck(allowMemoryProject)
	ctx := sharedContext(t.Context())
	request, _ := access.FromContext(ctx)
	create := func(subject, agent string, expiration *int64) *memory.Entry {
		t.Helper()
		doc := sharedFact()
		doc.SubjectKey, doc.AgentID, doc.ValidUntil = subject, agent, expiration
		entry, err := svc.Create(ctx, "alice", "alice", subject, doc)
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	active := create("active", "agent", nil)
	expired := time.Now().Add(-time.Hour).Unix()
	create("expired", "agent", &expired)
	create("other-agent", "other", nil)
	retired := create("retired", "", nil)
	if _, err := svc.Retire(ctx, "bob", "bob", "retire", retired.ID, retired.Revision); err != nil {
		t.Fatal(err)
	}
	collision := sharedFact()
	collision.Scope.Kind = memory.ScopeOwnerPrivate
	if _, err := svc.Create(ctx, active.Scope.Owner, active.Scope.Owner, "private", collision); err != nil {
		t.Fatal(err)
	}
	grant := access.WithProjectRead(ctx, "bob", request)
	got := recallInTx(t, grant, svc, store, active.Scope, "agent", "editor", memory.RecallFilter{})
	if len(got) != 1 || got[0].ID != active.ID {
		t.Fatalf("direct shared recall: %+v", got)
	}
	got = recallInTx(
		t,
		grant,
		svc,
		store,
		active.Scope,
		"agent",
		"editor",
		memory.RecallFilter{IncludeProjectShared: new(bool)},
	)
	if len(got) != 0 {
		t.Fatalf("explicit false: %+v", got)
	}
	for _, unauthorized := range []context.Context{ctx, access.WithProjectRead(ctx, "bob", access.Scope{TenantID: "tenant", ProjectID: "other"})} {
		if _, err := svc.RecallTx(
			unauthorized,
			store.DB(),
			active.Scope,
			memory.AudiencePrivate,
			"agent",
			"editor",
			memory.RecallFilter{},
		); !errors.Is(
			err,
			memory.ErrForbidden,
		) {
			t.Fatalf("unauthorized shared recall: %v", err)
		}
	}
	entries, err := svc.List(ctx, "bob", "", 100)
	if err != nil || len(entries) != 4 {
		t.Fatalf("list leaks a private entry with a colliding owner ID: %+v, %v", entries, err)
	}
}
