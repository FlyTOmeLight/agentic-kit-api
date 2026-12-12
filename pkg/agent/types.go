// Package agent holds Agent asset values and pure validation rules. Values
// here carry the public JSON shape; HTTP DTOs and persistence reuse them.
package agent

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

// ErrInvalidConfig rejects a configuration that violates generic asset rules.
var ErrInvalidConfig = errors.New("invalid agent config")

// Policy decides how a tool call may be replayed after an uncertain outcome.
type Policy string

const (
	ReadOnly   Policy = "ReadOnly"
	Idempotent Policy = "Idempotent"
	Unsafe     Policy = "Unsafe"
)

type ModelSpec struct {
	// An empty list accepts text and image. Native PDF input requires document.
	InputModalities []string `json:"inputModalities,omitempty"`

	Temperature   *float32 `json:"temperature,omitempty"`
	TopP          *float32 `json:"topP,omitempty"`
	MaxTokens     *int     `json:"maxTokens,omitempty"`
	Stream        *bool    `json:"stream,omitempty"`
	ContextWindow int64    `json:"contextWindow,omitempty"`
	Name          string   `json:"name"`
	BaseURL       string   `json:"baseURL"`
	APIKeyEnv     string   `json:"apiKeyEnv"`
}

// Streaming reports whether model calls should use upstream SSE streaming.
// A nil Stream defaults to true for backward compatibility with P0-1 live deltas.
func (m ModelSpec) Streaming() bool {
	return m.Stream == nil || *m.Stream
}

// SupportsInputModality reports which input modalities the model accepts.
func (m ModelSpec) SupportsInputModality(kind string) bool {
	if len(m.InputModalities) == 0 {
		return kind == "text" || kind == "image"
	}
	return slices.Contains(m.InputModalities, kind)
}

type ToolSpec struct {
	EndRun         bool            `json:"endRun,omitempty"`
	ReturnDirectly bool            `json:"returnDirectly,omitempty"`
	Kind           string          `json:"kind,omitempty"`
	ResourceID     string          `json:"resourceID,omitempty"`
	ToolID         string          `json:"toolID,omitempty"`
	Name           string          `json:"name"`
	Description    string          `json:"description"`
	Parameters     json.RawMessage `json:"parameters"`
	URL            string          `json:"url,omitempty"`
	TokenEnv       string          `json:"tokenEnv,omitempty"`
	Policy         Policy          `json:"policy"`
}

const (
	MCPToolPrefix               = "mcp__"
	DelegateSubAgentToolName    = "delegate_subagent"
	ReadStepResultToolName      = "read_step_result"
	ListHistoryMessagesToolName = "list_history_messages"
	ProposeMemoryToolName       = "propose_memory"
	LoadSkillToolName           = "load_skill"
)

func FormatMCPToolName(serverName, toolName string) string {
	return MCPToolPrefix + serverName + "__" + toolName
}

type MCPServerSpec struct {
	Name          string            `json:"name"`
	URL           string            `json:"url"`
	TokenEnv      string            `json:"tokenEnv,omitempty"`
	DefaultPolicy Policy            `json:"defaultPolicy,omitempty"`
	AllowedTools  []string          `json:"allowedTools,omitempty"`
	ToolPolicies  map[string]Policy `json:"toolPolicies,omitempty"`
	ForwardScope  bool              `json:"forwardScope,omitempty"`
}

func (s MCPServerSpec) EffectiveDefaultPolicy() Policy {
	if s.DefaultPolicy == "" {
		return Unsafe
	}
	return s.DefaultPolicy
}

func (s MCPServerSpec) PolicyFor(toolName string) Policy {
	if policy, ok := s.ToolPolicies[toolName]; ok {
		return policy
	}
	return s.EffectiveDefaultPolicy()
}

type SubAgentSpec struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	AgentID     string `json:"agentID"`
	Version     int64  `json:"version,omitempty"`

	// Prompt overrides the referenced Agent version's prompt for this name.
	Prompt *PromptSpec `json:"prompt,omitempty"`
}

type PromptSpec struct {
	Inline      string         `json:"inline,omitempty"`
	ArtifactURI string         `json:"artifactURI,omitempty"`
	Defaults    map[string]any `json:"defaults,omitempty"`
}

func ClonePromptSpec(prompt *PromptSpec) *PromptSpec {
	if prompt == nil {
		return nil
	}
	cloned := *prompt
	cloned.Defaults = maps.Clone(prompt.Defaults)
	for name, value := range cloned.Defaults {
		switch values := value.(type) {
		case []string:
			cloned.Defaults[name] = slices.Clone(values)
		case []any:
			cloned.Defaults[name] = slices.Clone(values)
		}
	}
	return &cloned
}

type SkillRef struct {
	Name        string `json:"name"`
	ArtifactURI string `json:"artifactURI"`
	Description string `json:"description,omitempty"`
	Shared      bool   `json:"shared,omitempty"`
}

// BrowserPolicy is the frozen URL and resource policy for a browser toolset.
type BrowserPolicy = browserpolicy.Policy

func CloneBrowserPolicy(policy *BrowserPolicy) *BrowserPolicy {
	if policy == nil {
		return nil
	}
	clone := policy.Clone()
	return &clone
}

const (
	ToolsetFilesystem         = "filesystem"
	ToolsetBrowser            = "browser"
	ToolsetMemory             = "memory"
	BrowserToolPrefix         = "browser_"
	BrowserNavigateToolName   = "browser_navigate"
	BrowserSnapshotToolName   = "browser_snapshot"
	BrowserClickToolName      = "browser_click"
	BrowserTypeToolName       = "browser_type"
	BrowserPressKeyToolName   = "browser_press_key"
	BrowserSelectToolName     = "browser_select"
	BrowserScrollToolName     = "browser_scroll"
	BrowserTabsToolName       = "browser_tabs"
	BrowserScreenshotToolName = "browser_screenshot"
)

// RequiresFilesystem reports whether any configured toolset needs a workspace.
func RequiresFilesystem(toolsets []string) bool {
	return slices.Contains(toolsets, ToolsetFilesystem) || slices.Contains(toolsets, ToolsetBrowser)
}

type AgentConfig struct {
	Browser      *BrowserPolicy  `json:"browser,omitempty"`
	Toolsets     []string        `json:"toolsets,omitempty"`
	Prompt       *PromptSpec     `json:"prompt" binding:"required"`
	Model        ModelSpec       `json:"model"`
	Tools        []ToolSpec      `json:"tools,omitempty"`
	MCPServers   []MCPServerSpec `json:"mcpServers,omitempty"`
	Skills       []SkillRef      `json:"skills,omitempty"`
	MaxTurns     int             `json:"maxTurns"`
	SubAgents    []SubAgentSpec  `json:"subAgents,omitempty"`
	SelfDelegate bool            `json:"selfDelegate,omitempty"`
}

// DecodeStoredConfig decodes a persisted immutable AgentConfig payload,
// translating legacy payloads that stored top-level systemPrompt into an inline
// PromptSpec when prompt is absent.
func DecodeStoredConfig(payload []byte) (AgentConfig, error) {
	var config AgentConfig
	if err := json.Unmarshal(payload, &config); err != nil {
		return AgentConfig{}, err
	}
	if config.Prompt == nil {
		var legacy struct {
			SystemPrompt string `json:"systemPrompt"`
		}
		if err := json.Unmarshal(payload, &legacy); err == nil && legacy.SystemPrompt != "" {
			config.Prompt = &PromptSpec{Inline: legacy.SystemPrompt}
		}
	}
	return config, nil
}

type Agent struct {
	ID               string      `json:"id"`
	Name             string      `json:"name"`
	Draft            AgentConfig `json:"draft"`
	Revision         int64       `json:"revision"`
	PublishedVersion int64       `json:"publishedVersion"`
	LatestVersion    int64       `json:"latestVersion"`
	CanaryVersion    *int64      `json:"canaryVersion"`
	CanaryWeight     int         `json:"canaryWeight"`
	RolloutRevision  int64       `json:"rolloutRevision"`
	CreatedAt        time.Time   `json:"createdAt"`
	UpdatedAt        time.Time   `json:"updatedAt"`
}

type AgentVersion struct {
	AgentID   string      `json:"agentID"`
	Number    int64       `json:"number"`
	Config    AgentConfig `json:"config"`
	CreatedAt time.Time   `json:"createdAt"`
}
