package durable

import (
	"context"
	"errors"
	"testing"
	"time"

	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestFilesystemBindingIsFrozenAndRequired(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	ctx := context.Background()
	config := AgentConfig{
		Model:    ModelSpec{Name: "model", BaseURL: "http://model.test/v1"},
		MaxTurns: 3,
		Toolsets: []string{"filesystem"},
	}
	a := createAgentFixture(t, s, "owner", "Coding AIO", config)
	v := publishAgentFixture(t, s, "owner", a.ID, a.Revision)
	spec := sdk.ExecutionSpec{
		Scope: &sdk.Scope{
			TenantID:  "tenant",
			ProjectID: "project",
			ActorID:   "actor",
			TaskID:    "task",
			RoundID:   "round",
		},
		AgentID:      a.ID,
		AgentVersion: v.Number,
		Query:        "fix",
	}
	if _, _, err := submitExecutionFixture(
		t,
		s,
		"owner",
		"round",
		spec,
		time.Minute,
		config,
	); !errors.Is(
		err,
		ErrInvalid,
	) {
		t.Fatalf("missing workspace accepted: %v", err)
	}
	spec.Filesystem = &sdk.FilesystemBinding{
		Provider:  "AIO",
		URL:       "http://aio.test",
		TokenEnv:  "AIO_TOKEN",
		Workspace: "/workspace/repo",
	}
	r, created, err := submitExecutionFixture(t, s, "owner", "round", spec, time.Minute, config)
	if err != nil || !created {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "owner", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Spec.Filesystem == nil || got.Spec.Filesystem.Workspace != "/workspace/repo" ||
		len(got.Spec.Toolsets) != 1 {
		t.Fatalf("binding lost: %+v", got.Spec)
	}
	spec.Filesystem.Workspace = "/workspace/different"
	if _, _, err = submitExecutionFixture(
		t,
		s,
		"owner",
		"round",
		spec,
		time.Minute,
		config,
	); !errors.Is(
		err,
		ErrConflict,
	) {
		t.Fatalf("binding changed on replay: %v", err)
	}
}

func TestChatMemoryToolsetWithoutFilesystemAndChildIsolation(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	cfg := AgentConfig{
		Model: ModelSpec{Name: "test", BaseURL: "http://model.test/v1"}, MaxTurns: 5,
		Toolsets: []string{ToolsetMemory}, SelfDelegate: true,
	}
	configured := createAgentFixture(t, store, "owner", "memory", cfg)
	publishAgentFixture(t, store, "owner", configured.ID, configured.Revision)
	session, err := store.CreateSession(t.Context(), "owner", configured.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	run, created, err := submitFixture(t, store, "owner", session.ID, NewID(), "remember", time.Hour, 3, cfg)
	if err != nil || !created || run.Spec.Filesystem != nil ||
		len(run.Spec.Toolsets) != 1 || run.Spec.Toolsets[0] != ToolsetMemory {
		t.Fatalf("memory-only chat = %+v, created %t, %v", run, created, err)
	}
	child, err := childSpec(run.Spec, ChildSpawnRequest{Query: "subtask"}, true)
	if err != nil || len(child.Toolsets) != 0 || child.Filesystem != nil {
		t.Fatalf("self-delegated child inherited memory: %+v, %v", child, err)
	}
	run.Spec.SubAgents = []SubAgentSnapshot{{Name: "review", Toolsets: []string{ToolsetMemory}}}
	if _, err := childSpec(run.Spec, ChildSpawnRequest{SubAgent: "review"}, true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("child with a frozen memory toolset: %v", err)
	}
}
