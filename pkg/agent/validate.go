package agent

import (
	"encoding/json"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/FlyTOmeLight/prompt-studio/pkg/promptspec"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
)

var (
	mcpServerNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,15}$`)
	mcpToolNamePattern   = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	subAgentNamePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	skillNamePattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	credentialEnvPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
)

func validCredentialEnv(name string) bool {
	switch name {
	case "":
		return true
	case "DATABASE_URL", "AGENTIC_API_TOKEN", "SANDBOX_CENTER_TOKEN", "REDIS_PASSWORD", "FORGE_SERVICE_API_KEY",
		"TENANT_SERVICE_API_KEY", "AGENT_ARTIFACT_SERVICE_API_KEY", "CALLBACK_SIGNING_SECRET":
		return false
	default:
		return credentialEnvPattern.MatchString(name)
	}
}

func validEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil &&
		u.Fragment == ""
}

// ValidateAgentConfig applies generic model, tool and policy rules. It does
// not classify configurations by product scenario.
func ValidateAgentConfig(c AgentConfig) error {
	if err := ValidatePromptSpec(c.Prompt); err != nil {
		return err
	}
	model := c.Model
	reservedTools := 1 // Reserve a slot for read_step_result.
	if len(c.SubAgents) > 0 || c.SelfDelegate {
		reservedTools++ // Reserve a slot for delegate_subagent.
	}
	if len(c.Skills) > 0 {
		reservedTools++ // Reserve a slot for load_skill.
	}
	hasBrowser := slices.Contains(c.Toolsets, ToolsetBrowser)
	hasMemory := slices.Contains(c.Toolsets, ToolsetMemory)
	if hasMemory {
		reservedTools++
	}
	if hasBrowser {
		reservedTools += 9
	}
	if c.Browser != nil && (!hasBrowser || browserpolicy.ValidatePolicy(*c.Browser) != nil) {
		return ErrInvalidConfig
	}
	maxStaticTools := 128 - reservedTools
	if strings.TrimSpace(model.Name) == "" || !validEndpoint(model.BaseURL) ||
		!validCredentialEnv(model.APIKeyEnv) || model.ContextWindow < 0 ||
		(model.MaxTokens != nil && *model.MaxTokens <= 0) ||
		(model.ContextWindow > 0 &&
			(model.MaxTokens == nil || int64(*model.MaxTokens) >= model.ContextWindow)) ||
		c.MaxTurns < 1 || c.MaxTurns > 100 ||
		len(c.Tools) > maxStaticTools {
		return ErrInvalidConfig
	}
	seenModalities := make(map[string]bool, len(model.InputModalities))
	for _, kind := range model.InputModalities {
		switch kind {
		case "text", "image", "video", "document":
		default:
			return ErrInvalidConfig
		}
		if seenModalities[kind] {
			return ErrInvalidConfig
		}
		seenModalities[kind] = true
	}
	seenSets := map[string]bool{}
	for _, set := range c.Toolsets {
		if (set != ToolsetFilesystem && set != ToolsetBrowser && set != ToolsetMemory) || seenSets[set] {
			return ErrInvalidConfig
		}
		seenSets[set] = true
	}
	seen := map[string]bool{}
	for _, t := range c.Tools {
		var params map[string]any
		if strings.TrimSpace(t.Name) == "" || strings.HasPrefix(t.Name, MCPToolPrefix) ||
			strings.HasPrefix(t.Name, BrowserToolPrefix) ||
			t.Name == DelegateSubAgentToolName || t.Name == ReadStepResultToolName ||
			t.Name == LoadSkillToolName || (hasMemory && t.Name == ProposeMemoryToolName) ||
			seen[t.Name] || json.Unmarshal(t.Parameters, &params) != nil ||
			params == nil ||
			params["type"] != "object" {
			return ErrInvalidConfig
		}
		seen[t.Name] = true
		if !validPolicy(t.Policy) || !validCredentialEnv(t.TokenEnv) {
			return ErrInvalidConfig
		}
		switch t.Kind {
		case "", "HTTP":
		default:
			return ErrInvalidConfig
		}
		if t.Name == "ask_for_clarification" {
			if t.Policy != ReadOnly {
				return ErrInvalidConfig
			}
		} else if !validEndpoint(t.URL) {
			return ErrInvalidConfig
		}
	}
	if len(c.SubAgents) > 10 {
		return ErrInvalidConfig
	}
	subNames := make(map[string]bool, len(c.SubAgents))
	for _, sub := range c.SubAgents {
		agentID := strings.TrimSpace(sub.AgentID)
		if !subAgentNamePattern.MatchString(sub.Name) || sub.Name == "self" || subNames[sub.Name] ||
			strings.TrimSpace(sub.Description) == "" || len(sub.Description) > 1024 ||
			agentID == "" || len(agentID) > 128 || agentID != sub.AgentID || sub.Version < 0 {
			return ErrInvalidConfig
		}
		subNames[sub.Name] = true
		if sub.Prompt != nil {
			if err := ValidatePromptSpec(sub.Prompt); err != nil {
				return err
			}
		}
	}
	if err := validateSkills(c.Skills); err != nil {
		return err
	}
	return validateMCPServers(c.MCPServers)
}

func ValidatePromptSpec(prompt *PromptSpec) error {
	if prompt == nil || (prompt.Inline == "") == (prompt.ArtifactURI == "") {
		return ErrInvalidConfig
	}
	if prompt.ArtifactURI == "" {
		if len(prompt.Defaults) > 0 {
			return ErrInvalidConfig
		}
		return nil
	}
	if err := promptspec.ValidateAgentPromptURI(prompt.ArtifactURI); err != nil {
		return ErrInvalidConfig
	}
	for _, value := range prompt.Defaults {
		if !validPromptDefault(value) {
			return ErrInvalidConfig
		}
	}
	return nil
}

func validPromptDefault(value any) bool {
	switch v := value.(type) {
	case string, bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return true
	case float32:
		return !math.IsNaN(float64(v)) && !math.IsInf(float64(v), 0)
	case float64:
		return !math.IsNaN(v) && !math.IsInf(v, 0)
	case json.Number:
		n, err := v.Float64()
		return err == nil && !math.IsNaN(n) && !math.IsInf(n, 0) && json.Valid([]byte(v))
	case []string:
		return v != nil
	case []any:
		for _, item := range v {
			if _, ok := item.(string); !ok {
				return false
			}
		}
		return v != nil
	default:
		return false
	}
}

func validSkillArtifactURI(raw string) bool {
	if raw == "" || len(raw) > 2048 || raw != strings.TrimSpace(raw) ||
		strings.ContainsFunc(raw, unicode.IsControl) || strings.Contains(raw, "#") ||
		!strings.HasPrefix(raw, "artifact://") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() != "" && u.User == nil && u.Path != "" && u.Path != "/"
}

func validateSkills(skills []SkillRef) error {
	if len(skills) > 16 {
		return ErrInvalidConfig
	}
	seen := make(map[string]bool, len(skills))
	for _, skill := range skills {
		if !skillNamePattern.MatchString(skill.Name) || seen[skill.Name] ||
			!validSkillArtifactURI(skill.ArtifactURI) {
			return ErrInvalidConfig
		}
		if skill.Description != "" &&
			(strings.TrimSpace(skill.Description) == "" || len(skill.Description) > 1024 ||
				strings.ContainsFunc(skill.Description, unicode.IsControl)) {
			return ErrInvalidConfig
		}
		seen[skill.Name] = true
	}
	return nil
}

func validPolicy(policy Policy) bool {
	return policy == ReadOnly || policy == Idempotent || policy == Unsafe
}

func validMCPToolName(serverName, toolName string) bool {
	return mcpToolNamePattern.MatchString(toolName) && len(FormatMCPToolName(serverName, toolName)) <= 64
}

func validateMCPServers(servers []MCPServerSpec) error {
	if len(servers) > 16 {
		return ErrInvalidConfig
	}
	seen := make(map[string]bool, len(servers))
	for _, server := range servers {
		if !mcpServerNamePattern.MatchString(server.Name) || seen[server.Name] || !validEndpoint(server.URL) ||
			!validCredentialEnv(server.TokenEnv) ||
			!validPolicy(server.EffectiveDefaultPolicy()) || len(server.AllowedTools) > 64 {
			return ErrInvalidConfig
		}
		seen[server.Name] = true
		allowed := make(map[string]bool, len(server.AllowedTools))
		for _, toolName := range server.AllowedTools {
			if !validMCPToolName(server.Name, toolName) || allowed[toolName] {
				return ErrInvalidConfig
			}
			allowed[toolName] = true
		}
		for toolName, policy := range server.ToolPolicies {
			if !validMCPToolName(server.Name, toolName) || !validPolicy(policy) ||
				(len(allowed) > 0 && !allowed[toolName]) {
				return ErrInvalidConfig
			}
		}
	}
	return nil
}
