# 验证范围经验

## 明确外部依赖用例是否真的执行

本项目持久化测试需要 PostgreSQL，事件发布测试还需要 Redis。缺少环境变量时，部分测试会跳过；单独看到 `go test` 成功不能证明这些行为通过。

`make integration` 先检查 `TEST_DATABASE_URL` 和 `TEST_REDIS_URL`，再运行全仓库 race 测试与 vet。验证使用隔离数据库或 schema，避免修改已有业务数据。依赖升级还需关闭 workspace 验证正式模块，具体启动和命令以 [README](../../README.md) 与 [Makefile](../../Makefile) 为准。

Memory 真实 artifact 联调另需 `ARTIFACT_TEST_PG_DSN`；未设置时，artifact fixture 会跳过用例，即使上述两个变量齐全也不能证明归档联调通过。使用同一测试 PostgreSQL 地址即可，artifact 与 Memory 各自创建并清理随机 schema。通过 `go test -v -run '^TestArtifactIntegration'` 确认用例实际执行。证据：[真实 artifact 联调测试](../../internal/app/memory/artifact_integration_test.go)。其中 Pending 恢复通过代理丢弃已经提交的发布响应，再注入 503 后恢复连接；这验证同键重放与本地激活，不代表已经做过独立进程强杀或外部网络故障演练。

## 生命周期与 SSE 使用真实 HTTP 连接验证

handler 测试可以覆盖绑定和响应，但无法完整验证 app.Run 装配、就绪状态、后台任务退出和 SSE 写入期限。SSE 依赖真实连接提供逐次写入期限，测试中的 ResponseRecorder 不能代替这项能力。

本项目通过真实 HTTP 服务验证入口生命周期、SDK 调用和已提交事件回放，并等待 app.Run 返回，验证入口完成退出。OpenAPI 则核对生成文档的操作和路径参数是否对应实际路由。

证据：[框架生命周期测试](../../service/api_test.go)、[HTTP 与 SSE 契约测试](../../service/router_test.go)、[OpenAPI 路由测试](../../service/openapi_test.go)。

## Forge 假服务需要保留可空的项目字段

租户范围请求不带项目时，不要发送值为空的 `X-Forge-Project-ID`。Forge scope resolve 假服务响应必须包含 `project_id: null`；省略字段不满足当前 SDK 的响应契约，会使生命周期测试在业务路由执行前返回 503。

修复测试 transport 的空项目 Header 和假服务响应后，`TestAPIFrameworkLifecycle` 及全仓 race 测试通过。证据：[生命周期测试](../../service/api_test.go)、[共享请求 transport](../../service/router_test.go)；本次结果见[验证记录](../verification.md#2026-11-16-forge-鉴权与租户隔离)。

内部传播测试需要分别模拟服务身份验证和业务读权限。租户级共享 Prompt 使用空 `project_id` 检查读权限，测试应保留服务调用资格，单独撤销目标用户的租户读权限，并确认固定版本热缓存、冷缓存和别名请求均返回 403。参见[内部执行撤权测试](../../service/submission_prompt_test.go)和[接口契约](../api.md)。

## 项目记忆撤权还要检查公开归档入口

启用 `ActorProject` 远端归档的部署需要同时验证 Memory HTTP 和用户可达的 Artifact 入口。用专用用户和项目发布测试条目，撤销项目读权限后，分别验证 Memory 隐藏详情和历史、公开 Artifact 无法返回该归档版本，以及受信服务还能访问归档。

OrbStack 原先部署的 Artifact `v0.5.1` 按存储归属授权，测试用户撤权后仍能读取自己的归档版本。修复在 Artifact 验证 `agent-memory` 调用方并过滤查询，覆盖网关的 `/artifact`、`/storage` 和直接访问。验收时还要验证可信服务读取同一固定版本成功，以区分权限生效和服务故障。证据见 [Forge 网关归档撤权复测](../verification.md#2026-11-23-orbstack-forge-网关归档撤权复测)。

## 恢复承诺需要跨进程故障验证

恢复行为涉及独立 API、数据库、worker 执行权和已提交工具结果。只重建内存对象，无法证明进程退出后这些信息还能被新执行者正确使用。

相邻 worker 仓库的 `TestProcessKillResumesWithoutRepeatingTool` 实际启动 API 与 worker 子进程，在工具结果已提交、下一次模型调用被阻塞时强杀 worker，再由替代执行者接管。断言覆盖任务完成、epoch 递增、工具只调用一次和 Redis 不可用时的 SSE 回放。修改共享 durable 契约或恢复行为时，应保留这项验证。

证据与测试范围见 [验证记录](../verification.md) 中的“强杀进程验证”和“server-go v0.9.0 重构与 Coding 根模块升级”。该证据针对已提交步骤的恢复；外部工具去重与 checkpoint 格式约束仍以 [恢复设计](../design.md) 为准。
