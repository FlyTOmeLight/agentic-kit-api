# 可观测性指标、Grafana 看板与告警模板（P2-10 / P2-11 / P3-14）

本目录沉淀面向 `agentic-kit-api` 与 `agentic-kit-worker` 生产部署的 Prometheus 指标口径、Grafana 看板模板及告警规则样例：

- [grafana-dashboard.json](grafana-dashboard.json)：开箱即用的 Grafana 看板 JSON（UID `agentic-kit-overview`），覆盖异常滞留与 P2-11 运维巡检、按模型 Token 吞吐量与缓存命中率、API 队列 / Outbox / LayerFS，以及 Worker 执行 / 租约 / 零消费重试。
- [prometheus-alerts.yaml](prometheus-alerts.yaml)：13 条可直接加载的 Prometheus 告警规则，附阈值依据、持续时间与处理指引（含 P2-11 只读巡检接口联动）。

前置数据库迁移、OTel 环境变量与管理口配置请先阅读 [P2-10 可观测性升级](../observability-upgrade.md)。

---

## 1. 全量指标清单与聚合口径

### API 侧（`agentic-kit-api`）

| 指标名 | 类型 | 标签 | 聚合口径与说明 |
| --- | --- | --- | --- |
| `agentic_queue_depth` | Gauge | `state`（`ready`、`delayed`、`running`、`expired_lease`、`waiting_clarification`、`needs_review`、`waiting_external`、`blocked`） | DB 全局快照；跨副本必须按新鲜副本取 `max by (state)`，**不可 `sum()`** |
| `agentic_queue_metrics_last_success_timestamp_seconds` | Gauge | — | 最近一次成功抓取队列快照的 Unix 时间戳；与 `time()` 做差判断新鲜度 |
| `agentic_queue_metrics_scrape_errors_total` | Counter | — | 队列快照抓取失败次数；按副本 `sum(rate(...))` |
| `agentic_outbox_pending_events` | Gauge | — | DB 全局待发布 Outbox 事件数；按新鲜副本取 `max` |
| `agentic_outbox_oldest_pending_age_seconds` | Gauge | — | 最旧待发布 Outbox 事件滞后秒数；按新鲜副本取 `max` |
| `agentic_outbox_publish_total` | Counter | `result`（`ok`、`error`） | Outbox 发布计数；跨副本 `sum by (result) (rate(...))` |
| `agentic_outbox_publish_duration_seconds` | Histogram | — | Outbox 发布耗时分布；用 `histogram_quantile` 聚合 `_bucket` |
| `agentic_layerfs_save_total` | Counter | `mode`（`hostpath`、`pvc`）、`result`（`succeeded`、`retry`、`failed_attempt`） | LayerFS 保存事件；注意 `failed_attempt` 为进程级去重观测计数 |
| `agentic_layerfs_save_duration_seconds` | Histogram | `mode`、`result` | LayerFS 保存耗时（从 `stopped_at` 到确认保存） |

### Worker 侧（`agentic-kit-worker`）

| 指标名 | 类型 | 标签 | 聚合口径与说明 |
| --- | --- | --- | --- |
| `agentic_worker_model_tokens_total` | Counter | `model`、`kind`（`model`、`summary`）、`token_type`（`input`、`cached_input`、`output`、`unknown`） | Worker 进程内尽力而为的模型 Token 吞吐量计数（**P3-14 新增**，面向 TPM 监控与缓存命中率分析；权威计费账本仍以 PostgreSQL `durable_usage` 为准，进程内 Counter 不覆盖崩溃前未抓取窗口，也不对幂等重放冲突去重）。`input` 为未命中缓存的 prompt token，`cached_input` 为命中缓存的 prompt token，`output` 为 completion token（已含 reasoning），`unknown` 记录 `TotalTokens` 超出 `PromptTokens + CompletionTokens` 的未拆分差额（含仅返回 `TotalTokens` 场景），四者相加无重复计数 |
| `agentic_worker_active_runs` | Gauge | — | 单副本正在执行的 Run Epoch 数；跨副本 `sum()` 得集群总并发 |
| `agentic_worker_run_duration_seconds` | Histogram | `outcome`（`completed`、`failed`、`blocked`、`paused`、`requeued`、`interrupted`） | 单次执行轮次耗时；`_count` 同时提供按结局的吞吐速率 |
| `agentic_worker_claim_total` | Counter | `kind`（`run`、`evaluation`）、`result`（`claimed`、`empty`、`error`） | 队列领取结果计数 |
| `agentic_worker_claim_duration_seconds` | Histogram | `kind`、`result` | 队列领取耗时分布 |
| `agentic_worker_lease_renew_total` | Counter | `kind`（`run`、`evaluation`）、`result`（`ok`、`lease_lost`、`error`） | 租约续期结果计数 |
| `agentic_worker_lease_renew_duration_seconds` | Histogram | `kind` | 租约续期耗时分布 |
| `agentic_worker_model_retry_total` | Counter | `kind`（`model`、`summary`）、`reason`（`http_429`、`insufficient_quota`、`dns_not_found`、`dns_error`、`tcp_dial`）、`action`（`local_retry`、`requeue`、`rejected_no_retry`） | 明确零消费模型拒绝后的退避、重入队或直接拒收计数 |

> **多数据库/多集群部署与首次采样提示**：告警与看板均采用 `and` / `and ignoring(state)`（在完整目标标签集上匹配单副本新鲜度）配合 `max by (cluster, namespace, job, ...)` 去重同库多副本，既防止不同 `cluster`/`namespace`/`job` 的独立数据库跨集群错配，又自动折叠同一部署下不同的 `instance`/`pod`/`node` 等节点级标签（如使用自定义库隔离标签如 `env`/`db`，在 `by (...)` 中追加即可）。Worker 启动时会为固定告警目标序列（`insufficient_quota`、`http_429`、`claim error`、`lease_lost`、`model="other"` 及显式配置的 `[Metrics].AllowedModels` 四类 `token_type`）预置 `0` 值，使 Prometheus 完成进程启动后的首次基线抓取后，后续首次事件即可触发 `increase()`；若首次事件发生在进程新启动后的第一次抓取之前，或属于未配白名单的动态模型，仍受 Prometheus 新序列首样本限制（需后续增量或开启 Prometheus `created_timestamp` 零值接入）。

---

## 2. `model` 标签防高基数控制（Worker `[Metrics]`）

`agentic_worker_model_tokens_total` 的 `model` 标签在 Worker 侧默认启用有界基数保护：

- 模型名优先取 Run 冻结的 `PricingSnapshot.Model`，无计价快照时取 `Spec.Model.Name`。
- 合法标签限制为 1–128 位 ASCII `[A-Za-z0-9._:/@-]`；空值映射为 `unknown`，非法或超长值映射为 `other`。
- 未配置 `[Metrics].AllowedModels` 时，单 Worker 进程默认最多动态跟踪 `64` 个不同合法模型名（可通过 `[Metrics].MaxModels` 在 `1..256` 间调整），超出上限统一归入 `other`。
- 多租户且未启用 API `PricingCatalog` 时，建议在 Worker 配置显式白名单：

```toml
[Metrics]
AllowedModels = ["gpt-4o", "gpt-4o-mini", "claude-sonnet-4"]
```

当 `agentic_worker_model_tokens_total{model="other"}` 增长时，`AgenticWorkerModelLabelOverflow` 告警会提醒检查白名单或上限配置。

---

## 3. 导入看板与加载告警

### 导入 Grafana 看板
1. 在 Grafana 左侧菜单进入 **Dashboards -> New -> Import**，上传或粘贴 [grafana-dashboard.json](grafana-dashboard.json)。
2. 选择对应的 Prometheus 数据源，并按实际采集配置筛选顶部变量 `API Job`、`Worker Job` 与 `Model`。

### 加载 Prometheus 告警
- **原生 Prometheus**：将 [prometheus-alerts.yaml](prometheus-alerts.yaml) 挂载到规则目录并在 `prometheus.yml` 的 `rule_files` 中引用，执行 `promtool check rules prometheus-alerts.yaml` 校验（若 API 的 Prometheus `job` 名称不以 `agentic-kit-api` 开头，同步调整 `AgenticQueueMetricsMissing` 中的 `up{job=~"agentic-kit-api.*"}` 选择器）。
- **kube-prometheus-stack（Helm 一键启用）**：两套 Helm Chart 已内置默认关闭的内部 metrics `Service`、`ServiceMonitor` 与 API 侧 `PrometheusRule`（13 条规则与 `prometheus-alerts.yaml` 同步，并自动将 `AgenticQueueMetricsMissing` 绑定到 `^<release>-api-metrics$`）：

```yaml
# agentic-kit-api values 片段（推荐独立管理端口，避免对外 API Service 暴露 /metrics）
metrics:
  enabled: true
  adminListen: ":9090"
  service:
    enabled: true
    port: 9090
  serviceMonitor:
    enabled: true
    additionalLabels: {} # 按集群 Prometheus Operator selector 补充，例如 release: kube-prometheus-stack
  prometheusRule:
    enabled: true
    additionalLabels: {}
```

```yaml
# agentic-kit-worker values 片段
metrics:
  enabled: true
  adminListen: ":9091"
  service:
    enabled: true
    port: 9091
  serviceMonitor:
    enabled: true
    additionalLabels: {}
```

> **安全与迁移提示**：
> - 启用 `metrics.service` 或 `metrics.serviceMonitor` 时，`metrics.adminListen` 禁止绑定回环地址（`127.0.0.0/8`、`localhost`、`::1` 及各类 IPv4 映射回环等价写法）或非法/前导零端口（Helm 渲染期自动拦截）；API 侧当 Helm 显式设置 `metrics.enabled=true` 时，强制要求配置独立的 `metrics.adminListen`（如 `":9090"`），避免 `/metrics` 经对外 API Service（8080）暴露。
> - 若既有部署已通过 `existingSecret` 或自定义 `config.toml` 同时托管 `METRICS_ENABLE` 与独立管理口 `ADMIN_LISTEN_ADDR`，且 Helm `metrics.enabled` 与 `metrics.adminListen` 均留空（`null`/`""`），开启 `ServiceMonitor` 时可单独设置非 `8080` 的数值 `metrics.service.targetPort`（例如 `9090` / `9091`），避免流量路由到主端口返回 404。

---

## 4. 与 P2-11 异常滞留态巡检联动

以下滞留态需在触发指标告警或例行巡检时调用 API 的只读运维接口（需配置 `[Ops].AllowedServices` 并携带受信任服务凭据，详见 [接口契约](../api.md#异常滞留态运维巡检)）：

| 触发信号 / 场景 | 对应 P2-11 只读巡检接口 | 常见处置 |
| --- | --- | --- |
| `AgenticBlockedRunsPresent` 或 `agentic_queue_depth{state="blocked"} > 0` | `GET /internal/v1/ops/blocked-runs` | 核对上游模型账单与日志，确认消费情况后按需人工 `Unblock` 或取消 |
| `AgenticLayerFSSaveFailures` 或沙箱归档异常 | `GET /internal/v1/ops/save-blocked-sandboxes` | 排查 Saver/Verifier Pod 与 JuiceFS/PVC 存储问题后重试或人工释放 |
| 例行巡检或 Memory 写入/归档延迟 | 跨租户：`GET /internal/v1/ops/memory-operations?status=Pending`；查被拒记录：`GET /internal/v1/ops/memory-operations?status=Pending,Rejected&tenantID=<tenant_id>` | 排查 `artifact-go` 归档恢复或权限撤回导致的滞留回执（`Rejected` 查询按接口契约须指定 `tenantID`；当前无独立 DB Gauge，建议纳入周期巡检任务） |

---

## 5. 生产上线前真实环境联调验收清单

上线前建议在预发/测试 K8s 集群按以下 4 步完成一次真实外部依赖验收（覆盖本地单机 mock 无法替代的真实链路）：

1. **指标隔离与抓取验证**：
   - 验证外部 API Service 返回 `404`（不暴露 `/metrics`），内部 `*-api-metrics:9090/metrics` 与 `*-worker-metrics:9091/metrics` 返回 `200`；
   - 在 Prometheus Targets 确认 `ServiceMonitor` 状态 `UP`，并检查 `agentic_queue_metrics_last_success_timestamp_seconds > 0` 与 `agentic_worker_model_tokens_total{model="other"}` 初始 `0` 序列已入库。
2. **P3-13 真实对象存储 + 多模态模型联调**：
   - 分别提交携带私有 `artifact://` 图片（验证短生命周期 STS 预签名 URL 直传）与原生 `application/pdf`（验证 `--internal-validate-pdf` 子进程校验与带外注入）的 Run；
   - 运行完成后核查 PostgreSQL `durable_run` / `agent_message`、SSE 事件与 Worker 日志，确认零 `X-Amz-Signature` / `data:application/pdf;base64,` 凭据或正文残留。
3. **P3-14 Grafana 看板与缓存命中率验收**：
   - 导入 [grafana-dashboard.json](grafana-dashboard.json)，选择对应 `API Job` / `Worker Job`，确认 4 行面板均有数据、Token 吞吐率与 `durable_usage` 趋势吻合、无流量模型不产生 `0%` 假缓存命中率。
4. **告警与 P2-11 巡检闭环演练**：
   - 构造一次可控模型断流或错误触发 `Blocked` Run，确认 `agentic_queue_depth{state="blocked"} == 1`、`AgenticBlockedRunsPresent` 进入 Pending/Firing，并验证可通过 `GET /internal/v1/ops/blocked-runs` 检出后完成人工 `Unblock` 或取消。
