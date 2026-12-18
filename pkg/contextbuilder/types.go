// Package contextbuilder turns frozen conversation and memory materials into
// one normalized model input. It performs no I/O and does not import durable,
// memory, HTTP or Eino types.
package contextbuilder

import "encoding/json"

const (
	PolicyVersionV4              = "context-v4"
	PolicyVersionV5              = "context-v5"
	DefaultKeepFullToolResults   = 1
	DefaultKeepRecentToolResults = 3
	DefaultLadderPreviewBytes    = 4096
	DefaultStubHeadRunes         = 200
	DefaultArgFieldPreviewBytes  = 1024
)

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type ToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Message is the builder's normalized message shape. ToolCalls and ToolCallID
// keep the assistant/tool pairing required by model protocols.
type Message struct {
	Attachments []Attachment `json:"attachments,omitempty"`
	Role        Role         `json:"role"`
	Content     string       `json:"content"`
	ToolCalls   []ToolCall   `json:"toolCalls,omitempty"`
	ToolCallID  string       `json:"toolCallID,omitempty"`
	ToolName    string       `json:"toolName,omitempty"`
	ToolFailed  bool         `json:"toolFailed,omitempty"`
	Exempt      bool         `json:"exempt,omitempty"`
}

// Attachment is a normalized attachment reference independent of the execution store.
type Attachment struct {
	ID          string `json:"id,omitempty"`
	Kind        string `json:"kind"`
	URI         string `json:"uri"`
	Name        string `json:"name"`
	MediaType   string `json:"mediaType"`
	SizeBytes   int64  `json:"sizeBytes,omitempty"`
	ArtifactURI string `json:"artifactURI,omitempty"`
}

// FileIndexEntry is a file reference and its visibility in the current workspace.
type FileIndexEntry struct {
	URI        string `json:"uri"`
	Name       string `json:"name,omitempty"`
	MediaType  string `json:"mediaType,omitempty"`
	SizeBytes  int64  `json:"sizeBytes,omitempty"`
	Source     string `json:"source"`
	Action     string `json:"action"`
	Accessible bool   `json:"accessible,omitempty"`
}

// ToolDefinition is counted as required protocol input. It is not rendered
// into the message list; the model adapter passes the real tool schema.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type SourceKind string

const (
	SourceMemory  SourceKind = "Memory"
	SourceHistory SourceKind = "History"
)

// Source identifies one frozen material for stable ordering and omission
// reporting. Version is the frozen content reference, not a mutable pointer.
type Source struct {
	Kind     SourceKind `json:"kind"`
	ID       string     `json:"id"`
	Revision int64      `json:"revision,omitempty"`
	Version  string     `json:"version,omitempty"`
}

// ContextBlock is one authorized memory material. Higher Priority values are
// kept first when memory must be trimmed.
type ContextBlock struct {
	Source   Source `json:"source"`
	Content  string `json:"content"`
	Priority int    `json:"priority"`
}

// MessageGroup is a complete history turn. It may contain several
// assistant/tool cycles, but every tool call must have its result inside the
// same group.
type MessageGroup struct {
	Source   Source    `json:"source"`
	Messages []Message `json:"messages"`
}

// SkillSummary is the frozen directory entry for one mounted skill package.
type SkillSummary struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	EntryPath   string   `json:"entryPath,omitempty"`
	Files       []string `json:"files,omitempty"`
}

// FrozenMaterials are the inputs fixed when the Run was accepted. History is
// ordered oldest to newest and each group is atomic.
type FrozenMaterials struct {
	FileIndex                 []FileIndexEntry `json:"fileIndex,omitempty"`
	Skills                    []SkillSummary   `json:"skills,omitempty"`
	SystemInstruction         string           `json:"systemInstruction"`
	BaseSummary               string           `json:"baseSummary,omitempty"`
	Tools                     []ToolDefinition `json:"tools,omitempty"`
	Memory                    []ContextBlock   `json:"memory,omitempty"`
	History                   []MessageGroup   `json:"history,omitempty"`
	DirectArtifactAttachments bool             `json:"directArtifactAttachments,omitempty"`
}

// Policy versions composition and reduction rules. Zero keep counts use the defaults.
type Policy struct {
	Version               string `json:"version"`
	KeepFullToolResults   int    `json:"keepFullToolResults,omitempty"`
	KeepRecentToolResults int    `json:"keepRecentToolResults,omitempty"`
}

// Budget freezes the input limits and counting policy for one Run. The input
// token limit is the smaller of MaxInputTokens and ContextWindow minus
// OutputReserve when both are set. Zero means that dimension is unconstrained.
type Budget struct {
	ContextWindow          int64  `json:"contextWindow,omitempty"`
	OutputReserve          int64  `json:"outputReserve,omitempty"`
	MaxInputTokens         int64  `json:"maxInputTokens,omitempty"`
	MaxInputBytes          int64  `json:"maxInputBytes,omitempty"`
	ProtocolOverheadTokens int64  `json:"protocolOverheadTokens,omitempty"`
	CounterVersion         string `json:"counterVersion,omitempty"`
	MaxToolResultBytes     int64  `json:"maxToolResultBytes,omitempty"`
}

func (b Budget) InputTokenLimit() int64 {
	limit := b.MaxInputTokens
	if b.ContextWindow > 0 {
		windowLimit := b.ContextWindow - b.OutputReserve
		if limit == 0 || windowLimit < limit {
			limit = windowLimit
		}
	}
	return limit
}

func (b Budget) InputByteLimit() int64 { return b.MaxInputBytes }

// Counter measures canonical text under the frozen CounterVersion. A model
// adapter implements it; the builder never assumes bytes equal tokens.
type Counter interface {
	Count(text string) int64
}

type PinnedBlock struct {
	Label   string `json:"label"`
	Content string `json:"content"`
}

type BuildInput struct {
	DirectArtifactAttachments bool
	FileIndex                 []FileIndexEntry `json:"fileIndex,omitempty"`
	DirectModalities          []string
	FrozenMaterials           FrozenMaterials
	CurrentTurn               []Message
	Policy                    Policy
	Budget                    Budget
	Counter                   Counter
	CompactedSummary          string
	PinnedBlocks              []PinnedBlock
	Steers                    []string
	TargetInputTokens         int64
	TargetInputBytes          int64
	AllowDropCurrentRounds    bool

	// AllowLadder permits v5 to rewrite older tool results for a soft target.
	// Hard limits always permit reduction, as does v4.
	AllowLadder bool

	// LiveArtifactFiles maps current tool call IDs to newest-first files.
	// V5 annotates the result and moves hidden entries into the turn index.
	LiveArtifactFiles map[string][]FileIndexEntry
}

type Usage struct {
	InputTokens   int64 `json:"inputTokens"`
	InputBytes    int64 `json:"inputBytes"`
	TokenLimit    int64 `json:"tokenLimit,omitempty"`
	ByteLimit     int64 `json:"byteLimit,omitempty"`
	OutputReserve int64 `json:"outputReserve,omitempty"`
}

// OmitBudget is the only omission reason in the first version.
const OmitBudget = "Budget"

type OmittedSource struct {
	Source Source `json:"source"`
	Reason string `json:"reason"`
}

type BuildResult struct {
	Messages             []Message       `json:"messages"`
	Usage                Usage           `json:"usage"`
	OmittedSources       []OmittedSource `json:"omittedSources,omitempty"`
	CollapsedSources     []Source        `json:"collapsedSources,omitempty"`
	ProjectedToolResults int             `json:"projectedToolResults,omitempty"`
	LadderPreviewed      int             `json:"ladderPreviewed,omitempty"`
	LadderStubbed        int             `json:"ladderStubbed,omitempty"`
	DroppedRounds        int             `json:"droppedRounds,omitempty"`
	TargetMet            bool            `json:"targetMet"`
}
