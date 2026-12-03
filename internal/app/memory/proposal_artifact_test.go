package memory

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlyTOmeLight/server-go/constants"
	"github.com/gin-gonic/gin"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestProposalArtifactConcurrentApproval(t *testing.T) {
	gateway, _, _ := proposalArtifactGateway(t)
	archive := realArtifactStore(t, gateway.URL, "service")
	svc, store := testServiceWithArchive(t, archive)
	svc.WithProjectReadCheck(allowMemoryProject).WithProjectWriteCheck(allowMemoryProject)
	ctx := sharedContext(t.Context())
	doc := sharedFact()
	doc.SubjectKey = ""
	proposal := mustCreateProposal(t, svc, ctx, "alice", "candidate", memory.ProposalInput{Document: doc})
	type reviewResult struct {
		proposal *memory.Proposal
		err      error
	}
	start := make(chan struct{})
	results := make(chan reviewResult, 2)
	for _, reviewer := range []string{"alice", "bob"} {
		go func() {
			<-start
			got, err := svc.ApproveProposal(ctx, reviewer, reviewer, "approve", proposal.ID, "checked")
			results <- reviewResult{proposal: got, err: err}
		}()
	}
	close(start)
	for range 2 {
		got := <-results
		if got.err != nil && !errors.Is(got.err, memory.ErrConflict) && !errors.Is(got.err, memory.ErrPending) {
			t.Fatal(got.err)
		}
		if got.err == nil && got.proposal.Status != memory.ProposalApproved {
			t.Fatalf("approval returned %+v", got.proposal)
		}
	}
	approved, err := svc.GetProposal(ctx, "alice", proposal.ID)
	if err != nil || approved.Status != memory.ProposalApproved || approved.AppliedRevision == nil ||
		*approved.AppliedRevision != 1 {
		t.Fatalf("proposal = %+v, %v", approved, err)
	}
	assertProposalOperations(t, store.DB(), proposal.ID, 1)
	var entries []table.MemoryEntry
	if err := store.DB().
		Find(&entries).
		Error; err != nil || len(entries) != 1 ||
		entries[0].ID != approved.AppliedEntryID {
		t.Fatalf("entries = %+v, %v", entries, err)
	}
	entry := entries[0].ToDomain()
	if entry.Binding == nil || entry.Binding.UserID != approved.ReviewedBy || entry.ActiveVersionRef == nil {
		t.Fatalf("entry binding = %+v, approval = %+v", entry.Binding, approved)
	}

	// An update reviewed by the other writer must use the original collection.
	other := "bob"
	if approved.ReviewedBy == other {
		other = "alice"
	}
	doc.Summary = "updated fact"
	update := mustCreateProposal(t, svc, ctx, "alice", "update", memory.ProposalInput{
		Document: doc, TargetEntryID: entry.ID, BaseRevision: entry.Revision,
	})
	updated, err := svc.ApproveProposal(ctx, other, other, "update", update.ID, "")
	if err != nil || updated.AppliedRevision == nil || *updated.AppliedRevision != 2 {
		t.Fatalf("updated proposal = %+v, %v", updated, err)
	}
	current, err := svc.Get(ctx, "alice", entry.ID)
	if err != nil || current.Binding == nil || *current.Binding != *entry.Binding ||
		current.ActiveVersionRef.Sequence != 2 {
		t.Fatalf("updated binding = %+v, %v", current, err)
	}
}

func TestProposalArtifactOfflineRecoveryAndReconcile(t *testing.T) {
	gateway, offline, tombstone := proposalArtifactGateway(t)
	archive := realArtifactStore(t, gateway.URL, "service")
	svc, store := testServiceWithArchive(t, archive)
	svc.WithProjectReadCheck(allowMemoryProject).WithProjectWriteCheck(allowMemoryProject)
	ctx := sharedContext(t.Context())
	req := memory.ProposalInput{Document: sharedFact()}
	seedProposalEvidence(t, store.DB())
	req.Document.Source.Evidence = []memory.SourceEvidence{
		{RunID: "app", MessageID: "session:1", Summary: "untrusted"},
	}
	proposal := mustCreateProposal(t, svc, ctx, "alice", "offline", req)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(constants.KeyUserID, "alice")
		c.Request = c.Request.WithContext(sharedContext(c.Request.Context()))
	})
	NewController(svc).RegisterRoutes(router.Group("/v1"))
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	client, err := sdk.NewClient(server.URL, "alice", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	review := sdk.ReviewMemoryProposalRequest{IdempotencyKey: "approve", Note: "original note"}

	offline.Store(true)
	_, err = client.MemoryProposals.Approve(ctx, proposal.ID, &review)
	assertSharedHTTPError(t, err, http.StatusServiceUnavailable, "")
	applying, err := client.MemoryProposals.Get(ctx, proposal.ID)
	if err != nil || applying.Status != memory.ProposalApplying || applying.AppliedOperationID == "" ||
		applying.ReviewedAt == nil {
		t.Fatalf("offline proposal = %+v, %v", applying, err)
	}
	assertProposalOperations(t, store.DB(), proposal.ID, 1)
	offline.Store(false)
	recovery := NewService(store.DB(), archive).WithProjectWriteCheck(allowMemoryProject)
	if count, err := recovery.ResumePending(t.Context(), ResumeBatch); err != nil || count != 1 {
		t.Fatalf("resume = %d, %v", count, err)
	}
	approved, err := client.MemoryProposals.Approve(ctx, proposal.ID, &review)
	if err != nil || approved.Status != memory.ProposalApproved ||
		approved.AppliedOperationID != applying.AppliedOperationID ||
		approved.ReviewNote != applying.ReviewNote ||
		*approved.ReviewedAt != *applying.ReviewedAt {
		t.Fatalf("recovered proposal = %+v, %v", approved, err)
	}
	entry, err := svc.Get(ctx, "alice", approved.AppliedEntryID)
	if err != nil || entry.ActiveVersionRef == nil {
		t.Fatalf("recovered entry = %+v, %v", entry, err)
	}
	version, err := svc.GetVersion(ctx, "alice", entry.ID, entry.ActiveVersionRef.VersionID)
	if err != nil || !version.Active || version.Document.Source.Class != memory.SourceProposal ||
		version.Document.Source.Proposer != "alice" || version.Document.Source.ProposalID != proposal.ID ||
		len(
			version.Document.Source.Evidence,
		) != 1 || version.Document.Source.Evidence[0].Summary != proposal.Document.Source.Evidence[0].Summary {
		t.Fatalf("recovered version = %+v, %v", version, err)
	}
	if err := store.DB().Model(&table.MemoryProposal{}).Where("id = ?", proposal.ID).
		Updates(map[string]any{"status": memory.ProposalApplying, "applied_entry_id": "", "applied_revision": nil}).
		Error; err != nil {
		t.Fatal(err)
	}
	if count, err := recovery.ResumePending(t.Context(), ResumeBatch); err != nil || count != 1 {
		t.Fatalf("reconcile = %d, %v", count, err)
	}
	reconciled, err := client.MemoryProposals.Get(ctx, proposal.ID)
	if err != nil || reconciled.Status != memory.ProposalApproved || reconciled.AppliedEntryID != entry.ID ||
		reconciled.AppliedRevision == nil || *reconciled.AppliedRevision != entry.Revision {
		t.Fatalf("reconciled proposal = %+v, %v", reconciled, err)
	}

	req.Document.SubjectKey = "deleted-version"
	deleted := mustCreateProposal(t, svc, ctx, "alice", "deleted", req)
	tombstone.Store(true)
	_, err = client.MemoryProposals.Approve(ctx, deleted.ID, &review)
	assertSharedHTTPError(t, err, http.StatusServiceUnavailable, "MemoryVersionUnavailable")
	rejected, err := client.MemoryProposals.Get(ctx, deleted.ID)
	if err != nil || rejected.Status != memory.ProposalRejected || rejected.AppliedEntryID != "" ||
		rejected.ReviewNote != "original note\n"+memoryVersionUnavailableReason {
		t.Fatalf("unavailable proposal = %+v, %v", rejected, err)
	}
	var receipt table.MemoryOperation
	if err := store.DB().Take(&receipt, "id = ?", rejected.AppliedOperationID).Error; err != nil {
		t.Fatal(err)
	}
	op := receipt.ToDomain()
	if op.Status != memory.OperationRejected || op.VersionRef == nil ||
		op.ErrorReason != memoryVersionUnavailableReason ||
		op.AppliedRevision != nil ||
		op.ProposalID != deleted.ID {
		t.Fatalf("unavailable receipt = %+v", op)
	}

	// The automatic path commits the proposal and receipt before trying artifact-go.
	private := memory.ProposalInput{Document: sharedFact(), AutoApply: true}
	private.Document.Scope.Kind = memory.ScopeOwnerPrivate
	offline.Store(true)
	_, err = client.MemoryProposals.Create(
		ctx,
		&sdk.CreateMemoryProposalRequest{IdempotencyKey: "auto", ProposalInput: private},
	)
	assertSharedHTTPError(t, err, http.StatusServiceUnavailable, "")
	var candidate table.MemoryProposal
	if err := store.DB().Take(&candidate, "request_key = ?", "auto").Error; err != nil {
		t.Fatal(err)
	}
	if candidate.Status != memory.ProposalApplying || candidate.AppliedOperationID == "" ||
		candidate.ReviewedBy != "alice" {
		t.Fatalf("automatic offline proposal = %+v", candidate)
	}
	assertProposalOperations(t, store.DB(), candidate.ID, 1)
	offline.Store(false)
	auto := mustCreateProposal(t, svc, ctx, "alice", "auto", private)
	if auto.ID != candidate.ID || auto.AppliedOperationID != candidate.AppliedOperationID ||
		auto.Status != memory.ProposalApproved {
		t.Fatalf("automatic retry = %+v", auto)
	}
}

// Route the test service credential to the identity-scoped grants expected by
// the real artifact-go fixture. Inject faults at its HTTP boundary.
func proposalArtifactGateway(t *testing.T) (*httptest.Server, *atomic.Bool, *atomic.Bool) {
	t.Helper()
	server := realArtifactServer(t, map[string]memory.ArtifactBinding{
		"alice": {TenantID: "tenant", ProjectID: "project", UserID: "alice"},
		"bob":   {TenantID: "tenant", ProjectID: "project", UserID: "bob"},
	})
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	var offline, tombstone atomic.Bool
	proxy.ModifyResponse = func(res *http.Response) error {
		if res.StatusCode >= 300 || res.Request.Method != http.MethodPost ||
			!strings.HasSuffix(
				res.Request.URL.Path,
				"/versions",
			) || !tombstone.CompareAndSwap(true, false) {
			return nil
		}
		var version struct {
			ID         string `json:"id"`
			ArtifactID string `json:"artifactID"`
			Version    string `json:"version"`
			Sequence   int64  `json:"sequence"`
			VersionURI string `json:"versionUri"`
		}
		err := json.NewDecoder(res.Body).Decode(&version)
		_ = res.Body.Close()
		if err != nil {
			return err
		}
		body, err := json.Marshal(
			map[string]any{"code": "VersionDeleted", "message": "version is deleted", "version": version},
		)
		if err != nil {
			return err
		}
		res.StatusCode, res.Status = http.StatusGone, "410 Gone"
		res.Body = io.NopCloser(bytes.NewReader(body))
		res.ContentLength = int64(len(body))
		res.Header.Del("Content-Length")
		return nil
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") == "Bearer service" {
			r.Header.Set("Authorization", "Bearer "+r.Header.Get("X-Resource-User-ID"))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(gateway.Close)
	return gateway, &offline, &tombstone
}
