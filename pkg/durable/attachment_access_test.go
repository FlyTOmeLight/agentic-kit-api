package durable

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

func TestAuthorizeAttachmentAccess(t *testing.T) {
	store := testStore(t)
	const uri = "artifact://tenant/artifacts/doc/versions/v1/manual.pdf"
	const worker = "worker-1"
	frozen := execution.Attachment{
		ID: "file-1", Kind: execution.AttachmentDocument, Name: "manual.pdf",
		URI: uri, ArtifactURI: uri, MediaType: "application/pdf", SizeBytes: 1024,
	}
	for _, tc := range []struct {
		name, worker, uri                       string
		epoch                                   int64
		status                                  execution.Status
		disabled, expiredLease, expiredDeadline bool
		edit                                    func(*execution.Attachment)
		wantErr                                 error
	}{
		{name: "valid"},
		{name: "wrong worker", worker: "worker-2", wantErr: ErrLeaseLost},
		{name: "old epoch", epoch: 1, wantErr: ErrLeaseLost},
		{name: "expired lease", expiredLease: true, wantErr: ErrLeaseLost},
		{name: "expired deadline", expiredDeadline: true, wantErr: ErrLeaseLost},
		{name: "canceled", status: execution.Canceled, wantErr: ErrLeaseLost},
		{name: "disabled run", disabled: true, wantErr: ErrForbidden},
		{name: "not in manifest", uri: "artifact://tenant/not-in-run", wantErr: ErrNotFound},
		{name: "different URI", edit: func(a *execution.Attachment) { a.URI = "https://example.test" }, wantErr: ErrNotFound},
		{name: "unresolved", edit: func(a *execution.Attachment) { a.ID = "" }, wantErr: ErrNotFound},
		{name: "not PDF", edit: func(a *execution.Attachment) { a.MediaType = "text/plain" }, wantErr: ErrInvalid},
		{name: "unknown size", edit: func(a *execution.Attachment) { a.SizeBytes = 0 }, wantErr: ErrInvalid},
		{name: "oversized", edit: func(a *execution.Attachment) { a.SizeBytes = 20<<20 + 1 }, wantErr: ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, leaseWorker, artifactURI, epoch := tc.status, tc.worker, tc.uri, tc.epoch
			if status == "" {
				status = Running
			}
			if leaseWorker == "" {
				leaseWorker = worker
			}
			if artifactURI == "" {
				artifactURI = uri
			}
			if epoch == 0 {
				epoch = 2
			}
			deadline, lease := time.Now().Add(time.Minute), time.Now().Add(30*time.Second)
			if tc.expiredLease {
				lease = time.Now().Add(-time.Second)
			}
			if tc.expiredDeadline {
				deadline = time.Now().Add(-time.Second)
			}
			a := frozen
			if tc.edit != nil {
				tc.edit(&a)
			}
			row := table.Run{
				ID:          NewID(),
				TenantID:    "tenant",
				ProjectID:   "project",
				OwnerID:     "owner",
				SessionID:   NewID(),
				RequestKey:  NewID(),
				RequestHash: "hash",
				MaxAttempts: 3,
				Status:      status,
				WorkerID:    worker,
				Epoch:       2,
				Deadline:    deadline,
				LeaseUntil:  &lease,
				Spec: table.ExecutionSnapshot{
					DirectArtifactAttachments: !tc.disabled,
					Attachments:               []execution.Attachment{a},
				},
			}
			if err := store.DB().Create(&row).Error; err != nil {
				t.Fatal(err)
			}
			auth, err := store.AuthorizeAttachmentAccess(
				t.Context(),
				row.ID,
				leaseWorker,
				epoch,
				artifactURI,
			)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("authorize error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr != nil {
				if auth != nil {
					t.Fatal("authorization data returned for denied request")
				}
				return
			}
			if auth == nil || auth.RunID != row.ID || auth.TenantID != row.TenantID ||
				auth.ProjectID != row.ProjectID || auth.OwnerID != row.OwnerID || auth.Attachment != frozen ||
				auth.Now.IsZero() || !auth.LeaseUntil.After(auth.Now) || !auth.Deadline.After(auth.Now) {
				t.Fatalf("invalid authorization: %+v", auth)
			}
		})
	}
}

func TestPrepareRedactsLegacyCredentialAttachments(t *testing.T) {
	store := testStore(t)
	ctx := t.Context()
	const owner = "owner"
	session, _ := testConversation(t, store, Spec{MaxTurns: 5})
	const signedURI = "https://docs.example/legacy.pdf?X-Amz-Signature=legacy-secret&X-Amz-Security-Token=sts-secret"
	prevRunID := NewID()
	now := time.Now()
	prevRun := table.Run{
		ID:          prevRunID,
		OwnerID:     owner,
		SessionID:   session.ID,
		RequestKey:  NewID(),
		RequestHash: "hash-prev",
		MaxAttempts: 1,
		Status:      execution.Completed,
		Epoch:       1,
		Deadline:    now.Add(time.Minute),
	}
	if err := store.DB().Create(&prevRun).Error; err != nil {
		t.Fatal(err)
	}
	for seq, msg := range []struct {
		kind string
		body execution.Message
	}{
		{
			kind: "User",
			body: execution.Message{
				Role:    "user",
				Content: "previous turn",
				Attachments: []execution.Attachment{{
					Kind:      execution.AttachmentDocument,
					URI:       signedURI,
					Name:      "legacy.pdf",
					MediaType: "application/pdf",
					SizeBytes: 128,
				}},
			},
		},
		{
			kind: "Assistant",
			body: execution.Message{Role: "assistant", Content: "noted"},
		},
	} {
		row := table.Message{
			SessionID: session.ID,
			RunID:     prevRunID,
			Seq:       int64(seq + 1),
			Kind:      msg.kind,
			Message:   msg.body,
		}
		if err := store.DB().Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := store.DB().Model(&table.Session{}).
		Where("id = ?", session.ID).
		Update("message_seq", 2).Error; err != nil {
		t.Fatal(err)
	}
	files, err := loadSessionFileIndex(store.DB().WithContext(ctx), owner, session.ID, nil)
	if err != nil || len(files) != 1 || files[0].URI != "https://docs.example/legacy.pdf" {
		t.Fatalf("loadSessionFileIndex = %+v, err=%v", files, err)
	}
	groups, summary, err := loadConversationHistory(store.DB().WithContext(ctx), owner, session.ID)
	if err != nil || len(groups) != 1 || len(groups[0].Messages) != 2 ||
		len(groups[0].Messages[0].Attachments) != 1 ||
		groups[0].Messages[0].Attachments[0].URI != "https://docs.example/legacy.pdf" {
		t.Fatalf("loadSessionHistory = %+v, err=%v", groups, err)
	}
	snap, err := freezeContextMaterials(
		execution.Spec{Query: "next turn"},
		groups,
		summary,
		memory.SelectionOff,
		nil,
		files,
		"",
	)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snap.Payload), "legacy-secret") ||
		strings.Contains(string(snap.Payload), "sts-secret") {
		t.Fatalf("frozen snapshot retained legacy credentials: %s", snap.Payload)
	}
}
