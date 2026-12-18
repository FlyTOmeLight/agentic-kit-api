package durable

import (
	"errors"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

func TestSubmissionFreezesContextPolicyAndReplayKeepsIt(t *testing.T) {
	t.Parallel()
	store := testStore(t).WithContextPolicyVersion("invalid")
	session, cfg := testConversation(t, store, Spec{MaxTurns: 5})
	submit := func() (*Run, bool, error) {
		return submitFixture(t, store, "owner", session.ID, "key", "question", time.Hour, 3, cfg)
	}
	if _, _, err := submit(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid policy: %v", err)
	}
	store.WithContextPolicyVersion(contextbuilder.PolicyVersionV5)
	run, created, err := submit()
	if err != nil || !created {
		t.Fatalf("submit chat: created=%t, %v", created, err)
	}
	if got := decodeRunSnapshot(t, store, run.ID).Policy.Version; got != contextbuilder.PolicyVersionV5 {
		t.Fatalf("chat policy = %s", got)
	}
	agentID := publishTestAgent(t, store, "owner")
	app, created, err := submitExecutionFixture(t, store, "owner", "app", execution.ExecutionSpec{
		AgentID: agentID, AgentVersion: 1, Query: "question",
		Scope: &Scope{TenantID: "tenant", ActorID: "owner", TaskID: "task", RoundID: "round"},
	}, time.Hour, fixtureVersionConfig(t, agentID, 1))
	if err != nil || !created {
		t.Fatalf("submit application: created=%t, %v", created, err)
	}
	if got := decodeRunSnapshot(t, store, app.ID).Policy.Version; got != contextbuilder.PolicyVersionV5 {
		t.Fatalf("application policy = %s", got)
	}
	store.WithContextPolicyVersion("")
	replayed, created, err := submit()
	if err != nil || created || replayed.ID != run.ID ||
		replayed.ContextSnapshot.Digest != run.ContextSnapshot.Digest ||
		replayed.ContextSnapshot.PolicyVersion != contextbuilder.PolicyVersionV5 {
		t.Fatalf("replay after rollback: %+v, %v", replayed, err)
	}
	if got := createRun(t, store).ContextSnapshot.PolicyVersion; got != contextbuilder.PolicyVersionV4 {
		t.Fatalf("new root after rollback = %s", got)
	}
}

func TestSubAgentSkillPrecheckUsesContextPolicy(t *testing.T) {
	subs := []SubAgentSnapshot{{Skills: []SkillSnapshot{{Name: "search"}}}}
	for _, version := range []string{"", contextbuilder.PolicyVersionV4, contextbuilder.PolicyVersionV5} {
		if err := precheckSubAgentSkillBudgets(subs, version); err != nil {
			t.Fatalf("precheck %q: %v", version, err)
		}
	}
	if err := precheckSubAgentSkillBudgets(subs, "invalid"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("sub-agent precheck ignored invalid policy: %v", err)
	}
	maxTokens := 1
	subs[0].Model = ModelSpec{ContextWindow: 300, MaxTokens: &maxTokens}
	if err := precheckSubAgentSkillBudgets(
		subs,
		contextbuilder.PolicyVersionV5,
	); !errors.Is(
		err,
		contextbuilder.ErrBudgetExceeded,
	) {
		t.Fatalf("skill directory over budget: %v", err)
	}
}

func TestInheritedContextPolicy(t *testing.T) {
	for _, tc := range []struct{ frozen, worker string }{
		{frozen: contextbuilder.PolicyVersionV4, worker: contextbuilder.PolicyVersionV5},
		{frozen: contextbuilder.PolicyVersionV5, worker: contextbuilder.PolicyVersionV4},
	} {
		t.Run("child/"+tc.frozen, func(t *testing.T) {
			t.Parallel()
			store := testStore(t).WithContextPolicyVersion(tc.frozen)
			parent := createRun(t, store)
			spec := parent.Spec
			spec.SelfDelegate = true
			updateChildTestSpec(t, store, parent, spec)
			store.WithContextPolicyVersion(tc.worker)
			child := spawnAtomicChild(
				t,
				store,
				startChildStep(t, store, parent),
				ChildSpawnRequest{Query: "delegate", TTL: time.Minute},
			)
			if got := decodeRunSnapshot(t, store, child.ID).Policy.Version; got != tc.frozen {
				t.Fatalf("child inherited %q, want %q", got, tc.frozen)
			}
		})
		t.Run("goal/"+tc.frozen, func(t *testing.T) {
			t.Parallel()
			store := testStore(t).WithContextPolicyVersion(tc.frozen)
			failedGoalIteration(t, store)
			store.WithContextPolicyVersion(tc.worker)
			next, err := store.QueueGoalIteration(t.Context())
			if err != nil || next == nil {
				t.Fatalf("queue goal iteration: %v", err)
			}
			if got := decodeRunSnapshot(t, store, next.ID).Policy.Version; got != tc.frozen {
				t.Fatalf("goal inherited %q, want %q", got, tc.frozen)
			}
		})
	}
	var store Store
	if got := store.inheritedPolicy(ContextSnapshot{}); got != contextbuilder.PolicyVersionV4 {
		t.Fatalf("legacy fallback: %q", got)
	}
	store.WithContextPolicyVersion(contextbuilder.PolicyVersionV5)
	if got := store.inheritedPolicy(ContextSnapshot{}); got != contextbuilder.PolicyVersionV5 {
		t.Fatalf("legacy configured fallback: %q", got)
	}
}
