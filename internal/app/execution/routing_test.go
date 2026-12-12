package execution

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	execpkg "github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/workspace"
)

type routingArtifacts struct {
	tenantArtifactStore
	fetched []string
	change  func()
}

func (a *routingArtifacts) GetPayload(_ context.Context, _ client.Identity, _, versionID string) ([]byte, error) {
	a.fetched = append(a.fetched, versionID)
	if len(a.fetched) == 1 {
		a.change()
	}
	return json.Marshal(
		agent.AgentConfig{
			Prompt:   &agent.PromptSpec{Inline: versionID},
			Model:    agent.ModelSpec{Name: versionID, BaseURL: "https://model.test/v1"},
			MaxTurns: 5,
		},
	)
}

// Commit a second transaction between the speculative read and session lock.
func TestSubmissionRepreparesAfterRouteChange(t *testing.T) {
	for _, kind := range []string{"chat", "application"} {
		t.Run(kind, func(t *testing.T) {
			store := tenantTestStore(t)
			ctx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant"})
			row := table.Agent{
				ID:               "root",
				OwnerID:          "owner",
				TenantID:         "tenant",
				PublishedVersion: 1,
				LatestVersion:    2,
				CanaryVersion:    new(int64(2)),
				CanaryWeight:     100,
			}
			if err := store.DB().Create(&row).Error; err != nil {
				t.Fatal(err)
			}
			versions := []table.AgentVersion{
				{AgentID: "root", Number: 1, ArtifactVersionID: "primary"},
				{AgentID: "root", Number: 2, ArtifactVersionID: "canary"},
			}
			if err := store.DB().Create(&versions).Error; err != nil {
				t.Fatal(err)
			}
			artifacts := &routingArtifacts{}
			s := NewService(store, artifacts)
			identity := client.Identity{TenantID: "tenant", PropagatedUserID: "owner"}
			var submit func() (*execpkg.Run, bool, error)
			if kind == "application" {
				artifacts.change = func() {
					if err := store.DB().Model(&row).Update("canary_weight", 0).Error; err != nil {
						t.Fatal(err)
					}
				}
				spec := execpkg.ExecutionSpec{
					AgentID: "root",
					Scope: &workspace.Scope{
						TenantID: "tenant",
						ActorID:  "owner",
						TaskID:   "task",
						RoundID:  "round",
					},
					Query: "hello",
				}
				submit = func() (*execpkg.Run, bool, error) {
					return s.SubmitApplication(
						ctx,
						identity,
						"owner",
						"key",
						spec,
						time.Minute,
						memory.SelectionOff,
						memory.RecallFilter{},
					)
				}
			} else {
				sess, err := store.CreateSession(ctx, "owner", "root", "")
				if err != nil {
					t.Fatal(err)
				}
				artifacts.change = func() {
					if err := store.DB().
						Model(&table.Session{}).
						Where("id = ?", sess.ID).
						Updates(map[string]any{"pinned_agent_version": 1, "routing_bucket": "primary"}).
						Error; err != nil {
						t.Fatal(err)
					}
				}
				submit = func() (*execpkg.Run, bool, error) {
					return s.SubmitChat(
						ctx,
						identity,
						"owner",
						sess.ID,
						"key",
						"hello",
						nil,
						nil,
						nil,
						time.Minute,
						3,
						memory.SelectionOff,
						memory.RecallFilter{},
					)
				}
			}
			run, created, err := submit()
			if err != nil || !created || run.Spec.ConfigVersion != "1" ||
				run.Spec.Model.Name != "primary" ||
				run.Spec.SystemPrompt != "primary" ||
				run.RoutingBucket != "primary" {
				t.Fatalf("stale snapshot: %+v %v", run, err)
			}
			sess, err := store.Session(ctx, "owner", run.SessionID)
			if err != nil || sess.PinnedAgentVersion != 1 || sess.RoutingBucket != "primary" ||
				sess.MessageSeq != 1 {
				t.Fatalf("session: %+v %v", sess, err)
			}
			if err = store.DB().Model(&row).Update("canary_weight", 100).Error; err != nil {
				t.Fatal(err)
			}
			replay, created, err := submit()
			if err != nil || created || run.ID != replay.ID || len(artifacts.fetched) != 2 ||
				artifacts.fetched[0] != "canary" ||
				artifacts.fetched[1] != "primary" {
				t.Fatalf("unexpected replay: %+v calls=%v %v", replay, artifacts.fetched, err)
			}
		})
	}
}
