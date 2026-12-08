package durable

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
)

func TestSessionHistoryInterleavedRunsAndStepVisibility(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	ctx := t.Context()
	created := createRun(t, store)
	lease := claim(t, store, "worker").Lease()
	db := store.DB()
	var current table.Run
	if err := db.Where("id = ?", created.ID).Take(&current).Error; err != nil {
		t.Fatal(err)
	}
	// A restored Run sees the earlier prefix, including interleaved completed
	// Runs, while its own initial message still bounds the visible sequence.
	const currentStart = int64(1<<33 + 12)
	if err := db.Model(&table.Message{}).
		Where("run_id = ?", current.ID).
		Update("seq", currentStart).
		Error; err != nil {
		t.Fatal(err)
	}
	for _, prior := range []table.Run{
		{ID: "first", OwnerID: current.OwnerID, TenantID: current.TenantID, ProjectID: current.ProjectID},
		{ID: "second", OwnerID: current.OwnerID, TenantID: current.TenantID, ProjectID: current.ProjectID},
		{ID: "foreign-owner", OwnerID: "other", TenantID: current.TenantID, ProjectID: current.ProjectID},
		{ID: "foreign-project", OwnerID: current.OwnerID, TenantID: current.TenantID, ProjectID: "other"},
		{ID: "foreign-tenant", OwnerID: current.OwnerID, TenantID: "other", ProjectID: current.ProjectID},
	} {
		prior.SessionID = current.SessionID
		prior.RequestKey = prior.ID
		prior.Status = Completed
		prior.Deadline = time.Now()
		prior.MaxAttempts = 1
		if err := db.Create(&prior).Error; err != nil {
			t.Fatal(err)
		}
	}
	msg := func(seq int64, runID, kind string, message Message) table.Message {
		return table.Message{SessionID: current.SessionID, Seq: seq, RunID: runID, Kind: kind, Message: message}
	}
	call := func(id, name string) ToolCall {
		return ToolCall{ID: id, Name: name, Arguments: "private arguments"}
	}
	tool := func(id string) Message {
		return Message{
			Role: "tool", ToolCallID: id, Content: "projected result",
			Artifacts: []FileArtifact{{Path: "/workspace/report"}},
		}
	}
	rows := []table.Message{
		msg(1, "first", "User", Message{Role: "user", Content: "question", Attachments: []Attachment{
			{
				Name:      "report.pdf",
				Kind:      AttachmentDocument,
				MediaType: "application/pdf",
				URI:       "https://private.test/token",
			},
		}}),
		msg(
			2,
			"first",
			"Assistant",
			Message{
				Role:      "assistant",
				Content:   " \n",
				ToolCalls: []ToolCall{call("a", "read"), call("b:1", "review")},
			},
		),
		msg(3, "first", "Tool", tool("a")),
		msg(
			4,
			"second",
			"Assistant",
			Message{Role: "assistant", Content: "need details", ToolCalls: []ToolCall{call("a", "ask")}},
		),
		msg(5, "second", "ClarificationAnswer", tool("a")),
		msg(6, "first", "ReviewResult", tool("b:1")),
		msg(7, "foreign-owner", "Tool", tool("private")),
		msg(currentStart+1, "second", "Tool", tool("future")),
		msg(10, "foreign-tenant", "Tool", tool("private")),
		msg(11, "foreign-project", "Tool", tool("private")),
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for _, step := range []table.Step{
		{RunID: "first", StepID: "a", Result: "authoritative first"},
		{RunID: "first", StepID: "b:1", Result: "authoritative review"},
		{RunID: "second", StepID: "a", Result: "authoritative clarification"},
		{RunID: "second", StepID: "future", Result: "after visible prefix"},
		{RunID: "foreign-owner", StepID: "private", Result: "different owner"},
		{RunID: "first", StepID: "no-message", Result: "finished without a projected result"},
		{RunID: current.ID, StepID: "own", Result: "local"},
		{RunID: current.ID, StepID: "first:a", Result: "exact legacy colon ID"},
	} {
		step.Policy, step.Status = Idempotent, "Completed"
		if err := db.Create(&step).Error; err != nil {
			t.Fatal(err)
		}
	}

	if page, err := store.ListSessionHistory(ctx, lease, -1, 2); page != nil || !errors.Is(err, ErrInvalid) {
		t.Fatalf("negative cursor: %v, %v", page, err)
	}
	for _, initialCursor := range []int64{0, 1 << 62} {
		var items []SessionHistoryItem
		for cursor := initialCursor; ; {
			page, err := store.ListSessionHistory(ctx, lease, cursor, 2)
			if err != nil {
				t.Fatal(err)
			}
			items = append(items, page.Items...)
			if !page.HasMore {
				if page.NextBeforeSeq != 0 || len(page.Items) != 1 {
					t.Fatalf("final page %+v", page)
				}
				break
			}
			if len(page.Items) != 2 || page.NextBeforeSeq != page.Items[1].Seq ||
				cursor > 0 && page.NextBeforeSeq >= cursor {
				t.Fatalf("nonadvancing cursor %d: %+v", cursor, page)
			}
			cursor = page.NextBeforeSeq
		}
		var seqs []int64
		for _, item := range items {
			seqs = append(seqs, item.Seq)
		}
		if !slices.Equal(seqs, []int64{6, 5, 4, 3, 1}) {
			t.Fatalf("history seqs %v", seqs)
		}
		if items[0].ToolName != "review" || items[0].RunID != "first" || items[0].StepID != "b:1" ||
			items[1].ToolName != "ask" || items[1].RunID != "second" || items[1].StepID != "a" ||
			items[2].Content != "need details" || items[3].ToolName != "read" ||
			items[3].RunID != "first" || items[3].StepID != "a" ||
			!slices.Equal(items[0].Artifacts, []string{"/workspace/report"}) ||
			len(items[4].Attachments) != 1 || items[4].Attachments[0].Name != "report.pdf" ||
			items[4].Attachments[0].MediaType != "application/pdf" {
			t.Fatalf("history metadata %+v", items)
		}
		item := items[3]
		if got, err := store.ReadStepResultByRun(
			ctx,
			lease,
			item.RunID,
			item.StepID,
		); err != nil ||
			got != "authoritative first" {
			t.Fatalf("structured history read %s/%s = %q, %v", item.RunID, item.StepID, got, err)
		}
		body, err := json.Marshal(items)
		if err != nil {
			t.Fatal(err)
		}
		for _, excluded := range []string{"private.test", "projected result", "private arguments"} {
			if strings.Contains(string(body), excluded) {
				t.Fatalf("history exposed %q", excluded)
			}
		}
	}

	for id, want := range map[string]string{
		"first:a": "exact legacy colon ID", "first:b:1": "authoritative review",
		"second:a": "authoritative clarification", current.ID + ":own": "local",
	} {
		if got, err := store.ReadStepResult(ctx, lease, id); err != nil || got != want {
			t.Errorf("step %q = %q, %v", id, got, err)
		}
	}
	for _, runID := range []string{"", current.ID} {
		if got, err := store.ReadStepResultByRun(
			ctx,
			lease,
			runID,
			"first:a",
		); err != nil ||
			got != "exact legacy colon ID" {
			t.Errorf("current/legacy lookup %q: %q, %v", runID, got, err)
		}
	}
	for _, handle := range [][2]string{{"second", "future"}, {"foreign-owner", "private"}, {current.ID, "first:b:1"}} {
		if _, err := store.ReadStepResultByRun(ctx, lease, handle[0], handle[1]); !errors.Is(err, ErrNotFound) {
			t.Errorf("inaccessible structured step %v: %v", handle, err)
		}
	}
	for _, id := range []string{"a", "second:future", "first:no-message", "foreign-owner:private", ":", "first:"} {
		if _, err := store.ReadStepResult(ctx, lease, id); !errors.Is(err, ErrNotFound) {
			t.Errorf("inaccessible step %q: %v", id, err)
		}
	}

	// With no message of its own, the current Run can see the whole session.
	if err := db.Where("run_id = ?", current.ID).Delete(&table.Message{}).Error; err != nil {
		t.Fatal(err)
	}
	page, err := store.ListSessionHistory(ctx, lease, 0, 0)
	if err != nil || len(page.Items) != 6 || page.Items[0].Seq != currentStart+1 || page.HasMore {
		t.Fatalf("message-free run page = %+v, %v", page, err)
	}
	if got, err := store.ReadStepResult(ctx, lease, "second:future"); err != nil || got != "after visible prefix" {
		t.Fatalf("message-free run read = %q, %v", got, err)
	}
	wrongTenant := access.WithScope(ctx, access.Scope{TenantID: "other"})
	if _, err := store.ListSessionHistory(wrongTenant, lease, 0, 0); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("foreign tenant lease: %v", err)
	}
}

func TestSessionHistoryNestedForkAndStepResults(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	ctx := t.Context()
	source, cfg := testConversation(t, store, Spec{MaxTurns: 5})
	submit := func(sessionID, query string) Lease {
		t.Helper()
		run, _, err := submitFixture(t, store, "owner", sessionID, NewID(), query, time.Hour, 3, cfg)
		if err != nil {
			t.Fatal(err)
		}
		lease := claim(t, store, "worker").Lease()
		if lease.RunID != run.ID {
			t.Fatalf("claimed %+v, want %s", lease, run.ID)
		}
		return lease
	}
	complete := func(lease Lease, call string) {
		t.Helper()
		compactionBatch(t, store, lease, call)
		if err := store.CommitBoundary(
			ctx,
			lease,
			Boundary{Kind: BoundaryComplete, State: json.RawMessage(`{}`), Output: "done"},
		); err != nil {
			t.Fatal(err)
		}
	}
	inherited := submit(source.ID, "before fork")
	complete(inherited, "inherited")
	fork, err := store.ForkSession(ctx, "owner", source.ID, ForkSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sourceOnly := submit(source.ID, "after fork")
	complete(sourceOnly, "source-only")
	branch := submit(fork.ID, "branch")
	complete(branch, "branch")
	nested, err := store.ForkSession(ctx, "owner", fork.ID, ForkSessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	lease := submit(nested.ID, "nested")
	for handle, want := range map[string]string{
		inherited.RunID + ":inherited": "result:inherited",
		branch.RunID + ":branch":       "result:branch",
	} {
		got, err := store.ReadStepResult(ctx, lease, handle)
		if err != nil || got != want {
			t.Fatalf("fork step %s = %q, %v", handle, got, err)
		}
	}
	if _, err := store.ReadStepResult(ctx, lease, sourceOnly.RunID+":source-only"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("post-fork step exposed: %v", err)
	}
	page, err := store.ListSessionHistory(ctx, lease, 0, 30)
	if err != nil || len(page.Items) != 8 || page.HasMore || page.NextBeforeSeq != 0 {
		t.Fatalf("nested page = %+v, %v", page, err)
	}
	if page.Items[1].RunID != branch.RunID || page.Items[1].StepID != "branch" ||
		page.Items[5].RunID != inherited.RunID || page.Items[5].StepID != "inherited" {
		t.Fatalf("nested steps = %+v", page.Items)
	}
	for _, item := range []SessionHistoryItem{page.Items[1], page.Items[5]} {
		if got, err := store.ReadStepResultByRun(
			ctx,
			lease,
			item.RunID,
			item.StepID,
		); err != nil ||
			got != "result:"+item.StepID {
			t.Fatalf("structured nested step %s/%s = %q, %v", item.RunID, item.StepID, got, err)
		}
	}
}

func TestSessionHistoryJSONBudgetAndLogicalLookahead(t *testing.T) {
	t.Parallel()
	store := testStore(t)
	ctx := t.Context()
	created := createRun(t, store)
	lease := claim(t, store, "worker").Lease()
	db := store.DB()
	var run table.Run
	if err := db.Where("id = ?", created.ID).Take(&run).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&table.Message{}).Where("run_id = ?", run.ID).Update("seq", 100).Error; err != nil {
		t.Fatal(err)
	}
	history := table.Run{
		ID: "prior", TenantID: run.TenantID, ProjectID: run.ProjectID, OwnerID: run.OwnerID,
		SessionID: run.SessionID, RequestKey: "prior", Status: Completed, Deadline: time.Now(), MaxAttempts: 1,
	}
	if err := db.Create(&history).Error; err != nil {
		t.Fatal(err)
	}
	rows := make([]table.Message, 0, 90)
	for seq := int64(1); seq <= 90; seq++ {
		row := table.Message{
			SessionID: run.SessionID,
			RunID:     history.ID,
			Seq:       seq,
			Kind:      "Assistant",
			Message: Message{
				Role:      "assistant",
				ToolCalls: []ToolCall{{ID: fmt.Sprint(seq), Name: "ignored"}},
			},
		}
		switch seq {
		case 1, 2, 90:
			row.Kind = "User"
			row.Message = Message{Role: "user", Content: strings.Repeat("<", 2200)}
		}
		if seq == 90 {
			row.Message.Attachments = []Attachment{{Name: strings.Repeat("<", 5000), Kind: AttachmentFile}}
		}
		rows = append(rows, row)
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	for i, seq := range []int64{90, 2, 1} {
		cursor := int64(0)
		if i > 0 {
			cursor = []int64{90, 2}[i-1]
		}
		page, err := store.ListSessionHistory(ctx, lease, cursor, 500)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != 1 || page.Items[0].Seq != seq || !page.Items[0].Truncated ||
			utf8.RuneCountInString(page.Items[0].Content) != 2000 {
			t.Fatalf("budget cursor %d: %d items, last seq want %d", cursor, len(page.Items), seq)
		}
		body, err := json.Marshal(page)
		if err != nil || len(body) > 16<<10 {
			t.Fatalf("serialized page size = %d, %v", len(body), err)
		}
		if page.HasMore != (i < 2) || i < 2 && page.NextBeforeSeq != seq || i == 2 && page.NextBeforeSeq != 0 {
			t.Fatalf("seq %d: hasMore=%t next=%d", seq, page.HasMore, page.NextBeforeSeq)
		}
	}
	// With only hidden declarations behind the delivered result, a full
	// limit of one still has no next page.
	if err := db.Where("seq IN ?", []int64{1, 2}).Delete(&table.Message{}).Error; err != nil {
		t.Fatal(err)
	}
	page, err := store.ListSessionHistory(ctx, lease, 0, 1)
	if err != nil || len(page.Items) != 1 || page.HasMore || page.NextBeforeSeq != 0 {
		t.Fatalf("declarations incorrectly created another page: %+v, %v", page, err)
	}
}
