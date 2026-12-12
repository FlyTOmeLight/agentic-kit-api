package agenticv1

import "github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"

type BrowserPolicy = agent.BrowserPolicy

const (
	ToolsetFilesystem         = agent.ToolsetFilesystem
	ToolsetBrowser            = agent.ToolsetBrowser
	BrowserToolPrefix         = agent.BrowserToolPrefix
	BrowserNavigateToolName   = agent.BrowserNavigateToolName
	BrowserSnapshotToolName   = agent.BrowserSnapshotToolName
	BrowserClickToolName      = agent.BrowserClickToolName
	BrowserTypeToolName       = agent.BrowserTypeToolName
	BrowserPressKeyToolName   = agent.BrowserPressKeyToolName
	BrowserSelectToolName     = agent.BrowserSelectToolName
	BrowserScrollToolName     = agent.BrowserScrollToolName
	BrowserTabsToolName       = agent.BrowserTabsToolName
	BrowserScreenshotToolName = agent.BrowserScreenshotToolName
)

type AgentConfig = agent.AgentConfig

type PromptSpec = agent.PromptSpec

type Agent = agent.Agent

type AgentVersion = agent.AgentVersion

type CreateAgentRequest struct {
	Name   string      `json:"name" binding:"required,max=200"`
	Config AgentConfig `json:"config"`
}

type UpdateAgentRequest struct {
	ID string `json:"-" uri:"id" binding:"required,max=128"`

	Name     string      `json:"name" binding:"required,max=200"`
	Revision int64       `json:"revision" binding:"min=1"`
	Config   AgentConfig `json:"config"`
}

type PublishAgentRequest struct {
	ID string `json:"-" uri:"id" binding:"required,max=128"`

	Revision int64 `json:"revision" binding:"min=1"`
}

type UpdateAgentRolloutRequest struct {
	ID                         string                 `json:"-" uri:"id" binding:"required,max=128"`
	ExpectedRolloutRevision    int64                  `json:"expectedRolloutRevision"`
	CanaryWeight               int                    `json:"canaryWeight" binding:"min=0,max=100"`
	CanaryVersion              *int64                 `json:"canaryVersion,omitempty"`
	CreateCanaryFromPublished  bool                   `json:"createCanaryFromPublished,omitempty"`
	PromptOverride             *PromptSpec            `json:"promptOverride,omitempty"`
	SubAgentPromptOverrides    map[string]*PromptSpec `json:"subAgentPromptOverrides,omitempty"`
	PromoteCanary              bool                   `json:"promoteCanary,omitempty"`
	ForceMigrateActiveSessions bool                   `json:"forceMigrateActiveSessions,omitempty"`
}

type AgentRolloutResponse struct {
	Agent            Agent `json:"agent"`
	MigratedSessions int64 `json:"migratedSessions"`
}
