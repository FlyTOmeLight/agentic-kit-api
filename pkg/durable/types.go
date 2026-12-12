// Package durable is the execution store shared by the API and the worker.
// Public value names are aliases of the pure domain packages so both sides
// and the SDK describe the same values.
package durable

import (
	"crypto/rand"
	"encoding/hex"

	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/workspace"
)

type Status = execution.Status

type Policy = agent.Policy

type Scope = workspace.Scope

type Message = execution.Message

type AttachmentKind = execution.AttachmentKind

type Attachment = execution.Attachment

type FileArtifact = execution.FileArtifact

const (
	AttachmentImage    = execution.AttachmentImage
	AttachmentDocument = execution.AttachmentDocument
	AttachmentAudio    = execution.AttachmentAudio
	AttachmentVideo    = execution.AttachmentVideo
	AttachmentFile     = execution.AttachmentFile
)

type ToolCall = execution.ToolCall

type ModelSpec = agent.ModelSpec

type ToolSpec = agent.ToolSpec

type MCPServerSpec = agent.MCPServerSpec

type SubAgentSpec = agent.SubAgentSpec

type SkillRef = agent.SkillRef

type SkillFileSnapshot = execution.SkillFileSnapshot

type SkillSnapshot = execution.SkillSnapshot

type SkillFileContent = execution.SkillFileContent

type SubAgentSnapshot = execution.SubAgentSnapshot

type ChildSpawnRequest = execution.ChildSpawnRequest

type AuthorizedSkillRead struct {
	TenantID   string
	ProjectID  string
	OwnerID    string
	Skill      string
	VersionURI string
	Shared     bool
	File       SkillFileSnapshot
}

type BrowserPolicy = agent.BrowserPolicy

const (
	ToolsetFilesystem         = agent.ToolsetFilesystem
	ToolsetBrowser            = agent.ToolsetBrowser
	ToolsetMemory             = agent.ToolsetMemory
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

type Session = execution.Session

type ForkSessionOptions = execution.ForkSessionOptions

type SessionMessage = execution.SessionMessage

type SessionHistoryItem = execution.SessionHistoryItem

type SessionHistoryPage = execution.SessionHistoryPage

type Spec = execution.Spec

type Run = execution.Run

type ContextSnapshot = execution.ContextSnapshot

type Lease = execution.Lease

type Event = execution.Event

type RunTrace = execution.RunTrace

type ExecutionSpec = execution.ExecutionSpec

type FilesystemBinding = execution.FilesystemBinding

type RunAuthorization = execution.RunAuthorization

type Boundary = execution.Boundary

type BoundaryKind = execution.BoundaryKind

type ContextInfo = execution.ContextInfo

type Source = execution.Source

type InteractionKind = execution.InteractionKind

type Goal = execution.Goal

type GoalStatus = execution.GoalStatus

type EvaluatorKind = execution.EvaluatorKind

type EvaluatorSpec = execution.EvaluatorSpec

type BudgetSpec = execution.BudgetSpec

type Evaluation = execution.Evaluation

type EvaluationStatus = execution.EvaluationStatus

type StepIntent = execution.StepIntent

type StepDecision = execution.StepDecision

type StepOutcome = execution.StepOutcome

const (
	BoundaryModelStarted        = execution.BoundaryModelStarted
	BoundaryComplete            = execution.BoundaryComplete
	BoundaryFail                = execution.BoundaryFail
	BoundaryAwaitClarification  = execution.BoundaryAwaitClarification
	BoundaryAwaitReview         = execution.BoundaryAwaitReview
	BoundaryAwaitExternal       = execution.BoundaryAwaitExternal
	BoundaryBlock               = execution.BoundaryBlock
	InteractionClarification    = execution.InteractionClarification
	InteractionReview           = execution.InteractionReview
	StepExecute                 = execution.StepExecute
	StepReplay                  = execution.StepReplay
	StepUncertain               = execution.StepUncertain
	StepExternalWait            = execution.StepExternalWait
	DelegateSubAgentToolName    = agent.DelegateSubAgentToolName
	ReadStepResultToolName      = agent.ReadStepResultToolName
	ListHistoryMessagesToolName = agent.ListHistoryMessagesToolName
	ProposeMemoryToolName       = agent.ProposeMemoryToolName
	LoadSkillToolName           = agent.LoadSkillToolName
)

const (
	Queued               = execution.Queued
	Running              = execution.Running
	WaitingClarification = execution.WaitingClarification
	NeedsReview          = execution.NeedsReview
	WaitingExternal      = execution.WaitingExternal
	Blocked              = execution.Blocked
	Completed            = execution.Completed
	Failed               = execution.Failed
	Canceled             = execution.Canceled
	ReadOnly             = agent.ReadOnly
	Idempotent           = agent.Idempotent
	Unsafe               = agent.Unsafe
	GoalActive           = execution.GoalActive
	GoalPaused           = execution.GoalPaused
	GoalBlocked          = execution.GoalBlocked
	GoalComplete         = execution.GoalComplete
	GoalFailed           = execution.GoalFailed
	EvaluatorNone        = execution.EvaluatorNone
	EvaluatorCommand     = execution.EvaluatorCommand
	EvaluatorHTTP        = execution.EvaluatorHTTP
	EvaluationPassed     = execution.EvaluationPassed
	EvaluationFailed     = execution.EvaluationFailed
	EvaluationError      = execution.EvaluationError
)

var (
	ErrInvalid   = execution.ErrInvalid
	ErrNotFound  = execution.ErrNotFound
	ErrConflict  = execution.ErrConflict
	ErrLeaseLost = execution.ErrLeaseLost
	ErrNoWork    = execution.ErrNoWork
)

func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
