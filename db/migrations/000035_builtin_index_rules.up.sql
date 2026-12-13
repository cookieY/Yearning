begin;

-- 000035_builtin_index_rules:
-- Promote two high-frequency index-metadata SQL review rules from custom prompt tools to
-- deterministic Go built-in guards backed by prehydrated FactSchemaVersion=2 index_metadata:
--   1) builtin.dml-require-indexed-where
--   2) builtin.ddl-forbid-duplicate-index

insert into prompt_tools (
    id, name, description, state, engine, parameters, finding_key, definition, config_hash, version, is_builtin, i18n, created_by_user_id, created_at, updated_at
) values (
    gen_random_uuid(),
    'builtin.dml-require-indexed-where',
    'UPDATE/DELETE 的 WHERE 条件必须命中已有索引前导列',
    'enabled',
    'all',
    '{}'::jsonb,
    'builtin.dml-require-indexed-where',
    '{"knowledge_text":"规则：UPDATE 或 DELETE 语句的 WHERE 条件必须至少包含一个已建索引（主键或二级索引）的前导列，禁止全部过滤列均无索引导致全表扫描。判定依据：调用 index_metadata 核对目标表已有索引的前导列，当单表 UPDATE/DELETE 的 WHERE 条件全部列均不在任何已有索引前导列中且元数据完整时输出本发现（忽略表行数估算）；索引元数据缺失或不完整时不输出。","max_severity":"critical","version":1}'::jsonb,
    '74a46b99f418f2e49ae9469f77e0633ca17f01d94eca0039ab519b703a4ffaa7',
    1,
    true,
    '{"en-US":{"description":"UPDATE/DELETE WHERE predicates must reference an indexed leading column","knowledge_text":"Rule: UPDATE or DELETE statements with a WHERE clause must reference at least one leading column of an existing primary or secondary index on the target table. Basis: call index_metadata and emit when all WHERE predicate columns on a single-table UPDATE/DELETE fail to match any leading index column while index metadata is complete (regardless of table row estimates); do not emit when index metadata is incomplete or unavailable.","finding_title":"WHERE clause does not use an indexed leading column","finding_message":"UPDATE or DELETE filters only on unindexed columns, risking a full table scan and broad locks.","finding_suggestion":"Filter by an existing primary or secondary index leading column, or create an appropriate index first."},"zh-CN":{"finding_title":"WHERE 条件未命中已有索引前导列","finding_message":"UPDATE 或 DELETE 的 WHERE 过滤列均非已有索引前导列，存在全表扫描与长锁风险。","finding_suggestion":"请补充命中主键或已有索引前导列的过滤条件，或先评估新增合适索引。"}}'::jsonb,
    '00000000-0000-0000-0000-000000000000',
    now(),
    now()
);

insert into prompt_tools (
    id, name, description, state, engine, parameters, finding_key, definition, config_hash, version, is_builtin, i18n, created_by_user_id, created_at, updated_at
) values (
    gen_random_uuid(),
    'builtin.ddl-forbid-duplicate-index',
    '新增二级索引禁止与目标表已有索引列完全重复',
    'enabled',
    'all',
    '{}'::jsonb,
    'builtin.ddl-forbid-duplicate-index',
    '{"knowledge_text":"规则：CREATE INDEX 或 ALTER TABLE ADD INDEX/UNIQUE 新增索引的有序字段列表禁止与目标表已有索引完全重复（在非唯一索引上新增唯一索引，或 PostgreSQL 新增额外 INCLUDE 覆盖列除外）。判定依据：调用 index_metadata 核对目标表已有索引的 columns 列表，存在有序字段列表完全一致的冗余索引且元数据完整时输出本发现；索引元数据缺失或不完整时不输出。","max_severity":"critical","version":1}'::jsonb,
    '4eadd0cbbce6073065d1658aff18e285d7be567872dfecfdf062fe9368f3e59d',
    1,
    true,
    '{"en-US":{"description":"New indexes must not duplicate existing index columns","knowledge_text":"Rule: New indexes created via CREATE INDEX or ALTER TABLE ADD INDEX/UNIQUE must not have the exact same ordered key column list as an existing index on the target table (upgrading a non-unique index to UNIQUE or adding extra PostgreSQL INCLUDE columns is permitted). Basis: call index_metadata and emit when the new ordered key columns exactly duplicate an existing index while index metadata is complete; do not emit when index metadata is incomplete or unavailable.","finding_title":"New index duplicates an existing index","finding_message":"The new index defines the exact same ordered key columns as an existing index on this table.","finding_suggestion":"Reuse the existing index or adjust the key column list, uniqueness, or INCLUDE columns."},"zh-CN":{"finding_title":"新增索引与目标表已有索引列完全重复","finding_message":"新增索引的有序字段列表与目标表已有索引完全一致，会造成冗余存储与额外写入开销。","finding_suggestion":"请直接复用已有索引，或按实际查询需求调整索引键列顺序、唯一性或覆盖列。"}}'::jsonb,
    '00000000-0000-0000-0000-000000000000',
    now(),
    now()
);

commit;
