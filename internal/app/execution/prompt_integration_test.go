package execution

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	artifactv1 "github.com/FlyTOmeLight/artifact-go/sdk/go/artifactv1"
	artifactservice "github.com/FlyTOmeLight/artifact-go/service"
	"github.com/FlyTOmeLight/artifact-go/tests/fixture"
	"github.com/FlyTOmeLight/prompt-studio/pkg/promptspec"
	"github.com/FlyTOmeLight/server-go/constants"
	"github.com/FlyTOmeLight/server-go/db"
	serrors "github.com/FlyTOmeLight/server-go/errors"
	"gorm.io/gorm"

	agentapp "github.com/FlyTOmeLight/agentic-kit-api/internal/app/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/client"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/durable"
	execpkg "github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/workspace"
	sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func TestArtifactIntegrationPromptFreeze(t *testing.T) {
	t.Run("project", func(t *testing.T) { testArtifactPromptFreeze(t, false) })
	t.Run("tenant", func(t *testing.T) { testArtifactPromptFreeze(t, true) })
}

func testArtifactPromptFreeze(t *testing.T, tenantShared bool) {
	const tenant, project, owner = "prompt-tenant", "prompt-project", "owner"
	const key = "isolated-artifact-prompt-test-key"
	store := tenantTestStore(t)
	scope := access.Scope{TenantID: tenant, ProjectID: project}
	ctx := access.WithScope(t.Context(), scope)
	identity := client.Identity{TenantID: tenant, ProjectID: new(project), PropagatedUserID: owner}
	assetProject := project
	assetProjectID := identity.ProjectID
	readsPerSubmission := 1
	if tenantShared {
		assetProject = ""
		assetProjectID = nil
		readsPerSubmission = 0
	}

	var artifactCalls, resolveCalls atomic.Int32
	database := fixture.Open(t, db.DriverPostgreSQL)
	server := fixture.HTTP(t, database, func(req *http.Request) (artifactservice.RequestIdentity, error) {
		artifactCalls.Add(1)
		user := req.Header.Get("X-Resource-User-ID")
		requestProject := req.Header.Get(constants.HeaderImpersonateProjectID)
		if req.URL.Path == "/v1/resolve" {
			resolveCalls.Add(1)
			if user != "" || requestProject != assetProject {
				t.Errorf("prompt resolve scope: project=%q, resource user=%q", requestProject, user)
			}
		}
		if req.Header.Get("Authorization") != "Bearer "+key ||
			req.Header.Get(constants.HeaderImpersonateTenantID) != tenant ||
			(requestProject != project && requestProject != assetProject) ||
			req.Header.Get(constants.HeaderImpersonateUserID) != owner {
			return artifactservice.RequestIdentity{}, serrors.NewError(403, "Forbidden", "scope mismatch")
		}
		result := artifactservice.RequestIdentity{
			UserID: owner, TenantID: tenant,
			OwnershipState: artifactservice.OwnershipActive, PropagatingService: "agentic-kit-api",
		}
		if requestProject != "" {
			result.ProjectID = &requestProject
		}
		if user != "" {
			result.ResourceUserID = &user
		}
		return result, nil
	})
	raw, err := artifactv1.NewClient(artifactv1.ClientConfig{Endpoint: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	artifact, err := client.NewArtifact(server.URL, key, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = artifact.Close() })
	assetCtx := artifactv1.WithRequestIdentity(ctx, artifactv1.RequestIdentity{
		TenantID: tenant, ProjectID: assetProjectID, PropagatedUserID: owner, BearerToken: key,
	})

	createAsset := func(kind, name string) *artifactv1.ArtifactResponse {
		t.Helper()
		row, err := raw.CreateArtifact(assetCtx, &artifactv1.CreateArtifactRequest{
			RequestKey: name, Name: name, Type: kind, VersionScheme: artifactv1.VersionSchemeInteger,
		})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	publish := func(path artifactv1.ArtifactPath, key string, payload any) *artifactv1.VersionResponse {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		version, err := raw.CreateVersion(assetCtx, &artifactv1.CreateVersionRequest{
			ArtifactPath: path, RequestKey: key, Payload: body, Protected: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	snippet, err := promptspec.CompileSnippet(promptspec.SnippetSourcePayload{
		SchemaVersion: promptspec.SnippetSchemaVersion, Category: "format", Content: "Guide",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	snippetAsset := createAsset("prompt-snippet", "test-snippet")
	snippetVersion := publish(artifactv1.ArtifactPath{ArtifactID: snippetAsset.ID}, "s1", snippet)
	promptAsset := createAsset("prompt", "test-prompt")
	path := artifactv1.ArtifactPath{ArtifactID: promptAsset.ID}
	compile := func(prefix string) promptspec.PromptVersionPayload {
		t.Helper()
		source := promptspec.PromptSourcePayload{
			SchemaVersion:  promptspec.PromptSchemaVersion,
			PromptType:     promptspec.TypeText,
			TemplateSyntax: promptspec.TemplateSyntax,
			Body: promptspec.PromptBody{
				Template: prefix + " {{> rules}} {{topic}} {{language}} {{items}} \\{{literal}} \\\\d C:\\work",
			},
			Snippets: map[string]promptspec.SnippetRef{"rules": {
				ArtifactURI: snippetVersion.VersionURI, ContentDigest: snippet.ContentDigest,
			}},
			VariablesSchema: map[string]any{
				"type": "object", "required": []any{"topic"}, "additionalProperties": false,
				"properties": map[string]any{
					"topic": map[string]any{"type": "string"},
					"language": map[string]any{
						"type":    "string",
						"enum":    []any{"go", "python", "rust"},
						"default": "go",
					},
					"items": map[string]any{
						"type":    "array",
						"items":   map[string]any{"type": "string"},
						"default": []any{"default"},
					},
				},
			},
		}
		payload, err := promptspec.CompilePrompt(
			source,
			map[string]promptspec.SnippetVersionPayload{"rules": snippet},
			promptspec.CompileOptions{
				TenantID:          tenant,
				ProjectID:         assetProject,
				AllowTenantShared: tenantShared,
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		return payload
	}
	v1 := publish(path, "v1", compile("v1"))
	v2 := publish(path, "v2", compile("v2"))
	chatPayload, err := promptspec.CompilePrompt(promptspec.PromptSourcePayload{
		SchemaVersion: promptspec.PromptSchemaVersion, PromptType: promptspec.TypeChat,
		TemplateSyntax:  promptspec.TemplateSyntax,
		VariablesSchema: map[string]any{"type": "object"},
		Body: promptspec.PromptBody{Messages: []promptspec.ChatMessageTemplate{
			{Role: "system", Template: "Chat prompt"},
		}},
	}, nil, promptspec.CompileOptions{TenantID: tenant, ProjectID: assetProject})
	if err != nil {
		t.Fatal(err)
	}
	chatVersion := publish(path, "chat", chatPayload)
	aliasURI := promptAsset.ArtifactURI + "/aliases/production"
	pointAlias := func(version string, expectedRevision int64) int64 {
		t.Helper()
		alias, err := raw.PutAlias(assetCtx, &artifactv1.PutAliasRequest{
			AliasPath: artifactv1.AliasPath{ArtifactPath: path, Name: "production"},
			VersionID: version, ExpectedRevision: &expectedRevision,
		})
		if err != nil {
			t.Fatal(err)
		}
		return alias.Revision
	}
	revision := pointAlias(v1.ID, 0)

	allowed := !tenantShared
	readChecks, tenantReadChecks := 0, 0
	canRead := func(_ context.Context, user string, checked access.Scope) (bool, error) {
		readChecks++
		return allowed && user == owner && checked == scope, nil
	}
	canReadTenant := func(_ context.Context, user, checkedTenant string) (bool, error) {
		tenantReadChecks++
		return (user == owner || user == "other-owner") && checkedTenant == tenant, nil
	}
	agents := agentapp.NewService(store.DB(), artifact, false, canRead, canReadTenant)
	register := func(name string, config agent.AgentConfig) *agent.AgentVersion {
		t.Helper()
		draft, err := agents.CreateAgent(ctx, owner, name, config)
		if err != nil {
			t.Fatal(err)
		}
		version, err := agents.PublishAgent(ctx, identity, owner, draft.ID, draft.Revision)
		if err != nil {
			t.Fatal(err)
		}
		return version
	}
	base := agent.AgentConfig{Model: agent.ModelSpec{Name: "test", BaseURL: "https://model.test/v1"}, MaxTurns: 4}
	childConfig := base
	childConfig.Prompt = &agent.PromptSpec{ArtifactURI: v1.VersionURI}
	child := register("specialist", childConfig)
	rootConfig := base
	rootConfig.Prompt = &agent.PromptSpec{ArtifactURI: aliasURI, Defaults: map[string]any{"language": "python"}}
	rootConfig.SubAgents = []agent.SubAgentSpec{
		{Name: "first", Description: "First specialist", AgentID: child.AgentID},
		{Name: "second", Description: "Second specialist", AgentID: child.AgentID, Prompt: childConfig.Prompt},
	}
	root := register("root", rootConfig)
	for _, invalidURI := range []string{
		chatVersion.VersionURI, "artifact://prompt-tenant/projects/other/artifacts/prompt/p/versions/v1",
		"artifact://other-tenant/artifacts/prompt/p/versions/v1",
	} {
		invalid := base
		invalid.Prompt = &agent.PromptSpec{ArtifactURI: invalidURI}
		if _, err := agents.CreateAgent(ctx, owner, "invalid", invalid); !errors.Is(err, agent.ErrInvalid) {
			t.Fatalf("invalid draft prompt %q: %v", invalidURI, err)
		}
		if _, err := agents.UpdateAgent(
			ctx,
			owner,
			root.AgentID,
			"root",
			1,
			invalid,
		); !errors.Is(
			err,
			agent.ErrInvalid,
		) {
			t.Fatalf("invalid draft update %q: %v", invalidURI, err)
		}
	}
	pending, err := agents.CreateAgent(ctx, owner, "pending", rootConfig)
	if err != nil {
		t.Fatal(err)
	}
	revision = pointAlias(chatVersion.ID, revision)
	if _, err := agents.PublishAgent(
		ctx,
		identity,
		owner,
		pending.ID,
		pending.Revision,
	); !errors.Is(
		err,
		agent.ErrInvalid,
	) {
		t.Fatalf("publish accepted an alias changed to a chat prompt: %v", err)
	}
	revision = pointAlias(v1.ID, revision)
	aliasChildConfig := base
	aliasChildConfig.Prompt = &agent.PromptSpec{ArtifactURI: aliasURI}
	aliasChild := register("alias specialist", aliasChildConfig)
	inlineParent := base
	inlineParent.Prompt = &agent.PromptSpec{Inline: "Parent"}
	inlineParent.SubAgents = []agent.SubAgentSpec{
		{Name: "review", Description: "Review", AgentID: aliasChild.AgentID},
	}
	parentDraft, err := agents.CreateAgent(ctx, owner, "inline parent", inlineParent)
	if err != nil {
		t.Fatal(err)
	}
	revision = pointAlias(chatVersion.ID, revision)
	if _, err := agents.PublishAgent(
		ctx,
		identity,
		owner,
		parentDraft.ID,
		parentDraft.Revision,
	); !errors.Is(
		err,
		agent.ErrInvalid,
	) {
		t.Fatalf("parent publish accepted a child bound to chat: %v", err)
	}
	revision = pointAlias(v1.ID, revision)

	svc := NewService(store, artifact).WithProjectReadCheck(canRead).WithTenantReadCheck(canReadTenant)
	if _, _, _, err := svc.resolvePrompt(
		ctx,
		identity,
		owner,
		inlineParent.Prompt,
		map[string]any{"topic": "ignored"},
		nil,
	); !errors.Is(
		err,
		agent.ErrInvalid,
	) {
		t.Fatalf("inline prompt accepted variables: %v", err)
	}
	session, err := store.CreateSession(ctx, owner, root.AgentID, "")
	if err != nil {
		t.Fatal(err)
	}
	subVars := map[string]map[string]any{
		"first":  {"topic": "first"},
		"second": {"topic": "second", "language": "rust"},
	}
	chat := func(key string, vars map[string]any, overrides map[string]map[string]any) (*execpkg.Run, bool, error) {
		return svc.SubmitChat(ctx, identity, owner, session.ID, key, "hello", nil, vars, overrides,
			time.Minute, 5, memory.SelectionOff, memory.RecallFilter{})
	}
	before := resolveCalls.Load()
	for _, invalid := range []map[string]any{
		nil, {"topic": "topic", "invalid": true}, {"topic": "topic", "language": "fortran"},
	} {
		if _, _, err := chat("same-key", invalid, subVars); !errors.Is(err, agent.ErrInvalid) {
			t.Fatalf("bad variables %#v: %v", invalid, err)
		}
	}
	if _, _, err := chat("same-key", map[string]any{"topic": "topic"},
		map[string]map[string]any{child.AgentID: nil}); !errors.Is(err, agent.ErrInvalid) {
		t.Fatalf("unknown child name: %v", err)
	}
	if resolveCalls.Load() != before+3 {
		t.Fatalf("invalid submissions resolved %d prompts; want 3 primary aliases", resolveCalls.Load()-before)
	}
	vars := map[string]any{"topic": "{{other}}", "language": "rust", "items": []string{"one", "two"}}
	mark := readChecks
	tenantMark := tenantReadChecks
	first, created, err := chat("same-key", vars, subVars)
	if err != nil || !created {
		t.Fatalf("first submission: created=%t err=%v", created, err)
	}
	if readChecks != mark+readsPerSubmission || tenantReadChecks != tenantMark+1-readsPerSubmission ||
		resolveCalls.Load() != before+5 {
		t.Fatalf(
			"first accepted submission did not share authorization and cached child versions: project checks=%d tenant checks=%d resolves=%d",
			readChecks-mark,
			tenantReadChecks-tenantMark,
			resolveCalls.Load()-before,
		)
	}

	wantText := "v1 Guide {{other}} rust one\ntwo {{literal}} \\\\d C:\\work"
	digest, err := promptspec.VariablesDigest(vars)
	if err != nil {
		t.Fatal(err)
	}
	want := &execpkg.PromptManifest{
		ArtifactID: promptAsset.ID, VersionURI: v1.VersionURI, Version: v1.Version,
		SnippetURIs: []string{snippetVersion.VersionURI}, VariablesDigest: digest,
	}
	persisted, err := store.Get(ctx, owner, first.ID)
	if err != nil || persisted.Spec.SystemPrompt != wantText ||
		!reflect.DeepEqual(persisted.Spec.PromptManifest, want) ||
		persisted.RoutingBucket != "primary" {
		t.Fatalf("persisted run: %+v, err=%v want text=%q manifest=%+v", persisted, err, wantText, want)
	}
	snapshot, err := contextbuilder.DecodeSnapshot(contextbuilder.Envelope(persisted.ContextSnapshot))
	if err != nil || snapshot.Materials.SystemInstruction != wantText {
		t.Fatalf("frozen context instruction: %q, err=%v", snapshot.Materials.SystemInstruction, err)
	}
	subs := persisted.Spec.SubAgents
	if len(subs) != 2 || subs[0].AgentID != subs[1].AgentID ||
		subs[0].SystemPrompt != "v1 Guide first go default {{literal}} \\\\d C:\\work" ||
		subs[1].SystemPrompt != "v1 Guide second rust default {{literal}} \\\\d C:\\work" ||
		subs[0].PromptManifest.VersionURI != v1.VersionURI || subs[1].PromptManifest.VersionURI != v1.VersionURI ||
		subs[0].PromptManifest.VariablesDigest == subs[1].PromptManifest.VariablesDigest {
		t.Fatalf("sub-agent snapshots: %+v", subs)
	}

	claimed, err := store.Claim(t.Context(), "before-switch", time.Minute)
	if err != nil || claimed.ID != first.ID {
		t.Fatalf("claim before switch: %+v, %v", claimed, err)
	}
	rolloutAgent := register("rollout", rootConfig)
	rollout, err := agents.UpdateAgentRollout(ctx, identity, owner, sdk.UpdateAgentRolloutRequest{
		ID: rolloutAgent.AgentID, CreateCanaryFromPublished: true, CanaryWeight: 10,
		SubAgentPromptOverrides: map[string]*agent.PromptSpec{"first": {ArtifactURI: aliasURI}},
	})
	if err != nil || rollout.Agent.PublishedVersion == 1 || rollout.Agent.CanaryVersion == nil ||
		rollout.Agent.LatestVersion != 3 ||
		rollout.Agent.Draft.Prompt.ArtifactURI != aliasURI {
		t.Fatalf("rollout: %+v %v", rollout, err)
	}
	if _, err := agents.UpdateAgent(ctx, owner, rolloutAgent.AgentID, "new draft", 1, rootConfig); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		published, err := agents.PublishAgent(ctx, identity, owner, rolloutAgent.AgentID, 2)
		if err != nil || published.Number != 4 || published.Config.Prompt.ArtifactURI != v1.VersionURI {
			t.Fatalf("floating primary after publish: %+v %v", published, err)
		}
	}
	// Reproduce a pre-fix candidate pointing to the original floating V1
	// after publication of a new primary. Both versions must be frozen.
	type frozenRef struct {
		id       string
		number   int64
		maxTurns int
	}
	var frozenVersions []frozenRef
	for _, promote := range []bool{false, true} {
		legacy := register("legacy", rootConfig)
		id := legacy.AgentID
		if _, err := agents.UpdateAgentRollout(ctx, identity, owner, sdk.UpdateAgentRolloutRequest{
			ID: id, CanaryVersion: new(int64(1)), CanaryWeight: 0,
		}); !errors.Is(err, agent.ErrInvalid) {
			t.Fatalf("primary as zero-weight candidate: %v", err)
		}
		newPrimary := rootConfig
		newPrimary.MaxTurns++
		if _, err := agents.UpdateAgent(ctx, owner, id, "next", 1, newPrimary); err != nil {
			t.Fatal(err)
		}
		if _, err := agents.PublishAgent(ctx, identity, owner, id, 2); err != nil {
			t.Fatal(err)
		}
		if err := store.DB().
			Model(&table.Agent{}).
			Where("id = ?", id).
			Update("canary_version", 1).
			Error; err != nil {
			t.Fatal(err)
		}
		req := sdk.UpdateAgentRolloutRequest{ID: id, PromoteCanary: promote}
		if !promote {
			req.CanaryWeight = 100
		}
		res, err := agents.UpdateAgentRollout(ctx, identity, owner, req)
		if err != nil || res.Agent.PublishedVersion <= 2 || (res.Agent.CanaryVersion == nil) != promote {
			t.Fatalf("promote=%t: %+v %v", promote, res, err)
		}
		if promote {
			frozenVersions = append(
				frozenVersions,
				frozenRef{id: id, number: res.Agent.PublishedVersion, maxTurns: rootConfig.MaxTurns},
			)
		} else {
			frozenVersions = append(frozenVersions,
				frozenRef{id: id, number: res.Agent.PublishedVersion, maxTurns: newPrimary.MaxTurns},
				frozenRef{id: id, number: *res.Agent.CanaryVersion, maxTurns: rootConfig.MaxTurns})
		}
	}
	pointAlias(v2.ID, revision)
	for _, v := range frozenVersions {
		frozen, err := agents.AgentVersion(ctx, identity, owner, v.id, v.number)
		if err != nil || frozen.Config.Prompt.ArtifactURI != v1.VersionURI ||
			frozen.Config.MaxTurns != v.maxTurns {
			t.Fatalf("legacy candidate after alias move: %+v %v", frozen, err)
		}
	}
	for _, n := range []int64{rollout.Agent.PublishedVersion, *rollout.Agent.CanaryVersion} {
		frozen, err := agents.AgentVersion(ctx, identity, owner, rolloutAgent.AgentID, n)
		if err != nil || frozen.Config.Prompt.ArtifactURI != v1.VersionURI {
			t.Fatalf("floating version %d: %+v %v", n, frozen, err)
		}
		if n == *rollout.Agent.CanaryVersion && frozen.Config.SubAgents[0].Prompt.ArtifactURI != v1.VersionURI {
			t.Fatal("floating child prompt")
		}
	}
	prior := artifactCalls.Load()
	if replay, created, err := chat("same-key", vars, subVars); err != nil || created || replay.ID != first.ID {
		t.Fatalf("same input did not replay: run=%+v created=%t err=%v", replay, created, err)
	}
	if _, _, err := chat(
		"same-key",
		map[string]any{"topic": "changed"},
		subVars,
	); !errors.Is(
		err,
		durable.ErrConflict,
	) {
		t.Fatalf("changed primary variables: %v", err)
	}
	if _, _, err := chat(
		"same-key",
		vars,
		map[string]map[string]any{"first": {"topic": "changed"}},
	); !errors.Is(
		err,
		durable.ErrConflict,
	) {
		t.Fatalf("changed child variables: %v", err)
	}
	if artifactCalls.Load() != prior {
		t.Fatal("replay or conflict called artifact-go")
	}

	spec := execpkg.ExecutionSpec{
		AgentID:                 root.AgentID,
		AgentVersion:            root.Number,
		Query:                   "app",
		PromptVariables:         map[string]any{"topic": "next"},
		SubAgentPromptVariables: subVars,
		Scope: &workspace.Scope{
			TenantID:  tenant,
			ProjectID: project,
			ActorID:   owner,
			TaskID:    "task",
			RoundID:   "round",
		},
	}
	next, created, err := svc.SubmitApplication(ctx, identity, owner, "app-key", spec,
		time.Minute, memory.SelectionOff, memory.RecallFilter{})
	if err != nil || !created || next.Spec.PromptManifest.VersionURI != v2.VersionURI ||
		next.Spec.SystemPrompt != "v2 Guide next python default {{literal}} \\\\d C:\\work" ||
		next.Spec.SubAgents[0].PromptManifest.VersionURI != v1.VersionURI {
		t.Fatalf("explicit application submission after switch: %+v %t %v", next, created, err)
	}
	spec.PromptVariables["topic"] = "different"
	if _, _, err := svc.SubmitApplication(ctx, identity, owner, "app-key", spec,
		time.Minute, memory.SelectionOff, memory.RecallFilter{}); !errors.Is(err, durable.ErrConflict) {
		t.Fatalf("changed application variables: %v", err)
	}
	spec.PromptVariables["topic"] = "next"
	spec.SubAgentPromptVariables = map[string]map[string]any{"first": {"topic": "different"}}
	if _, _, err := svc.SubmitApplication(ctx, identity, owner, "app-key", spec,
		time.Minute, memory.SelectionOff, memory.RecallFilter{}); !errors.Is(err, durable.ErrConflict) {
		t.Fatalf("changed application child variables: %v", err)
	}
	if err = store.Cancel(ctx, owner, next.ID); err != nil {
		t.Fatal(err)
	}

	if err = store.DB().Model(&table.Run{}).Where("id = ?", first.ID).
		Update("lease_until", gorm.Expr("clock_timestamp() - interval '1 second'")).Error; err != nil {
		t.Fatal(err)
	}
	prior = artifactCalls.Load()
	reclaimed, err := store.Claim(t.Context(), "after-switch", time.Minute)
	if err != nil || reclaimed.ID != first.ID || reclaimed.Epoch != claimed.Epoch+1 ||
		reclaimed.Spec.SystemPrompt != wantText || !reflect.DeepEqual(reclaimed.Spec.PromptManifest, want) ||
		!reflect.DeepEqual(
			reclaimed.Spec.SubAgents,
			persisted.Spec.SubAgents,
		) || artifactCalls.Load() != prior {
		t.Fatalf("reclaim changed frozen prompt: %+v, %v", reclaimed, err)
	}
	if err = store.Cancel(ctx, owner, first.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err = chat("second-round", nil, subVars); !errors.Is(err, agent.ErrInvalid) {
		t.Fatalf("second chat turn reused first turn variables: %v", err)
	}

	before = resolveCalls.Load()
	cachedVars := map[string]any{"topic": "first"}
	otherTenant := access.Scope{TenantID: "other-tenant", ProjectID: project}
	foreign := client.Identity{
		TenantID:         otherTenant.TenantID,
		ProjectID:        &otherTenant.ProjectID,
		PropagatedUserID: owner,
	}
	foreignCtx := access.WithScope(t.Context(), otherTenant)
	if _, _, _, err := svc.resolvePrompt(
		foreignCtx,
		foreign,
		owner,
		childConfig.Prompt,
		cachedVars,
		nil,
	); !errors.Is(
		err,
		agent.ErrInvalid,
	) {
		t.Fatalf("foreign tenant read cached prompt: %v", err)
	}
	if _, _, _, err := svc.resolvePrompt(
		foreignCtx,
		identity,
		owner,
		childConfig.Prompt,
		cachedVars,
		nil,
	); !errors.Is(
		err,
		memory.ErrForbidden,
	) {
		t.Fatalf("unverified caller identity read cached prompt: %v", err)
	}
	otherProject := access.Scope{TenantID: tenant, ProjectID: "other-project"}
	peer := client.Identity{TenantID: tenant, ProjectID: &otherProject.ProjectID, PropagatedUserID: "other-owner"}
	peerCtx := access.WithScope(t.Context(), otherProject)
	allowed = false
	mark = readChecks
	tenantMark = tenantReadChecks
	_, text, manifest, err := svc.resolvePrompt(
		peerCtx,
		peer,
		peer.PropagatedUserID,
		childConfig.Prompt,
		cachedVars,
		nil,
	)
	if tenantShared {
		if err != nil || text != persisted.Spec.SubAgents[0].SystemPrompt ||
			manifest == nil || manifest.VersionURI != v1.VersionURI || readChecks != mark || tenantReadChecks != tenantMark+1 {
			t.Fatalf(
				"same-tenant project did not read cached shared version: %q, %+v, %v",
				text,
				manifest,
				err,
			)
		}
		if readChecks != 0 {
			t.Fatalf("tenant prompt required %d project read checks", readChecks)
		}
	} else {
		if !errors.Is(err, agent.ErrInvalid) {
			t.Fatalf("foreign project read cached project prompt: %v", err)
		}
		if _, _, _, err := svc.resolvePrompt(
			ctx,
			identity,
			owner,
			childConfig.Prompt,
			cachedVars,
			nil,
		); !errors.Is(
			err,
			memory.ErrForbidden,
		) {
			t.Fatalf("revoked project reader reused cached prompt: %v", err)
		}
	}
	if resolveCalls.Load() != before {
		t.Fatalf("expected no additional resolve calls, got %d", resolveCalls.Load()-before)
	}

	if tenantShared {
		t.Run("tenant prompt cannot authorize project skills", func(t *testing.T) {
			skill := agent.SkillRef{
				Name:        "review",
				Shared:      true,
				ArtifactURI: "artifact://prompt-tenant/projects/prompt-project/artifacts/agent-skill/review/versions/v1",
			}
			artifact := &skillResolveCounter{ArtifactOperations: artifact}
			submissions := NewService(
				store,
				artifact,
			).WithProjectReadCheck(canRead).
				WithTenantReadCheck(canReadTenant)
			skilledConfig := base
			skilledConfig.Prompt = &agent.PromptSpec{
				ArtifactURI: v2.VersionURI,
				Defaults:    map[string]any{"topic": "review"},
			}
			skilledConfig.Skills = []agent.SkillRef{skill}
			skilled := register("project skill", skilledConfig)
			parentConfig := base
			parentConfig.Prompt = &agent.PromptSpec{Inline: "Parent"}
			parentConfig.SubAgents = []agent.SubAgentSpec{
				{
					Name:        "review",
					Description: "Review",
					AgentID:     skilled.AgentID,
					Version:     skilled.Number,
				},
			}
			parent := register("project skill specialist", parentConfig)
			startChecks := readChecks
			for _, cfg := range []struct {
				name    string
				version *agent.AgentVersion
			}{
				{name: "parent skill", version: skilled},
				{name: "specialist skill", version: parent},
			} {
				t.Run(cfg.name, func(t *testing.T) {
					session, err := store.CreateSession(ctx, owner, cfg.version.AgentID, "")
					if err != nil {
						t.Fatal(err)
					}
					tenantBefore := tenantReadChecks
					chatKey := durable.NewID()
					run, created, err := submissions.SubmitChat(
						ctx,
						identity,
						owner,
						session.ID,
						chatKey,
						"review",
						nil,
						nil,
						nil,
						time.Minute,
						5,
						memory.SelectionOff,
						memory.RecallFilter{},
					)
					if !errors.Is(err, memory.ErrForbidden) || run != nil || created {
						t.Fatalf(
							"chat with denied project Skill: run=%v created=%t err=%v",
							run,
							created,
							err,
						)
					}
					appKey := durable.NewID()
					run, created, err = submissions.SubmitApplication(
						ctx,
						identity,
						owner,
						appKey,
						execpkg.ExecutionSpec{
							AgentID:      cfg.version.AgentID,
							AgentVersion: cfg.version.Number,
							Query:        "review",
							Scope: &workspace.Scope{
								TenantID:  tenant,
								ProjectID: project,
								ActorID:   owner,
								TaskID:    appKey,
								RoundID:   "round",
							},
						},
						time.Minute,
						memory.SelectionOff,
						memory.RecallFilter{},
					)
					if !errors.Is(err, memory.ErrForbidden) || run != nil || created {
						t.Fatalf(
							"application with denied project Skill: run=%v created=%t err=%v",
							run,
							created,
							err,
						)
					}
					if tenantReadChecks != tenantBefore+2 {
						t.Fatalf(
							"expected one tenant grant per submission, got %d checks",
							tenantReadChecks-tenantBefore,
						)
					}
					var count int64
					if err := store.DB().
						Model(&table.Run{}).
						Where("request_key IN ?", []string{chatKey, appKey}).
						Count(&count).
						Error; err != nil ||
						count != 0 {
						t.Fatalf("denied submissions persisted %d runs: %v", count, err)
					}
				})
			}
			if artifact.skillCalls.Load() != 0 || readChecks != startChecks+4 {
				t.Fatalf(
					"expected four project checks and zero Skill resolves, got %d checks and %d resolves",
					readChecks-startChecks,
					artifact.skillCalls.Load(),
				)
			}
		})
	}
}

type skillResolveCounter struct {
	client.ArtifactOperations
	skillCalls atomic.Int32
}

func TestTenantPromptRequiresGrantBeforeCachedAlias(t *testing.T) {
	const owner = "owner"
	const uri = "artifact://tenant/artifacts/prompt/p1/aliases/production"
	scope := access.Scope{TenantID: "tenant", ProjectID: "project"}
	ctx := access.WithProjectRead(access.WithScope(t.Context(), scope), owner, scope)
	identity := client.Identity{TenantID: scope.TenantID, ProjectID: &scope.ProjectID, PropagatedUserID: owner}
	aliases := map[string]*client.ResolvedPrompt{uri: {}}
	svc := &Service{}

	_, _, _, err := svc.resolvePrompt(ctx, identity, owner, &agent.PromptSpec{ArtifactURI: uri}, nil, aliases)
	if !errors.Is(err, memory.ErrForbidden) {
		t.Fatalf("cached tenant alias without a tenant grant or checker = %v, want forbidden", err)
	}
}

func (a *skillResolveCounter) ResolveSkill(
	ctx context.Context, identity client.Identity, uri string, shared bool,
) (client.ResolvedSkill, error) {
	a.skillCalls.Add(1)
	return a.ArtifactOperations.ResolveSkill(ctx, identity, uri, shared)
}

func TestResolvePromptMissingAliasMapsToInvalid(t *testing.T) {
	const tenant, project, owner = "prompt-tenant", "prompt-project", "owner"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":"AliasNotFound","message":"alias does not exist"}`))
	}))
	defer srv.Close()

	artifact, err := client.NewArtifact(srv.URL, "test-key", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = artifact.Close() }()

	scope := access.Scope{TenantID: tenant, ProjectID: project}
	ctx := access.WithScope(t.Context(), scope)
	ctx = access.WithProjectRead(ctx, owner, scope)
	identity := client.Identity{TenantID: tenant, ProjectID: new(project), PropagatedUserID: owner}
	svc := &Service{artifact: artifact}
	prompt := &agent.PromptSpec{
		ArtifactURI: "artifact://" + tenant + "/projects/" + project + "/artifacts/prompt/p1/aliases/production",
	}

	_, _, _, err = svc.resolvePrompt(ctx, identity, owner, prompt, nil, map[string]*client.ResolvedPrompt{})
	if !errors.Is(err, agent.ErrInvalid) {
		t.Fatalf("missing alias err = %v, want agent.ErrInvalid", err)
	}
}
