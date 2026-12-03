# 运维巡检索引升级

存量 PostgreSQL 库先创建并校验三个部分索引，再上线包含 P2-11 的 API。新库由 `internal/schema.Init` 创建索引。存量库若跳过预建，API 初始化时会在事务内普通建索引，可能阻塞表写入。

## 1. 并发创建索引

在目标数据库、目标 schema 中逐条执行，保持连接自动提交并确认 `search_path`。`CREATE INDEX CONCURRENTLY` 必须在事务块之外执行。

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS durable_run_blocked
ON durable_run (updated_at, id) WHERE status = 'Blocked';

CREATE INDEX CONCURRENTLY IF NOT EXISTS sandbox_save_blocked
ON sandbox ((COALESCE(stopped_at, created_at)), id) WHERE status = 'SaveBlocked';

CREATE INDEX CONCURRENTLY IF NOT EXISTS memory_operation_pending
ON memory_operation (created_at, id) WHERE status = 'Pending';
```

## 2. 校验与重建

```sql
SELECT idx.relname AS index_name, i.indisvalid, pg_get_indexdef(i.indexrelid) AS definition
FROM pg_index AS i
JOIN pg_class AS idx ON idx.oid = i.indexrelid
JOIN pg_namespace AS ns ON ns.oid = idx.relnamespace
WHERE ns.nspname = current_schema()
  AND idx.relname IN ('durable_run_blocked', 'sandbox_save_blocked', 'memory_operation_pending')
ORDER BY idx.relname;
```

确认返回三行，`indisvalid` 均为 `true`，表、列、排序和 `WHERE` 条件与上面的 SQL 一致。并发建索引中断可能留下同名无效索引，`IF NOT EXISTS` 会跳过它。遇到无效或定义不符的索引，在同一目标 schema 确认索引身份后，于事务块之外执行 `DROP INDEX CONCURRENTLY IF EXISTS <index_name>`，重跑对应建索引命令并重新校验。

## 3. 上线与授权

索引校验通过后上线 API。在启用巡检的环境里配置 `[Ops].AllowedServices`，只授予有跨租户巡检职责的专用 Forge 服务。Ops 服务名不得和 `Tenant.AllowedPropagationServices` 或 `Worker.AllowedServices` 重叠。未启用巡检的环境保留空白名单。启用后用该服务凭据验证三个 GET 接口，检查审计日志中的服务名、筛选条件和条数。接口参数见 [运维巡检契约](api.md#异常滞留态运维巡检)。
