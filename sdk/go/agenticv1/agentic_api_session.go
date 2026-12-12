package agenticv1

import "github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"

type Session = execution.Session

type SessionMessage = execution.SessionMessage

type CreateSessionRequest struct {
	AgentID string `json:"agentID" binding:"required,max=128"`
	Title   string `json:"title,omitempty" binding:"max=200"`
}

type ForkSessionRequest struct {
	SessionID  string `json:"-" uri:"id" binding:"required,max=128"`
	ThroughSeq *int64 `json:"throughSeq,omitempty" binding:"omitempty,min=0"`
	Title      string `json:"title,omitempty" binding:"max=200"`
}

type SendMessageRequest struct {
	SessionID      string `json:"-" uri:"id" binding:"required,max=128"`
	IdempotencyKey string `json:"-" form:"-" uri:"-" header:"Idempotency-Key" binding:"omitempty,max=128"`

	Attachments     []Attachment        `json:"attachments,omitempty"`
	Query           string              `json:"query" binding:"required"`
	Memory          string              `json:"memory,omitempty" binding:"omitempty,oneof=Off Recall"`
	MemoryFilter    *MemoryRecallFilter `json:"memoryFilter,omitempty"`
	PromptVariables map[string]any      `json:"promptVariables,omitempty"`

	// SubAgentPromptVariables is keyed by SubAgentSpec.Name.
	SubAgentPromptVariables map[string]map[string]any `json:"subAgentPromptVariables,omitempty"`
}

// MemoryRecallFilter narrows one explicit Recall submission. Terms must all
// match the entry text; Tags must all appear in entry conditions. MaxEntries
// and MaxBytes bound the frozen material; zero falls back to defaults.
type MemoryRecallFilter struct {
	Terms      []string `json:"terms,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	MaxEntries int      `json:"maxEntries,omitempty"`
	MaxBytes   int      `json:"maxBytes,omitempty"`

	// IncludeProjectShared defaults to true for authorized project recall.
	IncludeProjectShared *bool `json:"includeProjectShared,omitempty"`

	// Mode selects exact matching or hybrid ranking. An empty value uses exact matching.
	Mode string `json:"mode,omitempty" enums:",exact,hybrid" default:"exact"`
}

type ListSessionsOptions struct {
	PageOptions
	AgentID string `json:"-" form:"agentID"`
	Query   string `json:"-" form:"query"`
}

type ListMessagesOptions struct {
	After int64 `json:"-" form:"after,default=0" binding:"min=0"`
	Limit int   `json:"-" form:"limit,default=50" binding:"min=1,max=200"`
}
