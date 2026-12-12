package execution

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/app/apperror"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	appconfig "github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	execpkg "github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/workspace"
)

type attachmentStore struct {
	tenantArtifactStore
	files map[string]client.ResolvedAttachment
	calls int
	err   error
}

func (a *attachmentStore) ResolveAttachment(
	_ context.Context,
	_ client.Identity,
	uri string,
) (client.ResolvedAttachment, error) {
	a.calls++
	return a.files[uri], a.err
}

func TestArtifactAttachmentsAuthorizeAndReplay(t *testing.T) {
	const owner, project = "owner", "project"
	const alias = "artifact://tenant/media/aliases/latest/photo.jpg"
	const fixed = "artifact://tenant/media/versions/v1/photo.jpg"
	for _, tc := range []struct {
		name          string
		chat, enabled bool
	}{
		{name: "application disabled"},
		{name: "application enabled", enabled: true},
		{name: "chat disabled", chat: true},
		{name: "chat enabled", chat: true, enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat, enabled := tc.chat, tc.enabled
			store := tenantTestStore(t)
			scope := access.Scope{TenantID: "tenant", ProjectID: project}
			ctx := access.WithScope(t.Context(), scope)
			identity := client.Identity{
				TenantID:         scope.TenantID,
				ProjectID:        &scope.ProjectID,
				PropagatedUserID: owner,
			}
			config := agent.AgentConfig{
				Prompt:   &agent.PromptSpec{Inline: "System instructions."},
				Model:    agent.ModelSpec{Name: "test", BaseURL: "http://model.test"},
				MaxTurns: 5,
			}
			payload, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			remote := &attachmentStore{
				tenantArtifactStore: tenantArtifactStore{payload: payload},
				files: map[string]client.ResolvedAttachment{
					alias: {
						FileURI:   fixed,
						FileID:    "manifest-id",
						Path:      "files/photo.jpg",
						MediaType: "image/jpeg",
						SizeBytes: 512,
					},
				},
			}
			allowed := true
			checks := 0
			svc := NewService(store, remote).
				WithAttachments(appconfig.AttachmentsConfig{ArtifactDirectEnabled: enabled}).
				WithProjectReadCheck(func(_ context.Context, user string, got access.Scope) (bool, error) {
					checks++
					return allowed && user == owner && got == scope, nil
				})
			row := table.Agent{
				ID: durable.NewID(), TenantID: scope.TenantID, ProjectID: project, OwnerID: owner,
				Name: "agent", Draft: config, Revision: 1, PublishedRevision: 1, PublishedVersion: 1,
			}
			if err = store.DB().Create(&row).Error; err != nil {
				t.Fatal(err)
			}
			if err = store.DB().Create(&table.AgentVersion{
				AgentID:            row.ID,
				Number:             1,
				ArtifactVersionID:  "version-1",
				ArtifactVersionURI: "artifact://tenant/agent/version-1",
			}).Error; err != nil {
				t.Fatal(err)
			}
			session, err := store.CreateSession(ctx, owner, row.ID, "attachments")
			if err != nil {
				t.Fatal(err)
			}
			query := "inspect the files"
			spec := execpkg.ExecutionSpec{
				DirectArtifactAttachments: true, // The caller cannot opt in.
				AgentID:                   row.ID,
				AgentVersion:              1,
				Query:                     query,
				Scope: &workspace.Scope{
					TenantID:  scope.TenantID,
					ProjectID: project,
					ActorID:   owner,
					TaskID:    "task",
					RoundID:   "1",
				},
			}
			input := []execpkg.Attachment{
				{Kind: execpkg.AttachmentImage, ArtifactURI: alias},
				{
					Kind:      execpkg.AttachmentImage,
					URI:       "https://media.test/preview.jpg",
					SizeBytes: 42,
					Name:      "preview.jpg",
					MediaType: "image/jpeg",
				},
			}
			submit := func(ctx context.Context, identity client.Identity, key string, input []execpkg.Attachment) (*execpkg.Run, bool, error) {
				if chat {
					return svc.SubmitChat(
						ctx,
						identity,
						owner,
						session.ID,
						key,
						query,
						input,
						nil, nil, time.Minute,
						3,
						memory.SelectionOff,
						memory.RecallFilter{},
					)
				}
				spec.Attachments = input
				return svc.SubmitApplication(
					ctx,
					identity,
					owner,
					key,
					spec,
					time.Minute,
					memory.SelectionOff,
					memory.RecallFilter{},
				)
			}
			assertForbidden := func(ctx context.Context, identity client.Identity) {
				t.Helper()
				before := remote.calls
				if run, _, err := submit(
					ctx,
					identity,
					"key",
					input,
				); !errors.Is(err, memory.ErrForbidden) ||
					remote.calls != before {
					t.Fatalf(
						"denied submission = %+v %v, resolve calls=%d (was %d)",
						run,
						err,
						remote.calls,
						before,
					)
				}
			}
			assertForbidden(t.Context(), identity)
			allowed = false
			assertForbidden(ctx, identity)
			allowed = true
			otherProject := access.Scope{TenantID: scope.TenantID, ProjectID: "other-project"}
			otherIdentity := identity
			otherIdentity.ProjectID = &otherProject.ProjectID
			// Give the alternate project read permission so the binding check
			// itself must reject the session or application scope mismatch.
			svc.WithProjectReadCheck(
				func(context.Context, string, access.Scope) (bool, error) { return allowed, nil },
			)
			assertForbidden(access.WithScope(ctx, otherProject), otherIdentity)
			svc.WithProjectReadCheck(func(_ context.Context, user string, got access.Scope) (bool, error) {
				checks++
				return allowed && user == owner && got == scope, nil
			})
			otherIdentity = identity
			otherIdentity.PropagatedUserID = "other-owner"
			assertForbidden(ctx, otherIdentity)
			if !chat {
				spec.Scope.ActorID = "other-owner"
				assertForbidden(ctx, identity)
				spec.Scope.ActorID = owner
			}
			svc.artifact = nil
			if _, _, err = submit(ctx, identity, "key", input); !errors.Is(err, agent.ErrUnavailable) {
				t.Fatalf("missing artifact store: %v", err)
			}
			svc.artifact = remote
			first, created, err := submit(ctx, identity, "key", input)
			if err != nil || !created {
				t.Fatalf("submit = %+v %v %v", first, created, err)
			}
			snapshot, err := contextbuilder.DecodeSnapshot(contextbuilder.Envelope(first.ContextSnapshot))
			if err != nil || first.Spec.DirectArtifactAttachments != enabled ||
				snapshot.Materials.DirectArtifactAttachments != enabled {
				t.Fatalf(
					"run and context disagree with the server gate: %t, %t, %v",
					first.Spec.DirectArtifactAttachments,
					snapshot.Materials.DirectArtifactAttachments,
					err,
				)
			}
			want := []execpkg.Attachment{
				{
					ID:          "manifest-id",
					Kind:        execpkg.AttachmentImage,
					ArtifactURI: fixed,
					URI:         fixed,
					SizeBytes:   512,
					Name:        "photo.jpg",
					MediaType:   "image/jpeg",
				},
				{
					Kind:      execpkg.AttachmentImage,
					URI:       input[1].URI,
					SizeBytes: 42,
					Name:      "preview.jpg",
					MediaType: "image/jpeg",
				},
			}
			messages, err := store.Messages(ctx, owner, first.SessionID, 0, 10)
			if err != nil || !slices.Equal(first.Spec.Attachments, want) || len(messages) != 1 ||
				!slices.Equal(
					messages[0].Attachments,
					want,
				) || remote.calls != 1 || input[0].URI != "" {
				t.Fatalf(
					"frozen attachments = %+v, messages=%+v, calls=%d err=%v",
					first.Spec.Attachments,
					messages,
					remote.calls,
					err,
				)
			}
			moved := remote.files[alias]
			moved.FileURI = "artifact://tenant/media/versions/v2/photo.jpg"
			remote.files[alias] = moved
			svc.WithAttachments(appconfig.AttachmentsConfig{ArtifactDirectEnabled: !enabled})
			for _, downstreamErr := range []error{nil, agent.ErrUnavailable} {
				remote.err = downstreamErr
				before := checks
				replay, created, err := submit(ctx, identity, "key", input)
				if err != nil || created || replay.ID != first.ID || remote.calls != 1 ||
					replay.Spec.DirectArtifactAttachments != enabled ||
					replay.ContextSnapshot.Digest != first.ContextSnapshot.Digest ||
					checks != before+1 || !slices.Equal(replay.Spec.Attachments, want) {
					t.Fatalf(
						"replay = %+v %v %v, resolve calls=%d project checks=%d",
						replay,
						created,
						err,
						remote.calls,
						checks,
					)
				}
			}
			if !chat {
				t.Run("explicit version conflict precedes unavailable resolver", func(t *testing.T) {
					beforeCalls, beforeChecks := remote.calls, checks
					remote.err = agent.ErrUnavailable
					spec.AgentVersion = 2
					defer func() { spec.AgentVersion = 1 }()
					_, _, err := submit(ctx, identity, "conflicting-version", input)
					response := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(response)
					c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
					apperror.Respond(c, err)
					if response.Code != http.StatusConflict {
						t.Fatalf("response: %d %s", response.Code, response.Body.String())
					}
					if !errors.Is(err, durable.ErrConflict) || remote.calls != beforeCalls ||
						checks != beforeChecks+1 {
						t.Fatalf(
							"version conflict: %v, resolve calls=%d, project checks=%d",
							err,
							remote.calls-beforeCalls,
							checks-beforeChecks,
						)
					}
				})
			}
			allowed = false
			assertForbidden(ctx, identity)
			allowed = true
			assertForbidden(t.Context(), identity)
			reordered := []execpkg.Attachment{input[1], input[0]}
			if _, _, err = submit(
				ctx,
				identity,
				"key",
				reordered,
			); !errors.Is(err, durable.ErrConflict) ||
				remote.calls != 1 {
				t.Fatalf("different order = %v, resolve calls=%d", err, remote.calls)
			}
		})
	}
}

func TestAttachmentResolutionRevalidatesMetadata(t *testing.T) {
	const alias = "artifact://tenant/files/latest/photo.jpg"
	const textAlias = "artifact://tenant/files/latest/note.txt"
	resolved := client.ResolvedAttachment{
		FileURI: "artifact://tenant/files/version/photo.jpg", FileID: "file-1", Path: "photo.jpg",
		MediaType: "image/jpeg", SizeBytes: 50 << 20,
	}
	textResolved := client.ResolvedAttachment{
		FileURI: "artifact://tenant/files/version/note.txt", FileID: "file-2", Path: "",
		MediaType: "Text/Plain; charset=utf-8", SizeBytes: 128,
	}
	svc := NewService(nil, &attachmentStore{files: map[string]client.ResolvedAttachment{
		alias:     resolved,
		textAlias: textResolved,
	}})
	base := execpkg.Attachment{Kind: execpkg.AttachmentImage, ArtifactURI: alias}
	conflict := base
	conflict.MediaType = "image/png"
	mixed := base
	mixed.URI = "https://media.test/photo.jpg"
	for _, attachments := range [][]execpkg.Attachment{
		{conflict}, {base, base, base}, {mixed},
	} {
		if _, err := svc.resolveAttachments(
			t.Context(),
			client.Identity{},
			attachments,
		); !errors.Is(err, agent.ErrInvalid) &&
			!errors.Is(err, execpkg.ErrInvalid) {
			t.Fatalf("resolve accepted inconsistent metadata: %v", err)
		}
	}
	normalized, err := svc.resolveAttachments(
		t.Context(),
		client.Identity{},
		[]execpkg.Attachment{{Kind: execpkg.AttachmentFile, ArtifactURI: textAlias, MediaType: "text/plain"}},
	)
	if err != nil || len(normalized) != 1 || normalized[0].MediaType != "text/plain" ||
		normalized[0].Name != "file-2" {
		t.Fatalf("parameterized MIME normalization = %+v, err=%v", normalized, err)
	}
}

type accessAttachmentStore struct {
	attachmentStore
	access func(context.Context, client.Identity, client.AttachmentAccessRequest) (client.AttachmentAccessResult, error)
}

func (a *accessAttachmentStore) AccessAttachment(
	ctx context.Context,
	identity client.Identity,
	req client.AttachmentAccessRequest,
) (client.AttachmentAccessResult, error) {
	return a.access(ctx, identity, req)
}

func TestAccessAttachmentRechecksLeaseAndExpiryAfterFetch(t *testing.T) {
	store := tenantTestStore(t)
	const uri = "artifact://tenant/artifacts/media/versions/v1/photo.png"
	attachment := execpkg.Attachment{
		ID: "file-1", Kind: execpkg.AttachmentImage, Name: "photo.png", MediaType: "image/png",
		URI: uri, ArtifactURI: uri, SizeBytes: 12,
	}
	createRunning := func(t *testing.T) table.Run {
		t.Helper()
		now := time.Now()
		lease := now.Add(time.Minute)
		row := table.Run{
			ID:          durable.NewID(),
			TenantID:    "tenant",
			ProjectID:   "project",
			OwnerID:     "owner",
			SessionID:   durable.NewID(),
			RequestKey:  durable.NewID(),
			RequestHash: "hash",
			MaxAttempts: 1,
			Status:      execpkg.Running,
			WorkerID:    "worker-1",
			Epoch:       2,
			Deadline:    now.Add(2 * time.Minute),
			LeaseUntil:  &lease,
			Spec: table.ExecutionSnapshot{
				DirectArtifactAttachments: true,
				Attachments:               []execpkg.Attachment{attachment},
			},
		}
		if err := store.DB().Create(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}

	for _, tc := range []struct {
		name     string
		delivery string
		mutate   func(t *testing.T, row table.Run) (client.AttachmentAccessResult, error)
		wantErr  error
	}{
		{
			name:     "canceled during inline fetch",
			delivery: "inline",
			mutate: func(t *testing.T, row table.Run) (client.AttachmentAccessResult, error) {
				if err := store.DB().Model(&table.Run{}).Where("id = ?", row.ID).Updates(map[string]any{
					"status":      execpkg.Canceled,
					"epoch":       row.Epoch + 1,
					"worker_id":   "",
					"lease_until": nil,
				}).Error; err != nil {
					t.Fatal(err)
				}
				return client.AttachmentAccessResult{Delivery: "inline", Data: []byte("0123456789ab")}, nil
			},
			wantErr: durable.ErrLeaseLost,
		},
		{
			name:     "lease expired during storage timeout returns LeaseLost",
			delivery: "inline",
			mutate: func(t *testing.T, row table.Run) (client.AttachmentAccessResult, error) {
				expired := time.Now().Add(-time.Second)
				if err := store.DB().Model(&table.Run{}).Where("id = ?", row.ID).Updates(map[string]any{
					"lease_until": expired,
				}).Error; err != nil {
					t.Fatal(err)
				}
				return client.AttachmentAccessResult{}, agent.ErrUnavailable
			},
			wantErr: durable.ErrLeaseLost,
		},
		{
			name:     "storage error with active lease keeps ErrUnavailable",
			delivery: "inline",
			mutate: func(_ *testing.T, _ table.Run) (client.AttachmentAccessResult, error) {
				return client.AttachmentAccessResult{}, agent.ErrUnavailable
			},
			wantErr: agent.ErrUnavailable,
		},
		{
			name:     "canceled during url presign",
			delivery: "url",
			mutate: func(t *testing.T, row table.Run) (client.AttachmentAccessResult, error) {
				if err := store.DB().Model(&table.Run{}).Where("id = ?", row.ID).Updates(map[string]any{
					"status":      execpkg.Canceled,
					"epoch":       row.Epoch + 1,
					"worker_id":   "",
					"lease_until": nil,
				}).Error; err != nil {
					t.Fatal(err)
				}
				return client.AttachmentAccessResult{
					Delivery:  "url",
					URL:       "https://s3.example.test/photo.png?X-Amz-Signature=abc",
					ExpiresAt: time.Now().Add(40 * time.Second),
				}, nil
			},
			wantErr: durable.ErrLeaseLost,
		},
		{
			name:     "url expires too soon on recheck",
			delivery: "url",
			mutate: func(_ *testing.T, _ table.Run) (client.AttachmentAccessResult, error) {
				return client.AttachmentAccessResult{
					Delivery:  "url",
					URL:       "https://s3.example.test/photo.png?X-Amz-Signature=abc",
					ExpiresAt: time.Now().Add(5 * time.Second),
				}, nil
			},
			wantErr: agent.ErrUnavailable,
		},
		{
			name:     "url exceeds lease on recheck",
			delivery: "url",
			mutate: func(_ *testing.T, row table.Run) (client.AttachmentAccessResult, error) {
				return client.AttachmentAccessResult{
					Delivery:  "url",
					URL:       "https://s3.example.test/photo.png?X-Amz-Signature=abc",
					ExpiresAt: row.LeaseUntil.Add(15 * time.Second),
				}, nil
			},
			wantErr: agent.ErrUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := createRunning(t)
			remote := &accessAttachmentStore{
				access: func(_ context.Context, _ client.Identity, _ client.AttachmentAccessRequest) (client.AttachmentAccessResult, error) {
					return tc.mutate(t, row)
				},
			}
			svc := NewService(store, remote).WithAttachments(appconfig.AttachmentsConfig{
				ArtifactDirectEnabled: true,
			})
			result, _, err := svc.AccessAttachment(
				t.Context(),
				row.ID,
				row.WorkerID,
				row.Epoch,
				uri,
				"auto",
			)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("AccessAttachment err = %v, want %v", err, tc.wantErr)
			}
			if result.Delivery != "" || result.URL != "" || result.Data != nil {
				t.Fatalf("revoked/expired access leaked result: %+v", result)
			}
		})
	}
}
