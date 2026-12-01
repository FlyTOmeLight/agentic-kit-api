package durable

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/workspace"
)

func TestForkSessionHistoryCompactionAndMultiLevel(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	source, cfg := testConversation(t, s, Spec{MaxTurns: 5})
	agentID, version := sessionPublishedFixture(t, s, source.ID)
	prepare := PrepareChatSubmission(cfg, agentID, version, nil)

	runChatTurn := func(sessionID, query, answer string, compactFirstKept int64, compactSummary string) *Run {
		t.Helper()
		key := NewID()
		run, created, err := s.Accept(ctx, execution.SubmitCommand{
			Owner:       "owner",
			SessionID:   sessionID,
			Kind:        execution.SubmitChat,
			RequestKey:  key,
			RequestHash: key,
			Query:       query,
			TTL:         time.Hour,
			MaxAttempts: 3,
		}, prepare)
		if err != nil || !created {
			t.Fatalf("Accept err=%v created=%t", err, created)
		}
		claimed := claim(t, s, "worker")
		if claimed.ID != run.ID {
			t.Fatalf("claimed %s, want %s", claimed.ID, run.ID)
		}
		if compactSummary != "" && compactFirstKept > 0 {
			if err := s.CompactRun(ctx, claimed.Lease(), compactSummary, compactFirstKept); err != nil {
				t.Fatalf("CompactRun err=%v", err)
			}
		}
		if err := s.CommitBoundary(ctx, claimed.Lease(), Boundary{
			Kind:   BoundaryComplete,
			State:  json.RawMessage(`{}`),
			Output: answer,
		}); err != nil {
			t.Fatalf("CommitBoundary err=%v", err)
		}
		return claimed
	}

	// Turn 1: seq 1 (User), seq 2 (Final).
	runChatTurn(source.ID, "turn 1 q", "turn 1 a", 0, "")
	// Turn 2: seq 3 (User), compact at FirstKeptSeq=4 (through=3), then seq 4 (Final).
	runChatTurn(source.ID, "turn 2 q", "turn 2 a", 4, "summary through turn 1")
	// Turn 3: seq 5 (User), compact at FirstKeptSeq=6 (through=5), then seq 6 (Final).
	runChatTurn(source.ID, "turn 3 q", "turn 3 a", 6, "summary through turn 2")

	// Fork B at Turn 2's Final (seq 4): must derive Turn 2's compaction watermark (not Turn 3's!).
	seq4 := int64(4)
	forkB, err := s.ForkSession(ctx, "owner", source.ID, ForkSessionOptions{ThroughSeq: &seq4})
	if err != nil {
		t.Fatalf("ForkSession seq=4 err=%v", err)
	}
	if forkB.ParentSessionID != source.ID || forkB.ForkedThroughSeq == nil || *forkB.ForkedThroughSeq != 4 ||
		forkB.MessageSeq != 4 || forkB.RestoreFromSandboxID != "" ||
		!strings.HasSuffix(forkB.Title, " (1)") {
		t.Fatalf("unexpected forkB = %+v", forkB)
	}
	var forkBRow table.Session
	if err := s.DB().Where("id = ?", forkB.ID).Take(&forkBRow).Error; err != nil {
		t.Fatal(err)
	}
	if forkBRow.CompactedSummary != "summary through turn 1" || forkBRow.CompactedThroughSeq != 3 {
		t.Fatalf("derived compaction = (%q, %d), want (summary through turn 1, 3)",
			forkBRow.CompactedSummary, forkBRow.CompactedThroughSeq)
	}

	// Fork B's copied messages contain seq 1..4; its SessionRuns list is initially empty.
	msgsB, err := s.Messages(ctx, "owner", forkB.ID, 0, 50)
	if err != nil || len(msgsB) != 4 || msgsB[3].Seq != 4 || msgsB[3].Content != "turn 2 a" {
		t.Fatalf("forkB messages = %+v err=%v", msgsB, err)
	}
	runsB, err := s.SessionRuns(ctx, "owner", forkB.ID, "", 50)
	if err != nil || len(runsB) != 0 {
		t.Fatalf("forkB runs = %+v err=%v", runsB, err)
	}

	// Fork at Turn 1's Final (seq 2, before any compaction): watermark must be empty, auto-title increments to (2).
	seq2 := int64(2)
	forkEarly, err := s.ForkSession(ctx, "owner", source.ID, ForkSessionOptions{ThroughSeq: &seq2})
	if err != nil {
		t.Fatalf("ForkSession seq=2 err=%v", err)
	}
	if !strings.HasSuffix(forkEarly.Title, " (2)") {
		t.Fatalf("forkEarly title = %q, want suffix (2)", forkEarly.Title)
	}
	var forkEarlyRow table.Session
	if err := s.DB().Where("id = ?", forkEarly.ID).Take(&forkEarlyRow).Error; err != nil {
		t.Fatal(err)
	}
	if forkEarlyRow.CompactedSummary != "" || forkEarlyRow.CompactedThroughSeq != 0 {
		t.Fatalf("forkEarly compaction = (%q, %d), want empty",
			forkEarlyRow.CompactedSummary, forkEarlyRow.CompactedThroughSeq)
	}

	// Continue conversation on Fork B: context snapshot must include derived summary + Turn 2's boundary Final.
	forkRun := runChatTurn(forkB.ID, "branch B q", "branch B a", 0, "")
	decoded, err := contextbuilder.DecodeSnapshot(contextbuilder.Envelope{
		Format: forkRun.ContextSnapshot.Format, PolicyVersion: forkRun.ContextSnapshot.PolicyVersion,
		Digest: forkRun.ContextSnapshot.Digest, Payload: forkRun.ContextSnapshot.Payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Materials.BaseSummary != "summary through turn 1" {
		t.Fatalf("forkRun BaseSummary = %q", decoded.Materials.BaseSummary)
	}
	if len(decoded.Materials.History) != 1 || decoded.Materials.History[0].Messages[0].Content != "turn 2 a" {
		t.Fatalf("forkRun History = %+v", decoded.Materials.History)
	}

	// Multi-level fork (Fork B -> Fork C) with default ThroughSeq == nil after a failed tip on B.
	failKey := NewID()
	failRun, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", SessionID: forkB.ID, Kind: execution.SubmitChat,
		RequestKey: failKey, RequestHash: failKey, Query: "will fail", TTL: time.Hour, MaxAttempts: 1,
	}, prepare)
	if err != nil {
		t.Fatal(err)
	}
	failClaim := claim(t, s, "worker")
	if failClaim.ID != failRun.ID {
		t.Fatalf("claimed %s, want %s", failClaim.ID, failRun.ID)
	}
	if err := s.CommitBoundary(ctx, failClaim.Lease(), Boundary{
		Kind: BoundaryFail, State: json.RawMessage(`{}`), Detail: "boom",
	}); err != nil {
		t.Fatal(err)
	}

	// Default fork on B (ThroughSeq=nil) must skip the failed tip (seq 7) and pick Turn B's Final (seq 6).
	forkC, err := s.ForkSession(ctx, "owner", forkB.ID, ForkSessionOptions{Title: "Custom Branch C"})
	if err != nil {
		t.Fatalf("multi-level ForkSession err=%v", err)
	}
	if forkC.Title != "Custom Branch C" || forkC.ParentSessionID != forkB.ID ||
		forkC.ForkedThroughSeq == nil || *forkC.ForkedThroughSeq != 6 ||
		forkC.MessageSeq != 6 {
		t.Fatalf("forkC = %+v", forkC)
	}
	forkCRun := runChatTurn(forkC.ID, "branch C q", "branch C a", 0, "")
	decodedC, err := contextbuilder.DecodeSnapshot(contextbuilder.Envelope{
		Format: forkCRun.ContextSnapshot.Format, PolicyVersion: forkCRun.ContextSnapshot.PolicyVersion,
		Digest: forkCRun.ContextSnapshot.Digest, Payload: forkCRun.ContextSnapshot.Payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	if decodedC.Materials.BaseSummary != "summary through turn 1" || len(decodedC.Materials.History) != 2 {
		t.Fatalf(
			"forkC snapshot summary=%q history=%d",
			decodedC.Materials.BaseSummary,
			len(decodedC.Materials.History),
		)
	}

	// Fork empty with throughSeq = 0: JSON must explicitly serialize "forkedThroughSeq":0.
	zero := int64(0)
	forkEmpty, err := s.ForkSession(ctx, "owner", source.ID, ForkSessionOptions{ThroughSeq: &zero})
	if err != nil || forkEmpty.MessageSeq != 0 || forkEmpty.ForkedThroughSeq == nil ||
		*forkEmpty.ForkedThroughSeq != 0 {
		t.Fatalf("forkEmpty = %+v err=%v", forkEmpty, err)
	}
	rawEmpty, err := json.Marshal(forkEmpty)
	if err != nil || !strings.Contains(string(rawEmpty), `"forkedThroughSeq":0`) {
		t.Fatalf("empty fork JSON missing forkedThroughSeq:0: %s err=%v", rawEmpty, err)
	}
}

func TestForkSessionRejectsInterleavedBlockedRunChildAndCrossProject(t *testing.T) {
	s := testStore(t)
	scopedCtx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant-a", ProjectID: "proj-a"})
	cfg := agent.AgentConfig{
		SystemPrompt: "sys",
		Model:        agent.ModelSpec{Name: "m", BaseURL: "https://model.test/v1"},
		MaxTurns:     5,
		SelfDelegate: true,
	}
	agentID := NewID()
	if err := s.DB().Create(&table.Agent{
		ID: agentID, TenantID: "tenant-a", ProjectID: "proj-a", OwnerID: "owner", Name: "agent",
		Draft: cfg, Revision: 1, PublishedRevision: 1, PublishedVersion: 1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	sess, err := s.CreateSession(scopedCtx, "owner", agentID, "origin")
	if err != nil {
		t.Fatal(err)
	}
	prepare := PrepareChatSubmission(cfg, agentID, 1, nil)

	// Cross-project fork must return ErrNotFound.
	otherProjCtx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant-a", ProjectID: "proj-other"})
	if _, err := s.ForkSession(otherProjCtx, "owner", sess.ID, ForkSessionOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project fork err=%v, want ErrNotFound", err)
	}
	noProjCtx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant-a", ProjectID: ""})
	if _, err := s.ForkSession(noProjCtx, "owner", sess.ID, ForkSessionOptions{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty-project fork of project session err=%v, want ErrNotFound", err)
	}

	// R1 gets Blocked after appending seq 1 (User).
	r1, _, err := s.Accept(scopedCtx, execution.SubmitCommand{
		Owner: "owner", SessionID: sess.ID, Kind: execution.SubmitChat,
		RequestKey: "k1", RequestHash: "k1", Query: "q1", TTL: time.Hour, MaxAttempts: 3,
	}, prepare)
	if err != nil {
		t.Fatal(err)
	}
	c1 := claim(t, s, "w1")
	if err := s.CompactRun(t.Context(), c1.Lease(), "summary of r1 user", 2); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoundary(t.Context(), c1.Lease(), Boundary{
		Kind:   BoundaryBlock,
		State:  json.RawMessage(`{"version":3,"inflightModel":{"kind":"model","sequence":1}}`),
		Detail: "unknown usage",
	}); err != nil {
		t.Fatal(err)
	}

	// R2 runs & completes at seq 2 (User), seq 3 (Final) while R1 is Blocked!
	_, _, err = s.Accept(scopedCtx, execution.SubmitCommand{
		Owner: "owner", SessionID: sess.ID, Kind: execution.SubmitChat,
		RequestKey: "k2", RequestHash: "k2", Query: "q2", TTL: time.Hour, MaxAttempts: 3,
	}, prepare)
	if err != nil {
		t.Fatal(err)
	}
	c2 := claim(t, s, "w2")
	if err := s.CommitBoundary(t.Context(), c2.Lease(), Boundary{
		Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "a2",
	}); err != nil {
		t.Fatal(err)
	}

	// Fork at seq 3 while R1 (seq 1) is still Blocked must fail with ErrConflict.
	seq3 := int64(3)
	if _, err := s.ForkSession(
		scopedCtx,
		"owner",
		sess.ID,
		ForkSessionOptions{ThroughSeq: &seq3},
	); !errors.Is(
		err,
		ErrConflict,
	) {
		t.Fatalf("fork with Blocked R1 err=%v, want ErrConflict", err)
	}

	// Unblock R1 and complete it at seq 4 (Final) -> R1 now spans seq 1 and seq 4 (interleaved across seq 3!).
	if err := s.Unblock(scopedCtx, "owner", r1.ID, c1.Epoch, "approved"); err != nil {
		t.Fatal(err)
	}
	c1Resumed := claim(t, s, "w1")
	if c1Resumed.ID != r1.ID {
		t.Fatalf("claimed %s, want %s", c1Resumed.ID, r1.ID)
	}
	if err := s.CommitBoundary(t.Context(), c1Resumed.Lease(), Boundary{
		Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "a1",
	}); err != nil {
		t.Fatal(err)
	}

	// Fork at seq 3 must STILL fail with ErrConflict because R1 has messages at seq 1 (<=3) and seq 4 (>3).
	if _, err := s.ForkSession(
		scopedCtx,
		"owner",
		sess.ID,
		ForkSessionOptions{ThroughSeq: &seq3},
	); !errors.Is(
		err,
		ErrConflict,
	) {
		t.Fatalf("fork splitting interleaved R1 err=%v, want ErrConflict", err)
	}
	// Fork at mid-turn seq 2 (User) -> ErrConflict; out-of-range seq 99 -> ErrNotFound.
	seq2, seq99 := int64(2), int64(99)
	if _, err := s.ForkSession(
		scopedCtx,
		"owner",
		sess.ID,
		ForkSessionOptions{ThroughSeq: &seq2},
	); !errors.Is(
		err,
		ErrConflict,
	) {
		t.Fatalf("mid-turn fork err=%v, want ErrConflict", err)
	}
	if _, err := s.ForkSession(
		scopedCtx,
		"owner",
		sess.ID,
		ForkSessionOptions{ThroughSeq: &seq99},
	); !errors.Is(
		err,
		ErrNotFound,
	) {
		t.Fatalf("out-of-range fork err=%v, want ErrNotFound", err)
	}
	// Fork at seq 4 (after BOTH R1 and R2 completed cleanly) succeeds, and continuing on the fork
	// MUST retain R1's compacted Final ("a1") even though R2's seq 2 came right after CompactedThroughSeq=1!
	seq4 := int64(4)
	forkedInterleaved, err := s.ForkSession(
		scopedCtx,
		"owner",
		sess.ID,
		ForkSessionOptions{ThroughSeq: &seq4},
	)
	if err != nil || forkedInterleaved.MessageSeq != 4 {
		t.Fatalf("fork at seq 4 = %+v err=%v", forkedInterleaved, err)
	}
	nextOnInterleaved, _, err := s.Accept(scopedCtx, execution.SubmitCommand{
		Owner:       "owner",
		SessionID:   forkedInterleaved.ID,
		Kind:        execution.SubmitChat,
		RequestKey:  "k-interleaved-next",
		RequestHash: "k-interleaved-next",
		Query:       "follow up",
		TTL:         time.Hour,
		MaxAttempts: 3,
	}, prepare)
	if err != nil {
		t.Fatal(err)
	}
	decInterleaved, err := contextbuilder.DecodeSnapshot(contextbuilder.Envelope{
		Format:        nextOnInterleaved.ContextSnapshot.Format,
		PolicyVersion: nextOnInterleaved.ContextSnapshot.PolicyVersion,
		Digest:        nextOnInterleaved.ContextSnapshot.Digest,
		Payload:       nextOnInterleaved.ContextSnapshot.Payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	sawA1, sawA2 := false, false
	for _, g := range decInterleaved.Materials.History {
		for _, m := range g.Messages {
			if m.Content == "a1" {
				sawA1 = true
			}
			if m.Content == "a2" {
				sawA2 = true
			}
		}
	}
	if decInterleaved.Materials.BaseSummary != "summary of r1 user" || !sawA1 || !sawA2 {
		t.Fatalf("interleaved fork history dropped compacted Final: summary=%q sawA1=%t sawA2=%t history=%+v",
			decInterleaved.Materials.BaseSummary, sawA1, sawA2, decInterleaved.Materials.History)
	}
	if err := s.Cancel(scopedCtx, "owner", nextOnInterleaved.ID); err != nil {
		t.Fatal(err)
	}

	// Child-run sessions cannot be forked.
	parentRun, _, err := s.Accept(scopedCtx, execution.SubmitCommand{
		Owner: "owner", SessionID: sess.ID, Kind: execution.SubmitChat,
		RequestKey: "k3", RequestHash: "k3", Query: "delegate", TTL: time.Hour, MaxAttempts: 3,
	}, prepare)
	if err != nil {
		t.Fatal(err)
	}
	parentClaim := claim(t, s, "w3")
	if parentClaim.ID != parentRun.ID {
		t.Fatal("wrong claim")
	}
	if _, err := s.BeginStep(t.Context(), parentClaim.Lease(), StepIntent{
		ID: "s1", Input: `{"query":"child"}`, Policy: ReadOnly,
	}); err != nil {
		t.Fatal(err)
	}
	childRun, err := s.SpawnChildAndAwait(t.Context(), parentClaim.Lease(), ChildSpawnRequest{
		StepID: "s1", Query: "child work", TTL: time.Minute,
	}, json.RawMessage(`{}`), "waiting child")
	if err != nil {
		t.Fatal(err)
	}
	childClaim := claim(t, s, "w4")
	if childClaim.ID != childRun.ID {
		t.Fatal("wrong child claim")
	}
	if err := s.CommitBoundary(t.Context(), childClaim.Lease(), Boundary{
		Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "child done",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ForkSession(
		scopedCtx,
		"owner",
		childRun.SessionID,
		ForkSessionOptions{},
	); !errors.Is(
		err,
		ErrConflict,
	) {
		t.Fatalf("child session fork err=%v, want ErrConflict", err)
	}
}

func TestForkSessionWorkspaceCheckpointAndAutoBind(t *testing.T) {
	s := testStore(t)
	ctx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant-ws", ProjectID: "proj-ws"})
	cfg := agent.AgentConfig{
		SystemPrompt: "coder",
		Model:        agent.ModelSpec{Name: "m", BaseURL: "https://model.test/v1"},
		MaxTurns:     5,
		Toolsets:     []string{"filesystem"},
	}
	agentID := NewID()
	if err := s.DB().Create(&table.Agent{
		ID: agentID, TenantID: "tenant-ws", ProjectID: "proj-ws", OwnerID: "owner", Name: "coder",
		Draft: cfg, Revision: 1, PublishedRevision: 1, PublishedVersion: 1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	prepareApp := PrepareApplicationSubmission(cfg, agentID, 1, nil)
	baseScope := &workspace.Scope{
		TenantID: "tenant-ws", ProjectID: "proj-ws", ActorID: "owner", TaskID: "task-ws", RoundID: "r1",
	}
	sandboxFS := func(profile, ws, restore string) *execution.FilesystemBinding {
		return &execution.FilesystemBinding{
			Provider:             "Sandbox",
			URL:                  "https://sandbox.test",
			TokenEnv:             "SANDBOX_TOKEN",
			Workspace:            ws,
			ProfileID:            profile,
			RestoreFromSandboxID: restore,
		}
	}

	// Turn 1: writes /workspace/repo/a.txt and confirms checkpoint sbx-1.
	r1, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", RequestKey: "ws-1", RequestHash: "ws-1", TTL: time.Hour, MaxAttempts: 3,
		Kind: execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope: baseScope, AgentID: agentID, AgentVersion: 1, Query: "write a.txt",
			Filesystem: sandboxFS("coding", "/workspace/repo", ""),
		},
	}, prepareApp)
	if err != nil {
		t.Fatal(err)
	}
	c1 := claim(t, s, "w1")
	if err := s.RecordDecision(t.Context(), c1.Lease(), json.RawMessage(`{}`), Message{
		Role: "assistant", ToolCalls: []ToolCall{{ID: "t1", Name: "write_file"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginStep(
		t.Context(),
		c1.Lease(),
		StepIntent{ID: "t1", Input: "{}", Policy: Unsafe},
	); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishStepWithArtifacts(t.Context(), c1.Lease(), "t1", "ok", []FileArtifact{{
		Path: "/workspace/repo/a.txt", Action: "written", Provider: "Sandbox", SizeBytes: 12,
	}}, json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	env1, err := s.PrepareEnvironment(t.Context(), c1.Lease(), "env-1", "coding", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActivateEnvironment(t.Context(), c1.Lease(), "env-1", "sbx-1", "lease-1", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoundary(t.Context(), c1.Lease(), Boundary{
		Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "wrote a.txt",
	}); err != nil {
		t.Fatal(err)
	}
	// While sbx-1 is still Active (save in flight), ForkSession must fail with ErrConflict.
	if _, err := s.ForkSession(ctx, "owner", r1.SessionID, ForkSessionOptions{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("fork while sandbox Active err=%v, want ErrConflict", err)
	}
	// Confirm sbx-1 Released with SavedCheckpoint.
	if err := s.DB().Model(&table.RunEnvironment{}).Where("id = ?", env1.ID).Updates(map[string]any{
		"status": EnvironmentReleased, "saved_checkpoint": "sha256:aaa:bbb",
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Fork S1 from Turn 1 -> binds RestoreFromSandboxID = "sbx-1".
	fork1, err := s.ForkSession(ctx, "owner", r1.SessionID, ForkSessionOptions{})
	if err != nil {
		t.Fatalf("ForkSession with confirmed checkpoint err=%v", err)
	}
	if fork1.RestoreFromSandboxID != "sbx-1" {
		t.Fatalf("fork1.RestoreFromSandboxID = %q, want sbx-1", fork1.RestoreFromSandboxID)
	}

	// Multi-level fork S2 from S1 must ALSO preserve sbx-1 linkage!
	fork2, err := s.ForkSession(ctx, "owner", fork1.ID, ForkSessionOptions{})
	if err != nil || fork2.RestoreFromSandboxID != "sbx-1" {
		t.Fatalf("fork2 = %+v err=%v, want sbx-1", fork2, err)
	}

	// SubmitApplication targeting non-forked source session via SessionID must fail with ErrConflict.
	if _, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", RequestKey: "bad-nonfork", RequestHash: "bad-nonfork", TTL: time.Hour, MaxAttempts: 3,
		Kind: execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope: baseScope, SessionID: r1.SessionID, AgentID: agentID, AgentVersion: 1, Query: "hi",
			Filesystem: sandboxFS("coding", "/workspace/repo", ""),
		},
	}, prepareApp); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-fork SessionID err=%v, want ErrConflict", err)
	}

	// Profile mismatch on auto-bind must fail with ErrConflict.
	if _, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", RequestKey: "bad-profile", RequestHash: "bad-profile", TTL: time.Hour, MaxAttempts: 3,
		Kind: execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope: baseScope, SessionID: fork2.ID, AgentID: agentID, AgentVersion: 1, Query: "hi",
			Filesystem: sandboxFS("other-profile", "/workspace/repo", ""),
		},
	}, prepareApp); !errors.Is(err, ErrConflict) {
		t.Fatalf("profile mismatch err=%v, want ErrConflict", err)
	}

	// Workspace outside /workspace on auto-bind must fail with ErrConflict.
	if _, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", RequestKey: "bad-ws", RequestHash: "bad-ws", TTL: time.Hour, MaxAttempts: 3,
		Kind: execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope: baseScope, SessionID: fork2.ID, AgentID: agentID, AgentVersion: 1, Query: "hi",
			Filesystem: sandboxFS("coding", "/tmp/outside", ""),
		},
	}, prepareApp); !errors.Is(err, ErrConflict) {
		t.Fatalf("workspace outside /workspace err=%v, want ErrConflict", err)
	}

	// In-process SubmitApplication without access.Scope in ctx MUST still reject cross-tenant SessionID!
	otherTenantScope := &workspace.Scope{
		TenantID: "tenant-evil", ProjectID: "proj-ws", ActorID: "owner", TaskID: "task-ws", RoundID: "r2",
	}
	if _, _, err := s.Accept(context.Background(), execution.SubmitCommand{
		Owner:       "owner",
		RequestKey:  "cross-tenant-inproc",
		RequestHash: "cross-tenant-inproc",
		TTL:         time.Hour,
		MaxAttempts: 3,
		Kind:        execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope: otherTenantScope, SessionID: fork2.ID, AgentID: agentID, AgentVersion: 1, Query: "hi",
			Filesystem: sandboxFS("coding", "/workspace/repo", ""),
		},
	}, prepareApp); !errors.Is(err, ErrNotFound) {
		t.Fatalf("in-process cross-tenant SessionID err=%v, want ErrNotFound", err)
	}
	otherProjectScope := *baseScope
	otherProjectScope.ProjectID = "proj-other"
	if _, _, err := s.Accept(context.Background(), execution.SubmitCommand{
		Owner:       "owner",
		RequestKey:  "cross-project-inproc",
		RequestHash: "cross-project-inproc",
		TTL:         time.Hour,
		MaxAttempts: 3,
		Kind:        execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope: &otherProjectScope, SessionID: fork2.ID, AgentID: agentID, AgentVersion: 1, Query: "hi",
			Filesystem: sandboxFS("coding", "/workspace/repo", ""),
		},
	}, prepareApp); !errors.Is(err, ErrNotFound) {
		t.Fatalf("in-process same-tenant cross-project SessionID err=%v, want ErrNotFound", err)
	}

	// Compatible SubmitApplication on fork2 (omitting RestoreFromSandboxID) auto-binds sbx-1 into frozen spec
	// WITHOUT mutating caller's FilesystemBinding pointer, AND marks /workspace/repo/a.txt accessible!
	callerFS := sandboxFS("coding", "/workspace/repo", "")
	forkRun1, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", RequestKey: "fork2-r1", RequestHash: "fork2-r1", TTL: time.Hour, MaxAttempts: 3,
		Kind: execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope:        baseScope,
			SessionID:    fork2.ID,
			AgentID:      agentID,
			AgentVersion: 1,
			Query:        "inspect a.txt",
			Filesystem:   callerFS,
		},
	}, prepareApp)
	if err != nil {
		t.Fatalf("Accept on fork2 err=%v", err)
	}
	// In-process idempotent replay without access.Scope in ctx MUST reject mismatched project or tenant
	// even when RequestKey and RequestHash match forkRun1 exactly.
	if _, _, err := s.Accept(context.Background(), execution.SubmitCommand{
		Owner: "owner", RequestKey: "fork2-r1", RequestHash: "fork2-r1", TTL: time.Hour, MaxAttempts: 3,
		Kind: execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope:        &otherProjectScope,
			SessionID:    fork2.ID,
			AgentID:      agentID,
			AgentVersion: 1,
			Query:        "inspect a.txt",
			Filesystem:   sandboxFS("coding", "/workspace/repo", ""),
		},
	}, prepareApp); !errors.Is(err, ErrNotFound) {
		t.Fatalf("in-process cross-project replay err=%v, want ErrNotFound", err)
	}
	if _, _, err := s.Accept(context.Background(), execution.SubmitCommand{
		Owner: "owner", RequestKey: "fork2-r1", RequestHash: "fork2-r1", TTL: time.Hour, MaxAttempts: 3,
		Kind: execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope:        otherTenantScope,
			SessionID:    fork2.ID,
			AgentID:      agentID,
			AgentVersion: 1,
			Query:        "inspect a.txt",
			Filesystem:   sandboxFS("coding", "/workspace/repo", ""),
		},
	}, prepareApp); !errors.Is(err, ErrNotFound) {
		t.Fatalf("in-process cross-tenant replay err=%v, want ErrNotFound", err)
	}
	if callerFS.RestoreFromSandboxID != "" {
		t.Fatalf("caller FilesystemBinding was mutated in place: %q", callerFS.RestoreFromSandboxID)
	}
	if forkRun1.Spec.Filesystem == nil || forkRun1.Spec.Filesystem.RestoreFromSandboxID != "sbx-1" {
		t.Fatalf("frozen filesystem = %+v, want RestoreFromSandboxID=sbx-1", forkRun1.Spec.Filesystem)
	}
	decoded, err := contextbuilder.DecodeSnapshot(contextbuilder.Envelope{
		Format: forkRun1.ContextSnapshot.Format, PolicyVersion: forkRun1.ContextSnapshot.PolicyVersion,
		Digest: forkRun1.ContextSnapshot.Digest, Payload: forkRun1.ContextSnapshot.Payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	foundAccessible := false
	for _, f := range decoded.Materials.FileIndex {
		if f.URI == "/workspace/repo/a.txt" && f.Accessible {
			foundAccessible = true
		}
	}
	if !foundAccessible {
		t.Fatalf(
			"expected /workspace/repo/a.txt accessible in multi-level fork file index, got %+v",
			decoded.Materials.FileIndex,
		)
	}

	// Complete forkRun1 while its sandbox sbx-fork-1 is still Active (saving in progress):
	// submitting the next run on fork2 MUST return ErrConflict instead of re-binding stale parent sbx-1!
	fc1 := claim(t, s, "wf1")
	envF1, err := s.PrepareEnvironment(t.Context(), fc1.Lease(), "env-f1", "coding", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActivateEnvironment(
		t.Context(),
		fc1.Lease(),
		"env-f1",
		"sbx-fork-1",
		"lease-f1",
		1,
	); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoundary(t.Context(), fc1.Lease(), Boundary{
		Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "fork1 done",
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner:       "owner",
		RequestKey:  "fork2-r2-while-saving",
		RequestHash: "fork2-r2-while-saving",
		TTL:         time.Hour,
		MaxAttempts: 3,
		Kind:        execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope: baseScope, SessionID: fork2.ID, AgentID: agentID, AgentVersion: 1, Query: "too early",
			Filesystem: sandboxFS("coding", "/workspace/repo", ""),
		},
	}, prepareApp); !errors.Is(err, ErrConflict) {
		t.Fatalf("submit while fork's own sandbox is Active err=%v, want ErrConflict", err)
	}

	// Once sbx-fork-1 is Released with confirmed SavedCheckpoint, a subsequent run omitting
	// RestoreFromSandboxID does NOT re-bind the stale fork checkpoint sbx-1.
	if err := s.DB().Model(&table.RunEnvironment{}).Where("id = ?", envF1.ID).Updates(map[string]any{
		"status": EnvironmentReleased, "saved_checkpoint": "sha256:ccc:ddd",
	}).Error; err != nil {
		t.Fatal(err)
	}
	forkRun2, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", RequestKey: "fork2-r2", RequestHash: "fork2-r2", TTL: time.Hour, MaxAttempts: 3,
		Kind: execution.SubmitApplication,
		ExecutionSpec: execution.ExecutionSpec{
			Scope: baseScope, SessionID: fork2.ID, AgentID: agentID, AgentVersion: 1, Query: "next turn",
			Filesystem: sandboxFS("coding", "/workspace/repo", ""),
		},
	}, prepareApp)
	if err != nil {
		t.Fatal(err)
	}
	if forkRun2.Spec.Filesystem.RestoreFromSandboxID != "" {
		t.Fatalf(
			"forkRun2 should not re-bind stale sbx-1 after own checkpoint, got %q",
			forkRun2.Spec.Filesystem.RestoreFromSandboxID,
		)
	}
}

func TestForkSessionInterleavedCompactedByLaterRunAndDefaultCutoff(t *testing.T) {
	s := testStore(t)
	ctx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant", ProjectID: "proj-1"})
	otherProjCtx := access.WithScope(t.Context(), access.Scope{TenantID: "tenant", ProjectID: "proj-2"})
	agentID := NewID()
	cfg := agent.AgentConfig{
		SystemPrompt: "helper",
		Model:        agent.ModelSpec{Name: "m", BaseURL: "https://model.test/v1"},
		MaxTurns:     3,
	}
	if err := s.DB().Create(&table.Agent{
		ID: agentID, TenantID: "tenant", ProjectID: "proj-1", OwnerID: "owner", Name: "a-interleave-r2",
		Draft: cfg, Revision: 1, PublishedRevision: 1, PublishedVersion: 1,
	}).Error; err != nil {
		t.Fatal(err)
	}
	sess, err := s.CreateSession(ctx, "owner", agentID, "Interleave R2 Compact")
	if err != nil {
		t.Fatal(err)
	}
	prepare := PrepareChatSubmission(cfg, agentID, 1, nil)

	// R0 completes cleanly at seq 1 (User), seq 2 (Final).
	_, _, err = s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", SessionID: sess.ID, Kind: execution.SubmitChat,
		RequestKey: "r0", RequestHash: "r0", Query: "q0", TTL: time.Hour, MaxAttempts: 3,
	}, prepare)
	if err != nil {
		t.Fatal(err)
	}
	c0 := claim(t, s, "w0")
	if err := s.CommitBoundary(t.Context(), c0.Lease(), Boundary{
		Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "a0",
	}); err != nil {
		t.Fatal(err)
	}

	// R1 writes User at seq 3 and Blocks WITHOUT compacting itself.
	r1, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", SessionID: sess.ID, Kind: execution.SubmitChat,
		RequestKey: "r1", RequestHash: "r1", Query: "q1", TTL: time.Hour, MaxAttempts: 3,
	}, prepare)
	if err != nil {
		t.Fatal(err)
	}
	c1 := claim(t, s, "w1")
	if err := s.CommitBoundary(t.Context(), c1.Lease(), Boundary{
		Kind:   BoundaryBlock,
		State:  json.RawMessage(`{"version":3,"inflightModel":{"kind":"model","sequence":1}}`),
		Detail: "waiting approval",
	}); err != nil {
		t.Fatal(err)
	}

	// R2 writes User at seq 4, compacts through seq 4 (first_kept_seq=5), and finishes at seq 5 (Final).
	_, _, err = s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", SessionID: sess.ID, Kind: execution.SubmitChat,
		RequestKey: "r2", RequestHash: "r2", Query: "q2", TTL: time.Hour, MaxAttempts: 3,
	}, prepare)
	if err != nil {
		t.Fatal(err)
	}
	c2 := claim(t, s, "w2")
	if err := s.CompactRun(t.Context(), c2.Lease(), "summary through r2", 5); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitBoundary(t.Context(), c2.Lease(), Boundary{
		Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "a2",
	}); err != nil {
		t.Fatal(err)
	}

	// While R1 is still Blocked at seq 3, default fork MUST land cleanly on R0's Final (seq 2),
	// skipping R2's seq 5 in a single SQL query.
	earlyFork, err := s.ForkSession(ctx, "owner", sess.ID, ForkSessionOptions{})
	if err != nil {
		t.Fatalf("default fork while R1 blocked err=%v", err)
	}
	if earlyFork.ForkedThroughSeq == nil || *earlyFork.ForkedThroughSeq != 2 || earlyFork.MessageSeq != 2 {
		t.Fatalf("earlyFork = %+v, want cutoff 2", earlyFork)
	}

	// Unblock R1 and complete it at seq 6 (Final): R1 crossed watermark=4 (seq 3 <= 4, seq 6 > 4)
	// even though R1 itself never ran CompactRun!
	if err := s.Unblock(ctx, "owner", r1.ID, c1.Epoch, "approved"); err != nil {
		t.Fatal(err)
	}
	c1Resumed := claim(t, s, "w1")
	if c1Resumed.ID != r1.ID {
		t.Fatalf("claimed %s, want %s", c1Resumed.ID, r1.ID)
	}
	if err := s.CommitBoundary(t.Context(), c1Resumed.Lease(), Boundary{
		Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "a1",
	}); err != nil {
		t.Fatal(err)
	}

	// Fork at seq 6 and continue: snapshot MUST keep R2's summary AND BOTH a2 and a1!
	forked, err := s.ForkSession(ctx, "owner", sess.ID, ForkSessionOptions{})
	if err != nil {
		t.Fatalf("fork at seq 6 err=%v", err)
	}
	if forked.ForkedThroughSeq == nil || *forked.ForkedThroughSeq != 6 {
		t.Fatalf("forked = %+v, want cutoff 6", forked)
	}

	// Inject two malformed rows into the forked session after the watermark to verify guardrails:
	// 1. An un-crossed run with only an assistant message (must be dropped).
	// 2. A crossed run whose post-watermark messages have an unmatched tool call (must be dropped by ValidateGroup).
	orphanRunID := NewID()
	badToolRunID := NewID()
	for _, rid := range []string{orphanRunID, badToolRunID} {
		if err := s.DB().Model(&table.Run{}).Create(map[string]any{
			"id": rid, "owner_id": "owner", "tenant_id": "tenant", "project_id": "proj-1",
			"session_id": forked.ID, "request_key": "inj-" + rid, "request_hash": "inj-" + rid,
			"spec": "{}", "context_snapshot": "{}", "status": Completed,
			"deadline": time.Now().Add(time.Hour), "max_attempts": 1,
		}).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DB().Create(&table.Message{
		SessionID: forked.ID, Seq: 7, RunID: orphanRunID, Kind: "Final",
		Message: execution.Message{Role: "assistant", Content: "orphan-should-drop"},
	}).Error; err != nil {
		t.Fatal(err)
	}
	// Make badToolRunID cross watermark (seq 1 is taken, use a synthetic negative/0? No, use seq 4? Already taken.
	// Instead use seq 0 which is <= watermark=4, plus an unmatched tool_call assistant at seq 8).
	if err := s.DB().Create(&table.Message{
		SessionID: forked.ID, Seq: 0, RunID: badToolRunID, Kind: "User",
		Message: execution.Message{Role: "user", Content: "old-user"},
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.DB().Create(&table.Message{
		SessionID: forked.ID, Seq: 8, RunID: badToolRunID, Kind: "Assistant",
		Message: execution.Message{
			Role:      "assistant",
			Content:   "unpaired-tool-should-drop",
			ToolCalls: []execution.ToolCall{{ID: "tc-1", Name: "bash", Arguments: "{}"}},
		},
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := s.DB().Model(&table.Session{}).Where("id = ?", forked.ID).Update("message_seq", 8).Error; err != nil {
		t.Fatal(err)
	}

	// Cross-project chat Accept on forked session (new key) must fail with ErrNotFound.
	if _, _, err := s.Accept(otherProjCtx, execution.SubmitCommand{
		Owner: "owner", SessionID: forked.ID, Kind: execution.SubmitChat,
		RequestKey: "xproj-new", RequestHash: "xproj-new", Query: "hijack", TTL: time.Hour, MaxAttempts: 3,
	}, prepare); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project chat Accept err=%v, want ErrNotFound", err)
	}

	nextRun, _, err := s.Accept(ctx, execution.SubmitCommand{
		Owner: "owner", SessionID: forked.ID, Kind: execution.SubmitChat,
		RequestKey: "r2-next", RequestHash: "r2-next", Query: "follow up", TTL: time.Hour, MaxAttempts: 3,
	}, prepare)
	if err != nil {
		t.Fatal(err)
	}

	// Cross-project idempotent replay of the exact same key+hash on forked session must fail with ErrNotFound.
	if _, _, err := s.Accept(otherProjCtx, execution.SubmitCommand{
		Owner: "owner", SessionID: forked.ID, Kind: execution.SubmitChat,
		RequestKey: "r2-next", RequestHash: "r2-next", Query: "follow up", TTL: time.Hour, MaxAttempts: 3,
	}, prepare); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project chat replay Accept err=%v, want ErrNotFound", err)
	}

	dec, err := contextbuilder.DecodeSnapshot(contextbuilder.Envelope{
		Format:        nextRun.ContextSnapshot.Format,
		PolicyVersion: nextRun.ContextSnapshot.PolicyVersion,
		Digest:        nextRun.ContextSnapshot.Digest,
		Payload:       nextRun.ContextSnapshot.Payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	sawA1, sawA2, sawOrphan, sawBadTool := false, false, false, false
	for _, g := range dec.Materials.History {
		for _, m := range g.Messages {
			switch m.Content {
			case "a1":
				sawA1 = true
			case "a2":
				sawA2 = true
			case "orphan-should-drop":
				sawOrphan = true
			case "unpaired-tool-should-drop":
				sawBadTool = true
			}
		}
	}
	if dec.Materials.BaseSummary != "summary through r2" || !sawA1 || !sawA2 || sawOrphan || sawBadTool {
		t.Fatalf(
			"unexpected history: summary=%q sawA1=%t sawA2=%t sawOrphan=%t sawBadTool=%t history=%+v",
			dec.Materials.BaseSummary, sawA1, sawA2, sawOrphan, sawBadTool, dec.Materials.History,
		)
	}
}
