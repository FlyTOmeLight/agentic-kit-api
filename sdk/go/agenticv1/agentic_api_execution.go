package agenticv1

import (
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/workspace"
)

// RunAttachmentAccess contains the short-lived URL or validated inline bytes.
type RunAttachmentAccess struct {
	Delivery  string    `json:"delivery"`
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
	MediaType string    `json:"mediaType"`
	Name      string    `json:"name"`
	SizeBytes int64     `json:"sizeBytes"`
	Data      []byte    `json:"-"`
}

type Scope = workspace.Scope

// ExecutionSpec selects a published Agent version and passes this round's
// PromptVariables and SubAgentPromptVariables to it.
type ExecutionSpec = execution.ExecutionSpec

type SubmitExecutionRequest struct {
	IdempotencyKey string `json:"-" form:"-" uri:"-" header:"Idempotency-Key" binding:"omitempty,max=128"`

	Spec           ExecutionSpec       `json:"spec"`
	TimeoutSeconds int                 `json:"timeoutSeconds" binding:"min=1,max=86400"`
	Memory         string              `json:"memory,omitempty" binding:"omitempty,oneof=Off Recall"`
	MemoryFilter   *MemoryRecallFilter `json:"memoryFilter,omitempty"`
}

type LeaseCheck = execution.RunAuthorization

type FilesystemBinding = execution.FilesystemBinding
