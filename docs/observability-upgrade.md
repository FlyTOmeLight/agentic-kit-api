# P2-10 可观测性升级

存量 PostgreSQL 先加 `durable_run.trace_parent`，再部署新版 API 和使用新版 `pkg/durable` 的 Worker。下面以 `public` schema 为例，使用其他 schema 时替换两处 `public.durable_run`。脚本可以重复执行。已有 Run 的默认值为空，之后新建的 Run 按各自创建路径记录链路。

```sql
BEGIN;
SET LOCAL lock_timeout = '5s';

ALTER TABLE public.durable_run
    ADD COLUMN IF NOT EXISTS trace_parent text NOT NULL DEFAULT '';

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_attribute a
        JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
        WHERE a.attrelid = 'public.durable_run'::regclass
          AND a.attname = 'trace_parent'
          AND NOT a.attisdropped
          AND a.atttypid = 'text'::regtype
          AND a.attnotnull
          AND pg_get_expr(d.adbin, d.adrelid) = quote_literal('') || '::text'
    ) THEN
        RAISE EXCEPTION 'durable_run.trace_parent must be text NOT NULL DEFAULT empty string';
    END IF;
END $$;

COMMIT;
```

用 `psql -v ON_ERROR_STOP=1 -f <脚本>` 执行。`ALTER TABLE` 需要表级独占锁。如果 5 秒内未取到锁，事务失败，可在低峰重试。常量默认值在项目使用的 PostgreSQL 17 上通过目录元数据为存量行提供空值，避免全表重写。`InitSchema` 通过 GORM `AutoMigrate` 初始化列，已有同名列允许 `NULL` 时不会自动收紧为 `NOT NULL`。存量库以上面的显式迁移和列形态核验 SQL 为准。回滚应用时保留该列，旧版写入会使用默认值。

## 开启追踪和指标

- `TELEMETRY_ENABLED=true` 启用 OTel，`TELEMETRY_OTLP_ENDPOINT` 指向 HTTP 接收端。`http://`、`https://` URL 未指定路径或路径为 `/` 时使用 `/v1/traces`，自定义路径会保留。`host:port` 默认使用 TLS，可用 `TELEMETRY_OTLP_INSECURE=true` 显式开启明文。API 通过 `TELEMETRY_SAMPLE_RATIO` 配置采样率，默认 `1.0`，支持 `0` 到 `1`，远程父 span 的采样决定优先。禁用 OTel 时跳过导出地址、传输模式和采样率的校验，且不受宿主通用 `OTEL_*` 环境变量影响。`[Telemetry]` 改动需要重启。
- `METRICS_ENABLE=true` 开启 `/metrics`。配置 `ADMIN_LISTEN_ADDR` 后，指标只在独立管理口提供。Helm 对应 `metrics.enabled` 和 `metrics.adminListen`，管理口未加入对外的 API Service。使用 sandbox 自定义配置 Secret 时，同步加入发行版 TOML 的新环境变量绑定。
- `METRICS_ENABLE=true` 时，API 立即采集队列，随后每 15 秒采集一次，每次查询最多 3 秒。每次抓取读取一份完整快照。采集失败保留上一批 Gauge，用 `agentic_queue_metrics_last_success_timestamp_seconds` 判断数据是否新鲜，并用 `agentic_queue_metrics_scrape_errors_total` 观察查询失败。多个 API 副本连接同一数据库时，队列深度和 Outbox 积压、滞后 Gauge 表达同一份数据库全局状态。看板可按数据库或集群分组，从采集时间新鲜的副本中取 `max`，避免 `sum()` 重复计算。
- LayerFS 成功耗时由 PostgreSQL 从 `stopped_at` 算到保存确认。保存与重试在外层事务提交后计数。`agentic_layerfs_save_total{result="failed_attempt"}` 统计各 API 进程观察到的失败 Pod 尝试。每个进程用有界缓存对重复观察到的同一 Pod 去重，多个副本看到同一个失败 Pod 时会各自计数，缓存淘汰或进程重启也可能再次计数。跨副本求和得到的是观察次数。
- Worker 侧另暴露按模型维度的 Token 吞吐量指标 `agentic_worker_model_tokens_total{model,kind,token_type}`（防高基数策略见 Worker `[Metrics]` 配置）。完整的全量指标口径、开箱即用的 Grafana 看板 JSON 与 Prometheus 告警规则模板见 [可观测性模板说明](observability/README.md)。
