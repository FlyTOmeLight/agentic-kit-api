package durable

import (
	"context"
	"encoding/json"
	"net/url"
	"path"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/FlyTOmeLight/agentic-kit-api/internal/mediaurl"
	"github.com/FlyTOmeLight/agentic-kit-api/internal/table"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/access"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/agent"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/browserpolicy"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/contextbuilder"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/execution"
	"github.com/FlyTOmeLight/agentic-kit-api/pkg/memory"
)

// MemoryRecaller reads active memory entries inside the submission
// transaction. Implementations live outside pkg/durable; a nil recaller
// keeps every submission MemoryOff.
type MemoryRecaller interface {
	RecallTx(
		ctx context.Context,
		tx *gorm.DB,
		scope memory.Scope,
		audience memory.OutputAudience,
		agentID string,
		query string,
		filter memory.RecallFilter,
	) ([]memory.Entry, error)
}

func validEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https") && u.User == nil &&
		u.Fragment == ""
}

// PrepareChatSubmission compiles a chat run snapshot from a prefetched
// published config; the closure only reads conversation history inside the
// caller transaction and never queries agent tables or remote stores. The
// given recaller is used when the submission selects Recall; nil keeps every
// submission MemoryOff.
func PrepareChatSubmission(
	config agent.AgentConfig,
	agentID string,
	version int64,
	recaller MemoryRecaller,
) PrepareSubmission {
	return func(
		ctx context.Context,
		tx *gorm.DB,
		facts execution.SubmissionFacts,
	) (execution.PreparedSubmission, error) {
		if len(config.SubAgents) != len(facts.SubAgents) ||
			len(config.Skills) != len(facts.Skills) ||
			agent.RequiresFilesystem(config.Toolsets) || anySubAgentRequiresFilesystem(facts.SubAgents) ||
			anySubAgentHasMemoryToolset(facts.SubAgents) {
			return execution.PreparedSubmission{}, ErrInvalid
		}
		spec := execution.CompileRunSpec(
			config,
			agentID,
			version,
			facts.Query,
			facts.SystemInstruction,
			facts.PromptManifest,
			nil,
			nil,
			facts.Attachments...,
		)
		spec.DirectArtifactAttachments = facts.ExecutionSpec.DirectArtifactAttachments
		spec.PricingSnapshot = facts.PricingSnapshot
		spec.Skills = execution.CloneSkills(facts.Skills)
		spec.SubAgents = execution.CloneSubAgents(facts.SubAgents)
		if err := precheckSubAgentSkillBudgets(spec.SubAgents, facts.ContextPolicyVersion); err != nil {
			return execution.PreparedSubmission{}, err
		}
		history, baseSummary, err := loadConversationHistory(tx, facts.Owner, facts.SessionID)
		if err != nil {
			return execution.PreparedSubmission{}, err
		}
		spec.History = legacyHistory(history)
		snapshot, err := freezeContext(ctx, tx, recaller, facts, spec, history, baseSummary)
		if err != nil {
			return execution.PreparedSubmission{}, err
		}
		return execution.PreparedSubmission{
			Spec: spec,
			UserMessage: execution.Message{
				Role:        "user",
				Content:     facts.Query,
				Attachments: slices.Clone(spec.Attachments),
			},
			ContextSnapshot: snapshot,
		}, nil
	}
}

// PrepareApplicationSubmission compiles an application run snapshot from a
// prefetched config; toolset/filesystem consistency depends only on the spec.
// The given recaller is used when the submission selects Recall; nil keeps
// every submission MemoryOff.
func PrepareApplicationSubmission(
	config agent.AgentConfig,
	agentID string,
	version int64,
	recaller MemoryRecaller,
) PrepareSubmission {
	return func(
		ctx context.Context,
		tx *gorm.DB,
		facts execution.SubmissionFacts,
	) (execution.PreparedSubmission, error) {
		input := facts.ExecutionSpec
		attachments := facts.Attachments
		if attachments == nil {
			attachments = input.Attachments
		}
		if len(config.SubAgents) != len(facts.SubAgents) ||
			len(config.Skills) != len(facts.Skills) || anySubAgentHasMemoryToolset(facts.SubAgents) {
			return execution.PreparedSubmission{}, ErrInvalid
		}
		spec := execution.CompileRunSpec(
			config,
			agentID,
			version,
			input.Query,
			facts.SystemInstruction,
			facts.PromptManifest,
			input.Scope,
			input.Filesystem,
			attachments...)
		spec.DirectArtifactAttachments = input.DirectArtifactAttachments
		spec.PricingSnapshot = facts.PricingSnapshot
		spec.Skills = execution.CloneSkills(facts.Skills)
		spec.SubAgents = execution.CloneSubAgents(facts.SubAgents)
		if spec.UsesBrowser() && (spec.Filesystem == nil || spec.Filesystem.Provider != "Sandbox" ||
			!browserpolicy.ValidWorkspace(spec.Filesystem.Workspace)) {
			return execution.PreparedSubmission{}, ErrInvalid
		}
		needsFilesystem := agent.RequiresFilesystem(spec.Toolsets) ||
			anySubAgentRequiresFilesystem(facts.SubAgents)
		if needsFilesystem {
			if spec.Filesystem == nil || spec.Filesystem.Validate() != nil ||
				(spec.Filesystem.Provider != "AIO" && spec.Filesystem.Provider != "Sandbox") ||
				!validEndpoint(spec.Filesystem.URL) ||
				spec.Filesystem.TokenEnv == "" ||
				!strings.HasPrefix(spec.Filesystem.Workspace, "/") {
				return execution.PreparedSubmission{}, ErrInvalid
			}
			if spec.Filesystem.Provider == "AIO" &&
				(spec.Filesystem.ProfileID != "" || spec.Filesystem.RestoreFromSandboxID != "") {
				return execution.PreparedSubmission{}, ErrInvalid
			}
			if spec.Filesystem.Provider == "Sandbox" && spec.Filesystem.RestoreFromSandboxID == "" {
				if err := bindForkRestoreCheckpoint(
					tx,
					facts.Owner,
					facts.SessionID,
					spec.Filesystem,
				); err != nil {
					return execution.PreparedSubmission{}, err
				}
			}
		} else if spec.Filesystem != nil {
			return execution.PreparedSubmission{}, ErrInvalid
		}
		if err := precheckSubAgentSkillBudgets(spec.SubAgents, facts.ContextPolicyVersion); err != nil {
			return execution.PreparedSubmission{}, err
		}
		history, baseSummary, err := loadConversationHistory(tx, facts.Owner, facts.SessionID)
		if err != nil {
			return execution.PreparedSubmission{}, err
		}
		spec.History = legacyHistory(history)
		snapshot, err := freezeContext(ctx, tx, recaller, facts, spec, history, baseSummary)
		if err != nil {
			return execution.PreparedSubmission{}, err
		}
		return execution.PreparedSubmission{
			Spec: spec,
			UserMessage: execution.Message{
				Role:        "user",
				Content:     input.Query,
				Attachments: slices.Clone(spec.Attachments),
			},
			ContextSnapshot: snapshot,
		}, nil
	}
}

func anySubAgentRequiresFilesystem(subAgents []execution.SubAgentSnapshot) bool {
	for _, sub := range subAgents {
		if agent.RequiresFilesystem(sub.Toolsets) {
			return true
		}
	}
	return false
}

func anySubAgentHasMemoryToolset(subAgents []execution.SubAgentSnapshot) bool {
	for _, sub := range subAgents {
		if slices.Contains(sub.Toolsets, agent.ToolsetMemory) {
			return true
		}
	}
	return false
}

// bindForkRestoreCheckpoint auto-binds a forked session's LayerFS restore
// source into the frozen run spec until the branch has a workspace of its own.
func bindForkRestoreCheckpoint(
	tx *gorm.DB,
	owner, sessionID string,
	filesystem *execution.FilesystemBinding,
) error {
	var sessionRow table.Session
	if err := table.TenantQuery(tx.Statement.Context, tx).
		Select("parent_session_id", "restore_from_sandbox_id", "restore_from_profile_id").
		Where("id = ? AND owner_id = ?", sessionID, owner).
		Take(&sessionRow).Error; err != nil {
		return recordError(err)
	}
	if sessionRow.ParentSessionID == "" {
		return nil
	}
	var ownInFlight int64
	if err := tx.Raw(
		`SELECT COUNT(*)
		 FROM durable_run AS r
		 JOIN durable_run_environment AS e ON e.run_id = r.id AND e.run_epoch = r.epoch
		 WHERE r.session_id = ? AND r.owner_id = ?
		   AND e.status IN (?, ?)`,
		sessionID, owner, EnvironmentPreparing, EnvironmentActive,
	).Scan(&ownInFlight).Error; err != nil {
		return err
	}
	if ownInFlight > 0 {
		return ErrConflict
	}
	var ownWorkspace int64
	if err := tx.Raw(
		`SELECT COUNT(*)
		 FROM durable_run AS r
		 JOIN durable_run_environment AS e ON e.run_id = r.id AND e.run_epoch = r.epoch
		 WHERE r.session_id = ? AND r.owner_id = ? AND e.sandbox_id <> ''
		   AND (
			(e.status = ? AND (
				? OR r.spec->'filesystem'->'persistWorkspace' = 'true'::jsonb
				OR COALESCE(r.spec->'filesystem'->>'restoreFromSandboxId', '') <> '' OR r.goal_id <> ''))
			OR (e.status = ? AND e.saved_checkpoint <> '')
		   )`,
		sessionID, owner, EnvironmentIdle, sessionRow.RestoreFromSandboxID != "", EnvironmentReleased,
	).Scan(&ownWorkspace).Error; err != nil {
		return err
	}
	if ownWorkspace > 0 {
		filesystem.PersistWorkspace = true
		return nil
	}
	if sessionRow.RestoreFromSandboxID == "" {
		return nil
	}
	ws := path.Clean(filesystem.Workspace)
	if ws != "/workspace" && !strings.HasPrefix(ws, "/workspace/") {
		return ErrConflict
	}
	reqProfile := filesystem.ProfileID
	if reqProfile == "" {
		reqProfile = "coding"
	}
	if sessionRow.RestoreFromProfileID != "" && reqProfile != sessionRow.RestoreFromProfileID {
		return ErrConflict
	}
	filesystem.RestoreFromSandboxID = sessionRow.RestoreFromSandboxID
	filesystem.PersistWorkspace = true
	return nil
}

// loadConversationHistory returns complete stored turns oldest first. A Run is
// one turn: its User message, assistant decisions and paired tool results stay
// together. Incomplete turns are omitted rather than injecting orphan calls.
func loadConversationHistory(tx *gorm.DB, owner, session string) ([]contextbuilder.MessageGroup, string, error) {
	var sessionRow table.Session
	ctx := tx.Statement.Context
	if err := table.TenantQuery(ctx, tx).
		Select("compacted_summary", "compacted_through_seq").
		Where("id = ? AND owner_id = ?", session, owner).
		Take(&sessionRow).Error; err != nil {
		return nil, "", recordError(err)
	}

	tenantFilter := ""
	if scope, scoped := access.FromContext(ctx); scoped {
		tenantFilter = scope.TenantID
	}
	type storedMessageRow struct {
		Seq              int64
		RunID            string
		Message          execution.Message `gorm:"serializer:json"`
		CrossedWatermark bool
	}
	var stored []storedMessageRow
	if err := tx.Table("agent_message AS m").
		Select(
			"m.seq, m.run_id, m.message, "+
				"EXISTS (SELECT 1 FROM agent_message AS prev WHERE prev.session_id = m.session_id AND prev.run_id = m.run_id AND prev.seq <= ?) AS crossed_watermark",
			sessionRow.CompactedThroughSeq,
		).
		Joins("JOIN durable_run AS r ON r.id = m.run_id").
		Where(
			"m.session_id = ? AND m.seq > ? AND r.owner_id = ? AND (? = '' OR r.tenant_id = ?)",
			session, sessionRow.CompactedThroughSeq, owner, tenantFilter, tenantFilter,
		).
		Order("m.seq").
		Find(&stored).
		Error; err != nil {
		return nil, "", err
	}
	if len(stored) == 0 {
		return nil, sessionRow.CompactedSummary, nil
	}
	boundaryRuns := make(map[string]bool)
	if sessionRow.CompactedThroughSeq > 0 {
		for _, message := range stored {
			if message.CrossedWatermark {
				boundaryRuns[message.RunID] = true
			}
		}
	}
	var runOrder []string
	byRun := make(map[string][]execution.Message)
	for _, message := range stored {
		if _, seen := byRun[message.RunID]; !seen {
			runOrder = append(runOrder, message.RunID)
		}
		byRun[message.RunID] = append(byRun[message.RunID], message.Message)
	}
	groups := make([]contextbuilder.MessageGroup, 0, len(runOrder))
	for _, runID := range runOrder {
		if group, ok := completeHistoryGroup(runID, byRun[runID], boundaryRuns[runID]); ok {
			groups = append(groups, group)
		}
	}
	return groups, sessionRow.CompactedSummary, nil
}

func completeHistoryGroup(
	runID string,
	messages []execution.Message,
	allowAssistantStart bool,
) (contextbuilder.MessageGroup, bool) {
	if len(messages) == 0 {
		return contextbuilder.MessageGroup{}, false
	}
	role := messages[0].Role
	if role != "user" && !(allowAssistantStart && role == "assistant") {
		return contextbuilder.MessageGroup{}, false
	}
	group := contextbuilder.MessageGroup{
		Source:   contextbuilder.Source{Kind: contextbuilder.SourceHistory, ID: runID},
		Messages: make([]contextbuilder.Message, len(messages)),
	}
	for i, message := range messages {
		group.Messages[i] = contextbuilder.Message{
			Role:        contextbuilder.Role(message.Role),
			Content:     message.Content,
			ToolCalls:   contextToolCalls(message.ToolCalls),
			ToolCallID:  message.ToolCallID,
			Attachments: contextAttachments(message.Attachments),
		}
	}
	if err := contextbuilder.ValidateGroup(group.Messages); err != nil {
		return contextbuilder.MessageGroup{}, false
	}
	for index := range group.Messages {
		message := &group.Messages[index]
		if message.ToolCallID != "" {
			message.ToolCallID = runID + ":" + message.ToolCallID
		}
		for callIndex := range message.ToolCalls {
			message.ToolCalls[callIndex].ID = runID + ":" + message.ToolCalls[callIndex].ID
		}
	}
	return group, true
}

// legacyHistory keeps the flat user/final view consumed by the current worker.
// A group without a final assistant reply contributes nothing to the legacy
// view; tool calls and tool results live only in ContextSnapshot until the
// worker adapter switches to building model input from that snapshot.
func legacyHistory(groups []contextbuilder.MessageGroup) []execution.Message {
	var history []execution.Message
	for _, group := range groups {
		var user *execution.Message
		var final *execution.Message
		for _, message := range group.Messages {
			switch {
			case message.Role == contextbuilder.RoleUser:
				value := execution.Message{Role: string(message.Role), Content: message.Content}
				for _, a := range message.Attachments {
					value.Attachments = append(value.Attachments, execution.Attachment{
						ID:          a.ID,
						Kind:        execution.AttachmentKind(a.Kind),
						URI:         a.URI,
						Name:        a.Name,
						MediaType:   a.MediaType,
						SizeBytes:   a.SizeBytes,
						ArtifactURI: a.ArtifactURI,
					})
				}
				user = &value
			case message.Role == contextbuilder.RoleAssistant && len(message.ToolCalls) == 0:
				value := execution.Message{Role: string(message.Role), Content: message.Content}
				final = &value
			}
		}
		if user != nil && final != nil {
			history = append(history, *user, *final)
		}
	}
	return history
}

func memoryModeFromSelection(
	selection memory.Selection,
	materials []contextbuilder.ContextBlock,
) contextbuilder.MemoryMode {
	if selection != memory.SelectionRecall {
		return contextbuilder.MemoryOff
	}
	if len(materials) == 0 {
		return contextbuilder.MemoryEmpty
	}
	return contextbuilder.MemoryRecall
}

func freezeContextWithoutRecall(
	spec execution.Spec,
	history []contextbuilder.MessageGroup,
	selection memory.Selection,
) (execution.ContextSnapshot, error) {
	return freezeContextMaterials(spec, history, "", selection, nil, nil, "")
}

func freezeContext(
	ctx context.Context,
	tx *gorm.DB,
	recaller MemoryRecaller,
	facts execution.SubmissionFacts,
	spec execution.Spec,
	history []contextbuilder.MessageGroup,
	baseSummary string,
) (execution.ContextSnapshot, error) {
	materials, err := recallMaterials(ctx, tx, recaller, facts)
	if err != nil {
		return execution.ContextSnapshot{}, err
	}
	files, err := loadSessionFileIndex(
		tx, facts.Owner, facts.SessionID, spec.Filesystem,
		facts.GoalID != "" || facts.ExecutionSpec.GoalID != "",
	)
	if err != nil {
		return execution.ContextSnapshot{}, err
	}
	return freezeContextMaterials(
		spec,
		history,
		baseSummary,
		facts.Memory,
		materials,
		files,
		facts.ContextPolicyVersion,
	)
}

// recallMaterials reads the active projection for a Recall submission inside
// the accept transaction. An empty result is a distinct Empty fact, not a
// fallback; Off never reads memory.
func recallMaterials(
	ctx context.Context,
	tx *gorm.DB,
	recaller MemoryRecaller,
	facts execution.SubmissionFacts,
) ([]contextbuilder.ContextBlock, error) {
	if facts.Memory != memory.SelectionRecall {
		return nil, nil
	}
	if recaller == nil {
		return nil, ErrInvalid
	}
	agentID := facts.SessionAgentID
	audience := memory.AudiencePrivate
	if facts.Kind == execution.SubmitApplication {
		if facts.ExecutionSpec.Scope == nil || facts.ExecutionSpec.Scope.TenantID == "" ||
			facts.ExecutionSpec.Scope.ActorID == "" {
			return nil, memory.ErrForbidden
		}
		agentID = facts.ExecutionSpec.AgentID
		if facts.ExecutionSpec.Scope.ProjectID != "" {
			audience = memory.AudienceProject
		}
	}
	scope := memoryScopeFromFacts(ctx, facts)
	entries, err := recaller.RecallTx(ctx, tx, scope, audience, agentID, facts.Query, facts.MemoryFilter)
	if err != nil {
		return nil, err
	}
	blocks := make([]contextbuilder.ContextBlock, len(entries))
	for i := range entries {
		blocks[i] = memoryBlock(&entries[i])
	}
	return blocks, nil
}

func memoryScopeFromFacts(ctx context.Context, facts execution.SubmissionFacts) memory.Scope {
	requestScope, _ := access.FromContext(ctx)
	ownerScope := memory.Scope{
		Kind: memory.ScopeOwnerPrivate, Owner: facts.Owner,
		Tenant: requestScope.TenantID, Project: requestScope.ProjectID,
	}
	if facts.Kind != execution.SubmitApplication {
		return ownerScope
	}
	scope := facts.ExecutionSpec.Scope
	if scope.ProjectID == "" {
		return memory.Scope{
			Kind:   memory.ScopeActorPrivate,
			Owner:  facts.Owner,
			Tenant: scope.TenantID,
			Actor:  scope.ActorID,
		}
	}
	return memory.Scope{
		Kind:    memory.ScopeActorProject,
		Owner:   facts.Owner,
		Tenant:  scope.TenantID,
		Project: scope.ProjectID,
		Actor:   scope.ActorID,
	}
}

func memoryBlock(entry *memory.Entry) contextbuilder.ContextBlock {
	body := entry.Body
	var text string
	if err := json.Unmarshal(body, &text); err != nil || text == "" {
		text = string(body)
	}
	version := ""
	if ref := entry.ActiveVersionRef; ref != nil {
		version = ref.VersionURI
	}
	return contextbuilder.ContextBlock{
		Source: contextbuilder.Source{
			Kind:     contextbuilder.SourceMemory,
			ID:       entry.ID,
			Revision: entry.Revision,
			Version:  version,
		},
		Content:  "[" + string(entry.Kind) + "] " + entry.Summary + "\n" + text,
		Priority: memoryPriority(entry.Kind),
	}
}

func memoryPriority(kind memory.Kind) int {
	switch kind {
	case memory.KindProcedure:
		return 3
	case memory.KindPreference:
		return 2
	default:
		return 1
	}
}

func resolveContextPolicy(version string) (string, error) {
	switch version {
	case "", contextbuilder.PolicyVersionV4:
		return contextbuilder.PolicyVersionV4, nil
	case contextbuilder.PolicyVersionV5:
		return version, nil
	default:
		return "", ErrInvalid
	}
}

func freezeContextMaterials(
	spec execution.Spec,
	history []contextbuilder.MessageGroup,
	baseSummary string,
	selection memory.Selection,
	materials []contextbuilder.ContextBlock,
	files []contextbuilder.FileIndexEntry,
	policyVersion string,
) (execution.ContextSnapshot, error) {
	version, err := resolveContextPolicy(policyVersion)
	if err != nil {
		return execution.ContextSnapshot{}, err
	}
	budget := contextbuilder.Budget{MaxInputBytes: 128 * 1024, MaxToolResultBytes: 16 * 1024}
	if spec.Model.ContextWindow > 0 {
		if spec.Model.MaxTokens == nil {
			return execution.ContextSnapshot{}, ErrInvalid
		}
		budget.ContextWindow = spec.Model.ContextWindow
		budget.OutputReserve = int64(*spec.Model.MaxTokens)
		budget.MaxInputBytes = 0
		budget.ProtocolOverheadTokens = 256
		budget.CounterVersion = contextbuilder.CJKWeightedCounterVersion
		budget.MaxToolResultBytes = max(128, min(budget.MaxToolResultBytes, budget.InputTokenLimit()/2))
	}
	files = slices.Clone(files)
	for i := range files {
		if files[i].Source == "attachment" {
			files[i].URI = mediaurl.RedactAttachmentCredentials(files[i].URI)
		}
	}
	snapshot := contextbuilder.Snapshot{
		MemoryMode: memoryModeFromSelection(selection, materials),
		Materials: contextbuilder.FrozenMaterials{
			SystemInstruction:         spec.SystemPrompt,
			BaseSummary:               baseSummary,
			Tools:                     contextTools(spec.Tools),
			Memory:                    materials,
			History:                   history,
			FileIndex:                 files,
			Skills:                    contextSkills(spec.Skills),
			DirectArtifactAttachments: spec.DirectArtifactAttachments,
		},
		Policy: contextbuilder.Policy{
			Version:               version,
			KeepFullToolResults:   contextbuilder.DefaultKeepFullToolResults,
			KeepRecentToolResults: contextbuilder.DefaultKeepRecentToolResults,
		},
		Budget: budget,
	}
	counter, err := contextbuilder.ResolveCounter(budget.CounterVersion)
	if err != nil {
		return execution.ContextSnapshot{}, err
	}
	if _, err = contextbuilder.Build(contextbuilder.BuildInput{
		FrozenMaterials: snapshot.Materials,
		CurrentTurn: []contextbuilder.Message{
			{
				Role:        contextbuilder.RoleUser,
				Content:     spec.Query,
				Attachments: contextAttachments(spec.Attachments),
			},
		},
		DirectArtifactAttachments: spec.DirectArtifactAttachments,
		DirectModalities:          spec.Model.InputModalities,
		Policy:                    snapshot.Policy,
		Budget:                    budget,
		Counter:                   counter,
	}); err != nil {
		return execution.ContextSnapshot{}, err
	}
	envelope, err := contextbuilder.EncodeSnapshot(snapshot)
	if err != nil {
		return execution.ContextSnapshot{}, err
	}
	return execution.ContextSnapshot{
		Format:        envelope.Format,
		PolicyVersion: envelope.PolicyVersion,
		Digest:        envelope.Digest,
		Payload:       envelope.Payload,
	}, nil
}

func contextSkills(skills []execution.SkillSnapshot) []contextbuilder.SkillSummary {
	if len(skills) == 0 {
		return nil
	}
	out := make([]contextbuilder.SkillSummary, len(skills))
	for i, skill := range skills {
		files := make([]string, len(skill.Files))
		for j, f := range skill.Files {
			files[j] = f.Path
		}
		out[i] = contextbuilder.SkillSummary{
			Name:        skill.Name,
			Description: skill.Description,
			EntryPath:   skill.EntryPath,
			Files:       files,
		}
	}
	return out
}

func precheckSubAgentSkillBudgets(subAgents []execution.SubAgentSnapshot, policyVersion string) error {
	for _, sub := range subAgents {
		if len(sub.Skills) == 0 {
			continue
		}
		probe := execution.Spec{
			AgentID:       sub.AgentID,
			ConfigVersion: sub.ConfigVersion,
			Query:         "subtask",
			SystemPrompt:  sub.SystemPrompt,
			Model:         sub.Model,
			Tools:         sub.Tools,
			MCPServers:    sub.MCPServers,
			Skills:        sub.Skills,
			Toolsets:      sub.Toolsets,
			MaxTurns:      sub.MaxTurns,
		}
		if _, err := freezeContextMaterials(
			probe,
			nil,
			"",
			memory.SelectionOff,
			nil,
			nil,
			policyVersion,
		); err != nil {
			return err
		}
	}
	return nil
}

func contextTools(tools []agent.ToolSpec) []contextbuilder.ToolDefinition {
	definitions := make([]contextbuilder.ToolDefinition, len(tools))
	for i, tool := range tools {
		definitions[i] = contextbuilder.ToolDefinition{
			Name:        tool.Name,
			Description: tool.Description,
			Parameters:  tool.Parameters,
		}
	}
	return definitions
}

func contextToolCalls(calls []execution.ToolCall) []contextbuilder.ToolCall {
	converted := make([]contextbuilder.ToolCall, len(calls))
	for i, call := range calls {
		converted[i] = contextbuilder.ToolCall{
			ID:        call.ID,
			Name:      call.Name,
			Arguments: call.Arguments,
		}
	}
	return converted
}
