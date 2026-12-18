# Agent 长任务恢复设计

## 解决的问题

原代码的 `startBackgroundRun` 在服务进程内启动 goroutine，`context.WithoutCancel` 只移除了 HTTP 请求取消传播。旧 Runner 的 DB checkpoint 在工具中断、用户澄清时保存，不能据此承诺任意重启后的恢复。

当前实现将任务、模型决策、工具结果和用户交互状态持久化，由独立 worker 领取。Agent 执行使用 Eino ADK `ChatModelAgent + Runner`；平台通过 middleware 与 `CheckPointStore` 接入业务存储，不再自行维护 ReAct 循环。恢复单位是 Eino checkpoint 与已提交的工具结果。

## 数据与职责

```text
客户端 → API → PostgreSQL durable_run / durable_step / durable_event
                    ↑                           ↓
              worker 领取执行             Outbox relay → Redis Streams（权威唤醒）
                    └─────────（可选）─────────→ Redis Live Stream（瞬态 token/thinking 增量）
                                                ↓
客户端 ← API SSE ← 数据库权威事件回放 + Redis 唤醒与瞬态增量转发
```

- agent / agent_version：可编辑草稿与不可变发布版本指针（已发布正文存于 `artifact-go`）。revision 检测并发编辑，发布在 Agent 行锁下递增版本号。
- agent_session / agent_message：独立会话和消息记录；消息 seq 在会话行锁下递增。
- durable_run：不可变执行配置、输入、Eino checkpoint、当前状态、等待交互（waiting_step / waiting_kind）、期限、执行者、epoch 与内部链路上下文 `trace_parent`（仅用于跨进程 W3C `traceparent` 串联，`json:"-"` 不对外暴露）。
- durable_step：工具执行前的意图、输入摘要、重试策略、执行结果。操作编号是 runID:stepID，重试不改变。
- durable_event：与状态同事务写入的事件，也是 Outbox。Redis 仅承载唤醒通知与可选的瞬态 token/thinking 增量，数据库是权威事件与最终正文来源。

API 仓库拥有共享持久化包，worker 只调用其中的状态变更方法。持久化访问统一由 GORM 管理；领取使用 Locking 子句，事件计数用 Updates 与 Returning 子句递增并取回；事件写入仍在同一事务。表结构、约束与索引由 internal/table 中的领域模型定义，`internal/schema.Init` 在事务中执行 AutoMigrate，由 `service.Build` 在接收请求前调用，不再提供迁移 CLI 或历史升级。数据库时钟和数值递增通过 gorm.Expr 表达，事务级 advisory lock 通过 GORM Exec 调用。数据库时间决定执行权期限，避免多个 worker 的本地时钟差异影响领取判断。

## 会话提交与记录

带 Artifact 附件的请求先校验用户、租户、项目和项目读权限，再按原始请求查找已接受的 Run。新请求才解析附件并固定文件版本。附件按原始顺序计入幂等摘要，省略附件时沿用原有摘要。接受事务按 tenant、owner 和 request key 获取事务锁，再锁定会话。会话已有活动任务时拒绝新提交。接受时冻结配置、会话历史及独立于压缩游标的文件索引，并一同写入 Run、User 消息和 RunQueued 事件。

worker 在任务行锁与 epoch 校验之后保存执行结果。模型决策、工具结果、澄清回答和最终回复分别与其状态、事件同事务写入消息表。`FinishStepWithArtifacts` 将文件记录写入同一条 Tool 消息。恢复命中已保存工具结果时不追加第二条 Tool 消息。客户端查看聊天记录不需要解析执行器私有 checkpoint。

Run 锁保护执行步骤，Session 锁保护消息编号。提交持有 Session 锁时只查询旧 Run 状态，不锁旧 Run；worker 持有 Run 锁后追加消息。避免两个方向互相等待。

## 自动接管

领取事务通过 FOR UPDATE SKIP LOCKED 找到待执行或执行权过期的任务，增加 epoch 并记录执行者。事务提交后再执行模型和工具，不在长事务里做业务工作。

所有保存状态、工具结果、续期操作都检查 runID、workerID、epoch、Running 状态和执行权有效期。旧实例恢复后无法覆盖新实例的状态。续期失败会取消本地 context，但外部请求可能已经到达下游，不能宣称网络副作用也被数据库隔离。

[PostgreSQL 对 SKIP LOCKED 的说明](https://www.postgresql.org/docs/16/sql-select.html)明确其可用于多个消费者访问队列表；这里选择 PostgreSQL 是新执行存储的实现决策，不表示已兼容原项目支持的全部数据库。

## Eino 执行边界

发布的 JSON 配置装配为单个 `ChatModelAgent`，由 `Runner` 执行 ReAct。Eino 管理消息上下文、工具分派、模型轮次上限和中断恢复。任务领取、租约、项目授权及外部副作用记录属于平台。

执行状态的写入只使用类型化命令：`CommitBoundary` 接受 ModelStarted、Complete、Fail、AwaitClarification、AwaitReview、AwaitExternal、Block 七种边界，由存储推导状态、消息和事件；字段组合不合法时返回 Invalid 且不写数据库。`RecordDecision` 提交模型决策，`BeginStep` / `FinishStep` / `FinishStepWithArtifacts` 记录工具意图、产物与结果，`SpawnChildAndAwait`、`Retry`、`Cancel`、`SupplyResult` 保持各自的原子语义。

模型返回工具调用后，工具 middleware 先触发原生中断，不执行实际工具。Runner 调用平台的 `CheckPointStore.Set`；该适配器通过 `RecordDecision` 将 Eino checkpoint 与公开模型消息同事务提交。Runner 随后自动恢复此内部中断。

每个实际工具仍通过 `BeginStep` / `FinishStep` 记录意图与结果；`BeginStep` 返回 Execute、Replay 或 Uncertain，Replay 携带已保存结果，Uncertain 必须进入人工审核而不能自动重试。结果提交时保存的 checkpoint 可以位于本批工具之前。进程崩溃后，Eino 恢复工具节点，middleware 用已提交结果完成该调用；Eino 自己重建后续上下文，无需平台保存第二份消息队列或工具游标。澄清或 Unsafe 结果不明时，再保存原生 checkpoint 和等待元数据（waiting_step / waiting_kind），并释放执行权。

## 恢复边界

| 中断位置 | 接管行为 |
| --- | --- |
| 任务已保存，尚未领取 | 新 worker 领取 |
| 模型/摘要派发已标记，usage 未持久化（非明确零消费） | fail-closed：Run 置 Blocked，不重放、不记 0；人工通过 unblock 接受未知消费后恢复 |
| 模型/摘要收到明确零消费拒绝（HTTP 429、写头前非超时 TCP dial/DNS 失败） | Worker 清除在途标记，按数据库时钟记录冷却并执行指数退避重试（`429 insufficient_quota` 与 DNS `NXDOMAIN` 直接 `Failed`）；本地耗尽后走 `Store.Retry` |
| 派发前 Worker 丢失（无 inflight marker） | 新 worker 正常恢复执行 |
| 模型决策已保存，工具尚未开始 | 使用保存的工具名称、参数和调用编号 |
| 工具意图保存，结果尚未保存 | ReadOnly 重试；Idempotent 使用同一编号重试；Unsafe 待确认 |
| 工具结果与上下文已提交 | 跳过工具，继续下一步 |
| 等待澄清时重启 | 保持等待；用户回答提交后重新排队 |
| 完成状态提交，Redis 不可用 | Outbox 重试，API 仍从数据库返回完成状态和事件 |

工作区尚未就绪时，持有效执行租约的调用方可用 `Store.Defer` 保存状态、释放 claim 并设置下次可领取时间。`Claim` 递增的本次 attempt 会被抵消，新的 claim 仍递增 epoch。等待时间达到 Run deadline 时，在同一事务写入 `Failed`。排队与失败分别写入 `RunDeferred` 和 `RunFailed`，由现有事件发布流程处理。

同一 Run 的新 epoch 可用 `Store.AbandonPreparingEnvironment` 把未绑定物理沙箱的准备记录关闭为 `Lost`。Goal 续轮继续等待当前 epoch 的未决环境，以及任何 epoch 已绑定物理沙箱的未决环境。

工具执行与本地数据库事务不能跨服务原子提交。Idempotent 策略必须由下游真正实现操作编号去重；加 HTTP header 本身不构成幂等。当前新配置接受通用 HTTP 工具与标准 Streamable HTTP MCP 服务，未接入的 AppForge 专有协议不作为可执行能力接受。

NeedsReview 接口要求用户提供已经确认的外部结果；它不是“无条件重跑”按钮。人工确认、取消同样写事件。取消阻止后续状态提交和自动领取，但不会撤销已经完成的外部操作。

## 模型用量与恢复

模型响应必须带 provider 报告的 usage。Worker 在 `ResponseMeta` 或 `Usage` 缺失时返回 `ErrModelUsageUnavailable`，不把未知用量当成 0，也不继续执行工具或摘要。provider 明确返回的 0 是已知用量，按 0 记账，不能与缺失混为一谈。OpenAI 适配层保留原始响应的 usage 字段，防止 SDK 在字段缺失时合成零值。

每次调用按 `(run_id, turn, call)` 幂等记账。`call="model"` 使用模型轮次，`call="summary"` 使用 `State.SummaryCalls`。摘要计数递增后随 usage 和 state 同事务持久化，写入失败还原计数并传播错误。Token 总量优先取 `TotalTokens`，其为 0 时取 `PromptTokens + CompletionTokens`。重复提交同一编号不重复计费；Run 的 tokens/cost、Goal 的汇总用量、Run state 和 `UsageRecorded` 事件在同一事务提交。Worker 根据 Run 的冻结价格计算美元费用并通过 `RecordUsageWithCost` 提交。

API 在 Chat/Application 接受前从 `[Pricing]` 冻结 `PricingSnapshot`，包括版本、模型、BaseURL 与输入/缓存输入/输出单价。版本留空时对排序后的价格表生成稳定摘要。非空表缺模型拒绝提交；空表写入 `PricingFrozen=true`、`PricingSnapshot=nil`，表示仅 token 计量、费用为 0，不能解读为供应方免费；此时若 Goal 的 `MaxCostUSD > 0`，主模型和摘要调用前都会失败。幂等 replay 返回原 Run；Goal 续跑和 Child Run 继承持久化快照，部署改价不改变这些任务的价格依据。

Worker 不读取部署价格表。`PricingFrozen=false` 的旧 Run 在适配器构建前失败，需经 API 重新提交；快照版本必须非空且不含换行、模型与 BaseURL 必须匹配 Run、单价必须有限且非负。主模型和摘要共用同一模型及计价快照，没有独立摘要模型配置入口。缓存输入价格省略时使用普通输入价，显式 0 表示零价；价格单位为 USD / 1M tokens。

有价格快照但 usage 只有正数总量而缺少输入输出拆分时，已知 token、零费用和带 `PricingFailure` 的 state 同事务提交，再返回确定性计价错误。这里的零费用表示未完成计价；计价失败与预算耗尽分别处理。接管会先检查持久化的 `PricingFailure`，在应用 PendingModel、继续摘要或请求模型前继续阻断；相同 usage 编号的重放会去重，不能补价。主模型和摘要均遵守此规则。

Worker 在模型调用前和上下文构建后各检查一次 Goal 预算。响应 usage 提交后、执行工具前再检查一次；预算错误确定性地终止本轮，不把新模型或工具工作派发出去。摘要调用在发起前检查预算，usage 记账失败、usage 未知或预算错误直接传播，不降级为普通压缩失败继续主模型。

成功模型响应先写入 `State.PendingModel`，与递增后的 Turn、usage 和 Run state 同事务保存。接管时发现 PendingModel 就直接应用已保存响应，不再请求模型，避免同一响应重复产生费用。模型返回错误但同时带有响应和已知 usage 时，先记账再传播调用错误；未知 usage 无法记账时拒绝继续。流式响应全量读取并合并成一条消息后才校验 usage、记账并返回单条消息流，工具不会在用量确认前执行。

预算没有预占。检查与记账之间存在在途窗口，并发调用或单次超预算响应可以越过上限；响应已产生但记账事务尚未提交时进程退出，费用事实未知，重试可能再次产生费用。当前设计保证已提交用量可恢复且不重复，不承诺严格硬上限。`RecordUsageWithCost` 先读取 Run 的 owner/goal 绑定，再锁 Goal，最后锁 Run；调用方应保持该 Goal→Run 锁序。

## 派发中崩溃 fail-closed

模型或摘要请求已派发、usage 尚未持久化时 Worker 崩溃，消费事实未知；自动重放会重复产生费用并可能重复执行工具，把未知消费记为 0 会绕过预算。Worker 在派发前通过 `Store.SaveState` 把 `State.InflightModel{Kind, Sequence}` 持久化，usage 与清除 marker 由 `RecordUsageWithCost` 在同一事务完成。接班人发现 marker 即提交 `BoundaryBlock`：Run 置 `Blocked`（非终态）、释放租约、关联 Active Goal 置 `GoalBlocked`、发出 `RunBlocked`；不 Build、不调用模型、不执行工具、不记 0。

同进程内调用失败或摘要成功但 usage 未提交时，默认仍保留 marker 并阻断；仅当 Worker 启用 `[ModelRetry]`（默认开启）且同时满足强类型明确零消费条件（无输出与 usage、流式尚未建立 200 响应流、未发生重定向或重复写头、真实 HTTP 429 且正文无消费/输出/SSE 迹象，或未写出请求字节时的非超时 TCP `dial`/DNS 错误）时，才清除在途标记：不可重试拒绝（`429 insufficient_quota`、DNS `NXDOMAIN`）直接收敛为 `Failed`；可重试瞬态失败先持久化清除 marker 并按数据库时钟写入冷却截止 `ModelRetryNotBefore`，再做指数退避 + Equal Jitter 重试（遵循 `Retry-After-Ms` / `Retry-After`，HTTP-date 优先相对上游 `Date` 响应头换算），重发前复查预算并重新持久化 marker；本地重试耗尽或服务端冷却超过 `MaxDelay` 时交由 `Store.Retry` 重新入队（摘要重试耗尽不计入 `SummaryConsecutiveFailures` 熔断，且多块摘要的校验结果与游标随 `RecordUsageWithCost` 同事务提交）。若模型前端经过自带 POST 重试的 L7 代理/路由器，应配置 `[ModelRetry].Enabled = false` 保持纯 fail-closed。已知 usage 的主模型错误先记账再按原重试策略处理。摘要调用返回错误但 usage 已提交时，marker 已随记账事务清除，Run 记录 CompactionFailure 后正常继续，不会被误判为未知消费，也不重复记账。`SaveState` 走租户作用域，只认 lease 三元组且要求 Running；Blocked、过期、错 worker、错租户统一返回 `ErrLeaseLost`。SSE 在 Terminal 或 Blocked 且已追平事件序列后关闭流，调用方能确定收到 `RunBlocked`。

## 人工恢复未知消费

用户调用 `POST /v1/runs/{id}/unblock`，携带阻断时 epoch 与 reason，表示接受未知消费及重新派发可能重复计费的风险。共享事务 `Store.Unblock` 先锁 Goal、再锁 Run，复查绑定与版本后用 `SKIP LOCKED` 取得 Session 锁；会话繁忙、期限已过、预算耗尽或 Stall 达到阈值时拒绝。目标根 Run 必须仍是 Goal.ActiveRunID，Goal 允许 Active 或 Blocked。

恢复只定点删除 `inflightModel`，不改变 checkpoint、调用计数、已完成工具或已记录 usage。Run epoch 加一、清除旧执行权、重置 attempt 并重新排队，与 `RunUnblocked` 审计同事务提交。审计保存 actor、reason、原阻断版本、原 marker 和错误；失败全部回滚。旧 Worker 无法用旧 epoch 写回；重复批准返回 409。恢复 child 不直接恢复 Goal，只有恢复当前根 Run 且无其他 Blocked Run 时才将 GoalBlocked 改为 Active。

该入口将 state 中 `version`、`inflightModel`、`pricingFailure` 与 `pendingModel` 的准入含义纳入共享 execution 控制头；Eino checkpoint 与其他执行字段仍由 Worker 管理。API 通过 `json.RawMessage` 保留未知字段值和大整数精度，不保证整段 JSON 的字节布局不变。仅接受 version 3、合法 kind/sequence、空 PricingFailure 且无 PendingModel 的状态；损坏或未知格式不猜测恢复。

child 恢复完成后可以唤醒 WaitingExternal 的父 Run，Goal 仍停在 Blocked，需人工核查后显式 ResumeGoal。父子均 Blocked 时，先 child 后根 Run 的顺序允许根 Run 自动恢复 Goal；先根 Run 后 child 则仍需显式 ResumeGoal。恢复响应成功只表示目标 Run 重新排队，Goal 是否恢复以当前状态或 RunUnblocked.goalResumed 为准。

人工恢复不会回填未知费用，也不会清除已知计价失败。预算检查只覆盖已记录用量；本轮提供 HTTP 与 SDK 入口，人工操作界面、供应方账单核对及补账仍需另外实现。

## 事件一致性

状态、结果与事件在同一个 PostgreSQL 事务提交。每个任务的 event_seq 在该任务行的锁保护下递增，作为任务内的事件顺序。

Relay 只领取每个任务最早的未发布事件：NOT EXISTS 排除前面仍有未发布事件的记录，FOR UPDATE OF e SKIP LOCKED 锁定当前事件并跳过其他发布者已领取的记录。行锁一直持有到 Redis 返回成功、published 标记提交；未提交的标记对其他发布者仍不可见，因此同一任务的后续事件不能越过。事务失败会回滚标记并释放锁，后续重新发布同一事件；Redis 已收到时由显式事件 ID 去重。

不同任务可由多个 Relay 并行发布。每个 API 实例当前运行一个 Relay，多实例共享数据库进行协调；没有跨任务的全局发布锁。单个任务的首条待发布事件失败，会阻止该任务后续事件发布。Redis 调用在 Relay 中设有 3 秒 context 截止时间，同时受客户端网络超时约束，行锁和连接在事务结束时释放。`ClaimOutboxWithTrace` 通过 `LEFT JOIN durable_run` 仅投影 `trace_parent`（`FOR UPDATE OF e SKIP LOCKED` 仍只锁事件行，不锁 Run 行），用于串联 Outbox Span 且不写入事件 JSON 载荷；SSE 连接通过单连接 Span Link 关联 `durable_run.trace_parent`。尚未进行容量压测。

Redis Stream 使用事件 seq 作为显式 ID。Lua 在插入前查询该 ID，处理“Redis 已成功、数据库发布标记尚未提交”时的重试。事件不依赖 Redis 8.6 的新幂等命令，测试使用 Redis 7.2。数据库回放覆盖 Redis 丢失或过期；重复消费方仍应按 runID:seq 去重。[Redis XADD 文档](https://redis.io/docs/latest/commands/xadd/)

## 配置与版本

任务固定模型地址、模型名、系统提示词、工具/MCP/子代理元信息与配置版本。凭据保存环境变量引用（经格式与保留名校验及 Worker 可选白名单约束），允许部署侧轮换凭据。管理接口的调用权限由 Forge middleware 校验；普通发送消息接口接受 `query` 与可选 `attachments`。Agent 草稿保存在数据库，已发布版本不可变正文保存在 `artifact-go`，任务保存发布版本的完整快照。

执行状态带版本号 3，保存 Eino 原生 checkpoint、操作编号使用的模型轮次，以及直返步骤和最终输出等终止元数据；等待交互由 durable_run 的显式列保存，API 不再解析 worker 状态中的 waitingStep。旧 version 1/2 不转换、不从头重跑；新版 Worker 会明确拒绝。升级前由旧 Worker 完成或取消旧格式的所有活动、等待澄清和待确认运行，保留历史记录，再切换 Worker；需要继续的业务任务创建新的执行轮次。不要混跑两个版本的 Worker。后续 Eino 升级须验证 checkpoint 格式与工具语义兼容。

## 会话摘要与上下文恢复

新根 Run 采用 API 的 `[Context].PolicyVersion`，默认 `context-v4`。专职子 Agent 的技能预检使用同一版本。子 Run 继承父 Run，Goal 自动迭代继承上一 Run，缺少旧快照时才回退到 Store 配置或 v4。两种策略共用 `context-snapshot-v1`，校验原始载荷的 SHA-256 和内外策略版本。恢复按冻结版本执行。

`context-v5` 的消息顺序是静态系统指令、可选 `[Conversation context]`、完整历史组、可选 `[Turn context]` 和本轮消息（含纠偏）。技能目录即使没有摘要也固定在历史前。压实后使用新摘要和固定块替代历史。全切时允许保留尾为空，要求压实摘要和非空 `query` 固定块同时存在。本轮授权记忆按优先级降序、ID 升序展示，正文隔离边界标记。记忆和文件索引只作参考，整条用户角色的 `[Turn context]` 计入输入预算。

Worker 通过 `BuildInput.FileIndex` 传入已生效的压实文件索引，通过 `LiveArtifactFiles` 按本轮工具调用 ID 传入保留尾的文件记录，每组均按最新优先排序。构建器先做单结果大小限制，再在工具投影末尾逐文件追加脱敏注记。裁剪先移除低优先级记忆，再折叠或移除完整历史组。`AllowLadder` 开启或超过硬限时才逐步预览和存根化，可选淘汰旧轮次。被隐藏的注记回填到文件索引，首问附件优先，末尾可选行最后裁剪。仅未达软目标时返回 `TargetMet=false`，仍超硬限则返回预算错误。

`CompactRun` 保存 Run 摘要和首条保留消息的序号。相同摘要和边界的重放是幂等操作，同一边界可以保存更精简的摘要。只有完成事务提交时，会话摘要才随最终消息和完成事件一起更新。会话水位等于 `first_kept_seq - 1`，允许在相同水位替换摘要，水位单调不减。下一次提交在事务里冻结会话摘要和水位之后的历史。首个跨水位的历史组可以从 Assistant 开始，整组工具调用和结果仍须配对。

Worker 可以用有效租约调用 `RecordModelOverflow`，在同一事务中提交恢复状态与 `ModelOverflowRejected` 事件。工具结果存根引用的完整正文通过 `ReadStepResult` 读取，范围限于当前租约对应 Run 的已完成步骤。原始消息和步骤保留在审计记录里。快照列继续使用 text，解码时按原始 payload 字节校验摘要。

## 当前限制

- Eino checkpoint 以字节数据保存在 JSON 状态内；每批工具前有一次持久化中断／恢复。大附件应使用共享存储引用，不能依赖 worker 本地临时文件。
- 没有承诺外部工具 exactly once，也没有实现跨服务补偿事务。
- PostgreSQL 本身仍需按部署要求配置持久化、高可用和备份；进程重启测试不等于数据库灾备验证。
- 跨 Run 工作区检查点在生产多节点模式下依赖 JuiceFS `ReadWriteMany` 与 LayerFS 保存/校验/恢复流水线，单节点开发测试可使用 `hostPath`；大规模多节点容量压测仍需按部署规模验证。
- 双仓联合开发时可临时使用 `go.work`，正式发布与 CI 均在 `GOWORK=off` 下基于固定 `agentic-kit-api` 模块版本独立构建与验证。

## 应用与 Agent 定义

Writing、Coding 等应用都引用平台的已发布 Agent。应用提交业务输入与 scope，运行时解析不可变版本并保存快照。通用 Worker 无应用类型分支；应用专属工具通过发布配置的 HTTP 工具装配。

应用任务通过 owner/tenant/project/task 确定会话归属。首次创建会话前使用该身份的事务锁，之后锁定 Session 并拒绝活动 Run 重叠。幂等检查先于版本与活动任务检查。发布新版本和网络重试不改变已接受执行。

Worker 为 HTTP 工具注入来自冻结快照的 `X-Agentic-Scope`，并继续提供运行时 ID、epoch 与操作编号。模型参数不能覆盖这些 headers。业务工具结合当前运行时租约检查实际写入资格。
