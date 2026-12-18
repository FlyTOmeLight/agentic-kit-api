package contextbuilder

import (
	"strconv"
	"strings"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/mediaurl"
)

// A turnIndex belongs to one v5 projection. The order comes from the messages,
// never iteration over the caller's map or the order of ladder passes.
type turnIndex struct {
	attachments []FileIndexEntry
	compacted   []FileIndexEntry
	frozen      []FileIndexEntry
	notes       []artifactNote

	// Until a result is replaced, compare ladder candidates with the original
	// projection's body length, excluding the appended note.
	visible map[string]int
}

type artifactNote struct {
	id    string
	files []FileIndexEntry
}

func annotateArtifacts(in BuildInput, messages []Message) turnIndex {
	index := turnIndex{
		compacted: safeFileEntries(in.FileIndex),
		frozen:    safeFileEntries(in.FrozenMaterials.FileIndex),
		visible:   make(map[string]int),
	}
	if len(in.CurrentTurn) > 0 && in.CurrentTurn[0].Role == RoleUser {
		index.attachments = safeFileEntries(attachmentFileIndex(in.CurrentTurn[0].Attachments))
	}
	for i := range messages {
		m := &messages[i]
		if m.Role != RoleTool || len(in.LiveArtifactFiles[m.ToolCallID]) == 0 {
			continue
		}
		files := safeFileEntries(in.LiveArtifactFiles[m.ToolCallID])
		if note := renderFileIndex(nil, files); note != "" {
			index.notes = append(index.notes, artifactNote{id: m.ToolCallID, files: files})
			index.visible[m.ToolCallID] = len(m.Content)
			m.Content += "\n" + note
		}
	}
	return index
}

// Name and URI are quoted by renderFileIndex. Escape the two inline fields
// and opening brackets so untrusted metadata cannot add lines or forge context markers.
func safeFileEntries(entries []FileIndexEntry) []FileIndexEntry {
	out := make([]FileIndexEntry, len(entries))
	for i, entry := range entries {
		entry.URI = escapeContextBracket(mediaurl.RedactAttachmentCredentials(entry.URI))
		entry.Name = escapeContextBracket(mediaurl.RedactAttachmentCredentials(entry.Name))
		entry.Action = inlineField(entry.Action)
		entry.MediaType = inlineField(entry.MediaType)
		out[i] = entry
	}
	return out
}

func inlineField(value string) string {
	quoted := strconv.Quote(mediaurl.RedactAttachmentCredentials(value))
	return escapeContextBracket(quoted[1 : len(quoted)-1])
}

func escapeContextBracket(value string) string {
	return strings.ReplaceAll(value, "[", `\u005b`)
}

func (index *turnIndex) render() string {
	live := append([]FileIndexEntry(nil), index.attachments...)
	var compactedWorkspace []FileIndexEntry
	for _, entry := range index.compacted {
		if entry.Source == "attachment" {
			live = append(live, entry)
		} else {
			compactedWorkspace = append(compactedWorkspace, entry)
		}
	}
	for i := len(index.notes) - 1; i >= 0; i-- {
		note := index.notes[i]
		if _, visible := index.visible[note.id]; !visible {
			live = append(live, note.files...)
		}
	}
	live = append(live, compactedWorkspace...)
	return renderFileIndex(index.frozen, live)
}
