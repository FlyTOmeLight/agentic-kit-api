# 会话沙箱热复用的存量库升级

P1-7A Wave 1 增加会话工作区、沙箱代际和 Idle 状态。新库由 `internal/schema.Init` 建表。Wave 1 之前已初始化的 PostgreSQL 库需要显式替换同名约束和索引，GORM 初始化会沿用已存在的同名对象。

在维护窗口暂停会访问这四张表的 API 实例和对账器，备份后在目标 schema 执行以下 SQL。DDL 会锁表并重建索引，先用代表性数据量验证耗时。热复用依赖支持 `/idle` 和换代 `/admission` 的 Guard 镜像，配置更新后再开启 `reuseSession`。

```sql
BEGIN;

ALTER TABLE sandbox
    ADD COLUMN project_id text NOT NULL DEFAULT '',
    ADD COLUMN session_id text NOT NULL DEFAULT '',
    ADD COLUMN reusable boolean NOT NULL DEFAULT false,
    ADD COLUMN idle_expires_at timestamptz,
    ADD COLUMN max_expires_at timestamptz,
    ADD COLUMN auto_restore_from_sandbox_id text NOT NULL DEFAULT '';

ALTER TABLE sandbox_lease
    ADD COLUMN acquire_key text NOT NULL DEFAULT '',
    ADD COLUMN acquire_hash text NOT NULL DEFAULT '',
    ADD COLUMN resolved_restore_sandbox_id text NOT NULL DEFAULT '';

ALTER TABLE sandbox
    DROP CONSTRAINT sandbox_status_check,
    ADD CONSTRAINT sandbox_status_check CHECK (status IN (
        'Provisioning', 'Active', 'Idling', 'Idle', 'Rebinding',
        'SaveBlocked', 'Releasing', 'Destroyed', 'Lost'
    ));

ALTER TABLE durable_run_environment
    DROP CONSTRAINT durable_run_env_status_check,
    ADD CONSTRAINT durable_run_env_status_check CHECK (status IN (
        'Preparing', 'Active', 'Idle', 'Released', 'Lost'
    ));

DROP INDEX sandbox_owner_request_key;
CREATE UNIQUE INDEX sandbox_owner_request_key
    ON sandbox (owner_id, request_key) WHERE NOT reusable;

CREATE UNIQUE INDEX sandbox_lease_acquire_unique
    ON sandbox_lease (holder_run_id, holder_run_epoch, acquire_key)
    WHERE acquire_key <> '';

DROP INDEX sandbox_operation_key;
CREATE UNIQUE INDEX sandbox_operation_key
    ON sandbox_operation (lease_id, request_key);

CREATE INDEX sandbox_session_status
    ON sandbox (tenant_id, project_id, owner_id, session_id, status);

COMMIT;
```

既有沙箱保留单次生命周期，租约的 `acquire_key` 为空。检查点与已有回执继续有效。旧沙箱缺少会话归属，恢复旧工作区时通过显式 `restoreFromSandboxId` 引用。新沙箱在申请时从 Run 记录会话作用域，供后续热领和自动冷恢复使用。

升级后，用同一会话的两个 Run 验证交还进入 `Idle`、下一轮收到相同沙箱和新租约，以及旧代写入返回 409。再等 Idle TTL 到期，验证必要保存完成后新申请能返回 `resolvedRestoreSandboxId`。验收应使用实际部署的 Guard、StorageClass 和检查点卷，并记录热领、到期保存和冷恢复的 p95，供维护窗口及流量灰度评估。
