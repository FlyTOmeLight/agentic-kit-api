# Go SDK Reference Demo

用公开 Go SDK 创建并发布 Agent，提交带 PDF 和图像的会话消息，再用同一个幂等键重放。CLI 同时读模型增量和持久事件，在人工等待点关闭连接，用 `LastEventID` 续订；任务完成后读取附件及文件产物、检索会话标题并分叉。

## 运行

准备能连接 Forge、Artifact 和 worker 的 Agentic Kit API。模型需要支持流式输出和相应的输入模态。PDF 使用当前用户可访问的 ready Artifact 文件引用；图片可用 Artifact 文件或模型可访问的公网 HTTPS URL。若要将 PDF 字节直传给模型，还需要 API 和 worker 启用 Artifact 直传及 Worker 服务鉴权。[附件契约](../../docs/api.md#附件与文件索引)

在仓库根目录执行。先在环境中设置 `AGENTIC_TOKEN`（Forge 用户凭据）、`AGENTIC_BASE_URL` 和 `AGENTIC_TENANT_ID`。项目会话另设 `AGENTIC_PROJECT_ID`。后三个值也可用 `-base-url`、`-tenant-id` 和 `-project-id` 指定。

```sh
GOWORK=off go run ./examples/sdk-reference \
  -model 'your-multimodal-model' \
  -model-url 'https://model.example.com/v1' \
  -model-key-env MODEL_API_KEY \
  -pdf-artifact 'artifact://tenant/artifacts/demo/versions/v1/files/source.pdf' \
  -image-uri 'https://media.example.com/diagram.png' \
  -answer '面向工程团队'
```

`-model-url` 从 worker 侧访问，`-model-key-env` 是 worker 上的环境变量名。图片默认为 `image/png`，可用 `-image-media-type` 指定。`-query` 可替换示例问题。`-timeout` 默认 5 分钟，Ctrl+C 可退出。

`-answer` 和 `-review-result` 分别提供已确认的澄清回答和人工审核结果。CLI 只在对应等待态提交结果，缺少结果时会打印 Run ID 和等待步骤后退出。可用 `-review-tool-url` 配置一个测试用的 Unsafe HTTP 工具来演示 `NeedsReview`。例如，让测试工具返回会触发人工确认的 5xx。模型是否调用工具由实际输出决定。CLI 会打印 Run 已索引的 `FileArtifact`，产物由 worker 的受信任文件工具写入，下面的集成测试可稳定验证有产物的场景。

## 巡检与解封 Blocked Run

启用服务端 `[Ops].AllowedServices`，在 `AGENTIC_OPS_TOKEN` 中配置白名单内的 Forge 服务凭据。`-inspect-blocked` 通过标准 HTTP 分页巡检当前租户。使用 `-unblock-run` 指定已核查的 Run 后，CLI 用该条巡检记录的 epoch 和指定原因，通过用户 SDK 解封。该用户须能访问该 Run，项目归属仍由用户凭据和 `AGENTIC_PROJECT_ID` 决定。

```sh
GOWORK=off go run ./examples/sdk-reference -inspect-blocked
GOWORK=off go run ./examples/sdk-reference \
  -unblock-run '<runID>' -unblock-reason '已核查模型消费结果，授权重新派发'
```

## 本地端到端测试

准备 PostgreSQL 和 Redis 测试实例，并设置 `TEST_DATABASE_URL`、`TEST_REDIS_URL`。下列测试使用真实 HTTP 路由、PostgreSQL 持久状态、Redis 流和 Fake Artifact/Forge 服务，由测试驱动 worker 的领取和提交操作。

```sh
GOWORK=off go test -tags=nomsgpack -race -count=1 -v -run '^TestSDKReferenceEndToEndWorkflow$' ./service
```

测试验证 Agent 发布、PDF 版本冻结、图像附件、同键重放、双流分流、按游标续订、澄清与审批恢复、工具产物关联、标题检索、分叉历史复制，以及 Ops 拒绝用户凭据、接受服务凭据后通过 `Runs.Unblock` 恢复 `Queued`。
