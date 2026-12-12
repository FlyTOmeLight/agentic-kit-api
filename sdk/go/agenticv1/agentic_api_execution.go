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

type GetPromptMetricsRequest struct {
	ArtifactID string `form:"artifactID" json:"artifactID,omitempty"`
	AgentID    string `form:"agentID" json:"agentID,omitempty"`
	ProjectID  string `form:"projectID" json:"projectID,omitempty"`
	Since      string `form:"since" json:"since,omitempty"`
	Until      string `form:"until" json:"until,omitempty"`
}

type PromptMetricsResponse struct {
	Items []PromptMetrics `json:"items"`
}

type PromptMetrics struct {
	ArtifactID     string  `json:"artifactID"`
	PromptVersion  string  `json:"promptVersion"`
	AgentID        string  `json:"agentID"`
	AgentVersion   string  `json:"agentVersion"`
	RoutingBucket  string  `json:"routingBucket"`
	RunCount       int64   `json:"runCount"`
	CompletedCount int64   `json:"completedCount"`
	FailedCount    int64   `json:"failedCount"`
	CanceledCount  int64   `json:"canceledCount"`
	SuccessRate    float64 `json:"successRate"`
	P50DurationMs  float64 `json:"p50DurationMs"`
	P95DurationMs  float64 `json:"p95DurationMs"`
	TotalTokens    int64   `json:"totalTokens"`
	TotalCostUSD   float64 `json:"totalCostUSD"`
}
