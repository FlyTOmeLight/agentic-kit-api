package browserpolicy

import (
	"encoding/json"
	"path"
	"strings"
)

const (
	MaxRequestBytes  = 64 << 10
	MaxResponseBytes = 1 << 20
	ScreenshotDir    = "/workspace/.browser-screenshots"
)

func ValidAction(action string) bool {
	switch action {
	case "navigate", "snapshot", "click", "type", "press_key", "select", "scroll", "tabs", "screenshot":
		return true
	default:
		return false
	}
}

func ValidWorkspace(workspace string) bool {
	return path.Clean(workspace) == workspace && !strings.ContainsAny(workspace, "\x00\\") &&
		(workspace == "/workspace" || strings.HasPrefix(workspace, "/workspace/"))
}

type ActionRequest struct {
	LeaseID        string          `json:"leaseId"`
	Generation     int64           `json:"generation"`
	Action         string          `json:"action"`
	Params         json.RawMessage `json:"params,omitempty" swaggertype:"object"`
	TimeoutSeconds int             `json:"timeoutSeconds,omitempty"`
}

type GuardRequest struct {
	ActionRequest
	OperationID string `json:"operationId"`
	Policy      Policy `json:"policy"`
	Workspace   string `json:"workspace"`
}

type Artifact struct {
	Path         string `json:"path"`
	RelativePath string `json:"relativePath"`
	DisplayPath  string `json:"displayPath,omitempty"`
	SizeBytes    int64  `json:"sizeBytes"`
	SHA256       string `json:"sha256"`
}

type Receipt struct {
	Result           json.RawMessage `json:"result,omitempty" swaggertype:"object"`
	Artifact         *Artifact       `json:"artifact,omitempty"`
	Correctable      bool            `json:"correctable"`
	SideEffect       *bool           `json:"sideEffect"`
	Error            string          `json:"error,omitempty"`
	BrowserSessionID string          `json:"browserSessionId"`
}

func (r Receipt) ConfirmedNoSideEffect() bool { return r.SideEffect != nil && !*r.SideEffect }
