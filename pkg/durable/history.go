package durable

import (
	"context"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
)

const (
	historyBatchSize = 64
	historyPageBytes = 16 << 10
)

var historyResultKinds = []string{"Tool", "ClarificationAnswer", "ReviewResult"}

func currentRunStartSeq(tx *gorm.DB, run *table.Run) (int64, error) {
	var seq int64
	err := tx.Model(&table.Message{}).Select("COALESCE(MIN(seq), 0)").
		Where("session_id = ? AND run_id = ?", run.SessionID, run.ID).Scan(&seq).Error
	return seq, err
}

// The message's session determines visibility. Forks retain the original
// run_id when copying a prefix, so the source Run can belong to another session.
func visibleSessionHistory(tx *gorm.DB, run *table.Run, start int64) *gorm.DB {
	query := tx.Table("agent_message AS m").
		Joins("JOIN durable_run AS r ON r.id = m.run_id").
		Where("m.session_id = ?", run.SessionID).
		Where("r.tenant_id = ? AND r.owner_id = ? AND r.project_id = ?", run.TenantID, run.OwnerID, run.ProjectID)
	if start > 0 {
		query = query.Where("m.seq < ?", start)
	}
	return query
}

// ListSessionHistory returns a bounded directory of messages preceding the leased Run.
func (s *Store) ListSessionHistory(
	ctx context.Context, lease Lease, beforeSeq int64, limit int,
) (*SessionHistoryPage, error) {
	if beforeSeq < 0 {
		return nil, ErrInvalid
	}
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 30)
	var page *SessionHistoryPage
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		run, err := table.LockRunLease(table.TenantQuery(ctx, tx), lease)
		if err != nil {
			return err
		}
		start, err := currentRunStartSeq(tx, run)
		if err != nil {
			return err
		}
		page, err = listSessionHistory(tx, run, start, beforeSeq, limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	return page, nil
}

func listSessionHistory(tx *gorm.DB, run *table.Run, start, beforeSeq int64, limit int) (*SessionHistoryPage, error) {
	page := &SessionHistoryPage{Items: make([]SessionHistoryItem, 0, limit)}
	for {
		var rows []table.Message
		query := visibleSessionHistory(tx, run, start)
		if beforeSeq > 0 {
			query = query.Where("m.seq < ?", beforeSeq)
		}
		if err := query.Select(
			"m.seq, m.run_id, m.kind, CASE WHEN m.kind IN ? THEN m.message - 'content' ELSE m.message END AS message",
			historyResultKinds,
		).
			Order("m.seq DESC").Limit(historyBatchSize).Find(&rows).Error; err != nil {
			return nil, err
		}
		names, err := historyToolNames(tx, run, start, rows)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			item, visible := historyItem(row, names)
			if !visible {
				continue
			}
			if len(page.Items) == 0 {
				page.Items = append(page.Items, fitFirstHistoryItem(item))
				continue
			}
			if len(page.Items) == limit || !historyPageFits(append(page.Items, item), item.Seq) {
				page.HasMore = true
				page.NextBeforeSeq = page.Items[len(page.Items)-1].Seq
				return page, nil
			}
			page.Items = append(page.Items, item)
		}
		if len(rows) < historyBatchSize {
			return page, nil
		}
		beforeSeq = rows[len(rows)-1].Seq
	}
}

type historyCall struct {
	RunID      string
	ToolCallID string
}

func historyToolNames(tx *gorm.DB, run *table.Run, start int64, rows []table.Message) (map[historyCall]string, error) {
	var keys [][]any
	for _, row := range rows {
		if isHistoryResult(row.Kind) && row.Message.ToolCallID != "" {
			keys = append(keys, []any{row.RunID, row.Message.ToolCallID})
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	var calls []struct {
		RunID      string
		ToolCallID string
		ToolName   string
	}
	// Match calls individually, including Assistant messages with multiple calls.
	err := visibleSessionHistory(tx, run, start).
		Select("DISTINCT ON (m.run_id, c.value->>'id') m.run_id, c.value->>'id' AS tool_call_id, c.value->>'name' AS tool_name").
		Joins("CROSS JOIN LATERAL jsonb_array_elements(CASE WHEN jsonb_typeof(m.message->'toolCalls') = 'array' THEN m.message->'toolCalls' ELSE '[]'::jsonb END) AS c(value)").
		Where("m.kind = 'Assistant' AND (m.run_id, c.value->>'id') IN ?", keys).
		Order("m.run_id, c.value->>'id', m.seq DESC").Scan(&calls).Error
	if err != nil {
		return nil, err
	}
	names := make(map[historyCall]string, len(calls))
	for _, call := range calls {
		names[historyCall{RunID: call.RunID, ToolCallID: call.ToolCallID}] = call.ToolName
	}
	return names, nil
}

func isHistoryResult(kind string) bool {
	return kind == "Tool" || kind == "ClarificationAnswer" || kind == "ReviewResult"
}

func historyItem(row table.Message, names map[historyCall]string) (SessionHistoryItem, bool) {
	msg := row.Message
	item := SessionHistoryItem{Seq: row.Seq, RunID: row.RunID, Kind: row.Kind, Role: msg.Role}
	switch row.Kind {
	case "Assistant":
		if len(msg.ToolCalls) > 0 && strings.TrimSpace(msg.Content) == "" {
			return SessionHistoryItem{}, false
		}
	case "User", "Final":
	case "Tool", "ClarificationAnswer", "ReviewResult":
		if msg.ToolCallID != "" {
			item.ToolName = names[historyCall{RunID: row.RunID, ToolCallID: msg.ToolCallID}]
			item.StepID = msg.ToolCallID
		}
		for _, artifact := range msg.Artifacts {
			item.Artifacts = append(item.Artifacts, artifact.Path)
		}
		return item, true
	default:
		return SessionHistoryItem{}, false
	}
	item.Content = historyPreview(msg.Content, 2000)
	item.Truncated = len(item.Content) < len(msg.Content)
	for _, attachment := range msg.Attachments {
		item.Attachments = append(item.Attachments, execution.SessionHistoryAttachment{
			Name: attachment.Name, Kind: attachment.Kind, MediaType: attachment.MediaType,
		})
	}
	return item, true
}

func historyPageFits(items []SessionHistoryItem, cursor int64) bool {
	// Reserve the cursor in case a subsequent logical item requires a next page.
	// false occupies one more JSON byte than true.
	data, _ := json.Marshal(SessionHistoryPage{Items: items, NextBeforeSeq: cursor})
	return len(data) <= historyPageBytes
}

func fitFirstHistoryItem(item SessionHistoryItem) SessionHistoryItem {
	items := []SessionHistoryItem{item}
	if historyPageFits(items, item.Seq) {
		return item
	}
	// Trim metadata by whole entries so retained paths remain usable.
	item.Truncated = true
	item.Attachments = nil
	item.Artifacts = nil
	items[0] = item
	if !historyPageFits(items, item.Seq) {
		// Historical tool providers did not bound tool IDs or names.
		item.ToolName = ""
		item.StepID = ""
	}
	items[0] = item
	if !historyPageFits(items, item.Seq) {
		return SessionHistoryItem{Seq: item.Seq, Kind: item.Kind, Truncated: true}
	}
	return item
}

func historyPreview(content string, maxRunes int) string {
	if len(content) <= maxRunes {
		return content
	}
	end := 0
	for range maxRunes {
		_, size := utf8.DecodeRuneInString(content[end:])
		end += size
		if end == len(content) {
			return content
		}
	}
	return content[:end]
}
