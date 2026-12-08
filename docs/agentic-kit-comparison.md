# agentic-kit-api 与 agentic-kit 功能对比

本文档维护当前仓库（含配套执行面 `agentic-kit-worker`）与一体化仓库 `~/Code/agentic-kit` 最新活跃开发分支的功能异同、架构取舍、优劣评估及待补齐能力进度。正文始终反映最近一次核对结论；上游分支更新或内核补齐能力落地后，按第七节流程执行对比并同步更新本文档与第六节进度表。

## 当前对比基线

| 仓库 | 分支 / 引用 | 提交 SHA | 提交时间 | 备注 |
| --- | --- | --- | --- | --- |
| `agentic-kit-api` | `main` | `3186cf1`（`v0.18.0`+ / Chart `0.15.1`） | `2026-12-08` | 已完成 P0–P3 共 14 项，并补充双仓 Helm 监控模板（`064fb79`）、Sandbox 多租户 K8s `NetworkPolicy` 隔离（`51e99bd`）与 Go SDK `RunEventReader` + 端到端 Reference Demo（`3186cf1`） |
| `agentic-kit-worker` | `main` | `7c9bbf9`（`v0.13.0` / Chart `0.13.1`） | `2026-12-08` | 已完成 P0-1..P0-4、P1-5、P1-7A/7B、P2-9、P2-10、P3-12、P3-13、P3-14，并落地 Helm `Service`/`ServiceMonitor`/`PrometheusRule` 模板及告警规则漂移测试 |
| `~/Code/agentic-kit` | `origin/release-v2.1.0` | `ba08882f` | `2026-12-08 10:29:04 +0000` | 最新主线发布分支（相对上次基线 `72bf8c94` 新增 16 个非合并提交，已合入 `dev-v2.1.0-xl` 的 Sandbox `ripgrep` 搜索、Claw/多智能体工作流工具与资源绑定统一、技能个人/组织 `scope` 隔离，以及 `64a72036` 会话回查提示词/上下文分块标记与 OpenSearch 历史检索摘要） |

最近对比日期：`2026-12-08`（说明：`~/Code/agentic-kit` 本地工作区未改动，保持只读核对远端引用；本次以 `origin/release-v2.1.0` `ba08882f` 相对上次基线 `72bf8c94` 的 16 个非合并提交增量为准，并顺带核对了同期活跃分支 `origin/dev-v2.1.0-zyh` `b31afc9c` 的能力页资源列表统一改动，排除 `proj-*` 定制分支与评测分支专用裁剪）。

---

## 一、定位结论与选型边界

1. **核心定位差异**：
   - **`~/Code/agentic-kit`（v2.0.0 开发线）是一体化智能体与工作流全栈业务平台**：在同一单体 Go 服务内集成了 Agent 对话、多智能体（Multi-Agent）、自研 `compose` DAG 工作流图引擎、技能市场与 13+ 内置技能包、MCP/OpenAPI 插件绑定、RAG 知识库与多源数据库/本体工具、定时自动化任务、飞书/钉钉/企微/蓝信/Claw 等 IM 渠道、沙箱 Playwright 浏览器以及 OpenSearch 会话全文检索，面向内部平台生态（AppForge / Prism / AuthCenter）提供开箱即用的产品能力。
   - **`agentic-kit-api`（含配套 `agentic-kit-worker`）是剥离了垂直产品语义的通用持久化 Agent 控制面与执行内核**：仓库已移除工作流、技能包、知识库、IM 渠道与场景模板等产品层代码（见 [框架重构设计](refactoring-design.md#1-目标与范围)），专注于跨进程崩溃接管、冻结计价与未知消费阻断、不可变版本与上下文快照校验、多租户与输出受众权限隔离、长程目标（Goal）自动验收续跑，以及 LayerFS / JuiceFS RWX 工作区跨轮次快照恢复。
2. **选型与组合建议**：
   - 需要快速交付企业门户、低代码工作流编排、多智能体协同、文档生成技能（Word/PDF/PPT/Excel）及飞书/钉钉机器人接入时，可直接基于 `~/Code/agentic-kit`（`dev-v2.0.0`）开展业务交付。
   - 需要构建高可靠长程自主任务（如软件工程 Agent、无人值守研发流水线、多租户 SaaS 底座），要求进程崩溃后不重复触发副作用工具、不丢失事件、严格核算每次模型成本且跨轮继承完整文件系统状态时，应选用 `agentic-kit-api` + `agentic-kit-worker` 内核，并将上层产品工作流、模板与渠道作为独立外部应用通过 [Go SDK](../sdk/go/agenticv1/README.md) 接入。

---

## 二、全景功能矩阵对比

| 对比维度 | 当前仓库 `agentic-kit-api`（`main`，含配套 `worker`） | `~/Code/agentic-kit`（`origin/dev-v2.0.0` / `origin/dev-2.0.0`） |
| --- | --- | --- |
| **架构形态** | **控制面 / 执行面物理分离**：API 负责鉴权、资产、提交、事件回放与沙箱控制；独立 `worker` 轮询 PostgreSQL 领取任务，可独立扩缩容（[README](../README.md)） | **单体一体化运行时**：API 与 Eino 对话/工作流执行同进程运行（另有可选独立入口 `cmd/automation-worker` 执行定时自动化任务） |
| **接口风格与规模** | 标准 RESTful（`/v1/*`、`/internal/v1/*`），控制面与业务路由集中在 [service/routes.go](../service/routes.go)，配零框架依赖 SDK `sdk/go/agenticv1`（含 `RunEventReader` SSE 解码器与 [examples/sdk-reference](../examples/sdk-reference/README.md) 端到端参考示例） | RPC 风格内部接口（`POST /agentickit/internal/v1/<Action>`），90+ 条路由（`internal/app/{agent,workflow,skill,channel,sandboxmanager}`），配 `sdk/go/agentickitv1` 与 `internalsdk` |
| **多租户与鉴权** | 接入 `forge-tenant-api v0.13.0`：强制 `x-forge-tenant-id`、内部服务传播白名单、沙箱/回调独立服务鉴权、项目级实时读写鉴权（[布局与依赖约束](layout.md#http-与业务职责)） | 接入内部 `auth-center` 中间件与 `internal/pkg/authapikey`，绑定内部平台用户、组织（Org）与项目（ProjectID）模型 |
| **Agent 资产与版本** | 本地 `agent` 表存草稿与乐观锁 `revision`；发布正文存入外部 `artifact-go`（`protected=true` 不可变版本），Run 提交时冻结配置快照（[资产与 artifact 设计](agent-asset-artifact-design.md)） | 本地数据库表维护 Agent 基础信息、CoreFile（Agents/Identity/Soul 三合一）、模型配置、草稿与发布态配置 |
| **进程崩溃与容灾** | **跨进程无损接管**：DB 租约 + `epoch` 隔离僵尸写入 + Eino 原生 checkpoint + `durable_step` 幂等重放/副作用拦截（[恢复设计](design.md)） | **孤儿回收置失败**：后台 `runreaper` 扫描重启遗留的 `Running`/`Created` Run，结合 DB 消息活动防误杀后统一收口为 `Failed`（`service/service.go`） |
| **实时事件流（SSE）** | **PostgreSQL 权威事实 + 事务 Outbox + 可选 Redis 瞬态流**：权威事件零丢失且支持 Redis 离线 1 秒 DB 轮询降级；开启 Redis 时同步推送 `ModelReasoningDelta`/`ModelContentDelta` 逐 token 瞬态流（支持 `?live=false` 与 `XREVRANGE` 有界补发，[events.go](../internal/app/run/events.go)） | **Redis Stream 主通道（`HeadlessEmitter`）+ DB 历史**：支持会话级订阅、Run 代次隔离、`keepAlive` 与全局通知 SSE |
| **任务编排上限** | 单 Agent ReAct + **双模式 Sub-Agent（`subAgents` 专职子代理冻结 + `selfDelegate` 动态委派，1 层深度、单事务 `SpawnChildAndAwait`）** + **长程 Goal 状态机**（自动验收、预算控制、`StallMark` 死循环熔断、运行中 `Steer` 纠偏）+ 外部 HMAC `Callback`（[api.md](api.md)） | 单 Agent ReAct + **Multi-Agent 多智能体编排**（主从成员管理、`calledAgentID` 召唤专家、共享沙箱与写权限收窄）+ **对话分支 Fork** + 会话级 `PlanList` |
| **可视化工作流引擎** | **明确不做**（交由上层场景应用实现，见 [框架重构设计](refactoring-design.md#31-场景与通用能力的边界)） | **内置完整 `compose` 图引擎**：支持 LLM、Agent、子工作流、循环（Break/Continue）、批处理、意图识别、Text2SQL、DB 查询、知识库、本体（Ontology）、图表、代码沙箱与断点续传 |
| **上下文构建与压缩** | API 侧 `pkg/contextbuilder` 实现纯函数 `context-v4` 与 `cjk-weighted-v1`（裁 Memory、折叠历史工具链、删旧轮、预览与先成功再失败存根化、可选整轮淘汰与固定初始提问），支持首问多模态直传视觉 token 计量与独立于压缩游标的 `files` 会话文件索引块，快照以 `text` 存储并校验 SHA-256；配套 `worker` 统一装配模型输入、支持滚动分块摘要计费与 3 次失败熔断，且仅在 `BoundaryComplete` 推进会话水位 `compacted_through_seq`（[验证记录](verification.md#2026-11-23-上下文压缩-v4-与溢出自愈)） | Eino 中间件 `compression`（v2 重构版）：工具结果三档降级（`full` -> `preview` -> `stub`）后实时调用 LLM 生成九节结构化滚动摘要（拼接最多 20 条会话文件索引及关键块），兜底丢弃最旧轮次；支持模型上下文超限时按 0.7 倍收缩重试（`docs/agent-context-compression-design.md`） |
| **记忆（Memory）体系** | **强治理显式与受控提议记忆**：支持 `OwnerPrivate`、`ActorPrivate`、`ActorProject` 与 `ProjectShared` 多级受众隔离，每次项目读取/写入/召回实时校验 Forge 权限，支持受控 Memory Proposal 审批工作流（`ProjectShared` 强制人工审批）、PostgreSQL 原生 FTS + CJK/词法 RRF 混合召回（`exact`/`hybrid`）与 `artifact-go` 不可变版本归档；向量检索与后台自动提炼暂不默认引入（[Memory 设计](memory-design.md)） | **自动化个人记忆**：提供模型工具 `SaveUserMemory` 实时写入，后台 `usermemory.Curator` 每 24 小时调用 LLM 自动去重、消解冲突与剔除失效项（`internal/app/agent/usermemory/curator.go`）；另配 OpenSearch 跨会话历史消息检索与主模型 Markdown 摘要工具 |
| **技能（Skill）体系** | **通用按需 Skill 挂载协议（P1-5，已完成）**：不做技能市场与产品收藏夹，技能包版本与文件托管在 `artifact-go`（`type=agent-skill`）；API 提交期冻结版本与文件清单并注入 `skills` 目录摘要，提供受控租约读接口 `/internal/v1/worker/runs/{id}/skills/read`；Worker 注册只读 `load_skill` 工具按需拉取、`durable_step` 重放，并在压缩时提供 16 KiB `Exempt` 与 `skill` pin 自动降级保护 | **完整技能平台**：支持技能 zip 导入导出、收藏、市场技能与 13/14 个嵌入式内置技能包（`docx`/`pdf`/`pptx`/`xlsx`/`data-visualization`/`ui-ux-design`/`browser-playbook`/`chrome-devtools-cli` 等），通过 Eino skill middleware 注入提示词与沙箱 |
| **工具与外部资源生态** | 支持通用 **HTTP POST 工具**、**标准 Streamable HTTP MCP 协议**（配置驱动策略、`durable_step` 保护、凭据白名单）、**Filesystem（AIO/Sandbox）** 工具集与**类型化多模态附件 / Artifact 租约直传及原生 PDF 隔离输入**，明确拒绝专有平台协议（[api.md](api.md)） | 内置丰富工具目录：文件读写编排、产物自动上传 S3、澄清提问、计划清单、会话搜索、自动化管理、Prism 知识库/多源数据库查询/本体/词库工具、AppForge MCP 与 OpenAPI 插件绑定 |
| **沙箱与浏览器能力** | 自研 K8s `sandboxcenter`：零特权 `Guard` Pod（UDS 控制、命令回执去重 `OutcomeUnknown`）+ **JuiceFS RWX 与 LayerFS 跨 Run 增量保存、独立 `Verifier` 校验与 `initContainer` 原子恢复**（[LayerFS 保存与恢复](sandbox-center/layerfs-save-verification.md)）+ **会话级 Idle TTL 热复用** + **Sandbox 原生 `glob`/`grep`**（`ripgrep` 主路径 + Python 3 兜底、`O_NOFOLLOW` `dir_fd` 锚定、50 MiB/384 KiB 护栏）+ **默认关闭的受限浏览器工具集**（受控出口代理防 SSRF、UID `65533` 隔离、独立截图挂载点 `/workspace/.browser-screenshots`）+ **默认关闭的多租户 K8s `NetworkPolicy` 自动管理**（`default-deny` 覆盖 Sandbox/Saver/Verifier、DNS 53/5353、`AllowedServices`/`AllowedCIDRs` 与仅限浏览器沙箱的 `BrowserProxy` 隔离，见 [browser-rollout.md](sandbox-center/browser-rollout.md)） | 自研 K8s `sandboxmanager` + AIO SDK：支持实例池复用（`ReuseKey`）、显式唤醒/重启、同步/异步长命令（最长 24h）、S3 路径双向映射、公共只读卷、NetworkPolicy（含 DNS 5353 与 `AllowedServices` 白名单）、`release-v2.1.0` 已合入 Sandbox `ripgrep` 搜索，以及内置 **Playwright 沙箱浏览器中间件**（含本地 `file://` 访问、内网拦截与截图落盘非空校验） |
| **外部渠道与辅助场景** | **明确不做**（无 IM 渠道、无 Cron 调度、无写作模板） | 内置 **飞书、钉钉、企业微信、蓝信、Claw** 渠道连接器与事件总线（`internal/app/channel`、`internal/pkg/channel`）；内置定时自动化任务（`automation`）；内置写作助手（`WritingAgents`） |
| **计费治理与可观测性** | **严格计费闭环 + 跨进程 OTel/Prometheus 护栏 + 双仓 Helm 运维模板**：API 提交期冻结单价快照，`durable_usage` 按 `(run_id, turn, call)` 幂等记账，派发中崩溃触发 `InflightModel` 未知消费阻断（`Blocked`）与人工审计 `Unblock`（[pkg/durable/usage.go](../pkg/durable/usage.go)）；P2-10 已打通跨 API-DB-Worker-Outbox-SSE 全链路 `traceparent` 与队列/执行/重试低基数指标，P2-11 提供只读滞留态巡检，P3-14 与后续加固已补齐 Worker 按模型/类型 Token 吞吐量 Counter（防高基数）、覆盖全量 18 项指标的 Grafana 看板、13 条 Prometheus 告警模板及双仓 Helm `Service`/`ServiceMonitor`/`PrometheusRule`（含告警规则漂移测试，[observability/README.md](observability/README.md)） | 侧重可观测与运营统计：集成 OpenTelemetry（Trace/Metric/Log）、CozeLoop 链路追踪（已统一 Run TraceID）、按模型名称统计的全局 Token 吞吐量指标（`agentic_kit.model.token.count`）与 Grafana 看板模板、Run 级 Token/缓存命中统计日志、专家使用量统计与 `service-monitor` 上报；无 USD 账本与未知消费熔断 |

---

## 三、技术底座与设计共识（相同点）

两个仓库出自同一技术演进脉络，在底层运行契约与工程方法上保留了五项核心共识：

1. **统一的语言与推理内核**：均基于 Go 与各自版本的 `server-go` 框架构建，单 Agent 推理循环均采用 CloudWeGo **Eino `v0.9.2`** ADK（`ChatModelAgent` + `Runner` + `CheckPointStore`），不自研第二套 ReAct 循环。
2. **上下文分级降级与原文可恢复思想**：双方都放弃了早期粗暴截断导致的模型“失忆”或工具调用配对损坏问题，统一采用“会话摘要水位游标 + 工具结果分级降级（`full -> preview -> stub`）+ 数据库保留完整原文并提供按需回读句柄（`read_step_result` / `restore_tool`）”的模式。
3. **中文友好的窗口预算估算**：均针对中英文混排引入 CJK 加权估算逻辑（避免纯字节或纯字符计数在中文长文本下出现较大偏差），并在模型返回上下文超限时执行缩小重试。
4. **基于 Checkpoint 的人工澄清暂停恢复**：模型调用澄清工具向用户提问时，双方均持久化 Eino checkpoint 并释放当前执行协程，待用户回答到达后再从断点恢复执行。
5. **Kubernetes 原生沙箱隔离与租约管理**：均内置 Kubernetes 沙箱控制模块（[internal/sandboxcenter](../internal/sandboxcenter/handler.go) 与 `internal/app/sandboxmanager`），包含网络策略隔离、租约续期与异步/长耗时命令管控。

---

## 四、核心机制差异详解（7 大分水岭）

### 1. 执行可靠性：跨进程无缝接管 vs 孤儿任务回收失败
* **`agentic-kit-api`**：[pkg/durable/lease.go](../pkg/durable/lease.go) 通过 PostgreSQL `FOR UPDATE SKIP LOCKED` 与数据库时钟 `clock_timestamp()` 发放租约，所有写操作强制校验 `(run_id, worker_id, epoch)` 隔离僵尸 Worker。工具调用前由 [pkg/durable/step.go](../pkg/durable/step.go) 写入 `StepIntent`。进程被强杀后，替代 Worker 在租约到期后自动接管：已完成的工具直接回放结果（`StepReplay`），不重复触发外部请求；结果不明的非幂等 `Unsafe` 工具自动转入 `NeedsReview` 等待人工确认。
* **`~/Code/agentic-kit`（`dev-v2.0.0`）**：对话在 HTTP 服务副本内存的 `runmanager` 并发槽中运行。服务滚动发版或进程异常退出后，由后台 `runreaper` 扫描遗留的 `Running`/`Created` 任务（结合 DB 消息活动防误杀）并将主 Run 及其子 Run 收口为 `Failed`，不支持跨进程断点接管。

### 2. 事件投递一致性：事务性 Outbox vs Redis Stream 直写
* **`agentic-kit-api`**：Run 状态变更、会话消息与 `durable_event` 在同一 PostgreSQL 事务内原子提交（[pkg/durable/events.go](../pkg/durable/events.go)），再由后台 [service/outbox.go](../service/outbox.go) 按单 Run 严格保序中继到 Redis Stream。Redis 离线时 API 仍可启动，[internal/app/run/events.go](../internal/app/run/events.go) 自动降级为每秒轮询数据库按游标回放，做到零丢事件。
* **`~/Code/agentic-kit`（`dev-v2.0.0`）**：通过 `HeadlessEmitter` 直接向 Redis Stream 写入逐 token 输出、思考流与子智能体进度事件，终端交互实时性更佳，但实时推送强依赖 Redis 可用性。

### 3. 复杂任务范式：长程自治 Goal vs 多智能体协同 + DAG 工作流
* **`agentic-kit-api` 纵向深耕“长程自治 Goal + 可恢复双模式 Sub-Agent”**：[pkg/durable/goal.go](../pkg/durable/goal.go) 与 [pkg/durable/subtask.go](../pkg/durable/subtask.go) 提供 `Goal` 控制面（多轮 Run 自动续跑直到沙箱命令验收通过、三维预算、`StallMark` 熔断、运行中 `Steer` 与 HMAC `Callback`）以及单事务 `SpawnChildAndAwait` 双模式子代理闭环（专职 `subAgents` 提交期冻结独立单价与配置 + `selfDelegate` 动态委派，1 层嵌套深度与统一终态唤醒）。
* **`~/Code/agentic-kit` 横向铺开“多智能体编排与低代码工作流”**：`internal/app/agent/controller.go` 提供完整的 Multi-Agent 主从架构（子成员独立配置模型、CoreFile、技能、插件与知识库，运行时复用主 Agent 沙箱并收窄写权限）、会话分支复制（`ForkAgentSession`）及会话级计划清单（`PlanList`）；同时在 `internal/pkg/compose` 自研了覆盖知识问答、Text2SQL、批处理与循环编排的 DAG 工作流图引擎。

### 4. 上下文构建：纯函数可验证快照 vs 在线 LLM 九节结构化摘要
* **`agentic-kit-api`**：[pkg/contextbuilder/build.go](../pkg/contextbuilder/build.go) 保持纯函数零 I/O，提交期即可确定性预检并在超限时返回 HTTP 400 `ContextBudgetExceeded`；编码后的 `ContextSnapshot` 以 `text` 列存储并校验 SHA-256 摘要（[snapshot.go](../pkg/contextbuilder/snapshot.go)），确保崩溃恢复与审计重放时的字节级一致性。配套 Worker 则负责模型侧滚动分块摘要、计费与 3 次连续摘要失败熔断。
* **`~/Code/agentic-kit`（`dev-v2.0.0`）**：将单个超长 Run 内部的实时压缩作为重点重构方向（`internal/app/agent/conversation/compression/`），支持在百次工具调用的同一轮 Run 内实时触发摘要模型生成九节结构化摘要，并由代码强制拼接最近文件索引与关键块，对超长交互对话的语义保留密度更高，但运行期会引入额外的摘要模型调用延迟。

### 5. 记忆治理：多级受众隔离与不可变归档 vs 零配置自动整理
* **`agentic-kit-api`**：[internal/app/memory/service.go](../internal/app/memory/service.go) 围绕企业合规与可追溯性设计，支持 `OwnerPrivate`、`ActorPrivate`、`ActorProject` 与 `ProjectShared`（区分 `Private`/`Project` 输出可见性，避免私人偏好泄漏进项目共享任务），每次项目操作实时校验 Forge 权限，提供受控 `MemoryProposal` 审批流与零外部扩展的 PostgreSQL 原生 FTS + CJK/词法 RRF 混合召回，并通过 `MemoryOperation` 持久回执将变更归档至 `artifact-go` 形成不可变版本历史，支持按版本读取与显式 `Restore`。向量语义检索与无审批后台 LLM 自动整理在真实召回需求与成本收益明确前暂不默认开启。
* **`~/Code/agentic-kit`（`dev-v2.0.0`）**：`internal/app/agent/usermemory/curator.go` 聚焦终端用户零配置体验，由模型调用 `SaveUserMemory` 实时记录用户记忆，后台每 24 小时批量唤醒 LLM 自动去重、以最新时间覆盖冲突并删除已声明失效的旧条目；但缺少项目级可见性隔离、乐观锁版本树与外部不可变审计归档。

### 6. 沙箱工程：LayerFS 跨轮持久工作区 vs 沙箱池复用与浏览器一体化
* **`agentic-kit-api`**：针对跨多个 Run 继承代码工作区的需求，构建了零特权 `Guard`（`uid=65534`、`CapEff=0`、只读根、UDS 控制通道）+ `Saver` + 独立 `Verifier` + `initContainer` 的 **LayerFS + JuiceFS RWX** 流水线（[LayerFS 保存与恢复](sandbox-center/layerfs-save-verification.md)），确保恢复失败不暴露半成品工作区，并通过命令回执去重（`X-Sandbox-Operation-ID` / `502 OutcomeUnknown`）解决网络断连重查问题。
* **`~/Code/agentic-kit`（`dev-v2.0.0`）**：侧重会话交互效率与多模态工具体验，支持按 `ReuseKey` 复用热沙箱、显式唤醒/重启、将沙箱生成产物自动上传并映射为 S3 地址，同时内置 Playwright 沙箱浏览器中间件，支持模型直接访问沙箱本地 `file://` 页面并拦截内网地址。

### 7. 成本与计费安全：Fail-Closed 账本 vs 观测统计
* **`agentic-kit-api`**：[pkg/durable/usage.go](../pkg/durable/usage.go) 将每次模型/摘要调用视为不可逆外部消费。API 提交时冻结模型单价快照；Worker 派发模型请求前先落库 `InflightModel` 标记，若进程在响应记账前崩溃，接管进程直接提交 `BoundaryBlock` 将 Run 置为 `Blocked`（绝不盲目重试导致重复计费，也不把缺失 usage 当作 0 放行），必须通过 `POST /v1/runs/:id/unblock` 附人工审计理由显式解封。
* **`~/Code/agentic-kit`（`dev-v2.0.0`）**：记录 Run 级 Token 与缓存命中日志并对接 CozeLoop / OpenTelemetry 与 `service-monitor`，模型瞬时失败按统一重试预算自动恢复重试，优先保障终端对话连通率。

---

## 五、优劣势评估

### 当前仓库 `agentic-kit-api`（含配套 `worker`）

* **优势**：
  1. **故障恢复与状态一致性严密**：DB 租约 `epoch` 隔离、工具意图落库、事务性 Outbox 与 Redis 离线降级形成闭环，任意时刻杀进程均不会重复执行副作用工具或丢失事件。
  2. **长程任务与成本风控完备**：`Goal` 验收迭代、Stall 熔断、冻结单价、幂等账本与未知消费 `Blocked` 机制，能够满足高成本、长耗时、无人值守任务的生产容错要求。
  3. **架构解耦干净且安全边界明确**：零垂直场景耦合，Forge 租户/项目权限、Memory 受众隔离、Callback HMAC 验签与 LayerFS 内容寻址校验边界清晰，Go SDK 纯净易复用。
* **局限**：
  1. **产品层开箱能力较少**：不内置工作流图引擎、技能包市场、RAG 知识库接入、专有 OCR/图像理解工具与 IM 机器人渠道（通用受限浏览器工具默认关闭，需按需配置启用），业务方需在外部应用层自行组装。
  2. **P0、P1、P2 与 P3 共 14 项通用内核原语及配套生产加固已全部落地**：P0–P2 已覆盖实时双流 SSE、标准 MCP、双模式 Sub-Agent、多模态附件与产物索引、按需 Skill、Session Fork、沙箱热复用与受限浏览器、Memory 演进、明确零消费模型重试、全链路 OTel 与滞留巡检；P3 已在 Worker `v0.11.0`–`v0.13.0` 与 API `v0.18.0`+ 依次落地 Sandbox 原生 `glob`/`grep`（P3-12）、Artifact 签名 URL 直传与原生 PDF 隔离输入（P3-13）以及按模型 Token 吞吐量指标与 Grafana/告警模板（P3-14），并进一步补齐了双仓 Helm 监控模板（`Service`/`ServiceMonitor`/`PrometheusRule`）、Sandbox 多租户 K8s `NetworkPolicy` 隔离与 Go SDK `RunEventReader` + 端到端 Reference Demo。子 Run 的 Sandbox 写入按契约不回流父工作区。
  3. **运行期外部依赖门槛较高**：完整运行依赖 `artifact-go` 与 `forge-tenant-api`，生产级跨节点沙箱保存恢复需配置 JuiceFS `ReadWriteMany` 存储类。

### `~/Code/agentic-kit`（`origin/dev-v2.0.0` / `origin/dev-2.0.0`）

* **优势**：
  1. **产品功能矩阵完备**：一站式覆盖单智能体、Multi-Agent、可视化 Workflow、13/14 个高质量内置技能、MCP/OpenAPI 插件、知识库/数据库/本体工具、定时任务与主流企业 IM 渠道。
  2. **终端交互体验成熟**：具备逐 token 流式 SSE、思考过程展示、对话分支 Fork、OpenSearch 跨会话全文高亮搜索、LLM 九节滚动摘要、每日记忆整理与内置 Playwright 浏览器。
* **局限**：
  1. **单体耦合重、独立移植成本高**：深度绑定内部十余个基础设施客户端（AppForge、Prism、AuthCenter、Compute、Storage 等），难以脱离现有内网底座独立部署或作为通用内核复用。
  2. **缺少跨进程断点接管与强一致成本账本**：进程重启后在途 Run 由 `runreaper` 统一置为 `Failed`，缺少 `durable_step` 级副作用防重放、Outbox 离线兜底与未知消费熔断。
  3. **维护与回归半径大**：近百个 RPC 接口与多种业务形态共处同一代码库与数据模型中，任何核心表或执行链改动均涉及较大的跨模块回归范围。

---

## 六、内核待补齐能力优先级与进度跟踪

评估 `agentic-kit-api + agentic-kit-worker` 待补齐能力的原则是**守住通用内核边界**（见 [框架重构设计](refactoring-design.md#31-场景与通用能力的边界)）：工作流图引擎、IM 渠道、定时任务与垂直业务模板保留在外部场景层，内核优先补齐直接影响交互体验、工具生态接入、多智能体任务拆解与生产可观测性的通用运行时原语。

### 进度跟踪表

状态约定：`待实施` / `部分就绪` / `进行中` / `已完成`

| 优先级 | 编号 | 待补齐能力 | 涉及端 | 当前状态 | 备注 / 验收证据 |
| --- | --- | --- | --- | --- | --- |
| **P0** | 1 | 逐 Token 与思考过程（Thinking）实时流式输出 | API + Worker | `已完成` | API `v0.7.1` + Worker `v0.2.1` 双仓落地双流 SSE（`ModelReasoningDelta`/`ModelContentDelta`、无 `id:` 帧、中途补发、`?live=false`）、`model.stream` 开关与首帧前 `stream_options` 400 自动回退、可配置空闲超时及可选 Redis 积压合批 |
| **P0** | 2 | 厂商中立标准 MCP 工具协议支持 | API + Worker | `已完成` | API `v0.8.0` + Worker `v0.3.0` 双仓落地标准 Streamable HTTP MCP 发现（`mcp__<server>__<tool>`）、配置驱动策略（不采信远端 annotations）、Schema 规范化、隐私头隔离、`durable_step` 重放/审批保护与无条件会话清理 |
| **P0** | 3 | Worker 侧子智能体（Sub-Agent / `ChildRun`）执行闭环 | API + Worker | `已完成` | API `v0.9.0` + Worker `v0.4.0` 双仓落地双模式委派（模式 A `subAgents` 提交期冻结与独立单价 + 模式 B `selfDelegate` 动态分裂）、单事务 `SpawnChildAndAwait`、统一终态收口与防死锁锁序、`child:` 回调隔离及 Worker `delegate_subagent` 护栏 |
| **P0** | 4 | 多模态附件输入与产物文件索引契约 | API + Worker + SDK | `已完成` | API `v0.10.0` + Worker `v0.5.0` 双仓落地类型化 `Attachment`/`FileArtifact`/`ModelSpec.inputModalities`、`artifact-go ResolveAttachment` 强鉴权与版本冻结、单事务 `FinishStepWithArtifacts`、`context-v4` 视觉 token/文本字节分离计量与 `files` 固定索引块（支持 AIO/Sandbox 恢复链可读性区分），以及 Worker `UserInputMultiContent` 安全渲染与产物自动追踪 |
| **P1** | 5 | 按需加载的通用 Skill 挂载协议（不含技能市场） | API + Worker + SDK | `已完成` | 依托 `artifact-go v0.5.2`（`agent-skill`）实现零数据库迁移提交期清单冻结、`context-v4` `skills` 目录摘要、受控租约读接口 `POST /internal/v1/worker/runs/{id}/skills/read`（短期 `download` grant + S3 读取 + 有界缓存），以及 Worker `load_skill` 只读工具、`durable_step` 重放与 16 KiB `Exempt`/`skill` pin 压缩降级保护 |
| **P1** | 6 | 会话分支（Session Fork）与工作区检查点联动分叉 | API + SDK | `已完成` | 新增 `POST /v1/sessions/{id}/fork` 与 `Sessions.Fork` SDK，单事务复制作用域/历史消息（≤5000）/推导压缩水位，拦截交错 `Blocked` Run 与子会话分叉，联动绑定 LayerFS `restoreFromSandboxID` 并在 `ExecutionSpec.sessionID` 续跑时自动校验 profile/workspace 并冻结恢复链与文件索引 |
| **P1** | 7 | 沙箱会话级热复用（Idle TTL）与受限浏览器工具集 | API + Worker | `已完成` | **P1-7A 已完成**（API `v0.13.0` + Worker `v0.7.0`）：会话级 Idle TTL 热复用、两段式 `Idling`/`Idle`/`Rebinding` 状态机、按代际租约绑定、Guard `/idle` 换代协议、`Store.Defer` 工作区等待与 Fork/Goal/FileIndex 协同；**P1-7B 已完成**（API `v0.14.0` + Worker `v0.8.0`）：默认关闭全链路特性门控、受控出口代理（`SafeDialContext` 防 SSRF/DNS rebinding/重定向/WS 与两级可信出口透传）、Sandbox Center 按冻结 Spec 强授权与 `/browser` 协议、Guard UID `65533` 隔离与独立挂载点 `/workspace/.browser-screenshots` 可信截图、以及 Worker 显式工具集挂载、9 个受限浏览器工具与单事务 `FileArtifact` 落库 |
| **P1** | 8 | Memory 演进：`ProjectShared`、受控记忆提议与混合检索 | API + SDK | `已完成` | API `v0.15.0` 落地 `ProjectShared` 项目共享记忆维护与召回（统一归属 `project:<id>`、成员级回执隔离、跨成员版本历史与 `IncludeProjectShared` 开关）、受控记忆提议工作流（5 个 `/v1/memory-proposals*` 接口、项目共享强制人工审批、单事务 `Applying`+Operation、服务端权威 `EvidenceRef` 校验与失败自动回退）及零扩展 PostgreSQL 原生 FTS + CJK/词法 RRF 混合检索（`RecallFilter.Mode=hybrid`、向后兼容 `exact` 默认、存量 `NULL` 向量兼容与幂等升级指南 [memory-evolution-upgrade.md](memory-evolution-upgrade.md)） |
| **P2** | 9 | 明确零消费场景的模型限流/瞬时网络退避重试 | Worker | `已完成` | `agentic-kit-worker` 落地强类型零消费分类（HTTP `429`、写头前非超时 TCP `dial`/DNS 失败；`insufficient_quota` 与 DNS `NXDOMAIN` 直进 `Failed`）、`httptrace` 写字节/重定向/多次 RoundTrip 否决、真实 HTTP 状态与 64 KiB 429 原始正文守门（同时封堵 Eino 吞状态码导致的 500 假溢出与流内回退缺口）、主模型与摘要指数退避 + Equal Jitter + `Retry-After`（优先相对上游 `Date` 头）、数据库时钟 `ModelRetryNotBefore` 跨进程冷却、摘要单事务 `SummaryProgress` 游标与 `[ModelRetry]` 总开关；API 零代码改动 |
| **P2** | 10 | 跨 API-DB-Worker 全链路 OpenTelemetry 与队列指标 | API + Worker | `已完成` | 双仓落地共享 `pkg/telemetry`（仅注册 `TraceContext` 防公网 `baggage` 穿透、专用 `TELEMETRY_*` 环境变量、禁用态零侵入）、`durable_run.trace_parent`（`json:"-"` 不外泄，覆盖 `Submit`/`SpawnChild`/`QueueGoalIteration`/`ClaimOutboxWithTrace`/SSE Link 与 Worker 执行/模型/摘要/工具/Goal/出站 HTTP 全链路，OTLP 错误全脱敏）及低基数 Prometheus 指标（API 队列深度/Outbox 积压与发布/LayerFS 保存耗时 + Worker Claim/Renew/并发/Run 结果/零消费重试）与存量库迁移指南 [observability-upgrade.md](observability-upgrade.md) |
| **P2** | 11 | 异常滞留态（`Blocked` / `SaveBlocked` / `Pending`）巡检与会话检索 | API + SDK | `已完成` | 独立服务白名单、脱敏分页与 PostgreSQL 部分索引。会话标题支持字面子串搜索。见 [接口契约](api.md#异常滞留态运维巡检)与[索引升级](ops-inspection-upgrade.md)。 |
| **P3** | 12 | Sandbox 工作区原生 `glob` / `grep`（`ripgrep`）检索工具 | Worker | `已完成` | `agentic-kit-worker v0.11.0`（Chart `0.11.0`）落地 `GlobInfo`/`GrepRaw`：`ripgrep` 非 JSON 流式主路径 + 内置 Python 3 标准库兜底、`O_NOFOLLOW` `dir_fd`/`fchdir` 隔离防工作区及父级符号链接逃逸与 TOCTOU、单文件快照管道与目录模式 `--max-filesize` 50 MiB 上限、384 KiB 输出预算（Guard 请求体 ~8.7 KiB < 14 KiB）、200/100 跨文件上限、整文件 NUL 二进制跳过、真 `Glob ∩ FileType` 交集、迭代 O(1)-FD 目录遍历与 `*InputError` 自纠反馈；API 零改动 |
| **P3** | 13 | 多模态附件补完：Artifact 签名 URL 直传与原生 PDF 输入 | API + Worker + SDK | `已完成` | API `v0.18.0`（Chart `0.15.0`）+ Worker `v0.12.0`（Chart `0.12.0`）双仓落地：API 新增租约受控接口 `POST /internal/v1/worker/runs/{id}/attachments/access`（短生命周期 STS 预签名 URL 与 20 MiB inline 字节、按文件魔数嗅探校验、私密 query 拦截）与 `context-v4` `document`（PDF）投影及 Go SDK；Worker 新增默认关闭的 `[Attachments]` 策略与可信 HTTPS Origin 白名单、两阶段物化与 64 MiB 进程/40 MiB 单轮内存护栏、`--internal-validate-pdf` 隔离进程校验（`gopdf`）、Eino `RequestPayloadModifier` 带外零拷贝注入及响应/流式/错误体全链路凭据脱敏与重定向封堵 |
| **P3** | 14 | 按模型维度的 Token 吞吐量指标与 Grafana / 告警模板 | API + Worker + Docs | `已完成` | `agentic-kit-worker v0.13.0`（Chart `0.13.0`）新增 `agentic_worker_model_tokens_total{model,kind,token_type}`（区分主模型/摘要与 `input`/`cached_input`/`output`/`unknown` 守恒、无溢出减法、可选 `[Metrics]` 白名单或视图/collector 共享上限防高基数，并预置关键告警目标 0 值序列）；`agentic-kit-api` 零 Go 运行时改动，新增 [grafana-dashboard.json](observability/grafana-dashboard.json)（24 面板覆盖全量 18 项指标、Instant 状态卡与过滤空窗缓存命中率）、[prometheus-alerts.yaml](observability/prometheus-alerts.yaml)（13 条告警、跨集群 `by (cluster, namespace, job)` 隔离与 P2-11 巡检联动）及 [observability/README.md](observability/README.md) |

### 各项落地方向

* **P0（已全部落地并完成跨特性复审收口）**
  1. **逐 Token 与思考流输出（`P0-1`，已完成）**：API + Worker 已落地带 `include_usage` 的流式调用、`ModelReasoningDelta`/`ModelContentDelta` 双流 Redis 瞬态转发（不写 PostgreSQL `durable_event`）、`XREVRANGE` 有界建连补发、`model.stream` 开关、首帧前 `stream_options` 400 自动回退、分离的 `StreamFirstChunkTimeout` / `StreamIdleTimeout`，单轮结束后仍走 `RecordUsageWithCost` 与事务 Outbox 落库。
  2. **标准 MCP 工具协议（`P0-2`，已完成）**：在保持拒绝 `AppForgeMCP` 等专有协议前提下，已落地标准 Streamable HTTP MCP 发现（`mcp__<server>__<tool>`）、本地配置驱动策略映射、凭据环境变量格式/保留名校验与 Worker `[Credentials]` 白名单、隐私头默认不转发以及 `durable_step` 重放保护与会话清理。
  3. **Worker 子智能体执行闭环（`P0-3`，已完成）**：已落地 `subAgents`（专职冻结+独立单价）与 `selfDelegate`（动态委派）双模式、单事务 `SpawnChildAndAwait`、统一终态收口与防死锁锁序、`child:` 回调隔离及 Worker `delegate_subagent` 护栏（静态工具上限 127 / 委派 126，运行时总计 128）。
  4. **多模态附件与产物索引（`P0-4`，已完成）**：已落地类型化 `Attachment`/`FileArtifact`/`ModelSpec.inputModalities`、公网 `https://` 直传 SSRF 拦截、`artifact-go ResolveAttachment` 强鉴权与版本冻结、单事务 `FinishStepWithArtifacts`、`context-v4` 视觉 token 计量与 `files` 固定索引块，以及 Worker `UserInputMultiContent` 安全渲染。
* **P1（已全部落地，覆盖长程协同、沙箱浏览器与记忆演进）**
  5. **通用 Skill 挂载协议（`P1-5`，已完成）**：不引入技能市场与收藏夹产品接口，技能版本与文件完全托管在 `artifact-go`（`agent-skill`）；API 提交期冻结不可变版本与文件清单并注入 `skills` 目录摘要，通过 `/internal/v1/worker/runs/{id}/skills/read` 按有效租约与 Run 权威身份发放短期下载凭证读取；Worker 暴露内置只读 `load_skill` 工具（`durable_step` 防重复拉取），并在压缩中保护最新 `SKILL.md`（超限时自动降级为重载提示）。
  6. **会话分支与检查点联动分叉（`P1-6`，已完成）**：在 [session/router.go](../internal/app/session/router.go) 与 [session_fork.go](../pkg/durable/session_fork.go) 落地 `POST /v1/sessions/:id/fork` 及 `Sessions.Fork` SDK，按已完成轮次边界在单事务内复制作用域、推导压缩水位摘要与历史消息（保留原 `runID` 溯源），联动绑定 LayerFS 检查点 `restoreFromSandboxID`，并扩展 `ExecutionSpec.sessionID`、`loadConversationHistory` 与 `loadSessionFileIndex` 支持多级分叉续跑与工作区恢复。
  7. **沙箱会话级热复用与受限浏览器工具（`P1-7`，已完成）**：**P1-7A（已完成）**已在 [sandboxcenter](../internal/sandboxcenter/)、`guard-execd`、`pkg/durable` 与 Worker 落地会话级 Idle TTL 热复用（`Idling`/`Idle`/`Rebinding` 两段式状态机、按代际 `LeaseID`/`Generation` 鉴权、会话行串行选工作区、`Store.Defer` 不耗尝试次数退避、仅终代回填检查点、Fork/Goal/FileIndex 协同及存量库升级指南）；**P1-7B（已完成）**已在 [pkg/browserpolicy](../pkg/browserpolicy/)、[internal/browserproxy](../internal/browserproxy/)、[cmd/browser-egress-proxy](../cmd/browser-egress-proxy/)、[sandboxcenter](../internal/sandboxcenter/browser.go)、`guard-execd`、`browser_driver.py` 与 Worker 落地默认关闭特性门控、受控出口代理、`POST /v1/sandboxes/:id/browser` 持久浏览器协议（UID `65533` 隔离、stdin 传参、`/stop` 硬停止与 `/idle` 毫秒级打断、独立挂载点 `/workspace/.browser-screenshots` 可信截图发布）、Worker 显式按名挂载工具集、9 个受限浏览器工具与单事务 `FileArtifact` 落库（部署与灰度开闸见 [browser-rollout.md](sandbox-center/browser-rollout.md)）。
  8. **Memory 体系演进（`P1-8`，已完成）**：已在 [pkg/memory](../pkg/memory/)、[internal/app/memory](../internal/app/memory/)、[internal/table](../internal/table/) 与 [Go SDK](../sdk/go/agenticv1/agentic_client_memory_proposal.go) 落地三阶段演进：其一，补齐基于 Forge 读写权限的 `ProjectShared` 共享记忆维护、跨成员版本历史与 `RecallTx` 召回（统一条目归属 `project:<id>` 与真实调用者回执隔离、`IncludeProjectShared` 默认开启开关与幂等请求哈希绑定）；其二，新增受控候选记忆提议（Memory Proposal）与 5 个 `/v1/memory-proposals*` 接口（`ProjectShared` 强制人工审批、个人可选 `AutoApply`、每项目 200 条待审上限、服务端权威 `EvidenceRef` 校验、`memory_proposal → memory_operation → memory_entry` 全局锁序及撤权/离线恢复闭环）；其三，在零外部扩展前提下基于 PostgreSQL 原生 `tsvector` + GIN 索引与 Go 词法/CJK 二元组 RRF 融合落地 `RecallFilter.Mode=hybrid` 混合召回（默认 `exact` 完全向后兼容，存量 `NULL` 向量仍可召回），并提供幂等存量库升级指南 [memory-evolution-upgrade.md](memory-evolution-upgrade.md)。
* **P2（规模化生产运维护栏，已全部落地）**
  9. **明确零消费模型重试（`P2-9`，已完成）**：在 `agentic-kit-worker` 落地默认开启且可经 `[ModelRetry].Enabled = false` 退回纯 fail-closed 的明确零消费重试闭环。保持 HTTP 200 后流中断、5xx、连接重置、超时、重定向/重放与带消费迹象的 429 正文全部 fail-closed `Blocked` 不变；针对明确未计费的 HTTP `429` 与写头前非超时 TCP `dial`/DNS 失败，按 PostgreSQL `clock_timestamp()` 持久化清除在途标记与冷却截止时间后执行指数退避 + Equal Jitter（遵守 `Retry-After-Ms`/`Retry-After`）并在重发前复查预算与重写 marker；耗尽或冷却超 `MaxDelay` 时交 `Store.Retry` 入队（不触发摘要熔断，多块摘要单事务保存 `SummaryProgress` 防止已计费块重跑）。
  10. **全链路 OTel 与队列指标（`P2-10`，已完成）**：新增共享 `pkg/telemetry` 并在 `durable_run` 增加 `trace_parent` 列（`json:"-"` 不暴露至公开 HTTP/SSE/Redis 契约，存量库迁移见 [observability-upgrade.md](observability-upgrade.md)），打通 API HTTP → `durable.submit` → PostgreSQL 队列（含 `SpawnChild` / `QueueGoalIteration` 继承）→ Worker（`worker.run.execute` / `model` / `summary` / `tool` / `goal.advance` / `evaluation.recover` 与出站仅注 `traceparent`、OTLP 错误分类脱敏）→ Outbox Relay（`ClaimOutboxWithTrace` 不锁 `durable_run`）→ SSE（单连接 `run.sse.stream` + Span Link）；同时接入 `server-go/metrics`（默认 `MetricsEnable=false`，支持 `AdminListen` 隔离），暴露 API 侧队列深度（单快照原子 Collector）、Outbox 积压/滞后与发布耗时、LayerFS 保存耗时与结果，以及 Worker 侧 Claim、租约续期、在途并发、Run 结局耗时与零消费重试等低基数 Prometheus 指标。
  11. **异常滞留态运维巡检与会话筛选（`P2-11`，已完成）**。独立 Ops 服务白名单保护 `Blocked` Run、`SaveBlocked` 沙箱和滞留 Memory 回执的只读巡检。接口按数据库时间锚点与 ID 分页，返回脱敏投影。`GET /v1/sessions` 与 Go SDK 支持标题关键词筛选，保留租户、项目与 owner 隔离。见 [HTTP 契约](api.md#异常滞留态运维巡检)与[索引升级指南](ops-inspection-upgrade.md)。
* **P3（2026-12-06 增量对比后排入的通用内核补强，已全部落地）**
  12. **Sandbox 工作区原生 `glob` / `grep`（`P3-12`，已完成）**：已在 `agentic-kit-worker v0.11.0` 的 `internal/adapters/sandbox` 实现 `GlobInfo` 与 `GrepRaw`，主路径走非 JSON 流式 `rg`（消除 `submatches` 内存放大），沙箱镜像缺少 `rg` 时自动切入同契约纯 Python 3 标准库兜底；通过逐段 `O_NOFOLLOW` `dir_fd` + `fchdir` 消除工作区/父级链接逃逸与 TOCTOU，落实单文件 50 MiB 快照与目录 `--max-filesize`、384 KiB 输出预算与 zlib 压缩嵌入脚本（Guard 请求体 ~8.7 KiB < 14 KiB）、200 路径 / 100 匹配全局上限、整文件 NUL 二进制跳过、真 `Glob ∩ FileType` 交集与迭代 O(1)-FD 目录遍历，复用 `durable.ReadOnly` 重放与 `*InputError` 模型自纠反馈；API 零代码改动。
  13. **多模态附件补完（`P3-13`，已完成）**：已在 `agentic-kit-api v0.18.0` 与 `agentic-kit-worker v0.12.0` 双仓落地。API 侧新增租约受控的 `POST /internal/v1/worker/runs/{id}/attachments/access`（支持 `auto`/`inline` 交付、STS 短生命周期预签名与文件头魔数/容器校验、拦截带私密令牌的公网 URL）、`context-v4` 原生 `document`（PDF）投影与预算计量及 Go SDK；Worker 侧新增默认关闭的 `[Attachments]` 配置与严格 HTTPS `TrustedModelOrigins` 白名单、两阶段物化与单次重派刷新、64 MiB 进程信号量 / 40 MiB 单轮编码前上限护栏、`--internal-validate-pdf` 隔离进程 `gopdf` 校验（页数/加密/96 MiB 堆看门狗，兼容 `FROM scratch`）、Eino `RequestPayloadModifier` 带外零拷贝注入（不落库、不进 Checkpoint/摘要）以及非流式/流式/错误体/HTTP 200 错误帧全链路脱敏与严格同 Origin 重定向拦截，保持零专有 OCR/S3 耦合。
  14. **模型 Token 吞吐量指标与运维看板模板（`P3-14`，已完成）**：已在 `agentic-kit-worker v0.13.0` 与 `agentic-kit-api` `docs/observability/` 落地。Worker 新增进程内尽力而为的运维吞吐量指标 `agentic_worker_model_tokens_total{model,kind,token_type}`（主模型 `model` 与摘要 `summary`、无重复计数的 `input`/`cached_input`/`output` 及无溢出守恒差额 `unknown`，权威计费仍以 `durable_usage` 为准），提供 `[Metrics].AllowedModels` 白名单与视图/共享 collector 双重 `MaxModels` 上限（默认 64、上限 256）并在启动时为关键告警目标标签预置 `0` 值；API 侧零 Go 运行时改动，沉淀了覆盖全量 18 项真实指标的 [grafana-dashboard.json](observability/grafana-dashboard.json)、3 组 13 条告警的 [prometheus-alerts.yaml](observability/prometheus-alerts.yaml)（按完整目标标签匹配单副本新鲜度并按 `cluster`/`namespace`/`job` 聚合，避免跨集群错配或同库不同 `node` 翻倍，联动 P2-11 只读巡检）及 [observability/README.md](observability/README.md)。

### 明确不纳入补齐清单的项（保留在外部场景层）

以下 `agentic-kit` 能力属于产品应用层，继续通过 [Go SDK](../sdk/go/agenticv1/README.md) 在外部独立服务组装，不迁入通用内核：

* **可视化 DAG 工作流引擎（`compose`）与单节点调试器**：属于低代码编排产品，与持久化单/子 Agent 内核正交。
* **飞书 / 钉钉 / 企业微信 / 蓝信等 IM 渠道连接器与定时任务（Cron）调度器**：属于消息网关与外部触发器层，通过 `/v1/sessions` 或 `/internal/v1/executions` 对接即可。
* **固定业务场景模板（如写作助手、Coding 审批流）与离线评测数据集平台**：由各自垂直业务应用独立演进。

---

## 七、后续增量对比流程与历史对比记录

每次 `~/Code/agentic-kit` 发生更新需要核对或跟进时，按以下只读步骤执行增量对比（严禁在 `~/Code/agentic-kit` 工作区执行 `git checkout` / `git switch` 或产生未提交修改）：

1. **识别最新活跃开发分支**（离线或无法拉取远端时跳过 `fetch` 并在记录中注明本地引用刷新时间）：
   ```bash
   git -C ~/Code/agentic-kit fetch origin
   git -C ~/Code/agentic-kit for-each-ref --sort=-committerdate refs/remotes/origin/ \
     --format='%(committerdate:iso8601) %(refname:short) %(objectname:short) %(subject)' | head -n 15
   ```
   锁定最新活跃主线开发分支（注意区分主线 `dev-*` / `master` 与特定客户定制分支 `proj-*`）。
2. **提取双边增量提交与改动范围**：
   ```bash
   git -C ~/Code/agentic-kit log <上次基线SHA>..<新SHA> --oneline
   git -C ~/Code/agentic-kit diff --dirstat=files,0 <上次基线SHA>..<新SHA>
   git -C ~/Code/agentic-kit show <新SHA>:docs/agent-requirement-index.md | tail -n 60
   git -C /Users/light/Code/agentic-kit-api log <上次API基线SHA>..HEAD --oneline
   ```
   按需使用 `git -C ~/Code/agentic-kit show <新SHA>:<path>` 只读查看关键变更源码或需求记录文档。
3. **三类口径评估变更影响**：
   - **内核能力可吸收项**：涉及持久执行、上下文压缩、沙箱安全、工具协议或恢复边界的通用改进，评估是否纳入第六节待补齐能力列表或调整优先级。
   - **边界外产品项**：属于工作流节点、技能包、专有插件、IM 渠道、业务模板或评测的功能，确认继续保持在通用内核之外。
   - **契约或差距变化项**：双边已有对应能力但实现策略或优劣对比发生变化，就地更新本文档第一至五节对应条目；若本仓库或 `agentic-kit-worker` 已完成第六节中的某项能力，同步更新其 `当前状态` 与验收证据链接。
4. **回填基线与记录**：更新文首“当前对比基线”表的分支、提交 SHA 与对比日期，并在下方“历史对比记录”顶部按日期倒序追加一条新记录。

### 历史对比记录

* **2026-12-08 Context 与 Memory 五项内核深化能力双仓落地（经 `gpt-6.2-astra` 方案评审与三轮代码复核闭环）**：基于与上游 `origin/release-v2.1.0` 的深度机制对比，在零数据库 Schema 迁移前提下，双仓（`agentic-kit-api` + `agentic-kit-worker`）新增五项通用内核能力：（A）`Store.ReadStepResultByRun` 同会话跨 Run（含 Fork 截断边界与 `Tool`/`ClarificationAnswer`/`ReviewResult` 三类结果行）无碰撞结构化回读、摘要本轮 `<runID>:<stepID>` 句柄前缀统一及默认页 `1.1x` 尾页探测；（B）Worker 滚动摘要升级为 7 节模板（含用户请求演进时间线、安全约束最小原文引文、有界动态预算 `Steers` 入摘与置尾 30 行索引表）及 API `context-v4` 关键块新旧任务意图消歧提示；（C）`Store.ListSessionHistory` 与 Worker `list_history_messages` 只读历史脉络目录（不破 127 静态工具上限，按可用槽位挂载，单行 `seq` 游标与 16 KiB JSON 硬上限，探测瞬时 DB 错走有界 `commitRetry`）；（D）Memory 全写入/提议/审批备注路径确定性高敏凭据与 PII 红线拦截（读写分离，保护历史归档版本读取、后台 Pending 恢复与已成功操作同键重放）；（E）默认关闭的 `ToolsetMemory = "memory"`（无文件系统解耦）、API 租约受控路由 `POST /internal/v1/worker/runs/:id/memory-proposals`（首版仅开放私人范围且项目 Run `OwnerPrivate` 保留项目分区与 Forge 写权、单事务锁校验租约与冻结 `Assistant` 决策/哈希、同键幂等与 10 条配额、合并更新继承目标 `AgentID`/`OutputVisibility`/`ValidUntil`/缺省 `SubjectKey` 且拒绝显式空串覆盖、强制 `PendingReview`）及独立 SDK `WorkerMemoryProposalAPI` 与 Worker `propose_memory` 脱敏工具。

* **2026-12-08 增量对比 `origin/release-v2.1.0`（`ba08882f`）并收口三项生产加固与 SDK 底座**：只读核对上游 `72bf8c94..ba08882f` 的 16 个非合并提交（以及 `origin/dev-v2.1.0-zyh` `b31afc9c`）：（1）`3af76611`（Sandbox `ripgrep` 搜索）已由本仓 P3-12（`agentic-kit-worker v0.11.0`）完整覆盖；（2）`64a72036` 主体为产品层 OpenSearch 历史检索主模型 Markdown 摘要与对话模板重构，继续留在内核外，其 `<history_compressed>` / `<system_reminder>` 标签仅属提示词包装细节，当前 `context-v4` 无需引入不必要变更；（3）`ce831aab` / `9349050d`（Claw/多智能体调用已发布工作流）及执行面进程见证中，工作流属产品层，崩溃接管已由本仓 PostgreSQL 租约 + `epoch` 隔离与 `durable_step` 覆盖；（4）其余 12 个提交（个人/组织技能 `scope`、Claw/多智能体资源绑定统一与排序、技能迁移 CLI 及 `b31afc9c` 能力页列表统一）均属产品应用层，继续保持在通用内核外。同期本仓与 `agentic-kit-worker` 在 P0–P3 收官基础上完成三项加固交付：双仓 Helm 监控模板与告警漂移校验（`064fb79` / `7c9bbf9`，Chart `0.15.1` / `0.13.1`）、默认关闭的 Sandbox 多租户 K8s `NetworkPolicy` 隔离（`51e99bd`）以及 Go SDK `RunEventReader` SSE 解码器与端到端 Reference Demo（`3186cf1`，[examples/sdk-reference](../examples/sdk-reference/README.md)）。Memory 演进评估结论：在 P1-8 已落地 `ProjectShared`、受控 Memory Proposal 与 PostgreSQL FTS + CJK RRF 混合召回的基础上，向量检索与后台 LLM 自动整理待实际业务出现跨语言语义召回刚需后再评估引入，避免提前增加外部向量扩展与后台模型开销。

* **2026-12-08 P3-14（按模型 Token 吞吐量指标与 Grafana/告警模板）落地，P0–P3 共 14 项全部收官**：`agentic-kit-worker v0.13.0`（Chart `0.13.0`）新增 `agentic_worker_model_tokens_total{model,kind,token_type}`、防高基数 `[Metrics]` 配置（白名单 + 视图/共享 collector 双重动态上限）与关键告警目标 0 值预置；`agentic-kit-api` 零 Go 运行时改动，沉淀覆盖全量 18 项指标的 [grafana-dashboard.json](observability/grafana-dashboard.json)、13 条跨集群安全聚合的 [prometheus-alerts.yaml](observability/prometheus-alerts.yaml) 与 [observability/README.md](observability/README.md)（联动 P2-11 只读巡检）。至此 P0–P3 全部 14 项通用内核补强能力全部完成。

* **2026-12-08 P3-13（Artifact 签名 URL 直传与原生 PDF 输入）双仓落地**：`agentic-kit-api v0.18.0`（Chart `0.15.0`）落地租约受控附件访问接口 `/internal/v1/worker/runs/{id}/attachments/access`、文件魔数/媒体容器校验、私密令牌 URL 拦截、`context-v4` 原生 PDF 投影及 Go SDK；`agentic-kit-worker v0.12.0`（Chart `0.12.0`）落地默认关闭的 `[Attachments]` 策略与可信模型 Origin 白名单、两阶段物化与 64 MiB/40 MiB 内存预算、`--internal-validate-pdf` 隔离进程 PDF 校验（`gopdf`）、带外零拷贝注入、全链路凭据脱敏与重定向封堵。下一项推进 P3-14（按模型 Token 吞吐量指标与 Grafana/告警模板）。

* **2026-12-07 P3-12（Sandbox 工作区原生 `glob`/`grep`）落地**：`agentic-kit-worker v0.11.0`（Chart `0.11.0`）实现 Sandbox `GlobInfo`/`GrepRaw`（`ripgrep` 非 JSON 流式主路径 + 纯 Python 3 兜底、`O_NOFOLLOW` `dir_fd` 隔离、50 MiB/384 KiB/Guard 16 KiB 护栏、200/100 上限与 Eino `durable_step` 重放集成），`agentic-kit-api` 零代码改动。下一项推进 P3-13（Artifact 签名 URL 直传与原生 PDF 输入）。

* **2026-12-06 增量对比 `origin/release-v2.1.0`（`72bf8c94`）与 `origin/dev-v2.1.0-xl`（`138428f9`），排入 P3-12..P3-14**：只读刷新上游引用后核对 `c9ecfe80..72bf8c94` 与 `dev-v2.1.0-xl` 增量。上游新增多围绕内置技能目录统一至 `/skills/builtin` 与独立解耦、Claw/多智能体资源绑定与工作流调用、GLM-OCR/图像理解工具及应用广场删除校验，均属产品应用层继续保持在内核外；上游 `RunCompleted` 落库与统一 OTel TraceID 已被本仓 Outbox 与 P2-10 覆盖，浏览器截图非空校验已由本仓受保护截图挂载点与 Worker 回执校验覆盖（生产镜像核查即可），Sandbox DNS 5353 与 `AllowedServices` 留作后续引入 K8s NetworkPolicy 的设计参考。据此同步修正本文档过时的浏览器/可观测性描述，并将 **P3-12（Sandbox `ripgrep` `glob`/`grep`）**、**P3-13（Artifact 签名 URL 直传与原生 PDF 输入）** 与 **P3-14（按模型 Token 吞吐量指标与 Grafana/告警模板）** 纳入第六节待补齐候选表。

* **2026-12-03 P2-11 落地，P2 收官**。`agentic-kit-api` 增加三条只读巡检接口及对应部分索引，补齐会话标题筛选、Go SDK 参数和存量库并发建索引流程。

* **2026-12-03 P2-10（跨 API-DB-Worker 全链路 OTel 与队列指标）落地**：双仓完成共享 `pkg/telemetry`（仅 `TraceContext` 传播、专用 `TELEMETRY_*` 变量、默认关闭零副作用）、`durable_run.trace_parent` 跨进程透传与脱敏 Span 串联（API/Submit/Child/Goal/Outbox/SSE/Worker/出站 HTTP），以及 API（队列深度原子快照、Outbox 积压与发布、LayerFS 保存耗时）与 Worker（Claim、租约续期、在途并发、Run 结局、零消费重试）全套低基数 Prometheus 指标，并补充存量库迁移与指标口径指南 [observability-upgrade.md](observability-upgrade.md)。下一项进入 P2 收官项 P2-11（异常滞留态运维巡检与会话筛选）。
* **2026-12-03 P2-9（明确零消费模型重试）落地**：`agentic-kit-worker` 完成主模型（流式/非流式）与摘要模型的明确零消费分类与指数退避重试，保留响应中断、5xx、超时、重定向/多轮传输与含消费迹象 429 正文的 fail-closed `Blocked` 保护，补充真实 HTTP 状态守门（同步修补 Eino 丢状态码导致 500/畸形响应误判溢出的缺口）、数据库时钟跨进程冷却、多块摘要 `RecordUsageWithCost` 同事务游标及 `[ModelRetry]` 配置与进程强杀回归；`agentic-kit-api` 零代码改动，仅同步设计、经验与对比文档。下一项推进 P2-10（全链路 OTel 与队列指标）。
* **2026-12-03 P1-8（Memory 演进）全部落地，P0/P1 里程碑收官**：基于 `agentic-kit-api`（`v0.15.0`，Chart `0.12.0`；`agentic-kit-worker` 零改动），完成 `ProjectShared` 共享记忆隔离与召回、受控记忆提议（Memory Proposal）审批与服务端证据校验闭环，以及零外部扩展的 PostgreSQL 原生 FTS + CJK/词法 RRF 混合检索，并补充存量库幂等升级文档 [memory-evolution-upgrade.md](memory-evolution-upgrade.md)。至此 P0 与 P1 共 8 项核心能力全部完成，下一阶段进入 P2（P2-9..P2-11 生产运维护栏）。
* **2026-12-01 P1-5..P1-7（通用 Skill、Session Fork、沙箱热复用与受限浏览器）全部落地**：基于 `agentic-kit-api`（`v0.14.0`）与 `agentic-kit-worker`（`v0.8.0`），相继完成 P1-5（通用 Skill 按需挂载）、P1-6（Session Fork 与工作区检查点联动分叉）、P1-7A（会话级 Idle TTL 沙箱热复用）与 P1-7B（受限浏览器工具集：默认关闭门控、受控出口代理、Center 强授权、Guard UID `65533` 隔离与独立挂载点截图发布、Worker 显式工具集挂载及 9 个受限浏览器工具与单事务制品落库）。下一阶段进入 P1-8（Memory 演进）。
* **2026-11-27 P0-1..P0-4 全部落地与整体复审收口**：基于 `agentic-kit-api`（`v0.10.1`）与 `agentic-kit-worker`（`v0.5.1`），已全部补齐 P0-1（双流 SSE 实时输出）、P0-2（标准 Streamable HTTP MCP）、P0-3（双模式 Sub-Agent 闭环）与 P0-4（多模态附件与会话文件索引），并同步完成凭据环境变量白名单/保留名拦截、127/126/128 工具上限统一、流式首响与空闲超时解耦、直传媒体公网 HTTPS SSRF 拦截、SSE `XREVRANGE` 有界补发及 SDK/文档同步。下一阶段进入 P1（通用 Skill、Session Fork、沙箱热复用/受限浏览器、Memory 演进）。
* **2026-11-24 首版全量基线对比**：基于 `agentic-kit-api`（`main` @ `54922f0`）+ `agentic-kit-worker`（`main` @ `0434172`）与 `~/Code/agentic-kit`（`origin/dev-v2.0.0` @ `c9ecfe80` 及 `origin/dev-2.0.0` @ `18ab6c92`）完成全量架构、路由、持久执行、上下文压缩、记忆、沙箱、技能、渠道与工作流对比，并确立 P0/P1/P2 共 11 项内核待补齐能力进度基线（`P0-3` 为 `部分就绪`，其余 10 项为 `待实施`）。确认本仓库已完成 `context-v4` 与 `ActorProject` 记忆隔离等内核能力建设，后续重点按 P0 优先推进流式输出、标准 MCP、子智能体闭环与多模态附件契约，同时保持工作流、技能市场、渠道与专有插件继续归属外部场景层。
