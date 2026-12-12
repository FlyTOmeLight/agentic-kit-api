package agent

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/FlyTOmeLight/prompt-studio/pkg/promptspec"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestRolloutOverride(t *testing.T) {
	source := &agent.PromptSpec{Defaults: map[string]any{"lang": "go"}}
	request := &agent.PromptSpec{ArtifactURI: "target"}
	next := rolloutOverride(request, source)
	if next == request || request.Defaults != nil || !maps.Equal(next.Defaults, source.Defaults) {
		t.Fatalf("source=%+v request=%+v next=%+v", source, request, next)
	}
	next.Defaults["lang"] = "rust"
	if source.Defaults["lang"] != "go" {
		t.Fatal("candidate modified the primary defaults")
	}
	for _, explicit := range []*agent.PromptSpec{
		{Inline: "inline"},
		{ArtifactURI: "target", Defaults: map[string]any{}},
		{ArtifactURI: "target", Defaults: map[string]any{"topic": "other"}},
	} {
		got := rolloutOverride(explicit, source)
		if got == explicit || !maps.Equal(got.Defaults, explicit.Defaults) ||
			(got.Defaults == nil) != (explicit.Defaults == nil) {
			t.Fatalf("explicit override %+v became %+v", explicit, got)
		}
	}
}

func TestValidatePromptDefaults(t *testing.T) {
	schema := map[string]any{
		"type": "object", "required": []any{"topic"}, "additionalProperties": false,
		"properties": map[string]any{
			"topic": map[string]any{"type": "string"},
			"lang":  map[string]any{"type": "string", "enum": []any{"go", "rust"}},
			"count": map[string]any{"type": "integer", "minimum": 1, "maximum": 3},
		},
	}
	for _, tc := range []struct {
		name     string
		defaults map[string]any
		invalid  bool
	}{
		{name: "runtime required", defaults: map[string]any{"lang": "go", "count": 2}, invalid: false},
		{name: "closed", defaults: map[string]any{"extra": "go"}, invalid: true},
		{name: "enum", defaults: map[string]any{"lang": "ruby"}, invalid: true},
		{name: "wrong type", defaults: map[string]any{"lang": 1}, invalid: true},
		{name: "low", defaults: map[string]any{"count": 0}, invalid: true},
		{name: "high", defaults: map[string]any{"count": 4}, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validatePromptDefaults(schema, tc.defaults)
			if tc.invalid && !errors.Is(err, agent.ErrInvalid) || !tc.invalid && err != nil {
				t.Fatalf("invalid=%t error=%v", tc.invalid, err)
			}
		})
	}
	if _, err := promptspec.MergeVariables(schema, nil, nil); err == nil {
		t.Fatal("preflight removed the runtime requirement from the shared schema")
	}
	for _, raw := range []map[string]any{nil, {}, {"type": "object"}, {"type": "object", "additionalProperties": false}} {
		defaults := map[string]any{"extra": "ok"}
		_, want := promptspec.MergeVariables(raw, defaults, nil)
		if err := validatePromptDefaults(raw, defaults); (err == nil) != (want == nil) {
			t.Fatalf("schema=%v preflight=%v promptspec=%v", raw, err, want)
		}
	}
}

func TestRolloutDefaultsUnpublishedChild(t *testing.T) {
	s, fake := testService(t)
	const owner = "owner"
	const uri = "artifact://tenant-1/artifacts/prompt/p1/versions/v1"
	ctx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant-1"})
	ctx = access.WithTenantRead(ctx, owner, "tenant-1")
	identity := client.Identity{TenantID: "tenant-1", PropagatedUserID: owner}
	fake.resolvePrompt = func(context.Context, client.Identity, string) (*client.ResolvedPrompt, error) {
		return &client.ResolvedPrompt{VersionURI: uri}, nil
	}
	child, err := s.CreateAgent(ctx, owner, "child", testConfig("child"))
	if err != nil {
		t.Fatal(err)
	}
	config := testConfig("root")
	config.SubAgents = []agent.SubAgentSpec{{Name: "sub", Description: "sub", AgentID: child.ID}}
	root, err := s.CreateAgent(ctx, owner, "root", config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.PublishAgent(ctx, identity, owner, root.ID, root.Revision); err != nil {
		t.Fatal(err)
	}
	override := &agent.PromptSpec{ArtifactURI: uri}
	req := sdk.UpdateAgentRolloutRequest{
		ID:                        root.ID,
		CreateCanaryFromPublished: true,
		SubAgentPromptOverrides:   map[string]*agent.PromptSpec{"sub": override},
	}
	if _, err = s.UpdateAgentRollout(
		ctx,
		identity,
		owner,
		req,
	); !errors.Is(err, agent.ErrConflict) ||
		fake.publishes != 1 {
		t.Fatalf("missing child baseline: err=%v publishes=%d", err, fake.publishes)
	}
	override.Defaults = map[string]any{}
	if _, err = s.UpdateAgentRollout(ctx, identity, owner, req); err != nil {
		t.Fatalf("explicit empty defaults: %v", err)
	}
}
