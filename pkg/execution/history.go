package execution

// SessionHistoryAttachment exposes the display metadata of a historical attachment.
type SessionHistoryAttachment struct {
	Name      string         `json:"name"`
	Kind      AttachmentKind `json:"kind"`
	MediaType string         `json:"mediaType,omitempty"`
}

// SessionHistoryItem describes one visible message without tool payloads or attachment URLs.
// For result items, StepID is the raw tool call ID within RunID.
type SessionHistoryItem struct {
	Seq         int64                      `json:"seq"`
	RunID       string                     `json:"runID"`
	Kind        string                     `json:"kind"`
	Role        string                     `json:"role"`
	Content     string                     `json:"content,omitempty"`
	ToolName    string                     `json:"toolName,omitempty"`
	StepID      string                     `json:"stepID,omitempty"`
	Artifacts   []string                   `json:"artifacts,omitempty"`
	Attachments []SessionHistoryAttachment `json:"attachments,omitempty"`
	Truncated   bool                       `json:"truncated,omitempty"`
}

// SessionHistoryPage is ordered newest first. A nonzero cursor is exclusive.
type SessionHistoryPage struct {
	Items         []SessionHistoryItem `json:"items"`
	HasMore       bool                 `json:"hasMore"`
	NextBeforeSeq int64                `json:"nextBeforeSeq"`
}
