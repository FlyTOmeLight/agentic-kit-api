package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/FlyTOmeLight/prompt-studio/pkg/promptspec"
	serrors "github.com/FlyTOmeLight/server-go/errors"
	"github.com/gin-gonic/gin"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/config"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

const (
	rolloutBase   = "artifact://tenant/artifacts/prompt/p1/versions/"
	rolloutSource = rolloutBase + "source"
	rolloutTarget = rolloutBase + "target"
)

type rolloutFixture struct {
	*sdk.Client
	store *durable.Store
	fake  *fakeArtifact
}

func rolloutTestClient(t *testing.T, barrier *rolloutBarrier) rolloutFixture {
	t.Helper()
	server, fake := newFakeArtifact(t)
	resolver := &countedPromptResolver{
		ArtifactOperations: newArtifactClient(t, server),
		prompts:            map[string]*client.ResolvedPrompt{},
	}
	for version, rule := range map[string]map[string]any{
		"source":  {"type": "string"},
		"target":  {"type": "string"},
		"removed": nil,
		"narrow":  {"type": "string", "enum": []any{"different"}},
		"type":    {"type": "integer"},
	} {
		properties := map[string]any{}
		required := []any{}
		template := version
		if version != "source" {
			properties["topic"] = map[string]any{"type": "string"}
			required = append(required, "topic")
			template += " {{topic}}"
		}
		if rule != nil {
			properties["lang"] = rule
			template += " {{lang}}"
		}
		payload, err := promptspec.CompilePrompt(promptspec.PromptSourcePayload{
			SchemaVersion:  promptspec.PromptSchemaVersion,
			PromptType:     promptspec.TypeText,
			TemplateSyntax: promptspec.TemplateSyntax,
			Body:           promptspec.PromptBody{Template: template},
			VariablesSchema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"properties":           properties,
				"required":             required,
			},
		}, nil, promptspec.CompileOptions{TenantID: "tenant"})
		if err != nil {
			t.Fatal(err)
		}
		uri := rolloutBase + version
		resolver.prompts[uri] = &client.ResolvedPrompt{
			ArtifactID: "p1",
			VersionURI: uri,
			Version:    version,
			Payload:    payload,
		}
	}
	var artifact client.ArtifactOperations = resolver
	if barrier != nil {
		barrier.ArtifactOperations = resolver
		artifact = barrier
	}
	auth := newTestAuthentication(map[string]string{testToken: "owner"})
	auth.TenantRead = func(context.Context, string, string) (bool, error) { return true, nil }
	store := integrationStore(t)
	router := gin.New()
	newRoutes(
		store,
		nil,
		artifact,
		nil,
		nil,
		nil,
		config.CallbackConfig{},
		auth,
		execution.PricingCatalog{},
	).register(router.Group(""))
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	api, err := sdk.NewClient(srv.URL, testToken, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { api.Close() })
	return rolloutFixture{Client: api, store: store, fake: fake}
}

func rolloutConfig(lang string) sdk.AgentConfig {
	return sdk.AgentConfig{
		Model: sdk.ModelSpec{Name: "test", BaseURL: "https://model.test/v1"}, MaxTurns: 4,
		Prompt: &sdk.PromptSpec{ArtifactURI: rolloutSource, Defaults: map[string]any{"lang": lang}},
	}
}

func (f rolloutFixture) publish(t *testing.T, name string, cfg sdk.AgentConfig) *sdk.AgentVersion {
	t.Helper()
	a, err := f.Agents.Create(t.Context(), &sdk.CreateAgentRequest{Name: name, Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	v, err := f.Agents.Publish(t.Context(), &sdk.PublishAgentRequest{ID: a.ID, Revision: a.Revision})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestRolloutDefaultsRenderAndClear(t *testing.T) {
	f := rolloutTestClient(t, nil)
	ctx := t.Context()
	first := f.publish(t, "child", rolloutConfig("first"))
	draft, err := f.Agents.Update(
		ctx,
		&sdk.UpdateAgentRequest{ID: first.AgentID, Name: "child", Revision: 1, Config: rolloutConfig("second")},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Agents.Publish(
		ctx,
		&sdk.PublishAgentRequest{ID: first.AgentID, Revision: draft.Revision},
	); err != nil {
		t.Fatal(err)
	}
	cfg := rolloutConfig("root")
	cfg.SubAgents = []sdk.SubAgentSpec{
		{Name: "pinned", Description: "pinned", AgentID: first.AgentID, Version: first.Number},
		{Name: "floating", Description: "floating", AgentID: first.AgentID},
		{
			Name:        "mounted",
			Description: "mounted",
			AgentID:     first.AgentID,
			Prompt:      rolloutConfig("mount").Prompt,
		},
		{
			Name:        "empty",
			Description: "empty",
			AgentID:     first.AgentID,
			Prompt:      &sdk.PromptSpec{ArtifactURI: rolloutSource},
		},
	}
	root := f.publish(t, "root", cfg)
	req := sdk.UpdateAgentRolloutRequest{
		ID:                        root.AgentID,
		CreateCanaryFromPublished: true,
		CanaryWeight:              100,
		PromptOverride: &sdk.PromptSpec{
			ArtifactURI: rolloutTarget,
		},
		SubAgentPromptOverrides: map[string]*sdk.PromptSpec{},
	}
	inputs := map[string]map[string]any{}
	for _, sub := range cfg.SubAgents {
		req.SubAgentPromptOverrides[sub.Name] = &sdk.PromptSpec{ArtifactURI: rolloutTarget}
		inputs[sub.Name] = map[string]any{"topic": sub.Name}
	}
	inputs["empty"]["lang"] = "runtime"
	res, err := f.Agents.UpdateAgentRollout(ctx, &req)
	if err != nil {
		t.Fatal(err)
	}
	session, err := f.Sessions.Create(ctx, &sdk.CreateSessionRequest{AgentID: root.AgentID})
	if err != nil || res.Agent.CanaryVersion == nil || session.PinnedAgentVersion != *res.Agent.CanaryVersion {
		t.Fatalf("session=%+v err=%v", session, err)
	}
	sent, err := f.Sessions.SendMessage(ctx, &sdk.SendMessageRequest{
		SessionID: session.ID, Query: "hello", IdempotencyKey: "render",
		PromptVariables: map[string]any{"topic": "main"}, SubAgentPromptVariables: inputs,
	})
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.store.Get(ctx, "owner", sent.Run.ID)
	if err != nil || run.Spec.SystemPrompt != "target main root" || len(run.Spec.SubAgents) != 4 {
		t.Fatalf("run=%+v err=%v", run, err)
	}
	for i, want := range []string{"target pinned first", "target floating second", "target mounted mount", "target empty runtime"} {
		if got := run.Spec.SubAgents[i].SystemPrompt; got != want {
			t.Fatalf("child %d: %q want %q", i, got, want)
		}
	}
	req.ExpectedRolloutRevision = res.Agent.RolloutRevision
	req.PromptOverride.Defaults = map[string]any{}
	req.SubAgentPromptOverrides["pinned"].Defaults = map[string]any{}
	req.SubAgentPromptOverrides["floating"].Defaults = map[string]any{"lang": "explicit"}
	cleared, err := f.Agents.UpdateAgentRollout(ctx, &req)
	if err != nil {
		t.Fatal(err)
	}
	version, err := f.Agents.GetVersion(
		ctx,
		&sdk.GetAgentVersionRequest{ID: root.AgentID, Number: *cleared.Agent.CanaryVersion},
	)
	if err != nil {
		t.Fatal(err)
	}
	subs := version.Config.SubAgents
	if len(version.Config.Prompt.Defaults) != 0 || len(subs[0].Prompt.Defaults) != 0 ||
		subs[1].Prompt.Defaults["lang"] != "explicit" ||
		subs[2].Prompt.Defaults["lang"] != "mount" ||
		len(subs[3].Prompt.Defaults) != 0 {
		t.Fatalf("unexpected defaults: %+v", version.Config)
	}
}

func TestRolloutDefaultsRejectIncompatible(t *testing.T) {
	f := rolloutTestClient(t, nil)
	cfg := rolloutConfig("old")
	cfg.SubAgents = []sdk.SubAgentSpec{
		{Name: "sub", Description: "sub", AgentID: "child", Prompt: rolloutConfig("old").Prompt},
	}
	root := f.publish(t, "root", cfg)
	for _, version := range []string{"removed", "narrow", "type", "cached-root", "cached-mount"} {
		t.Run(version, func(t *testing.T) {
			req := sdk.UpdateAgentRolloutRequest{
				ID: root.AgentID, CreateCanaryFromPublished: true,
				PromptOverride: &sdk.PromptSpec{ArtifactURI: rolloutBase + version},
			}
			switch version {
			case "cached-root":
				req.PromptOverride = &sdk.PromptSpec{
					ArtifactURI: rolloutSource,
					Defaults:    map[string]any{"extra": true},
				}
			case "cached-mount":
				req.PromptOverride = &sdk.PromptSpec{ArtifactURI: rolloutTarget}
				req.SubAgentPromptOverrides = map[string]*sdk.PromptSpec{
					"sub": {ArtifactURI: rolloutTarget, Defaults: map[string]any{"lang": 1}},
				}
			}
			_, err := f.Agents.UpdateAgentRollout(t.Context(), &req)
			var apiErr *serrors.Error
			if !errors.As(err, &apiErr) || apiErr.Status != 400 {
				t.Fatalf("wanted HTTP 400, got %v", err)
			}
		})
	}
	a, err := f.Agents.Get(t.Context(), &sdk.GetAgentRequest{ID: root.AgentID})
	if err != nil || a.RolloutRevision != 0 || a.CanaryVersion != nil || a.LatestVersion != root.Number {
		t.Fatalf("agent=%+v err=%v", a, err)
	}
	f.fake.mu.Lock()
	defer f.fake.mu.Unlock()
	if len(f.fake.version) != 1 {
		t.Fatalf("published %d versions", len(f.fake.version))
	}
}

// Pause only the candidate, after the artifact write but before the local CAS.
type rolloutBarrier struct {
	client.ArtifactOperations
	prepared chan *sdk.PromptSpec
	resume   chan struct{}
}

func (b *rolloutBarrier) PublishVersion(
	ctx context.Context,
	identity client.Identity,
	id, key string,
	payload []byte,
) (client.VersionRef, error) {
	ref, err := b.ArtifactOperations.PublishVersion(ctx, identity, id, key, payload)
	if err != nil {
		return ref, err
	}
	var cfg sdk.AgentConfig
	if err := json.Unmarshal(payload, &cfg); err != nil {
		return ref, err
	}
	if cfg.Prompt.ArtifactURI == rolloutTarget {
		b.prepared <- cfg.Prompt
		select {
		case <-ctx.Done():
			return ref, ctx.Err()
		case <-b.resume:
		}
	}
	return ref, nil
}

func TestRolloutDefaultsConcurrentPublish(t *testing.T) {
	b := &rolloutBarrier{prepared: make(chan *sdk.PromptSpec, 1), resume: make(chan struct{})}
	f := rolloutTestClient(t, b)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	initial := f.publish(t, "root", rolloutConfig("old"))
	id := initial.AgentID
	draft, err := f.Agents.Update(
		ctx,
		&sdk.UpdateAgentRequest{ID: id, Name: "root", Revision: 1, Config: rolloutConfig("new")},
	)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.Agents.UpdateAgentRollout(ctx, &sdk.UpdateAgentRolloutRequest{
			ID: id, ExpectedRolloutRevision: draft.RolloutRevision, CreateCanaryFromPublished: true,
			PromptOverride: &sdk.PromptSpec{ArtifactURI: rolloutTarget}, CanaryWeight: 100,
		})
		done <- err
	}()
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case err := <-done:
		t.Fatalf("rollout finished before the barrier: %v", err)
	case prepared := <-b.prepared:
		if prepared.Defaults["lang"] != "old" {
			t.Fatalf("candidate read draft: %+v", prepared)
		}
	}
	published, err := f.Agents.Publish(ctx, &sdk.PublishAgentRequest{ID: id, Revision: draft.Revision})
	if err != nil || published.Number <= initial.Number {
		t.Fatalf("publish=%+v err=%v", published, err)
	}
	close(b.resume)
	var apiErr *serrors.Error
	if err := <-done; !errors.As(err, &apiErr) || apiErr.Status != 409 {
		t.Fatalf("wanted HTTP 409, got %v", err)
	}
	current, err := f.Agents.Get(ctx, &sdk.GetAgentRequest{ID: id})
	if err != nil || current.PublishedVersion != published.Number || current.LatestVersion != published.Number ||
		current.RolloutRevision != draft.RolloutRevision || current.CanaryVersion != nil || current.CanaryWeight != 0 {
		t.Fatalf("lost publish or installed candidate: %+v err=%v", current, err)
	}
	v, err := f.Agents.GetVersion(ctx, &sdk.GetAgentVersionRequest{ID: id, Number: current.PublishedVersion})
	if err != nil || v.Config.Prompt.Defaults["lang"] != "new" || v.Config.Prompt.ArtifactURI != rolloutSource {
		t.Fatalf("mixed baseline: %+v err=%v", v, err)
	}
}
