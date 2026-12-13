package application

import (
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func indexGuardTestSkill(key string) []agent.SkillInjection {
	return []agent.SkillInjection{
		{
			ToolID:     key,
			Name:       key,
			Engine:     "all",
			FindingKey: key,
			I18n: map[string]agent.SkillLocaleCopy{
				"en-US": {
					FindingTitle:      key + " title",
					FindingMessage:    key + " message",
					FindingSuggestion: key + " suggestion",
				},
				"zh-CN": {
					FindingTitle:      key + " \u6807\u9898",
					FindingMessage:    key + " \u8bf4\u660e",
					FindingSuggestion: key + " \u5efa\u8bae",
				},
			},
		},
	}
}

func indexMetadataTestFact(
	schema, table string,
	metadataComplete, truncated bool,
	indexes []map[string]any,
) provider.NormalizedEvidenceRef {
	return provider.NormalizedEvidenceRef{
		FactKind: "index_metadata",
		Fact: map[string]any{
			"schema":            schema,
			"table":             table,
			"existence":         "present",
			"index_count":       len(indexes),
			"indexes":           indexes,
			"metadata_complete": metadataComplete,
			"truncated":         truncated,
		},
	}
}

func makeRawGroup(groupID, op, schema, table, sql string, extraObjects ...provider.AnonymizedObjectReference) provider.AnonymizedGroup {
	objs := []provider.AnonymizedObjectReference{{
		Kind:        "table",
		SchemaToken: schema,
		Token:       table,
	}}
	objs = append(objs, extraObjects...)
	stats := map[string]any{}
	if (op == "update" || op == "delete") && !strings.Contains(strings.ToLower(sql), " where ") {
		stats["unbounded_mutation"] = true
	}
	return provider.AnonymizedGroup{
		GroupID:                     groupID,
		StatementCount:              1,
		RepresentativeShape:         "op=" + op,
		RepresentativeAnonymizedSQL: sql,
		Objects:                     objs,
		Statistics:                  stats,
	}
}

func TestBuiltinRuleGuard_DMLRequireIndexedWhere(t *testing.T) {
	skills := indexGuardTestSkill("builtin.dml-require-indexed-where")

	accountsIdx := indexMetadataTestFact("", "accounts", true, false, []map[string]any{
		{"index_name": "PRIMARY", "non_unique": false, "primary": true, "columns": []string{"id"}},
		{"index_name": "idx_acct_status_code", "non_unique": true, "primary": false, "columns": []string{"status", "code"}},
	})
	pgOrdersIdx := indexMetadataTestFact("demo", "t_orders", true, false, []map[string]any{
		{"index_name": "t_orders_pkey", "non_unique": false, "primary": true, "columns": []string{"id"}},
		{"index_name": "idx_orders_acct_status", "non_unique": true, "primary": false, "columns": []string{"acct_id", "status"}},
	})
	anonIdx := indexMetadataTestFact("sch_1", "tbl_1", true, false, []map[string]any{
		{"index_name": "PRIMARY", "non_unique": false, "primary": true, "columns": []string{"col_1"}},
		{"index_name": "idx_2", "non_unique": true, "primary": false, "columns": []string{"col_2", "col_3"}},
	})
	incompleteIdx := indexMetadataTestFact("demo", "b1_expr", false, true, []map[string]any{
		{"index_name": "idx_expr", "non_unique": true, "primary": false, "columns": []string{"id"}, "has_expression": true, "expression_count": 1},
	})
	hasExprCompleteFlagIdx := indexMetadataTestFact("demo", "b1_pidx", true, false, []map[string]any{
		{"index_name": "idx_prefix", "non_unique": true, "primary": false, "columns": []string{"name"}, "has_prefix": true, "prefix_column_count": 1},
	})

	ev := []provider.NormalizedEvidenceRef{accountsIdx, pgOrdersIdx, anonIdx, incompleteIdx, hasExprCompleteFlagIdx}

	cases := []struct {
		name     string
		engine   string
		group    provider.AnonymizedGroup
		wantHit  int
		wantPrun int
	}{
		{
			name:     "mysql unindexed where small table triggers custom-ex-05",
			engine:   "mysql",
			group:    makeRawGroup("g-1", "update", "", "accounts", "UPDATE accounts SET name = 'alice_new' WHERE balance = 1000;"),
			wantHit:  1,
			wantPrun: 0,
		},
		{
			name:     "mysql composite non-leading column triggers",
			engine:   "mysql",
			group:    makeRawGroup("g-2", "delete", "", "accounts", "DELETE FROM accounts WHERE code = 'A1' AND balance BETWEEN 10 AND 20;"),
			wantHit:  1,
			wantPrun: 0,
		},
		{
			name:     "pg unindexed where with between and like triggers",
			engine:   "postgresql",
			group:    makeRawGroup("g-3", "update", "demo", "t_orders", "UPDATE demo.t_orders SET memo = 'x' WHERE total_amt BETWEEN 10 AND 50 AND memo LIKE '%vip%';"),
			wantHit:  1,
			wantPrun: 0,
		},
		{
			name:     "anonymized token mode unindexed col_4 triggers",
			engine:   "mysql",
			group:    makeRawGroup("g-4", "update", "sch_1", "tbl_1", "UPDATE tbl_1 SET col_2 = :s1 WHERE col_3 = :s2 AND col_4 IN (:n1, :n2);"),
			wantHit:  1,
			wantPrun: 0,
		},
		{
			name:     "mysql leading primary key id compliant and pruned",
			engine:   "mysql",
			group:    makeRawGroup("g-5", "update", "", "accounts", "UPDATE accounts SET balance = balance + 1 WHERE id = 1 AND name LIKE '%alice%';"),
			wantHit:  0,
			wantPrun: 1,
		},
		{
			name:     "pg leading secondary index acct_id compliant and pruned",
			engine:   "postgresql",
			group:    makeRawGroup("g-6", "delete", "demo", "t_orders", "DELETE FROM demo.t_orders WHERE acct_id IN (1, 2) AND memo IS NOT NULL;"),
			wantHit:  0,
			wantPrun: 1,
		},
		{
			name:     "or tautology with indexed leading column does not trigger",
			engine:   "postgresql",
			group:    makeRawGroup("g-7", "update", "demo", "t_orders", "UPDATE demo.t_orders SET status = 'x' WHERE id = 1 OR 1 = 1;"),
			wantHit:  0,
			wantPrun: 1,
		},
		{
			name:    "unbounded update skipped for dml-require-where",
			engine:  "mysql",
			group:   makeRawGroup("g-8", "update", "", "accounts", "UPDATE accounts SET balance = 0;"),
			wantHit: 0,
		},
		{
			name:   "multi-table update fails open",
			engine: "mysql",
			group: makeRawGroup("g-9", "update", "", "accounts", "UPDATE accounts a JOIN items i ON a.id = i.id SET a.balance = 0 WHERE i.label = 'x';",
				provider.AnonymizedObjectReference{Kind: "table", Token: "items"}),
			wantHit: 0,
		},
		{
			name:    "incomplete metadata fails open for S4",
			engine:  "postgresql",
			group:   makeRawGroup("g-10", "update", "demo", "b1_expr", "UPDATE demo.b1_expr SET code = 'z' WHERE unindexed_col = 1;"),
			wantHit: 0,
		},
		{
			name:    "prefix index fails open for S4",
			engine:  "mysql",
			group:   makeRawGroup("g-11", "update", "demo", "b1_pidx", "UPDATE demo.b1_pidx SET code = 'z' WHERE other_col = 1;"),
			wantHit: 0,
		},
		{
			name:    "cast-wrapped column fails open without false compliance",
			engine:  "postgresql",
			group:   makeRawGroup("g-12", "update", "demo", "t_orders", "UPDATE demo.t_orders SET memo = 'x' WHERE id::text = '1';"),
			wantHit: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := &stageOutcome{}
			got := appendDeterministicBuiltinFindingsWithExplain(out, skills, []provider.AnonymizedGroup{tc.group}, ev, tc.engine, "en-US", nil)
			if got != tc.wantHit {
				t.Fatalf("appendDeterministicBuiltinFindingsWithExplain = %d (findings=%+v), want %d", got, out.findings, tc.wantHit)
			}
			pruneOut := &stageOutcome{findings: []mappedFinding{{
				cause:     "policy_finding",
				sourceKey: "builtin.dml-require-indexed-where",
				groupID:   tc.group.GroupID,
			}}}
			pruned := pruneDeterministicBuiltinFalsePositives(pruneOut, skills, []provider.AnonymizedGroup{tc.group}, ev, tc.engine)
			if pruned != tc.wantPrun {
				t.Fatalf("pruneDeterministicBuiltinFalsePositives = %d, want %d", pruned, tc.wantPrun)
			}
		})
	}
}

func TestBuiltinRuleGuard_DDLForbidDuplicateIndex(t *testing.T) {
	skills := indexGuardTestSkill("builtin.ddl-forbid-duplicate-index")

	batchIdx := indexMetadataTestFact("", "t_batch_log", true, false, []map[string]any{
		{"index_name": "PRIMARY", "non_unique": false, "primary": true, "columns": []string{"id"}},
		{"index_name": "idx_batch_status", "non_unique": true, "primary": false, "columns": []string{"status"}},
		{"index_name": "idx_code_status", "non_unique": true, "primary": false, "columns": []string{"code", "status"}},
	})
	pgDispIdx := indexMetadataTestFact("demo", "b1_disp", true, false, []map[string]any{
		{"index_name": "b1_disp_pkey", "non_unique": false, "primary": true, "columns": []string{"id"}},
		{"index_name": "idx_disp_zone_bay", "non_unique": true, "primary": false, "columns": []string{"zone_code", "bay_no"}},
		{"index_name": "uniq_disp_code", "non_unique": false, "primary": false, "columns": []string{"disp_code"}},
	})
	pgCoverIdx := indexMetadataTestFact("demo", "b1_rfnd", true, false, []map[string]any{
		{"index_name": "idx_rfnd_channel", "non_unique": true, "primary": false, "columns": []string{"channel_id"}, "included_columns": []string{"seq_no"}},
	})
	anonIdx := indexMetadataTestFact("sch_1", "tbl_1", true, false, []map[string]any{
		{"index_name": "idx_1", "non_unique": true, "primary": false, "columns": []string{"col_1"}},
	})
	incompleteIdx := indexMetadataTestFact("demo", "b1_expr", false, true, []map[string]any{
		{"index_name": "idx_expr", "non_unique": true, "primary": false, "columns": []string{"status"}, "has_expression": true, "expression_count": 1},
	})

	ev := []provider.NormalizedEvidenceRef{batchIdx, pgDispIdx, pgCoverIdx, anonIdx, incompleteIdx}

	cases := []struct {
		name     string
		engine   string
		group    provider.AnonymizedGroup
		wantHit  int
		wantPrun int
	}{
		{
			name:     "mysql alter table add exact duplicate index custom-ex-06",
			engine:   "mysql",
			group:    makeRawGroup("d-1", "alter", "", "t_batch_log", "ALTER TABLE t_batch_log ADD INDEX idx_status_dup (status);"),
			wantHit:  1,
			wantPrun: 0,
		},
		{
			name:     "pg create index concurrently exact duplicate composite columns",
			engine:   "postgresql",
			group:    makeRawGroup("d-2", "create", "demo", "b1_disp", "CREATE INDEX CONCURRENTLY idx_dup_zb ON demo.b1_disp (zone_code, bay_no);"),
			wantHit:  1,
			wantPrun: 0,
		},
		{
			name:     "pg non-unique over existing unique blocked",
			engine:   "postgresql",
			group:    makeRawGroup("d-3", "create", "demo", "b1_disp", "CREATE INDEX idx_nonuniq_over_uniq ON demo.b1_disp (disp_code);"),
			wantHit:  1,
			wantPrun: 0,
		},
		{
			name:     "anonymized token create index duplicate blocked",
			engine:   "mysql",
			group:    makeRawGroup("d-4", "create", "sch_1", "tbl_1", "CREATE INDEX idx_2 ON tbl_1 (col_1);"),
			wantHit:  1,
			wantPrun: 0,
		},
		{
			name:     "distinct column compliant and pruned",
			engine:   "mysql",
			group:    makeRawGroup("d-5", "alter", "", "t_batch_log", "ALTER TABLE t_batch_log ADD INDEX idx_code (code);"),
			wantHit:  0,
			wantPrun: 1,
		},
		{
			name:     "reversed composite column order compliant and pruned",
			engine:   "mysql",
			group:    makeRawGroup("d-6", "create", "", "t_batch_log", "CREATE INDEX idx_status_code ON t_batch_log (status, code);"),
			wantHit:  0,
			wantPrun: 1,
		},
		{
			name:     "unique upgrade over existing non-unique compliant and pruned",
			engine:   "mysql",
			group:    makeRawGroup("d-7", "alter", "", "t_batch_log", "ALTER TABLE t_batch_log ADD UNIQUE INDEX uniq_status (status);"),
			wantHit:  0,
			wantPrun: 1,
		},
		{
			name:     "pg include adding extra covering column compliant and pruned",
			engine:   "postgresql",
			group:    makeRawGroup("d-8", "create", "demo", "b1_rfnd", "CREATE INDEX idx_rfnd_ch_inc ON demo.b1_rfnd (channel_id) INCLUDE (rfnd_cents);"),
			wantHit:  0,
			wantPrun: 1,
		},
		{
			name:     "pg duplicate covering include column blocked",
			engine:   "postgresql",
			group:    makeRawGroup("d-9", "create", "demo", "b1_rfnd", "CREATE INDEX idx_rfnd_ch_dup ON demo.b1_rfnd (channel_id) INCLUDE (seq_no);"),
			wantHit:  1,
			wantPrun: 0,
		},
		{
			name:    "pg partial index fails open",
			engine:  "postgresql",
			group:   makeRawGroup("d-10", "create", "demo", "b1_disp", "CREATE INDEX idx_zb_partial ON demo.b1_disp (zone_code, bay_no) WHERE status = 'open';"),
			wantHit: 0,
		},
		{
			name:    "mysql prefix index fails open",
			engine:  "mysql",
			group:   makeRawGroup("d-11", "create", "", "t_batch_log", "CREATE INDEX idx_status_pfx ON t_batch_log (status(4));"),
			wantHit: 0,
		},
		{
			name:    "incomplete metadata fails open for S4",
			engine:  "postgresql",
			group:   makeRawGroup("d-12", "create", "demo", "b1_expr", "CREATE INDEX idx_s4_expr ON demo.b1_expr (status);"),
			wantHit: 0,
		},
		{
			name:    "mysql alter drop and add index fails open",
			engine:  "mysql",
			group:   makeRawGroup("d-13", "alter", "", "t_batch_log", "ALTER TABLE t_batch_log DROP INDEX idx_batch_status, ADD INDEX idx_status_v2 (status);"),
			wantHit: 0,
		},
		{
			name:    "pg opclass index fails open",
			engine:  "postgresql",
			group:   makeRawGroup("d-14", "create", "demo", "b1_disp", "CREATE INDEX idx_disp_zone_pat ON demo.b1_disp (zone_code varchar_pattern_ops, bay_no);"),
			wantHit: 0,
		},
		{
			name:    "pg descending ordering index fails open",
			engine:  "postgresql",
			group:   makeRawGroup("d-15", "create", "demo", "b1_disp", "CREATE INDEX idx_disp_zone_desc ON demo.b1_disp (zone_code DESC, bay_no);"),
			wantHit: 0,
		},
		{
			name:    "mysql descending index fails open",
			engine:  "mysql",
			group:   makeRawGroup("d-16", "create", "", "t_batch_log", "CREATE INDEX idx_status_desc ON t_batch_log (status DESC);"),
			wantHit: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := &stageOutcome{}
			got := appendDeterministicBuiltinFindingsWithExplain(out, skills, []provider.AnonymizedGroup{tc.group}, ev, tc.engine, "en-US", nil)
			if got != tc.wantHit {
				t.Fatalf("appendDeterministicBuiltinFindingsWithExplain = %d (findings=%+v), want %d", got, out.findings, tc.wantHit)
			}
			pruneOut := &stageOutcome{findings: []mappedFinding{{
				cause:     "policy_finding",
				sourceKey: "builtin.ddl-forbid-duplicate-index",
				groupID:   tc.group.GroupID,
			}}}
			pruned := pruneDeterministicBuiltinFalsePositives(pruneOut, skills, []provider.AnonymizedGroup{tc.group}, ev, tc.engine)
			if pruned != tc.wantPrun {
				t.Fatalf("pruneDeterministicBuiltinFalsePositives = %d, want %d", pruned, tc.wantPrun)
			}
		})
	}
}
