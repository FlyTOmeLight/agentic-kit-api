# Memory 存量 PostgreSQL 升级

适用于已部署 `memory_entry` 和 `memory_operation`、已核验历史租户归属的 PostgreSQL 17 UTF-8 库。`schema.Init` 用于初始化空库或空 schema。存量库先执行以下 SQL，再启动新版本 API。使用目标 schema 的 `search_path`、具备 DDL 权限的角色和同一个 `psql` 会话，启用 `ON_ERROR_STOP`。从执行结构变更到新版本启动，暂停旧版本的 Memory 写入和 Pending 恢复，避免回填完成后旧版本继续写入投影。

## 1. 更新表结构

```sql
BEGIN;

ALTER TABLE memory_entry
    ADD COLUMN IF NOT EXISTS search_text text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS search_vector tsvector;

ALTER TABLE memory_operation
    ADD COLUMN IF NOT EXISTS proposal_id text NOT NULL DEFAULT '';

CREATE TABLE IF NOT EXISTS memory_proposal (
    id text PRIMARY KEY,
    tenant_id text NOT NULL,
    owner_id text NOT NULL,
    project_id text NOT NULL DEFAULT '',
    actor_id text NOT NULL,
    request_key text NOT NULL,
    intent_digest text NOT NULL,
    target_scope_kind text NOT NULL,
    target_entry_id text NOT NULL DEFAULT '',
    base_revision bigint NOT NULL DEFAULT 0,
    document jsonb NOT NULL,
    rationale text NOT NULL DEFAULT '',
    auto_apply boolean NOT NULL DEFAULT false,
    status text NOT NULL,
    reviewed_by text NOT NULL DEFAULT '',
    review_note text NOT NULL DEFAULT '',
    reviewed_at bigint,
    review_request_key text NOT NULL DEFAULT '',
    applied_entry_id text NOT NULL DEFAULT '',
    applied_revision bigint,
    applied_operation_id text NOT NULL DEFAULT '',
    expires_at bigint,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT memory_proposal_scope_kind
        CHECK (target_scope_kind IN ('OwnerPrivate', 'ActorPrivate', 'ActorProject', 'ProjectShared')),
    CONSTRAINT memory_proposal_status
        CHECK (status IN ('PendingReview', 'Applying', 'Approved', 'Rejected', 'Expired'))
);

COMMIT;
```

## 2. 回填检索投影

以下 SQL 处理 `search_vector IS NULL` 的条目。它按 `BuildSearchTokens` 的规则生成 ASCII 小写词、Han 单字和连续二元组，并以 subjectKey、summary、tags/body 的顺序分配全文通道的 256 KiB 词元预算。`search_text` 保存完整词元。未回填的条目仍可通过词项覆盖率召回。

```sql
CREATE OR REPLACE FUNCTION pg_temp.memory_search_tokens(input text)
RETURNS text LANGUAGE sql IMMUTABLE STRICT AS $$
    WITH runs AS (
        SELECT captured[1] AS word, captured[2] AS han, run_pos
        FROM regexp_matches(
            lower(input COLLATE "C"),
            U&'([a-z0-9]+)|([\2e80-\2e99\2e9b-\2ef3\2f00-\2fd5\3005\3007\3021-\3029\3038-\303b\3400-\4dbf\4e00-\9fff\f900-\fa6d\fa70-\fad9\+016fe2-\+016fe3\+016ff0-\+016ff6\+020000-\+02a6df\+02a700-\+02b81d\+02b820-\+02cead\+02ceb0-\+02ebe0\+02ebf0-\+02ee5d\+02f800-\+02fa1d\+030000-\+03134a\+031350-\+033479]+)',
            'g'
        ) WITH ORDINALITY AS runs(captured, run_pos)
    ), chars AS (
        SELECT run_pos, char_pos, han_char,
               lag(han_char) OVER (PARTITION BY run_pos ORDER BY char_pos) AS prev_char
        FROM runs
        CROSS JOIN LATERAL string_to_table(han, NULL) WITH ORDINALITY AS chars(han_char, char_pos)
    ), tokens AS (
        SELECT word AS token, run_pos, 0 AS char_pos, 0 AS token_pos
        FROM runs WHERE word IS NOT NULL
        UNION ALL
        SELECT han_char, run_pos, char_pos, 0 FROM chars
        UNION ALL
        SELECT prev_char || han_char, run_pos, char_pos, 1 FROM chars WHERE prev_char IS NOT NULL
    )
    SELECT coalesce(string_agg(token, ' ' ORDER BY run_pos, char_pos, token_pos), '')
    FROM tokens
$$;

CREATE OR REPLACE FUNCTION pg_temp.memory_search_prefix(input text, byte_budget integer)
RETURNS text LANGUAGE sql IMMUTABLE STRICT AS $$
    SELECT CASE WHEN octet_length(input) <= byte_budget THEN input ELSE (
        SELECT coalesce(string_agg(token, ' ' ORDER BY pos), '')
        FROM (
            SELECT token, pos, sum(octet_length(token) + 1) OVER (ORDER BY pos) - 1 AS total
            FROM regexp_split_to_table(input, ' ') WITH ORDINALITY AS words(token, pos)
        ) AS words
        WHERE total <= byte_budget
    ) END
$$;

WITH tokens AS MATERIALIZED (
    SELECT m.id,
           pg_temp.memory_search_tokens(m.subject_key) AS subject,
           pg_temp.memory_search_tokens(m.summary) AS summary,
           pg_temp.memory_search_tokens(concat_ws(' ', (
               SELECT string_agg(tag, ' ' ORDER BY pos)
               FROM jsonb_array_elements_text(
                   CASE WHEN jsonb_typeof(m.conditions->'taskTags') = 'array'
                        THEN m.conditions->'taskTags' ELSE '[]'::jsonb END
               ) WITH ORDINALITY AS tags(tag, pos)
           ), m.body::text)) AS content
    FROM memory_entry AS m
    WHERE m.search_vector IS NULL
)
UPDATE memory_entry AS m
SET search_text = concat_ws(' ', nullif(t.subject, ''), nullif(t.summary, ''), nullif(t.content, '')),
    search_vector = setweight(to_tsvector('simple', a.value), 'A')
                 || setweight(to_tsvector('simple', b.value), 'B')
                 || setweight(to_tsvector('simple', c.value), 'C')
FROM tokens AS t
CROSS JOIN LATERAL (SELECT pg_temp.memory_search_prefix(t.subject, 262144) AS value) AS a
CROSS JOIN LATERAL (SELECT pg_temp.memory_search_prefix(t.summary, 262144 - octet_length(a.value)) AS value) AS b
CROSS JOIN LATERAL (SELECT pg_temp.memory_search_prefix(t.content, 262144 - octet_length(a.value) - octet_length(b.value)) AS value) AS c
WHERE m.id = t.id AND m.search_vector IS NULL;
```

大表可在 `tokens` CTE 的 `WHERE` 后追加 `ORDER BY m.id LIMIT 1000` 分批执行，每批单独提交，直至 `UPDATE 0`。重新连接时先创建两个会话临时函数。确认回填完成可执行 `SELECT count(*) FROM memory_entry WHERE search_vector IS NULL;`。

## 3. 并发创建索引

逐条执行，保持 `psql` 自动提交。若并发建索引中断，先查 `pg_index.indisvalid`，遇到无效索引就用 `DROP INDEX CONCURRENTLY` 删除该索引，再重跑其创建语句。索引同名时应核对定义和有效性。

```sql
CREATE INDEX CONCURRENTLY IF NOT EXISTS memory_entry_search_vector_gin
    ON memory_entry USING GIN (search_vector);

CREATE INDEX CONCURRENTLY IF NOT EXISTS memory_entry_project_active
    ON memory_entry (tenant_id, project_id, scope_kind) WHERE retired_at IS NULL;

CREATE INDEX CONCURRENTLY IF NOT EXISTS memory_operation_tenant_entry_revision
    ON memory_operation (tenant_id, entry_id, applied_revision)
    WHERE status = 'Applied' AND applied_revision IS NOT NULL;

CREATE INDEX CONCURRENTLY IF NOT EXISTS memory_operation_proposal_id
    ON memory_operation (proposal_id) WHERE proposal_id != '';

CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS memory_proposal_tenant_owner_key
    ON memory_proposal (tenant_id, owner_id, request_key);

CREATE INDEX CONCURRENTLY IF NOT EXISTS memory_proposal_project_queue
    ON memory_proposal (tenant_id, project_id, target_scope_kind, status, created_at DESC, id);

CREATE INDEX CONCURRENTLY IF NOT EXISTS memory_proposal_owner_list
    ON memory_proposal (tenant_id, owner_id, status, created_at DESC, id);

CREATE INDEX CONCURRENTLY IF NOT EXISTS memory_proposal_target_entry
    ON memory_proposal (tenant_id, target_entry_id) WHERE target_entry_id != '';
```
