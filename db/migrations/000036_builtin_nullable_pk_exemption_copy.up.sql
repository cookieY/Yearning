begin;

-- 000036_builtin_nullable_pk_exemption_copy:
-- Align bilingual built-in rule copy for builtin.ddl-column-nullable-check with the Go
-- deterministic guard (countNotNullExemptColumns), which exempts primary key columns
-- (inline or table-level PRIMARY KEY) from explicitly declaring NOT NULL.

update prompt_tools set
    description = '非主键列应显式声明NOT NULL（主键列默认豁免）',
    definition = '{"knowledge_text":"规则：非主键列应显式声明NOT NULL，主键列（行内或表级PRIMARY KEY）隐含NOT NULL默认豁免（旧DDLCheckColumnNullable）。判定依据：排除未显式写NOT NULL的主键列后，仍有非主键列缺少NOT NULL（ddl_not_null_count小于应显式声明NOT NULL的非主键列数）时输出本发现；事实缺失不输出。","max_severity":"critical","version":1}'::jsonb,
    config_hash = 'a3920200896febcd7b862dba025e569ddea531e78b7a3a217d205b7195833561',
    i18n = '{"en-US":{"description":"Non-PK columns must explicitly declare NOT NULL","knowledge_text":"Rule: Non-primary-key columns must explicitly declare NOT NULL; primary key columns (inline or table-level PRIMARY KEY) are implicitly NOT NULL and exempt by default (legacy DDLCheckColumnNullable). Basis: excluding primary key columns without explicit NOT NULL, emit this finding when any non-primary-key column still lacks NOT NULL (ddl_not_null_count < required non-primary-key columns); do not emit if facts are missing.","finding_title":"Non-primary-key columns must explicitly declare NOT NULL","finding_message":"One or more non-primary-key columns omit NOT NULL.","finding_suggestion":"Declare NOT NULL on every non-primary-key column (primary key columns are exempt by default)."},"zh-CN":{"finding_title":"建表存在未显式声明 NOT NULL 的非主键列","finding_message":"检测到部分非主键列未声明 NOT NULL。","finding_suggestion":"请为非主键列显式添加 NOT NULL 约束（主键列默认豁免）。"}}'::jsonb,
    version = version + 1,
    updated_at = now()
where name = 'builtin.ddl-column-nullable-check' and is_builtin;

commit;
