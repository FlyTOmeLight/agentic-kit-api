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
	store := testStore(t)
	session, cfg := testConversation(t, store, Spec{MaxTurns: 5})
	submit := func() (*Run, bool, error) {
		return submitFixture(t, store, "owner", session.ID, "key", "question", time.Hour, 3, cfg)
	}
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
	replayed, created, err := submit()
	if err != nil || created || replayed.ID != run.ID ||
		replayed.ContextSnapshot.Digest != run.ContextSnapshot.Digest ||
		replayed.ContextSnapshot.PolicyVersion != contextbuilder.PolicyVersionV5 {
		t.Fatalf("replay: %+v, %v", replayed, err)
	}
}

func TestSubAgentSkillBudgetPrecheck(t *testing.T) {
	subs := []SubAgentSnapshot{{Skills: []SkillSnapshot{{Name: "search"}}}}
	if err := precheckSubAgentSkillBudgets(subs); err != nil {
		t.Fatal(err)
	}
	maxTokens := 1
	subs[0].Model = ModelSpec{ContextWindow: 300, MaxTokens: &maxTokens}
	if err := precheckSubAgentSkillBudgets(subs); !errors.Is(err, contextbuilder.ErrBudgetExceeded) {
		t.Fatalf("skill directory over budget: %v", err)
	}
}

func TestChildFreezesContextPolicy(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	parent := createRun(t, store)
	spec := parent.Spec
	spec.SelfDelegate = true
	updateChildTestSpec(t, store, parent, spec)
	child := spawnAtomicChild(
		t,
		store,
		startChildStep(t, store, parent),
		ChildSpawnRequest{Query: "delegate", TTL: time.Minute},
	)
	if got := decodeRunSnapshot(t, store, child.ID).Policy.Version; got != contextbuilder.PolicyVersionV5 {
		t.Fatalf("child policy = %s", got)
	}
}

func TestGoalIterationFreezesContextPolicy(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	failedGoalIteration(t, store)
	next, err := store.QueueGoalIteration(t.Context())
	if err != nil || next == nil {
		t.Fatalf("queue goal iteration: %v", err)
	}
	if got := decodeRunSnapshot(t, store, next.ID).Policy.Version; got != contextbuilder.PolicyVersionV5 {
		t.Fatalf("goal policy = %s", got)
	}
}
