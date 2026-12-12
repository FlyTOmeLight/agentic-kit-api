# Go SDK

导入 `github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1`。SDK 与 API 同模块发布；私有仓库认证见根目录 README。

身份校验已接入 Forge middleware。用户业务请求必须携带 `x-forge-tenant-id`，可选 `x-forge-project-id`；服务端将验证后的 tenant/project 写入 `access.Scope`，路由末端拒绝空租户。

`NewClient(baseURL, token, httpClient)` 当前要求非空 Bearer token。用户调用应传入 Forge 可验证的用户 API key，并在 HTTP 传输层补齐 `x-forge-tenant-id` 与可选 `x-forge-project-id`。发布、读取版本正文和新任务提交会访问 artifact。API 使用自身配置的 `Tenant.ServiceAPIKey` 传播已核验的 user/tenant/project，并将个人资源归属固定为该用户。入站用户 Bearer、Cookie、CSRF 和 Origin 均不转发。缺 tenant 或 actor 时服务端拒绝远端调用。会话认证示例见 [根 README](../../../README.md#调用接口)。

下面的函数读取草稿，接收调用方已完成身份和租户 Header 装配的客户端；客户端的创建和关闭由调用方负责。

```go
package example

import (
    "context"
    "time"

    sdk "github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1"
)

func ReadAgent(ctx context.Context, client *sdk.Client, agentID string) (*sdk.Agent, error) {
    ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
    defer cancel()
    return client.Agents.Get(ctx, &sdk.GetAgentRequest{ID: agentID})
}
```

实际应用保存 Agent 和 Session ID，后续消息调用 `client.Sessions.SendMessage`。`Idempotency-Key` 在同一 tenant、owner 下去重，不重放其他租户的 Run；应用应为每条新消息生成并保存唯一编号，网络失败重试时复用它。客户端不自动创建编号或重试。需要从某一已完成轮次开新分支时，调用 `client.Sessions.Fork(ctx, &sdk.ForkSessionRequest{SessionID: sessionID, ThroughSeq: &seq})` 创建独立分支会话（若截断轮次有已确认的 LayerFS 沙箱检查点，返回对象同步携带 `RestoreFromSandboxID`，并可在 `ExecutionSpec.SessionID` 中续跑自动恢复）。

创建 Agent 时用 `&agenticv1.PromptSpec{Inline: "系统提示词"}`，或填写同租户共享、当前项目共享的 `ArtifactURI` 和可选 `Defaults`。项目级 Prompt 要求当前项目的读权限。Agent 和子 Agent 的资产 URI 支持固定版本及 `staging`、`preview`、`production` 别名。资产模式下，`SendMessageRequest` 与 `ExecutionSpec` 均可传入本轮的 `PromptVariables` 和 `SubAgentPromptVariables`。子 Agent 变量的键是配置中的 `SubAgentSpec.Name`。同一请求重试时复用变量和幂等键。

`Sessions.SendMessage` 的响应 `Created` 表示是否创建新任务：202 为 true，200 幂等回放为 false。提交成功只代表服务接受任务；通过 `Runs.Get`、`Sessions.ListMessages` 或事件流获取执行结果。

Run 因模型或摘要消费未知进入 Blocked 后，人工可调用 `client.Runs.Unblock(ctx, &sdk.UnblockRunRequest{ID: runID, Epoch: blockedRun.Epoch, Reason: "已核查并接受未知消费，授权重新派发"})`。成功返回 nil，服务端递增 epoch 并重新排队，保留 checkpoint 和已记录用量。该动作可能重复计费，不补写未知 usage。状态、epoch、期限、会话或预算不允许恢复时返回 409；计价失败也不能用此入口解除。重复请求返回 409，响应丢失时先查 Run 与事件，不自动读取新 epoch 后再次批准。恢复 child 不直接恢复 Goal；完成相关核查后还需调用 `POST /internal/v1/goals/{id}/resume` 显式恢复 Goal，完整准入与审计字段见 HTTP 契约。

## Memory

`Client.Memories` 提供 Create、Get、List、Update、Retire、ListVersions 和 GetVersion，支持 OwnerPrivate、租户级 ActorPrivate、项目内 ActorProject 和 ProjectShared。ActorPrivate 使用租户级身份，ActorProject 和 ProjectShared 使用项目级身份（`x-forge-project-id`）。ActorPrivate 和 ActorProject 的 `scope.actor` 可留空或填写当前用户。ProjectShared 的 `scope.actor` 须留空，服务端将 `scope.owner` 设为 `project:<projectID>`，`outputVisibility` 固定为 `Project`。项目级读取需要 `read` 权限，变更需要 `write` 权限。有写权限的项目成员可以维护同一个 ProjectShared 条目，同键重试按调用者隔离。并发创建同主题的 ProjectShared 条目时，未获胜的请求收到 409 `SubjectConflict`。

使用 `ListMemoriesOptions.ScopeKind` 可按作用域筛选。`UpdateMemoryRequest.Restore` 为 `false` 或省略时更新活跃条目，为 `true` 时恢复停用条目。两种操作都需要当前 `ExpectedRevision` 和完整 `Document`。

项目内的聊天和应用执行使用 `Recall` 时，默认合并 ProjectShared 条目并共用 `MaxEntries` 和 `MaxBytes`。将 `MemoryRecallFilter.IncludeProjectShared` 指向 `false` 可排除共享条目。ActorProject 的 `outputVisibility` 默认为 `Private`，项目应用执行只召回标为 `Project` 的条目。

`MemoryRecallFilter.Mode` 留空或设为 `"exact"` 时，查询要求原有词项全部命中。设为 `"hybrid"` 会融合 PostgreSQL 全文排名与英文词项、中文二元组的加权覆盖率。两种模式都要求 `Tags` 和 `Terms` 全部匹配，含汉字的 `Terms` 条件按连续子串匹配。未知模式或 `Off` 携带召回条件时返回 400。同一幂等键变更 `Mode` 返回 409，包括从省略改成显式 `"exact"`。

已部署的数据库按 [Memory 存量 PostgreSQL 升级](../../../docs/memory-evolution-upgrade.md) 迁移。

```go
restored, err := client.Memories.Update(ctx, entry.ID, &sdk.UpdateMemoryRequest{
    IdempotencyKey:   "memory-restore-001",
    ExpectedRevision: entry.Revision,
    Restore:          true,
    Document:         sdk.MemoryDocument{
        // 填写完整的 scope、kind、subjectKey、summary、body 和 source。
    },
})
if err != nil {
    return err
}
```

`IdempotencyKey` 由 SDK 写入必填的 `Idempotency-Key` Header。同一租户和 owner 下，同键同参重试返回首次生效结果，同键不同参或 actor 返回 409。网络超时或 503 后复用原键。

Update 和 Restore 的 revision 不匹配、恢复活跃条目、更新停用条目或改变身份字段都会返回 409。Memory 写操作的 503 状态包括：`MemoryOperationPending`（操作已受理但尚未完成，使用原键重试）、`MemoryUnavailable`（依赖暂不可用，修复后继续原键）、`MemoryOperationOutcomeUnknown`（本地生效提交结果不明，保留原键、原 collection 和原版本身份继续原键处理，不能换键或重建集合）和 `MemoryVersionUnavailable`（归档版本正文不可用，可能来自源版本 410；同样保留原版本身份并交由受控修复）。

`ListVersions` 使用 `ListMemoryVersionsOptions` 的 `AfterRevision` 和 `Limit` 分页；下一页游标取响应的 `NextAfterRevision`，为零表示结束。`GetVersion` 只读取该条目曾生效的归档版本。列表不访问 artifact；未配置归档时列表为空。详情的正文缺失返回 `MemoryVersionUnavailable`。

### 记忆提议

`client.MemoryProposals` 提供 `Create`、`Get`、`List`、`Approve` 和 `Reject`。创建候选时提交完整文档。更新已有条目还需提交 `TargetEntryID` 和 `BaseRevision`。审批时如果条目已变更或停用，提议转为 `Rejected` 并返回 409。

- 个人范围可设置 `AutoApply: true`，发起人与审核人均为当前用户。`ProjectShared` 总是进入 `PendingReview`，项目读权限成员可提交、查看，项目写权限成员可审批，包括审批自己的提议。提议人可用 `Reject` 撤回待审提议。
- `PendingReview` 和 `Applying` 的文档尚未进入召回。归档暂不可用时写请求可能返回 503，此时用原幂等键重试操作，后台也会恢复已受理的操作。操作生效后，提议为 `Approved`，`AppliedEntryID` 和 `AppliedRevision` 指向生效条目。待审提议在评审时若已过期，会转为 `Expired` 并返回 409。
- 创建与评审必须发送 `Idempotency-Key`，`proposal:` 是服务端保留前缀。`List` 支持 `Status`、`ScopeKind`、`TargetEntryID` 和 `Limit`，分页时将 `NextCursor` 传入下一次 `List` 的 `Cursor`。
- `Document.Source.Evidence` 最多 10 条。每条必须引用提议人自己的同租户、同项目 Run。共享提议只接受项目受众的 Application Run。每条可选填一个子引用，`MessageID` 用 `<sessionID>:<seq>` 或 `<seq>`，`StepID` 用步骤 ID，`EventID` 用 `<runID>:<seq>` 或 `<seq>`。服务端提取摘要并按 UTF-8 边界截断至最多 500 字节。

`NewClient` 的第三个参数可以传自定义 `*http.Client`，用于连接池、TLS 和超时设置。SDK 复用 server-go 客户端，以 Resty v3 执行请求并禁用重定向。标准 HTTP Transport 被克隆，不修改原 client；普通 JSON 默认 20 秒超时，传入 HTTP Client 的正超时值会覆盖此默认值。调用方在请求与流结束后调用 client.Close()。Client 可以并发复用。

非 2xx 响应返回 `*github.com/FlyTOmeLight/server-go/errors.Error`，包含 HTTP 状态 `Status`、框架错误编号 `StatusCode`、`Code`、`Message` 和 `RequestID`，可用 `errors.As(err, &apiErr)` 判断。网络错误和 context 取消保留原错误链，可用 `errors.Is` 判断。

`sdk.ModelSpec.ContextWindow` 配置模型窗口；大于零时同时设置正数且小于窗口的 `MaxTokens`，作为输出预留。未配置窗口时使用 128 KiB 输入字节上限；配置窗口时采用 `cjk-weighted-v1` 字符加权估算并预留 256 token 协议开销（不是精确 tokenizer 计数）。`ModelSpec.Stream` 默认启用流式输出（显式设 `false` 可切回非流式），`ModelSpec.InputModalities` 控制首问公网 `https://` 图片/视频直传能力（省略默认支持文本与图片）。提交期已知输入超限返回 HTTP 400、`Code == "ContextBudgetExceeded"`，不会创建 Run；worker 仍会按实际工具定义和当前消息再次检查。

`sdk.AgentConfig` 除静态 HTTP `Tools` 外，还支持 `MCPServers`（标准 Streamable HTTP MCP 源配置）、`Skills`（按需加载的 Artifact `agent-skill` 清单，提交期冻结版本与文件列表，执行期由 worker 暴露内置 `load_skill` 只读工具按需拉取正文）、`SubAgents`（专职子 Agent 引用，提交期冻结版本与单价）与 `SelfDelegate`（根 Run 动态派生子任务）。Run 状态常量导出覆盖完整生命周期（含 `sdk.WaitingExternal` 与 `sdk.Blocked`），等待交互类型导出 `sdk.InteractionKind`（`sdk.InteractionClarification` / `sdk.InteractionReview`）。

`client.Runs.OpenEvents` 返回原始 SSE `io.ReadCloser`。用 `sdk.NewRunEventReader` 接管响应体，逐帧读取并在退出订阅时关闭。用 context 控制订阅时长。

```go
body, err := client.Runs.OpenEvents(ctx, &sdk.OpenRunEventsRequest{ID: runID, LastEventID: after})
if err != nil {
    return err
}
events := sdk.NewRunEventReader(body)
defer events.Close()
for {
    item, err := events.Next()
    if errors.Is(err, io.EOF) {
        break
    }
    if err != nil {
        return err
    }
    if item.Delta != nil {
        log.Printf("%s %s", item.EventType, item.Delta.Delta)
    } else {
        log.Printf("%s %s", item.Event.Kind, item.ID)
    }
    if id := events.LastEventID(); id != "" {
        after = id // 业务处理成功后，保存下一次 OpenEvents 的续传游标。
    }
}
```

`ModelReasoningDelta` 和 `ModelContentDelta` 解码为 `StreamDelta`，无帧 ID。权威事件解码为 `Event`，它的非空 `id: runID:seq` 推进 `LastEventID()`。读到 EOF 时丢弃未结束的帧，单帧上限为 4 MiB。重连由调用方发起。`Live` 默认开启，将其设为指向 `false` 的指针可以只订阅权威事件。正文以 `ModelCompleted` 和 `RunCompleted` 的 `payload.output` 为准。

完整的附件提交、重连、人工恢复与会话分叉流程见 [SDK Reference Demo](../../../examples/sdk-reference/README.md)。

列表方法返回 `sdk.Page[T]`。ID 列表用最后一项 ID 作为下一次的 `After`，消息列表用最后一项 `Seq`；`Limit=0` 使用服务端默认值。详细分页规则、权限和状态码见 [HTTP 契约](../../../docs/api.md)。

## 接口与依赖注入

`Client.Agents`、`Client.Sessions`、`Client.Runs`、`Client.Memories`、`Client.MemoryProposals` 分别是 `AgentAPI`、`SessionAPI`、`RunAPI`、`MemoryAPI`、`MemoryProposalAPI` 接口。业务实现和 server-go SDK（Resty v3）客户端均不导出。调用方可以只接收所需的业务接口，例如：

```go
type Conversation struct {
    sessions sdk.SessionAPI
}

func NewConversation(sessions sdk.SessionAPI) *Conversation {
    return &Conversation{sessions: sessions}
}

// 装配时：conversation := NewConversation(client.Sessions)
// 测试时：传入实现 SessionAPI 的测试替身。
```

调用方若只使用一两个方法，可以在自己的包内定义更小的接口。Client 的业务实现可以并发复用，开始并发调用后不要替换 Client 字段。

## 请求与响应

所有操作接收标准 `context.Context` 和一个操作请求指针；带目标 ID 的方法同时接收单独的 ID 参数。请求对象可以承载路径、query、Header 和 JSON 字段，SDK 按协议分别编码，不将路径和 Header 字段写入 JSON。比如 `Runs.Get(ctx, &sdk.GetRunRequest{ID: runID})`、`Sessions.ListMessages(ctx, &sdk.ListMessagesRequest{SessionID: sessionID, ListMessagesOptions: sdk.ListMessagesOptions{After: 10, Limit: 50}})`、`Memories.Update(ctx, memoryID, &sdk.UpdateMemoryRequest{IdempotencyKey: key, ExpectedRevision: revision, Document: document})`。

普通查询返回领域对象或分页结果；没有响应 body 的操作返回 `error`。提交消息和执行返回包含领域结果与 `Created` 的操作响应。事件流使用 `OpenEvents(ctx, &sdk.OpenRunEventsRequest{ID: runID, LastEventID: "runID:seq"})`，调用方负责关闭返回的 `io.ReadCloser`。

错误类型复用 `server-go/errors.Error`，普通 JSON 请求直接使用框架 `sdk.Complete` 处理网络、取消、解码和 HTTP 失败。客户端额外拒绝重定向，避免把认证信息带到其他地址。

## 受信任应用执行

`Client.Executions` 提供 Submit、CheckLease 与 ReadSkillFile，使用 SubmitExecutionRequest / ExecutionSpec / Scope 与 ReadSkillFileRequest / SkillFileContent。先通过 Agents 创建并发布定义，再调用 Executions.Submit；同一应用任务跨轮复用 Session。Submit 的幂等键与不可变快照重试语义和服务端一致。内部 execution/goal/lease 路由仅在配置 propagation 服务白名单时注册，由 Forge `MiddlewareInternalPropagation` 校验服务 Authorization 及目标身份；调用方需携带 `x-impersonate-target-tenant-id`、`x-impersonate-target-user-id` 和可选 `x-impersonate-target-project-id`，并使 ExecutionSpec 的 tenant/project 与已验证 scope 一致。浏览器用户不得持有服务凭据。Run.Scope 记录提交时的业务上下文，不替代每次敏感操作的动态授权。`Executions.ReadSkillFile` 对应 `POST /internal/v1/worker/runs/{id}/skills/read`，仅在服务端配置 `[Worker].AllowedServices` 时注册，供 worker 凭有效任务租约按需读取冻结 Skill 文件。

`Executions.AccessAttachment(ctx, &sdk.AccessRunAttachmentRequest{ID: runID, WorkerID: workerID, Epoch: epoch, ArtifactURI: uri})` 凭活动租约访问 Run 中已冻结的 Artifact 文件。需启用 API 的 `[Attachments].ArtifactDirectEnabled`，并使用有 Worker 访问权限的服务凭据。

- `Mode` 默认为 `auto`。若返回 `Delivery == "url"`，在 `ExpiresAt` 前使用该 `URL`。URL 含临时访问权限，应按凭据处理。
- 指定 `Mode: "inline"` 时，返回 `Delivery == "inline"` 和 `Data` 原始字节。PDF 与未获公网签名授权的存储也使用此模式。SDK 从 HTTP 响应流读取，校验媒体类型以及长度头和实际字节数，单次最多 20 MiB。SDK 关闭 HTTP 响应体。

## 沙箱检查点恢复

沙箱路由仅在配置 `Sandbox.AllowedServices` 并装配服务认证时注册；申请的 tenant/owner 来自可信调用方请求体，不从 Forge 用户 scope 推导。`Sandboxes.Acquire` 的 `RequiredSave` 开启必要保存保护；`RestoreFromSandboxID` 指定已保存、销毁的来源沙箱。服务端依据新 Run 冻结的 Sandbox 文件系统配置校验来源和 Profile；SDK 不接受检查点目录路径。恢复成功后才返回 Active 和 lease，`Sandbox.ResumeCheckpoint` 返回实际恢复的检查点。

释放返回 SaveBlocked 表示保存尚未完成，需查询到 Destroyed 和非空 SavedCheckpoint 后才能作为恢复来源。同一申请重试保留 requestKey；修改恢复来源必须使用新请求键。当前实现与本地验证范围见仓库 `docs/sandbox-center/layerfs-save-verification.md`。

## 受限浏览器

使用 `ToolsetBrowser` 和可选 `BrowserPolicy` 配置 Agent。受信任应用执行提交 Sandbox 工作区。`AcquireSandboxRequest.BrowserEnabled` 申请浏览器镜像，检查响应的 `Sandbox.BrowserEnabled`，并使用 `Lease.ID` 和 `Lease.SandboxGeneration` 执行动作。

```go
result, err := client.Sandboxes.BrowserAction(ctx, &agenticv1.BrowserActionRequest{
    ID:             sandbox.ID,
    LeaseID:        lease.ID,
    Generation:     lease.SandboxGeneration,
    RequestKey:     "navigate-1",
    Action:         "navigate",
    Params:         json.RawMessage(`{"url":"https://example.com"}`),
    TimeoutSeconds: 30,
})
```

`BrowserAction` 使用独立请求期限，调用方传入的 `ctx` 仍可提前取消。若返回 `err` 和 `Status == SandboxOpUnknown` 的非空结果，使用 `OperationID` 调用 `GetOperation`。已经完成的 `SandboxOperation.Output` 可解码为浏览器动作回执。`Correctable` 为真且 `SideEffect` 为假时，可以按错误提示修正参数后使用新请求键执行。截图回执的 `Artifact.Path` 指向 `/workspace/.browser-screenshots/` 中的权威文件，`DisplayPath` 可选，指向工作区子目录中的展示副本。动作参数见[浏览器接口](../../../docs/api.md#受限浏览器)，运行时升级见[浏览器开闸](../../../docs/sandbox-center/browser-rollout.md)。

## 布局迁移

旧导入路径 `github.com/FlyTOmeLight/agentic-kit-api/sdk` 已移除，改用 `github.com/FlyTOmeLight/agentic-kit-api/sdk/go/agenticv1`。可用 `sdk` 别名保留调用代码的类型前缀；业务路径和成功响应字段保持原契约；错误采用框架的平铺格式，详见上文错误处理。框架客户端的传输资源由 Client.Close 释放，调用方须在全部请求与事件流结束后关闭。

## 提交附件

将 `[]agenticv1.Attachment` 传入 `SendMessageRequest.Attachments` 或
`ExecutionSpec.Attachments`，并保留原始顺序重试同一个幂等键。会话消息中的
`Attachments` 为已冻结的输入引用，`Artifacts` 为工具生成的文件记录。
详见 [附件与文件索引契约](../../../docs/api.md#附件与文件索引)。

## 灰度与 Prompt 统计

用 `client.Agents.UpdateAgentRollout` 传入 Agent ID、当前 ExpectedRolloutRevision 和 0 到 100 的 CanaryWeight。首次可设 CreateCanaryFromPublished 并提供 PromptOverride，后续使用响应中 Agent.RolloutRevision 调权。晋升设 PromoteCanary，回滚设权重为 0。已有候选归零时可设置 ForceMigrateActiveSessions，将没有活动 Run 或 Active Goal 的 canary 会话迁回主版本。其余会话与分叉保留 PinnedAgentVersion 和 RoutingBucket。应用提交将 AgentVersion 设为 0 即可自动路由，指定不同于会话固定版本的正数会返回 409。

使用 `CreateCanaryFromPublished` 切换资产 Prompt 时，`PromptOverride` 和 `SubAgentPromptOverrides` 中的 `Defaults` 为 nil 表示继承。主 Agent 使用已发布版本的默认值，子 Agent 使用挂载 Prompt 的默认值，未配置挂载 Prompt 时使用子 Agent 的固定版本或当前发布版本。设置非 nil 的 map 会整体替换默认值，传 `map[string]any{}` 可清空。默认值与目标 Schema 不兼容时返回 400，其余必填变量在提交时提供。

受信任应用调用 `client.Executions.GetPromptMetrics(ctx, &sdk.GetPromptMetricsRequest{ArtifactID: id})` 获取分组统计。Since 和 Until 接受 RFC3339 字符串，默认最近七天。项目及租户限制见[接口契约](../../../docs/api.md#prompt-运行统计)。
