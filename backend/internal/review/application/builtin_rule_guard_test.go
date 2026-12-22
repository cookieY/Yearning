package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/platform/addrguard"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func allDeterministicBuiltinSkillsForEngine(t *testing.T, engine string) []agent.SkillInjection {
	t.Helper()
	out := make([]agent.SkillInjection, 0, len(deterministicBuiltinSpecs))
	for key := range deterministicBuiltinSpecs {
		skillEngine := "all"
		switch key {
		case "builtin.ddl-autoincrement-init-one",
			"builtin.ddl-autoincrement-unsigned",
			"builtin.ddl-charset-allowlist",
			"builtin.ddl-collation-allowlist",
			"builtin.ddl-forbid-across-db-rename",
			"builtin.ddl-forbid-column-position-change",
			"builtin.ddl-pk-auto-increment",
			"builtin.dml-forbid-limit",
			"builtin.dml-forbid-order-by":
			skillEngine = "mysql"
		}
		sk := agent.SkillInjection{
			ToolID:     key,
			Name:       key,
			Engine:     skillEngine,
			FindingKey: key,
		}
		switch key {
		case "builtin.ddl-charset-allowlist":
			sk.Parameters = map[string]any{"allowed_charsets": []string{"utf8mb4", "utf8"}}
		case "builtin.ddl-collation-allowlist":
			sk.Parameters = map[string]any{"allowed_collations": []string{"utf8mb4_0900_ai_ci", "utf8mb4_unicode_ci", "utf8mb4_general_ci", "utf8mb4_bin", "utf8_general_ci", "utf8_bin"}}
		case "builtin.ddl-max-char-length":
			sk.Parameters = map[string]any{"max_char_length": 10, "max_varchar_length": 1024}
		case "builtin.ddl-max-index-count":
			sk.Parameters = map[string]any{"max_index_count": 5}
		case "builtin.ddl-max-index-key-parts":
			sk.Parameters = map[string]any{"max_index_key_parts": 5}
		case "builtin.ddl-max-table-name-length":
			sk.Parameters = map[string]any{"max_table_name_length": 10}
		case "builtin.dml-insert-max-batch-rows":
			sk.Parameters = map[string]any{"max_batch_rows": 1000}
		case "builtin.max-group-statement-count":
			sk.Parameters = map[string]any{"max_group_statements": 10000}
		case "builtin.max-in-value-count":
			sk.Parameters = map[string]any{"max_in_values": 1000}
		case "builtin.max-statement-size":
			sk.Parameters = map[string]any{"max_statement_bytes": 262144}
		}
		if sk.MatchesEngine(engine, engine) {
			out = append(out, sk)
		}
	}
	return out
}

func analyzeGroupsForGuardTest(t *testing.T, engineName, sql string) []provider.AnonymizedGroup {
	t.Helper()
	mapper := privacy.NewRunMapper()
	eng := newPerfTestEngine(t)
	analysis, err := analyzeRunStatementsStreaming(streamingAnalysisOptions{
		runID:          "guard-test-run",
		rawSQL:         []byte(sql),
		profile:        fingerprint.Profile{Engine: engineName, Mode: engineName},
		mapper:         mapper,
		engine:         eng,
		validateSyntax: false,
		inlineLimit:    ephemeralInlineStatementLimit,
	})
	if err != nil {
		t.Fatalf("analyzeRunStatementsStreaming(%q): %v", sql, err)
	}
	er := &EphemeralRun{
		ID:        "guard-test-run",
		groupMeta: map[string]ephemeralGroupMeta{},
	}
	for i, g := range analysis.groups {
		typed, merr := buildGroupTypedShape(g)
		if merr != nil {
			t.Fatal(merr)
		}
		gid := fmt.Sprintf("g-%d", i+1)
		er.Groups = append(er.Groups, persistence.SQLFingerprintGroupModel{
			ID:             gid,
			ReviewRunID:    er.ID,
			TypedShape:     typed,
			StatementCount: int32(g.count),
		})
		er.groupMeta[gid] = ephemeralGroupMeta{
			RepKind:      g.repKind,
			RepOperation: g.repOperation,
			SizeMax:      g.sizeMax,
			RepOrdinal:   g.representativeOrdinal,
		}
	}
	return ephemeralStageGroups(er, "ds-guard-test")
}

func TestBuiltinRuleGuard_RespectsDisabledRules(t *testing.T) {
	groups := analyzeGroupsForGuardTest(t, "postgresql", "TRUNCATE TABLE demo.items; DROP TABLE demo.accounts;")
	// When stageSkills omits the disabled/unbound rules, the guard must emit 0 findings.
	out := &stageOutcome{}
	added := appendDeterministicBuiltinFindingsWithExplain(out, nil, groups, nil, "postgresql", "zh-CN", nil)
	if added != 0 || len(out.findings) != 0 {
		t.Fatalf("disabled/unbound rules must never fire: added=%d findings=%+v", added, out.findings)
	}

	// Enabling only forbid-truncate fires only that rule, leaving drop-table disabled.
	onlyTruncate := []agent.SkillInjection{{
		ToolID: "1", Name: "builtin.forbid-truncate", Engine: "all", FindingKey: "builtin.forbid-truncate",
	}}
	added = appendDeterministicBuiltinFindingsWithExplain(out, onlyTruncate, groups, nil, "postgresql", "en-US", nil)
	if added != 1 || len(out.findings) != 1 || out.findings[0].sourceKey != "builtin.forbid-truncate" {
		t.Fatalf("expected only builtin.forbid-truncate, got added=%d findings=%+v", added, out.findings)
	}
}

func TestBuiltinRuleGuard_HonorsLiveParametersAndDeduplicates(t *testing.T) {
	groups := analyzeGroupsForGuardTest(t, "mysql",
		"CREATE TABLE order_detail_archive (id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'id', PRIMARY KEY (id)) COMMENT='t';")
	skill := agent.SkillInjection{
		ToolID:     "1",
		Name:       "builtin.ddl-max-table-name-length",
		Engine:     "all",
		FindingKey: "builtin.ddl-max-table-name-length",
		Parameters: map[string]any{"max_table_name_length": 32},
	}
	out := &stageOutcome{}
	if added := appendDeterministicBuiltinFindingsWithExplain(out, []agent.SkillInjection{skill}, groups, nil, "mysql", "zh-CN", nil); added != 0 {
		t.Fatalf("expected threshold 32 to allow 20-char table name, got %d findings", added)
	}

	// Lowering threshold to 10 triggers, and pre-existing model finding deduplicates.
	skill.Parameters["max_table_name_length"] = 10
	out.findings = []mappedFinding{{
		cause: "policy_finding", sourceKey: "builtin.ddl-max-table-name-length",
		groupID: groups[0].GroupID, severity: domain.SeverityCritical,
	}}
	if added := appendDeterministicBuiltinFindingsWithExplain(out, []agent.SkillInjection{skill}, groups, nil, "mysql", "zh-CN", nil); added != 0 {
		t.Fatalf("expected deduplication of existing policy finding, got added=%d", added)
	}
}

func TestBuiltinRuleGuard_PositiveComplianceAndNegativeCoverage(t *testing.T) {
	pgSkills := allDeterministicBuiltinSkillsForEngine(t, "postgresql")
	mySkills := allDeterministicBuiltinSkillsForEngine(t, "mysql")

	positives := []struct {
		name   string
		engine string
		skills []agent.SkillInjection
		sql    string
	}{
		{"pg update", "postgresql", pgSkills, "UPDATE demo.accounts SET balance = balance + 100 WHERE id = 1;"},
		{"pg alter", "postgresql", pgSkills, "ALTER TABLE demo.items ADD COLUMN status VARCHAR(16) NOT NULL DEFAULT 'active';"},
		{"mysql update", "mysql", mySkills, "UPDATE accounts SET balance = balance + 200 WHERE id = 1;"},
		{"mysql alter", "mysql", mySkills, "ALTER TABLE accounts ADD INDEX idx_name (name);"},
		{"mysql create", "mysql", mySkills, "CREATE TABLE t_orders (id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'id', code CHAR(8) NOT NULL DEFAULT '' COMMENT 'c', amount DECIMAL(12,2) NOT NULL DEFAULT 0.00 COMMENT 'a', status TINYINT NOT NULL DEFAULT 0 COMMENT 's', PRIMARY KEY (id), UNIQUE KEY uniq_code (code), KEY idx_status (status)) ENGINE=InnoDB AUTO_INCREMENT=1 DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_general_ci COMMENT='orders';"},
	}
	for _, tc := range positives {
		t.Run("pos/"+tc.name, func(t *testing.T) {
			groups := analyzeGroupsForGuardTest(t, tc.engine, tc.sql)
			out := &stageOutcome{}
			if added := appendDeterministicBuiltinFindingsWithExplain(out, tc.skills, groups, nil, tc.engine, "zh-CN", nil); added != 0 {
				t.Fatalf("positive %s triggered %d unexpected findings: %+v", tc.name, added, out.findings)
			}
		})
	}

	negatives := []struct {
		name     string
		engine   string
		skills   []agent.SkillInjection
		sql      string
		wantKeys []string
	}{
		{"truncate", "postgresql", pgSkills, "TRUNCATE TABLE demo.items;", []string{"builtin.forbid-truncate"}},
		{"drop table", "postgresql", pgSkills, "DROP TABLE demo.items;", []string{"builtin.ddl-forbid-drop-table"}},
		{"create view", "postgresql", pgSkills, "CREATE VIEW demo.v_accounts AS SELECT * FROM demo.accounts;", []string{"builtin.ddl-allow-create-view", "builtin.ddl-view-forbid-select-star"}},
		{"mysql order limit", "mysql", mySkills, "UPDATE accounts SET balance = balance + 10 WHERE balance >= 0 ORDER BY id DESC LIMIT 1;", []string{"builtin.dml-forbid-order-by", "builtin.dml-forbid-limit"}},
		{"mysql multi alter", "mysql", mySkills, "ALTER TABLE accounts MODIFY COLUMN name VARCHAR(128) NOT NULL AFTER id; ALTER TABLE accounts ADD COLUMN remark VARCHAR(64) NOT NULL DEFAULT '' FIRST;", []string{"builtin.ddl-multi-ddl", "builtin.ddl-multi-alter", "builtin.ddl-forbid-column-type-change", "builtin.ddl-forbid-column-position-change"}},
	}
	for _, tc := range negatives {
		t.Run("neg/"+tc.name, func(t *testing.T) {
			groups := analyzeGroupsForGuardTest(t, tc.engine, tc.sql)
			out := &stageOutcome{}
			appendDeterministicBuiltinFindingsWithExplain(out, tc.skills, groups, nil, tc.engine, "zh-CN", nil)
			got := map[string]bool{}
			for _, f := range out.findings {
				if f.severity != domain.SeverityCritical || f.cause != "policy_finding" {
					t.Fatalf("unexpected finding governance: %+v", f)
				}
				got[f.sourceKey] = true
			}
			for _, want := range tc.wantKeys {
				if !got[want] {
					t.Fatalf("missing expected key %q in %+v", want, got)
				}
			}
		})
	}
}

func TestBuiltinRuleGuard_DialectSpecificBehavior(t *testing.T) {
	pgSkills := allDeterministicBuiltinSkillsForEngine(t, "postgresql")
	mySkills := allDeterministicBuiltinSkillsForEngine(t, "mysql")

	t.Run("postgres compliant table with text jsonb and comment on", func(t *testing.T) {
		sql := `
			CREATE TABLE demo.t_pg (
				id BIGSERIAL PRIMARY KEY,
				name TEXT NOT NULL DEFAULT '',
				meta JSONB NOT NULL DEFAULT '{}'
			);
			COMMENT ON TABLE demo.t_pg IS 'orders table';
			COMMENT ON COLUMN demo.t_pg.id IS 'primary key';
			COMMENT ON COLUMN demo.t_pg.name IS 'display name';
			COMMENT ON COLUMN demo.t_pg.meta IS 'metadata jsonb';
		`
		groups := analyzeGroupsForGuardTest(t, "postgresql", sql)
		out := &stageOutcome{}
		if added := appendDeterministicBuiltinFindingsWithExplain(out, pgSkills, groups, nil, "postgresql", "zh-CN", nil); added != 0 {
			t.Fatalf("compliant PG DDL triggered %d unexpected findings: %+v", added, out.findings)
		}
		if got, ok := groups[0].Statistics["ddl_has_special_type"].(bool); !ok || got {
			t.Fatalf("PG TEXT/JSONB create table ddl_has_special_type = %v (ok=%v), want false", groups[0].Statistics["ddl_has_special_type"], ok)
		}
		if got, ok := groups[0].Statistics["ddl_table_comment_present"].(bool); !ok || !got {
			t.Fatalf("PG companion COMMENT ON TABLE must set ddl_table_comment_present=true, got %v", groups[0].Statistics["ddl_table_comment_present"])
		}
		if got, ok := statIntOK(groups[0], "ddl_column_comment_count"); !ok || got != 3 {
			t.Fatalf("PG companion COMMENT ON COLUMN count = %d (ok=%v), want 3", got, ok)
		}
	})

	t.Run("postgres special json vs allowed jsonb", func(t *testing.T) {
		groups := analyzeGroupsForGuardTest(t, "postgresql", "CREATE TABLE demo.t_json (id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, raw_doc JSON NOT NULL DEFAULT '{}');")
		out := &stageOutcome{}
		appendDeterministicBuiltinFindingsWithExplain(out, pgSkills, groups, nil, "postgresql", "en-US", nil)
		got := map[string]bool{}
		for _, f := range out.findings {
			got[f.sourceKey] = true
		}
		if !got["builtin.ddl-special-type"] {
			t.Fatalf("expected builtin.ddl-special-type for PG JSON column, got %+v", got)
		}
		if got, ok := groups[0].Statistics["ddl_has_special_type"].(bool); !ok || !got {
			t.Fatalf("PG JSON column ddl_has_special_type = %v, want true", groups[0].Statistics["ddl_has_special_type"])
		}
		if got, ok := groups[0].Statistics["ddl_table_comment_present"].(bool); !ok || got {
			t.Fatalf("PG table without COMMENT ON TABLE must keep ddl_table_comment_present=false, got %v", groups[0].Statistics["ddl_table_comment_present"])
		}
		if got["builtin.ddl-column-default-check"] {
			t.Fatalf("GENERATED ALWAYS AS IDENTITY must be exempt from default check: %+v", got)
		}
	})

	t.Run("postgres standalone create index and alter column type", func(t *testing.T) {
		groups := analyzeGroupsForGuardTest(t, "postgresql", "CREATE INDEX ON demo.items (label);")
		out := &stageOutcome{}
		appendDeterministicBuiltinFindingsWithExplain(out, pgSkills, groups, nil, "postgresql", "zh-CN", nil)
		got := map[string]bool{}
		for _, f := range out.findings {
			got[f.sourceKey] = true
		}
		if !got["builtin.ddl-forbid-unnamed-index"] {
			t.Fatalf("expected unnamed index violation, got %+v", got)
		}
		if got["builtin.ddl-require-primary-key"] || got["builtin.ddl-require-table-comment"] {
			t.Fatalf("standalone CREATE INDEX must not trigger table PK/comment rules: %+v", got)
		}

		badPrefix := analyzeGroupsForGuardTest(t, "postgresql", "CREATE INDEX bad_name ON demo.items (label);")
		outPrefix := &stageOutcome{}
		appendDeterministicBuiltinFindingsWithExplain(outPrefix, pgSkills, badPrefix, nil, "postgresql", "zh-CN", nil)
		if len(outPrefix.findings) != 1 || outPrefix.findings[0].sourceKey != "builtin.ddl-index-name-prefix" {
			t.Fatalf("expected only ddl-index-name-prefix, got %+v", outPrefix.findings)
		}

		alterType := analyzeGroupsForGuardTest(t, "postgresql", "ALTER TABLE demo.items ALTER COLUMN label TYPE varchar(128);")
		outAlter := &stageOutcome{}
		appendDeterministicBuiltinFindingsWithExplain(outAlter, pgSkills, alterType, nil, "postgresql", "zh-CN", nil)
		if len(outAlter.findings) != 1 || outAlter.findings[0].sourceKey != "builtin.ddl-forbid-column-type-change" {
			t.Fatalf("expected only ddl-forbid-column-type-change, got %+v", outAlter.findings)
		}
	})

	t.Run("mysql create table without default charset and with double comma", func(t *testing.T) {
		noCharsetOK := "CREATE TABLE t_ok (id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'id', code CHAR(8) NOT NULL DEFAULT '' COMMENT 'code', PRIMARY KEY (id)) COMMENT='ok';"
		groupsOK := analyzeGroupsForGuardTest(t, "mysql", noCharsetOK)
		outOK := &stageOutcome{}
		if added := appendDeterministicBuiltinFindingsWithExplain(outOK, mySkills, groupsOK, nil, "mysql", "zh-CN", nil); added != 0 {
			t.Fatalf("compliant MySQL table without DEFAULT CHARSET triggered unexpected findings: %+v", outOK.findings)
		}

		withDouble := "CREATE TABLE t_dbl (id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'id', price DOUBLE, code CHAR(4) NOT NULL DEFAULT '' COMMENT 'c', PRIMARY KEY (id)) COMMENT='dbl';"
		groupsDbl := analyzeGroupsForGuardTest(t, "mysql", withDouble)
		outDbl := &stageOutcome{}
		appendDeterministicBuiltinFindingsWithExplain(outDbl, mySkills, groupsDbl, nil, "mysql", "zh-CN", nil)
		gotDbl := map[string]bool{}
		for _, f := range outDbl.findings {
			gotDbl[f.sourceKey] = true
		}
		if !gotDbl["builtin.ddl-float-double-decimal"] {
			t.Fatalf("expected ddl-float-double-decimal for `price DOUBLE,`, got %+v", outDbl.findings)
		}
	})
}

func TestBuiltinRuleGuard_ImplicitTypeConversionDirectionA(t *testing.T) {
	pgSkills := allDeterministicBuiltinSkillsForEngine(t, "postgresql")
	mySkills := allDeterministicBuiltinSkillsForEngine(t, "mysql")

	sanEvidence := []provider.NormalizedEvidenceRef{{
		FactKind: "schema_metadata",
		Fact: map[string]any{
			"table":     "accounts",
			"existence": "present",
			"columns": []any{
				map[string]any{"column_name": "id", "type_class": "integer", "type_status": "observed"},
				map[string]any{"column_name": "name", "type_class": "string", "type_status": "observed"},
			},
		},
	}}
	sanGroup := func(sql string) provider.AnonymizedGroup {
		return provider.AnonymizedGroup{
			GroupID:                     "g-san-1",
			StatementCount:              1,
			RepresentativeShape:         "op=update kind=dml",
			RepresentativeAnonymizedSQL: sql,
			Objects:                     []provider.AnonymizedObjectReference{{Kind: "table", Token: "accounts"}},
		}
	}

	t.Run("mysql blocks integer vs string literal and string vs numeric literal", func(t *testing.T) {
		for _, maxSev := range []string{"high", "critical", ""} {
			wantSev := domain.SeverityCritical
			if maxSev == "high" {
				wantSev = domain.SeverityHigh
			}
			for _, sql := range []string{
				"UPDATE accounts SET balance = 10 WHERE id = '1';",
				"UPDATE accounts SET balance = 10 WHERE name = 123;",
			} {
				skillsForSev := append([]agent.SkillInjection(nil), mySkills...)
				for idx := range skillsForSev {
					if skillsForSev[idx].FindingKey == "builtin.ddl-implicit-type-conversion" {
						skillsForSev[idx].MaxSeverity = maxSev
					}
				}
				out := &stageOutcome{}
				added := appendDeterministicBuiltinFindingsWithExplain(out, skillsForSev, []provider.AnonymizedGroup{sanGroup(sql)}, sanEvidence, "mysql", "zh-CN", nil)
				if added != 1 || out.findings[0].sourceKey != "builtin.ddl-implicit-type-conversion" || out.findings[0].severity != wantSev {
					t.Fatalf("MySQL (maxSev=%q) %q got added=%d findings=%+v, want %s", maxSev, sql, added, out.findings, wantSev)
				}
			}
		}
	})

	t.Run("default anonymized mode matches :int/:decimal/:date/:timestamp/:uuid/:int[N]", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			engine string
			sql    string
			col    string
			tcName string
		}{
			{"pg string=int", "postgresql", "UPDATE demo.accounts SET balance = 10 WHERE name = 123;", "name", "string"},
			{"pg string=decimal", "postgresql", "UPDATE demo.accounts SET balance = 10 WHERE name = 12.34;", "name", "string"},
			{"pg string in int list", "postgresql", "UPDATE demo.accounts SET balance = 10 WHERE name IN (1, 2, 3, 4);", "name", "string"},
			{"mysql int=date", "mysql", "UPDATE accounts SET balance = 10 WHERE id = '2026-10-01';", "id", "integer"},
			{"mysql int=timestamp", "mysql", "UPDATE accounts SET balance = 10 WHERE id = '2026-10-01 12:00:00';", "id", "integer"},
			{"mysql int=uuid", "mysql", "UPDATE accounts SET balance = 10 WHERE id = '550e8400-e29b-41d4-a716-446655440000';", "id", "integer"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				groups := analyzeGroupsForGuardTest(t, tc.engine, tc.sql)
				var tblTok, colTok string
				for _, obj := range groups[0].Objects {
					if obj.Kind == "table" && tblTok == "" {
						tblTok = obj.Token
					}
					if obj.Kind == "column" && obj.Token != "" {
						colTok = obj.Token
					}
				}
				if tc.name == "pg string=int" || tc.name == "pg string=decimal" || tc.name == "pg string in int list" {
					// Representative statement sets balance first and compares name second; use last column token for predicate column.
					for _, obj := range groups[0].Objects {
						if obj.Kind == "column" {
							colTok = obj.Token
						}
					}
				}
				anonEv := []provider.NormalizedEvidenceRef{{
					FactKind: "schema_metadata",
					Fact: map[string]any{
						"table":     tblTok,
						"existence": "present",
						"columns": []map[string]any{
							{"column_name": colTok, "type_class": tc.tcName, "type_status": "observed"},
						},
					},
				}}
				skills := mySkills
				if tc.engine == "postgresql" {
					skills = pgSkills
				}
				out := &stageOutcome{}
				if added := appendDeterministicBuiltinFindingsWithExplain(out, skills, groups, anonEv, tc.engine, "zh-CN", nil); added != 1 {
					t.Fatalf("%s (%s): expected 1 violation, got added=%d sql=%q findings=%+v", tc.name, tc.engine, added, groups[0].RepresentativeAnonymizedSQL, out.findings)
				}
			})
		}

		// PG date literal (:date) against temporal or integer column is an unknown-type literal and must be pruned.
		pgDateGroups := analyzeGroupsForGuardTest(t, "postgresql", "UPDATE demo.accounts SET balance = 10 WHERE created_at = '2026-10-01';")
		var tblTok, colTok string
		for _, obj := range pgDateGroups[0].Objects {
			if obj.Kind == "table" && tblTok == "" {
				tblTok = obj.Token
			}
			if obj.Kind == "column" {
				colTok = obj.Token
			}
		}
		pgDateEv := []provider.NormalizedEvidenceRef{{
			FactKind: "schema_metadata",
			Fact: map[string]any{
				"table":     tblTok,
				"existence": "present",
				"columns":   []map[string]any{{"column_name": colTok, "type_class": "temporal", "type_status": "observed"}},
			},
		}}
		outDate := &stageOutcome{
			findings: []mappedFinding{{
				cause: "policy_finding", sourceKey: "builtin.ddl-implicit-type-conversion",
				groupID: pgDateGroups[0].GroupID, severity: domain.SeverityCritical,
			}},
		}
		if pruned := prunePGUnknownLiteralFalsePositives(outDate, pgDateGroups, pgDateEv, "postgresql"); pruned != 1 || len(outDate.findings) != 0 {
			t.Fatalf("expected PG :date literal pruned, got pruned=%d findings=%+v", pruned, outDate.findings)
		}
	})

	t.Run("postgres blocks string=number and casts, allows unknown single-quoted literals", func(t *testing.T) {
		for _, sql := range []string{
			"UPDATE demo.accounts SET balance = 10 WHERE name = 123;",
			"UPDATE demo.accounts SET balance = 10 WHERE id::text = '1';",
			"UPDATE demo.accounts SET balance = 10 WHERE CAST(id AS TEXT) = '1';",
		} {
			out := &stageOutcome{}
			if added := appendDeterministicBuiltinFindingsWithExplain(out, pgSkills, []provider.AnonymizedGroup{sanGroup(sql)}, sanEvidence, "postgresql", "zh-CN", nil); added != 1 {
				t.Fatalf("PG %q expected violation, got added=%d findings=%+v", sql, added, out.findings)
			}
		}

		safePG := []provider.AnonymizedGroup{sanGroup("UPDATE demo.accounts SET balance = 10 WHERE id = '1';")}
		outSafe := &stageOutcome{
			findings: []mappedFinding{{
				cause:     "policy_finding",
				sourceKey: "builtin.ddl-implicit-type-conversion",
				groupID:   "g-san-1",
				severity:  domain.SeverityCritical,
			}},
		}
		if pruned := prunePGUnknownLiteralFalsePositives(outSafe, safePG, sanEvidence, "postgresql"); pruned != 1 || len(outSafe.findings) != 0 {
			t.Fatalf("expected PG id='1' false positive pruned, got pruned=%d findings=%+v", pruned, outSafe.findings)
		}
		if added := appendDeterministicBuiltinFindingsWithExplain(outSafe, pgSkills, safePG, sanEvidence, "postgresql", "zh-CN", nil); added != 0 {
			t.Fatalf("PG id='1' must not trigger guard, got added=%d findings=%+v", added, outSafe.findings)
		}
	})

	t.Run("disabled implicit type conversion rule never fires", func(t *testing.T) {
		out := &stageOutcome{}
		groups := []provider.AnonymizedGroup{sanGroup("UPDATE accounts SET balance = 10 WHERE name = 123;")}
		if added := appendDeterministicBuiltinFindingsWithExplain(out, nil, groups, sanEvidence, "postgresql", "zh-CN", nil); added != 0 {
			t.Fatalf("disabled rule must never fire, got added=%d", added)
		}
	})

	t.Run("postgres companion comment collapse false positives pruned only when complete", func(t *testing.T) {
		absentEvidence := []provider.NormalizedEvidenceRef{{
			FactKind: "schema_metadata",
			Fact: map[string]any{
				"table":     "t_pg",
				"existence": "absent",
				"columns":   []any{},
			},
		}}
		sqlComplete := `
			CREATE TABLE demo.t_pg (
				id BIGSERIAL PRIMARY KEY,
				name TEXT NOT NULL DEFAULT '',
				meta JSONB NOT NULL DEFAULT '{}'
			);
			COMMENT ON TABLE demo.t_pg IS 'orders';
			COMMENT ON COLUMN demo.t_pg.id IS 'id';
			COMMENT ON COLUMN demo.t_pg.name IS 'name';
			COMMENT ON COLUMN demo.t_pg.meta IS 'meta';
		`
		groupsComplete := analyzeGroupsForGuardTest(t, "postgresql", sqlComplete)
		outComplete := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.ddl-require-table-comment", groupID: groupsComplete[0].GroupID, severity: domain.SeverityCritical},
				{cause: "policy_finding", sourceKey: "builtin.ddl-require-column-comments", groupID: groupsComplete[0].GroupID, severity: domain.SeverityCritical},
			},
		}
		if pruned := prunePGUnknownLiteralFalsePositives(outComplete, groupsComplete, absentEvidence, "postgresql"); pruned != 2 || len(outComplete.findings) != 0 {
			t.Fatalf("complete companion PG comments should prune both false positives, got pruned=%d findings=%+v", pruned, outComplete.findings)
		}

		sqlMissingOne := `
			CREATE TABLE demo.t_pg (
				id BIGSERIAL PRIMARY KEY,
				name TEXT NOT NULL DEFAULT '',
				meta JSONB NOT NULL DEFAULT '{}'
			);
			COMMENT ON COLUMN demo.t_pg.id IS 'id';
			COMMENT ON COLUMN demo.t_pg.name IS 'name';
		`
		groupsMissing := analyzeGroupsForGuardTest(t, "postgresql", sqlMissingOne)
		outMissing := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.ddl-require-table-comment", groupID: groupsMissing[0].GroupID, severity: domain.SeverityCritical},
				{cause: "policy_finding", sourceKey: "builtin.ddl-require-column-comments", groupID: groupsMissing[0].GroupID, severity: domain.SeverityCritical},
			},
		}
		if pruned := prunePGUnknownLiteralFalsePositives(outMissing, groupsMissing, absentEvidence, "postgresql"); pruned != 0 || len(outMissing.findings) != 2 {
			t.Fatalf("incomplete PG comments (2<3, no table comment) must NOT be pruned, got pruned=%d findings=%+v", pruned, outMissing.findings)
		}
	})
}

func TestBuiltinRuleGuard_ASTAndRowThresholds(t *testing.T) {
	t.Parallel()

	allDDLSkills := []agent.SkillInjection{
		{Name: "builtin.ddl-autoincrement-unsigned", FindingKey: "builtin.ddl-autoincrement-unsigned"},
		{Name: "builtin.ddl-identifier-keyword", FindingKey: "builtin.ddl-identifier-keyword"},
		{Name: "builtin.ddl-require-primary-key", FindingKey: "builtin.ddl-require-primary-key"},
		{Name: "builtin.ddl-pk-named-id", FindingKey: "builtin.ddl-pk-named-id"},
		{Name: "builtin.ddl-pk-integer", FindingKey: "builtin.ddl-pk-integer"},
		{Name: "builtin.ddl-column-nullable-check", FindingKey: "builtin.ddl-column-nullable-check"},
		{Name: "builtin.ddl-column-default-check", FindingKey: "builtin.ddl-column-default-check"},
		{Name: "builtin.ddl-require-table-comment", FindingKey: "builtin.ddl-require-table-comment"},
		{Name: "builtin.ddl-require-column-comments", FindingKey: "builtin.ddl-require-column-comments"},
	}

	t.Run("mysql unsigned missing despite UNSIGNED in COMMENT blocks", func(t *testing.T) {
		sql := `CREATE TABLE t_aisgn (
			id BIGINT NOT NULL AUTO_INCREMENT COMMENT 'pk',
			code VARCHAR(32) NOT NULL DEFAULT '' COMMENT 'code',
			PRIMARY KEY (id)
		) ENGINE=InnoDB AUTO_INCREMENT=1 DEFAULT CHARSET=utf8mb4 COMMENT='missing UNSIGNED test';`
		groups := analyzeGroupsForGuardTest(t, "mysql", sql)
		out := &stageOutcome{}
		added := appendDeterministicBuiltinFindingsWithExplain(out, allDDLSkills, groups, nil, "mysql", "zh-CN", nil)
		if added != 1 || out.findings[0].sourceKey != "builtin.ddl-autoincrement-unsigned" {
			t.Fatalf("expected only builtin.ddl-autoincrement-unsigned, got added=%d findings=%+v", added, out.findings)
		}
	})

	t.Run("pg quoted keyword table blocks and unlogged compliant table emits 0 builtin findings", func(t *testing.T) {
		kwSQL := `
			CREATE TABLE demo."order" (id BIGSERIAL PRIMARY KEY, code VARCHAR(16) NOT NULL DEFAULT '');
			COMMENT ON TABLE demo."order" IS 'kw';
			COMMENT ON COLUMN demo."order".id IS 'id';
			COMMENT ON COLUMN demo."order".code IS 'code';
		`
		kwGroups := analyzeGroupsForGuardTest(t, "postgresql", kwSQL)
		outKW := &stageOutcome{}
		added := appendDeterministicBuiltinFindingsWithExplain(outKW, allDDLSkills, kwGroups, nil, "postgresql", "zh-CN", nil)
		if added != 1 || outKW.findings[0].sourceKey != "builtin.ddl-identifier-keyword" {
			t.Fatalf("expected only builtin.ddl-identifier-keyword, got added=%d findings=%+v", added, outKW.findings)
		}

		unloggedSQL := `
			CREATE UNLOGGED TABLE demo.t_unlog (id BIGSERIAL PRIMARY KEY, code VARCHAR(32) NOT NULL DEFAULT '');
			COMMENT ON TABLE demo.t_unlog IS 'unlogged';
			COMMENT ON COLUMN demo.t_unlog.id IS 'id';
			COMMENT ON COLUMN demo.t_unlog.code IS 'code';
		`
		unGroups := analyzeGroupsForGuardTest(t, "postgresql", unloggedSQL)
		outUn := &stageOutcome{}
		if got := appendDeterministicBuiltinFindingsWithExplain(outUn, allDDLSkills, unGroups, nil, "postgresql", "zh-CN", nil); got != 0 {
			t.Fatalf("compliant PG UNLOGGED TABLE must produce 0 built-in findings, got %+v", outUn.findings)
		}
	})

	t.Run("ddl-max-affect-rows and max-affect-rows honor enablement and parameters", func(t *testing.T) {
		ddlGroups := analyzeGroupsForGuardTest(t, "postgresql", "ALTER TABLE demo.t_big_events ADD COLUMN flag VARCHAR(16) NOT NULL DEFAULT '';")
		dmlGroups := analyzeGroupsForGuardTest(t, "postgresql", "UPDATE demo.t_big_events SET amount = amount + 1 WHERE status = 'pending';")

		var schemaTok, tableTok string
		for _, obj := range ddlGroups[0].Objects {
			if obj.Kind == "table" {
				schemaTok, tableTok = obj.SchemaToken, obj.Token
				break
			}
		}
		if tableTok == "" {
			t.Fatalf("expected table object in ALTER TABLE group: %+v", ddlGroups[0].Objects)
		}

		evHigh := []provider.NormalizedEvidenceRef{
			{
				FactKind: "table_statistics",
				Fact:     map[string]any{"schema": schemaTok, "table": tableTok, "existence": "present", "row_estimate_status": "observed", "estimated_rows": int64(1500)},
			},
			{
				FactKind: "safe_explain",
				Fact:     map[string]any{"access_method": "ModifyTable", "estimated_rows": int64(1200)},
			},
		}
		evLow := []provider.NormalizedEvidenceRef{
			{
				FactKind: "table_statistics",
				Fact:     map[string]any{"schema": schemaTok, "table": tableTok, "existence": "present", "row_estimate_status": "observed", "estimated_rows": int64(800)},
			},
			{
				FactKind: "safe_explain",
				Fact:     map[string]any{"access_method": "ModifyTable", "estimated_rows": int64(1)},
			},
		}

		rowSkillsDefault := []agent.SkillInjection{
			{Name: "builtin.ddl-max-affect-rows", FindingKey: "builtin.ddl-max-affect-rows", Parameters: map[string]any{"max_ddl_affect_rows": 1000}},
			{Name: "builtin.max-affect-rows", FindingKey: "builtin.max-affect-rows", Parameters: map[string]any{"max_affect_rows": 1000}},
		}
		rowSkillsCustomHigh := []agent.SkillInjection{
			{Name: "builtin.ddl-max-affect-rows", FindingKey: "builtin.ddl-max-affect-rows", Parameters: map[string]any{"max_ddl_affect_rows": 2000}},
			{Name: "builtin.max-affect-rows", FindingKey: "builtin.max-affect-rows", Parameters: map[string]any{"max_affect_rows": 2000}},
		}

		outDDL := &stageOutcome{}
		if got := appendDeterministicBuiltinFindingsWithExplain(outDDL, rowSkillsDefault, ddlGroups, evHigh, "postgresql", "zh-CN", nil); got != 1 || outDDL.findings[0].sourceKey != "builtin.ddl-max-affect-rows" {
			t.Fatalf("expected builtin.ddl-max-affect-rows on 1500 > 1000, got %+v", outDDL.findings)
		}
		outDML := &stageOutcome{}
		if got := appendDeterministicBuiltinFindingsWithExplain(outDML, rowSkillsDefault, dmlGroups, evHigh, "postgresql", "zh-CN", nil); got != 1 || outDML.findings[0].sourceKey != "builtin.max-affect-rows" {
			t.Fatalf("expected builtin.max-affect-rows on 1200 > 1000, got %+v", outDML.findings)
		}
		if got := appendDeterministicBuiltinFindingsWithExplain(&stageOutcome{}, rowSkillsDefault, ddlGroups, evLow, "postgresql", "zh-CN", nil); got != 0 {
			t.Fatalf("expected 0 findings for 800 <= 1000 DDL, got %d", got)
		}
		if got := appendDeterministicBuiltinFindingsWithExplain(&stageOutcome{}, rowSkillsDefault, dmlGroups, evLow, "postgresql", "zh-CN", nil); got != 0 {
			t.Fatalf("expected 0 findings for 1 <= 1000 DML, got %d", got)
		}
		if got := appendDeterministicBuiltinFindingsWithExplain(&stageOutcome{}, rowSkillsCustomHigh, ddlGroups, evHigh, "postgresql", "zh-CN", nil); got != 0 {
			t.Fatalf("expected 0 findings when max_ddl_affect_rows=2000, got %d", got)
		}
		if got := appendDeterministicBuiltinFindingsWithExplain(&stageOutcome{}, rowSkillsCustomHigh, dmlGroups, evHigh, "postgresql", "zh-CN", nil); got != 0 {
			t.Fatalf("expected 0 findings when max_affect_rows=2000, got %d", got)
		}
		if got := appendDeterministicBuiltinFindingsWithExplain(&stageOutcome{}, nil, dmlGroups, evHigh, "postgresql", "zh-CN", nil); got != 0 {
			t.Fatalf("disabled/unbound row rule must emit 0 findings, got %d", got)
		}

		// Verify SAN-detokenized object format where obj.Token is "schema.table".
		sanDDL := []provider.AnonymizedGroup{{
			GroupID:                     "g-san-ddl",
			RepresentativeShape:         "kind=ddl op=alter where=false",
			RepresentativeAnonymizedSQL: "ALTER TABLE demo.t_big_events ADD COLUMN flag VARCHAR(16) NOT NULL DEFAULT '';",
			StatementCount:              1,
			Objects: []provider.AnonymizedObjectReference{
				{Kind: "table", SchemaToken: "demo", Token: "demo.t_big_events"},
			},
		}}
		sanEv := []provider.NormalizedEvidenceRef{{
			FactKind: "table_statistics",
			Fact:     map[string]any{"schema": "demo", "table": "t_big_events", "existence": "present", "row_estimate_status": "observed", "estimated_rows": int64(1500)},
		}}
		outSAN := &stageOutcome{}
		if got := appendDeterministicBuiltinFindingsWithExplain(outSAN, rowSkillsDefault, sanDDL, sanEv, "postgresql", "zh-CN", nil); got != 1 || outSAN.findings[0].sourceKey != "builtin.ddl-max-affect-rows" {
			t.Fatalf("SAN schema-prefixed table token failed to match table_statistics: got %+v", outSAN.findings)
		}
	})

	t.Run("default anonymized DDL fallbacks handle not :null and GENERATED BY DEFAULT AS IDENTITY", func(t *testing.T) {
		nullSQL := "CREATE TABLE demo.t_null (id BIGINT NOT NULL PRIMARY KEY, bad_col VARCHAR(32));"
		nullGroups := analyzeGroupsForGuardTest(t, "postgresql", nullSQL)
		outNull := &stageOutcome{}
		appendDeterministicBuiltinFindingsWithExplain(outNull, allDDLSkills, nullGroups, nil, "postgresql", "zh-CN", nil)
		foundNullCheck := false
		for _, f := range outNull.findings {
			if f.sourceKey == "builtin.ddl-column-nullable-check" {
				foundNullCheck = true
				break
			}
		}
		if !foundNullCheck {
			t.Fatalf("expected builtin.ddl-column-nullable-check on nullable col alongside NOT NULL PK, got %+v", outNull.findings)
		}

		identSQL := `
			CREATE TABLE demo.t_ident (
				id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
				name TEXT NOT NULL DEFAULT ''
			);
			COMMENT ON TABLE demo.t_ident IS 'ident table';
			COMMENT ON COLUMN demo.t_ident.id IS 'id';
			COMMENT ON COLUMN demo.t_ident.name IS 'name';
		`
		identGroups := analyzeGroupsForGuardTest(t, "postgresql", identSQL)
		outIdent := &stageOutcome{}
		if got := appendDeterministicBuiltinFindingsWithExplain(outIdent, allDDLSkills, identGroups, nil, "postgresql", "zh-CN", nil); got != 0 {
			t.Fatalf("PG GENERATED BY DEFAULT AS IDENTITY compliant table must emit 0 findings, got %+v (anon=%q)", outIdent.findings, identGroups[0].RepresentativeAnonymizedSQL)
		}
	})

	t.Run("deterministic false-positive pruning for companion PG comments, MySQL 5-index boundary, and compliant CREATE TABLE defaults", func(t *testing.T) {
		multi01SQL := `
			CREATE TABLE demo.t_cfg (
				id BIGSERIAL PRIMARY KEY,
				code VARCHAR(32) NOT NULL DEFAULT '',
				val VARCHAR(64) NOT NULL DEFAULT ''
			);
			COMMENT ON TABLE demo.t_cfg IS 'cfg';
			COMMENT ON COLUMN demo.t_cfg.id IS 'id';
			COMMENT ON COLUMN demo.t_cfg.code IS 'code';
			COMMENT ON COLUMN demo.t_cfg.val IS 'val';
			INSERT INTO demo.t_cfg (code, val) VALUES ('a', 'b');
		`
		multiGroups := analyzeGroupsForGuardTest(t, "postgresql", multi01SQL)
		commentGroupID := multiGroups[len(multiGroups)-1].GroupID
		outMulti := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.ddl-require-column-comments", groupID: commentGroupID, severity: domain.SeverityCritical},
			},
		}
		if pruned := pruneDeterministicBuiltinFalsePositives(outMulti, allDDLSkills, multiGroups, nil, "postgresql"); pruned != 1 || len(outMulti.findings) != 0 {
			t.Fatalf("complete companion PG comment finding attached to companion group should prune, got pruned=%d findings=%+v", pruned, outMulti.findings)
		}

		boundary01SQL := `
			CREATE TABLE t_edge_len (
				id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'id',
				c1 TINYINT NOT NULL DEFAULT 0 COMMENT 'c1',
				c2 TINYINT NOT NULL DEFAULT 0 COMMENT 'c2',
				c3 TINYINT NOT NULL DEFAULT 0 COMMENT 'c3',
				c4 TINYINT NOT NULL DEFAULT 0 COMMENT 'c4',
				c5 TINYINT NOT NULL DEFAULT 0 COMMENT 'c5',
				PRIMARY KEY (id),
				KEY idx_c2 (c2),
				KEY idx_c3 (c3),
				KEY idx_c4 (c4),
				KEY idx_c1_5 (c1, c2, c3, c4, c5)
			) ENGINE=InnoDB AUTO_INCREMENT=1 DEFAULT CHARSET=utf8mb4 COMMENT='edge';
		`
		b01Groups := analyzeGroupsForGuardTest(t, "mysql", boundary01SQL)
		outB01 := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.ddl-max-index-count", groupID: b01Groups[0].GroupID, severity: domain.SeverityCritical},
				{cause: "policy_finding", sourceKey: "builtin.ddl-max-index-key-parts", groupID: b01Groups[0].GroupID, severity: domain.SeverityCritical},
			},
		}
		if pruned := pruneDeterministicBuiltinFalsePositives(outB01, allDDLSkills, b01Groups, nil, "mysql"); pruned != 2 || len(outB01.findings) != 0 {
			t.Fatalf("MySQL 5-index total (PK + 4 KEYs, 5 key parts) must prune false index findings, got pruned=%d findings=%+v", pruned, outB01.findings)
		}

		sixIdxSQL := `
			CREATE TABLE t_idx6 (
				id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'id',
				c1 INT NOT NULL DEFAULT 0 COMMENT 'c1',
				c2 INT NOT NULL DEFAULT 0 COMMENT 'c2',
				c3 INT NOT NULL DEFAULT 0 COMMENT 'c3',
				c4 INT NOT NULL DEFAULT 0 COMMENT 'c4',
				c5 INT NOT NULL DEFAULT 0 COMMENT 'c5',
				c6 INT NOT NULL DEFAULT 0 COMMENT 'c6',
				PRIMARY KEY (id),
				KEY idx_c1 (c1), KEY idx_c2 (c2), KEY idx_c3 (c3),
				KEY idx_c4 (c4), KEY idx_c5 (c5), KEY idx_c6 (c6)
			) ENGINE=InnoDB AUTO_INCREMENT=1 DEFAULT CHARSET=utf8mb4 COMMENT='idx6';
		`
		sixGroups := analyzeGroupsForGuardTest(t, "mysql", sixIdxSQL)
		outSix := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.ddl-max-index-count", groupID: sixGroups[0].GroupID, severity: domain.SeverityCritical},
			},
		}
		if pruned := pruneDeterministicBuiltinFalsePositives(outSix, allDDLSkills, sixGroups, nil, "mysql"); pruned != 0 || len(outSix.findings) != 1 {
			t.Fatalf("MySQL 6-index violation must NOT prune ddl-max-index-count, got pruned=%d findings=%+v", pruned, outSix.findings)
		}

		precond05SQL := `
			CREATE TABLE IF NOT EXISTS accounts (
				id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'id',
				name VARCHAR(64) NOT NULL DEFAULT '' COMMENT 'name',
				balance BIGINT NOT NULL DEFAULT 0 COMMENT 'balance',
				PRIMARY KEY (id)
			) ENGINE=InnoDB AUTO_INCREMENT=1 DEFAULT CHARSET=utf8mb4 COMMENT='accounts';
		`
		p05Groups := analyzeGroupsForGuardTest(t, "mysql", precond05SQL)
		outP05 := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.ddl-column-default-check", groupID: p05Groups[0].GroupID, severity: domain.SeverityCritical},
			},
		}
		if pruned := pruneDeterministicBuiltinFalsePositives(outP05, allDDLSkills, p05Groups, nil, "mysql"); pruned != 1 || len(outP05.findings) != 0 {
			t.Fatalf("compliant CREATE TABLE IF NOT EXISTS defaults must prune false ddl-column-default-check, got pruned=%d findings=%+v", pruned, outP05.findings)
		}

		noDefSQL := `
			CREATE TABLE IF NOT EXISTS accounts (
				id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'id',
				name VARCHAR(64) NOT NULL COMMENT 'name',
				PRIMARY KEY (id)
			) ENGINE=InnoDB AUTO_INCREMENT=1 DEFAULT CHARSET=utf8mb4 COMMENT='accounts';
		`
		noDefGroups := analyzeGroupsForGuardTest(t, "mysql", noDefSQL)
		outNoDef := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.ddl-column-default-check", groupID: noDefGroups[0].GroupID, severity: domain.SeverityCritical},
			},
		}
		if pruned := pruneDeterministicBuiltinFalsePositives(outNoDef, allDDLSkills, noDefGroups, nil, "mysql"); pruned != 0 || len(outNoDef.findings) != 1 {
			t.Fatalf("missing DEFAULT must NOT prune ddl-column-default-check, got pruned=%d findings=%+v", pruned, outNoDef.findings)
		}

		mixedAlterSQL := `
			CREATE TABLE t_ok (
				id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT 'id',
				code VARCHAR(32) NOT NULL DEFAULT '' COMMENT 'code',
				PRIMARY KEY (id)
			) ENGINE=InnoDB AUTO_INCREMENT=1 DEFAULT CHARSET=utf8mb4 COMMENT='ok';
			ALTER TABLE t_ok ADD COLUMN extra_val VARCHAR(64) NOT NULL;
			CREATE INDEX idx_6 ON t_ok (id, code, extra_val, id, code, extra_val);
		`
		mixedGroups := analyzeGroupsForGuardTest(t, "mysql", mixedAlterSQL)
		alterGroupID := mixedGroups[1].GroupID
		createIdxGroupID := mixedGroups[2].GroupID
		outMixed := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.ddl-column-default-check", groupID: alterGroupID, severity: domain.SeverityCritical},
				{cause: "policy_finding", sourceKey: "builtin.ddl-max-index-key-parts", groupID: createIdxGroupID, severity: domain.SeverityCritical},
				{cause: "policy_finding", sourceKey: "builtin.ddl-max-index-count", groupID: createIdxGroupID, severity: domain.SeverityCritical},
			},
		}
		if pruned := pruneDeterministicBuiltinFalsePositives(outMixed, allDDLSkills, mixedGroups, nil, "mysql"); pruned != 0 || len(outMixed.findings) != 3 {
			t.Fatalf("mixed CREATE TABLE + ALTER TABLE / CREATE INDEX findings must NOT be stage-wide pruned, got pruned=%d findings=%+v", pruned, outMixed.findings)
		}
	})

	t.Run("threshold compliance pruning exact limit vs over limit", func(t *testing.T) {
		batchSkills := allDeterministicBuiltinSkillsForEngine(t, "mysql")
		mkGroups := func(groupID string, stats map[string]any) []provider.AnonymizedGroup {
			return []provider.AnonymizedGroup{{
				GroupID:             groupID,
				RepresentativeShape: "kind=dml op=insert where=false",
				Statistics:          stats,
			}}
		}

		// Exact 1000 rows, 1000 IN values, 262144 bytes must prune false positives.
		atLimitGroups := mkGroups("g-at-limit", map[string]any{
			"operation":            "insert",
			"values_row_count_max": float64(1000),
			"in_value_count_max":   float64(1000),
			"max_statement_bytes":  float64(262144),
		})
		outAt := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.dml-insert-max-batch-rows", groupID: "g-at-limit", severity: domain.SeverityCritical},
				{cause: "policy_finding", sourceKey: "builtin.max-in-value-count", groupID: "g-at-limit", severity: domain.SeverityCritical},
				{cause: "policy_finding", sourceKey: "builtin.max-statement-size", groupID: "g-at-limit", severity: domain.SeverityCritical},
			},
		}
		if pruned := pruneDeterministicBuiltinFalsePositives(outAt, batchSkills, atLimitGroups, nil, "mysql"); pruned != 3 || len(outAt.findings) != 0 {
			t.Fatalf("exact threshold values must prune all 3 findings, got pruned=%d findings=%+v", pruned, outAt.findings)
		}

		// Exceeding limits (1001 / 1001 / 262145) must NOT be pruned.
		overLimitGroups := mkGroups("g-over-limit", map[string]any{
			"operation":            "insert",
			"values_row_count_max": float64(1001),
			"in_value_count_max":   float64(1001),
			"max_statement_bytes":  float64(262145),
		})
		outOver := &stageOutcome{
			findings: []mappedFinding{
				{cause: "policy_finding", sourceKey: "builtin.dml-insert-max-batch-rows", groupID: "g-over-limit", severity: domain.SeverityCritical},
				{cause: "policy_finding", sourceKey: "builtin.max-in-value-count", groupID: "g-over-limit", severity: domain.SeverityCritical},
				{cause: "policy_finding", sourceKey: "builtin.max-statement-size", groupID: "g-over-limit", severity: domain.SeverityCritical},
			},
		}
		if pruned := pruneDeterministicBuiltinFalsePositives(outOver, batchSkills, overLimitGroups, nil, "mysql"); pruned != 0 || len(outOver.findings) != 3 {
			t.Fatalf("over-limit findings must NOT be pruned, got pruned=%d findings=%+v", pruned, outOver.findings)
		}
	})
}

func TestResolveBuiltinGuardFindingCopy(t *testing.T) {
	sk := agent.SkillInjection{
		Name:       "builtin.forbid-truncate",
		FindingKey: "builtin.forbid-truncate",
		I18n: map[string]agent.SkillLocaleCopy{
			"zh-CN": {
				FindingTitle:      "zh-title",
				FindingMessage:    "zh-msg",
				FindingSuggestion: "zh-sug",
			},
			"en-US": {
				FindingTitle:      "TRUNCATE statement is forbidden",
				FindingMessage:    "TRUNCATE statement detected.",
				FindingSuggestion: "Remove TRUNCATE.",
			},
		},
	}
	tZH, mZH, sZH := resolveBuiltinGuardFindingCopy(sk, "zh-CN")
	if tZH != "zh-title" || mZH != "zh-msg" || sZH != "zh-sug" {
		t.Fatalf("zh-CN copy mismatch: (%q, %q, %q)", tZH, mZH, sZH)
	}
	tEN, mEN, sEN := resolveBuiltinGuardFindingCopy(sk, "en-US")
	if tEN != "TRUNCATE statement is forbidden" || mEN != "TRUNCATE statement detected." || sEN != "Remove TRUNCATE." {
		t.Fatalf("en-US copy mismatch: (%q, %q, %q)", tEN, mEN, sEN)
	}

	bare := agent.SkillInjection{Name: "builtin.forbid-truncate", FindingKey: "builtin.forbid-truncate"}
	ftEN, fmEN, fsEN := resolveBuiltinGuardFindingCopy(bare, "en-US")
	if ftEN == "" || fmEN == "" || fsEN == "" {
		t.Fatalf("bare en-US fallback must stay non-empty: (%q, %q, %q)", ftEN, fmEN, fsEN)
	}
	ftZH, fmZH, fsZH := resolveBuiltinGuardFindingCopy(bare, "zh-CN")
	if ftZH == "" || fmZH == "" || fsZH == "" {
		t.Fatalf("bare zh-CN fallback must stay non-empty: (%q, %q, %q)", ftZH, fmZH, fsZH)
	}
}

func TestPreAIDeterministicFailFast(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	runCase := func(
		t *testing.T,
		sqlText string,
		skills []agent.SkillInjection,
		validityFn stageValidityFunc,
		dialResp func(req provider.Request) ([]byte, int, error),
	) (string, *stageOutcome, int64) {
		t.Helper()
		runID := uuid.NewString()
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
		binding := &stageSchemaBinding{
			defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true,
		}
		groups := analyzeGroupsForGuardTest(t, "mysql", sqlText)
		for i := range groups {
			groups[i].MetadataContextComplete = true
			groups[i].Objects = []provider.AnonymizedObjectReference{{
				Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok,
			}}
		}
		var modelCalls atomic.Int64
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				modelCalls.Add(1)
				return dialResp(req)
			}), nil
		}
		var opens atomic.Int64
		facts := &shardingFactSource{openCount: &opens}
		svc := &Services{DB: db, Crypter: crypter}
		runner := NewAgentRunner(svc, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				opens.Add(1)
				return facts, func() {}, nil
			},
			RuntimeBudget: &RuntimeBudgetConfig{
				MaxModelTurns: 4, MaxModelCalls: 4, MaxToolCalls: 4, MaxDurationSec: 30, PerModelTimeout: 10, PerToolTimeout: 5,
			},
		})
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-san", Name: "san", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "sk",
			Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN, "context_window": float64(32768)},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		run := &persistence.ReviewRunModel{ID: runID}
		mandatory := make(map[string]string, len(skills))
		for _, sk := range skills {
			mandatory[sk.FindingKey] = agent.EffectiveSkillSeverity(sk.MaxSeverity)
		}
		inj := &injections{
			Skills:                     skills,
			mandatorySeveritiesByStage: map[string]map[string]string{snap.ID: mandatory},
			knowledgeScopeComplete:     map[string]bool{snap.ID: true},
		}
		ctx := withRepresentativeSQLResolver(context.Background(), func(_, gid string) (string, bool, error) {
			return sqlText, true, nil
		})
		var captured *stageOutcome
		outcome, rerr := runner.reviewStageCore(ctx, db, run, snap, chain, inj, BudgetSettings{Currency: "USD"}, mapper,
			map[int32]*stageSchemaBinding{1: binding}, "en-US",
			validityFn,
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				captured = out
				return nil
			})
		if rerr != nil {
			t.Fatalf("reviewStageCore failed: %v", rerr)
		}
		return outcome, captured, modelCalls.Load()
	}

	validFn := func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
		return ValidityResult{Status: ValidityValid}, nil, map[string]any{"status": ValidityValid}, nil
	}
	failIfCalled := func(provider.Request) ([]byte, int, error) {
		return nil, 500, errors.New("AI provider must be skipped on deterministic fail-fast")
	}

	t.Run("blocking builtin rule skips AI provider", func(t *testing.T) {
		skills := []agent.SkillInjection{{
			ToolID: "t-trunc", Name: "builtin.forbid-truncate", Engine: "all", FindingKey: "builtin.forbid-truncate",
		}}
		outcome, out, calls := runCase(t, "TRUNCATE TABLE shop.orders;", skills, validFn, failIfCalled)
		if calls != 0 {
			t.Fatalf("expected 0 provider calls, got %d", calls)
		}
		if outcome != "complete" || out == nil || out.evidenceIncomplete || out.evidenceUnavailable {
			t.Fatalf("expected complete converged stage, got outcome=%q out=%+v", outcome, out)
		}
		if len(out.findings) != 1 || out.findings[0].sourceKey != "builtin.forbid-truncate" || out.findings[0].severity != domain.SeverityCritical {
			t.Fatalf("expected 1 critical builtin finding, got %+v", out.findings)
		}
		if out.summary["ai_skipped"] != true {
			t.Fatalf("expected ai_skipped=true summary, got %+v", out.summary)
		}
	})

	t.Run("prehydrated precondition violation skips AI provider", func(t *testing.T) {
		precondInvalidFn := func(_ context.Context, _ *gorm.DB, _ *persistence.ReviewRunModel, _ *stageSchemaBinding, _ *privacy.RunMapper, _, _ string, refs []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			if len(refs) == 0 {
				return ValidityResult{Status: ValidityUnknown}, nil, map[string]any{"status": ValidityUnknown}, nil
			}
			return ValidityResult{Status: ValidityInvalid}, []mappedFinding{{
				cause:    "execution_precondition",
				groupID:  "g-precond",
				category: "correctness",
				severity: domain.SeverityCritical,
				title:    "Missing target table",
				message:  "Target table does not exist.",
				suggest:  "Verify object name.",
			}}, map[string]any{"status": ValidityInvalid}, nil
		}
		outcome, out, calls := runCase(t, "UPDATE shop.orders SET amount = 1 WHERE id = 1;", nil, precondInvalidFn, failIfCalled)
		if calls != 0 {
			t.Fatalf("expected 0 provider calls on precondition invalid, got %d", calls)
		}
		if outcome != "complete" || out == nil || len(out.findings) != 1 || out.findings[0].cause != "execution_precondition" {
			t.Fatalf("expected precondition finding fail-fast, got outcome=%q findings=%+v", outcome, out)
		}
		if out.summary["ai_skipped"] != true {
			t.Fatalf("expected ai_skipped=true summary, got %+v", out.summary)
		}
	})

	t.Run("compliant SQL proceeds to AI provider", func(t *testing.T) {
		skills := []agent.SkillInjection{{
			ToolID: "t-where", Name: "builtin.dml-require-where", Engine: "all", FindingKey: "builtin.dml-require-where",
		}}
		okDial := func(req provider.Request) ([]byte, int, error) {
			raw, _ := json.Marshal(map[string]any{
				"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
				"summary": "Review passed.", "findings": []any{}, "tool_requests": []any{},
			})
			return raw, 200, nil
		}
		outcome, out, calls := runCase(t, "UPDATE shop.orders SET amount = 2 WHERE id = 1;", skills, validFn, okDial)
		if calls != 1 {
			t.Fatalf("expected 1 provider call for compliant SQL, got %d", calls)
		}
		if outcome != "complete" || out == nil || len(out.findings) != 0 {
			t.Fatalf("expected clean pass, got outcome=%q out=%+v", outcome, out)
		}
	})
}

func TestPruneDeterministicMySQLCommentFalsePositives(t *testing.T) {
	skills := []agent.SkillInjection{
		{Name: "builtin.ddl-require-table-comment", FindingKey: "builtin.ddl-require-table-comment"},
		{Name: "builtin.ddl-require-column-comments", FindingKey: "builtin.ddl-require-column-comments"},
	}

	commentedGroups := []provider.AnonymizedGroup{{
		GroupID:             "g-mysql-pos09",
		RepresentativeShape: "kind=ddl; op=create; obj=table",
		StatementCount:      1,
		Statistics: map[string]any{
			"operation":                 "create",
			"ddl_column_count":          float64(4),
			"ddl_column_comment_count":  float64(4),
			"ddl_table_comment_present": true,
		},
	}}
	outClean := &stageOutcome{
		findings: []mappedFinding{
			{cause: "policy_finding", sourceKey: "builtin.ddl-require-table-comment", groupID: "g-mysql-pos09", severity: domain.SeverityCritical},
			{cause: "policy_finding", sourceKey: "builtin.ddl-require-column-comments", groupID: "g-mysql-pos09", severity: domain.SeverityCritical},
		},
	}
	if pruned := pruneDeterministicBuiltinFalsePositives(outClean, skills, commentedGroups, nil, "mysql"); pruned != 2 || len(outClean.findings) != 0 {
		t.Fatalf("expected MySQL commented CREATE TABLE false positives pruned, got pruned=%d findings=%+v", pruned, outClean.findings)
	}

	missingGroups := []provider.AnonymizedGroup{{
		GroupID:             "g-mysql-missing",
		RepresentativeShape: "kind=ddl; op=create; obj=table",
		StatementCount:      1,
		Statistics: map[string]any{
			"operation":                 "create",
			"ddl_column_count":          float64(4),
			"ddl_column_comment_count":  float64(3),
			"ddl_table_comment_present": false,
		},
	}}
	outMissing := &stageOutcome{
		findings: []mappedFinding{
			{cause: "policy_finding", sourceKey: "builtin.ddl-require-table-comment", groupID: "g-mysql-missing", severity: domain.SeverityCritical},
			{cause: "policy_finding", sourceKey: "builtin.ddl-require-column-comments", groupID: "g-mysql-missing", severity: domain.SeverityCritical},
		},
	}
	if pruned := pruneDeterministicBuiltinFalsePositives(outMissing, skills, missingGroups, nil, "mysql"); pruned != 0 || len(outMissing.findings) != 2 {
		t.Fatalf("expected missing MySQL comments NOT pruned, got pruned=%d findings=%+v", pruned, outMissing.findings)
	}
}

func TestPruneDeterministicAffectRowsFalsePositives(t *testing.T) {
	skills := []agent.SkillInjection{
		{Name: "builtin.max-affect-rows", FindingKey: "builtin.max-affect-rows", Parameters: map[string]any{"max_affect_rows": 1000}},
		{Name: "builtin.ddl-max-affect-rows", FindingKey: "builtin.ddl-max-affect-rows", Parameters: map[string]any{"max_ddl_affect_rows": 1000}},
	}
	dmlGroup := []provider.AnonymizedGroup{{
		GroupID:                     "g-dml-boundary",
		RepresentativeShape:         "kind=dml; op=delete; obj=table",
		RepresentativeAnonymizedSQL: "DELETE FROM schema_1.table_1 WHERE column_1 IN (?);",
		StatementCount:              1,
		Statistics:                  map[string]any{"operation": "delete"},
		Objects:                     []provider.AnonymizedObjectReference{{Kind: "table", SchemaToken: "schema_1", Token: "table_1"}},
	}}
	bigTableStats := []provider.NormalizedEvidenceRef{{
		EvidenceID: "e-stats-1500",
		FactKind:   "table_statistics",
		Fact:       map[string]any{"existence": "present", "schema": "schema_1", "table": "table_1", "estimated_rows": int64(1500)},
	}}

	// 1. safe_explain estimated_rows == 1000 (<= max_affect_rows) must prune false positive.
	explain1000 := append(append([]provider.NormalizedEvidenceRef(nil), bigTableStats...), provider.NormalizedEvidenceRef{
		EvidenceID: "e-exp-1000", FactKind: "safe_explain", Fact: map[string]any{"estimated_rows": int64(1000)},
	})
	outExplain1000 := &stageOutcome{
		findings: []mappedFinding{{cause: "policy_finding", sourceKey: "builtin.max-affect-rows", groupID: "g-dml-boundary", severity: domain.SeverityCritical}},
	}
	if pruned := pruneDeterministicBuiltinFalsePositivesWithExplain(outExplain1000, skills, dmlGroup, explain1000, "postgresql", map[string]int64{"g-dml-boundary": 1000}); pruned != 1 || len(outExplain1000.findings) != 0 {
		t.Fatalf("expected safe_explain=1000 false positive pruned, got pruned=%d findings=%+v", pruned, outExplain1000.findings)
	}

	// 2. safe_explain estimated_rows == 1001 (> max_affect_rows) must NOT be pruned.
	outExplain1001 := &stageOutcome{
		findings: []mappedFinding{{cause: "policy_finding", sourceKey: "builtin.max-affect-rows", groupID: "g-dml-boundary", severity: domain.SeverityCritical}},
	}
	if pruned := pruneDeterministicBuiltinFalsePositivesWithExplain(outExplain1001, skills, dmlGroup, bigTableStats, "postgresql", map[string]int64{"g-dml-boundary": 1001}); pruned != 0 || len(outExplain1001.findings) != 1 {
		t.Fatalf("expected safe_explain=1001 NOT pruned, got pruned=%d findings=%+v", pruned, outExplain1001.findings)
	}

	// 3. Large table without safe_explain must remain fail-closed (NOT pruned).
	outNoExplain := &stageOutcome{
		findings: []mappedFinding{{cause: "policy_finding", sourceKey: "builtin.max-affect-rows", groupID: "g-dml-boundary", severity: domain.SeverityCritical}},
	}
	if pruned := pruneDeterministicBuiltinFalsePositivesWithExplain(outNoExplain, skills, dmlGroup, bigTableStats, "postgresql", nil); pruned != 0 || len(outNoExplain.findings) != 1 {
		t.Fatalf("expected missing safe_explain on 1500-row table NOT pruned, got pruned=%d findings=%+v", pruned, outNoExplain.findings)
	}

	// 4. ddl-max-affect-rows: 1000 prunes, 1001 & missing table_statistics keep finding (fail-closed).
	ddlGroup := []provider.AnonymizedGroup{{
		GroupID:                     "g-ddl-alter",
		RepresentativeShape:         "kind=ddl; op=alter; obj=table",
		RepresentativeAnonymizedSQL: "ALTER TABLE schema_1.table_1 ADD COLUMN c INT;",
		StatementCount:              1,
		Statistics:                  map[string]any{"operation": "alter"},
		Objects:                     []provider.AnonymizedObjectReference{{Kind: "table", SchemaToken: "schema_1", Token: "table_1"}},
	}}
	stats1000 := []provider.NormalizedEvidenceRef{{
		EvidenceID: "e-stats-1000", FactKind: "table_statistics", Fact: map[string]any{"existence": "present", "schema": "schema_1", "table": "table_1", "estimated_rows": int64(1000)},
	}}
	stats1001 := []provider.NormalizedEvidenceRef{{
		EvidenceID: "e-stats-1001", FactKind: "table_statistics", Fact: map[string]any{"existence": "present", "schema": "schema_1", "table": "table_1", "estimated_rows": int64(1001)},
	}}

	outDDL1000 := &stageOutcome{findings: []mappedFinding{{cause: "policy_finding", sourceKey: "builtin.ddl-max-affect-rows", groupID: "g-ddl-alter", severity: domain.SeverityCritical}}}
	if pruned := pruneDeterministicBuiltinFalsePositivesWithExplain(outDDL1000, skills, ddlGroup, stats1000, "postgresql", nil); pruned != 1 || len(outDDL1000.findings) != 0 {
		t.Fatalf("expected DDL table_statistics=1000 pruned, got pruned=%d findings=%+v", pruned, outDDL1000.findings)
	}
	outDDL1001 := &stageOutcome{findings: []mappedFinding{{cause: "policy_finding", sourceKey: "builtin.ddl-max-affect-rows", groupID: "g-ddl-alter", severity: domain.SeverityCritical}}}
	if pruned := pruneDeterministicBuiltinFalsePositivesWithExplain(outDDL1001, skills, ddlGroup, stats1001, "postgresql", nil); pruned != 0 || len(outDDL1001.findings) != 1 {
		t.Fatalf("expected DDL table_statistics=1001 NOT pruned, got pruned=%d findings=%+v", pruned, outDDL1001.findings)
	}
	outDDLUnknown := &stageOutcome{findings: []mappedFinding{{cause: "policy_finding", sourceKey: "builtin.ddl-max-affect-rows", groupID: "g-ddl-alter", severity: domain.SeverityCritical}}}
	if pruned := pruneDeterministicBuiltinFalsePositivesWithExplain(outDDLUnknown, skills, ddlGroup, nil, "postgresql", nil); pruned != 0 || len(outDDLUnknown.findings) != 1 {
		t.Fatalf("expected missing table_statistics NOT pruned, got pruned=%d findings=%+v", pruned, outDDLUnknown.findings)
	}
}

func TestBackfillSafeExplainSkipsPrehydratedAndCoversTailGroups(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	runScenario := func(t *testing.T, failFirst bool) (*stageOutcome, *configurableExplainFactSource, []string) {
		t.Helper()
		runID := uuid.NewString()
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		const totalGroups = maxPrehydrateExplainGroups + 2
		groups := make([]provider.AnonymizedGroup, totalGroups)
		gids := make([]string, totalGroups)
		facts := newConfigurableExplainFactSource()
		sqlByGroup := map[string]string{}
		for i := 0; i < totalGroups; i++ {
			tName := fmt.Sprintf("big_tbl_%02d", i)
			tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", tName)
			gid := uuid.NewString()
			gids[i] = gid
			facts.tableRows[tName] = 50000
			facts.explainRowsByGroup[gid] = 120
			sqlByGroup[gid] = fmt.Sprintf("UPDATE shop.%s SET amount = 1 WHERE id = 1;", tName)
			groups[i] = provider.AnonymizedGroup{
				GroupID: gid, RepresentativeShape: "kind=dml op=update where=true",
				RepresentativeAnonymizedSQL: fmt.Sprintf("UPDATE %s SET col_1 = ? WHERE col_2 = ?;", tbTok),
				MetadataContextComplete:     true, StatementCount: 1, StatementOrdinal: int32(i + 1),
				StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: int32(i + 1), End: int32(i + 1)}},
				Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
			}
		}
		// Tail group 9 exceeds max_affect_rows threshold and must be caught by backfill.
		facts.explainRowsByGroup[gids[maxPrehydrateExplainGroups]] = 5000
		if failFirst {
			facts.explainErrByGroup[gids[0]] = errors.New("explain failed for group 0")
		}

		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
					"summary": "Review done.", "findings": []any{}, "tool_requests": []any{},
				})
				return raw, 200, nil
			}), nil
		}
		runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				facts.openCount.Add(1)
				return facts, func() {}, nil
			},
		})
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-san", Name: "san", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "san-4b", PrivacyContractHash: provider.PrivacyContractHashSAN, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "sk",
			Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileSAN, "context_window": float64(65536)},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		skills := []agent.SkillInjection{{
			ToolID: "t-max", Name: "builtin.max-affect-rows", Engine: "all",
			FindingKey: "builtin.max-affect-rows", Parameters: map[string]any{"max_affect_rows": 1000},
		}}
		inj := &injections{
			Skills:                     skills,
			mandatorySeveritiesByStage: map[string]map[string]string{snap.ID: {"builtin.max-affect-rows": "critical"}},
			knowledgeScopeComplete:     map[string]bool{snap.ID: true},
		}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		ctx := withRepresentativeSQLResolver(context.Background(), func(_, gid string) (string, bool, error) {
			s, ok := sqlByGroup[gid]
			return s, ok, nil
		})
		var captured *stageOutcome
		_, rerr := runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{"status": ValidityValid}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				captured = out
				return nil
			})
		if rerr != nil {
			t.Fatalf("reviewStageCore failed: %v", rerr)
		}
		return captured, facts, gids
	}

	t.Run("prehydrated groups are skipped by backfill while tail groups still block", func(t *testing.T) {
		out, facts, gids := runScenario(t, false)
		seen := facts.explainedSet()
		for i, gid := range gids {
			if seen[gid] != 1 {
				t.Fatalf("expected group[%d] (%s) explained exactly once (no duplicate backfill), got %d", i, gid, seen[gid])
			}
		}
		foundTail := false
		for _, f := range out.findings {
			if f.sourceKey == "builtin.max-affect-rows" && f.groupID == gids[maxPrehydrateExplainGroups] {
				foundTail = true
			}
		}
		if !foundTail || out.outcome != "complete" || out.summary["ai_skipped"] != true {
			t.Fatalf("expected pre-AI tail backfill blocking finding with ai_skipped=true, got outcome=%q findings=%+v summary=%+v",
				out.outcome, out.findings, out.summary)
		}
	})

	t.Run("single Phase-2 failure stays fail-closed without paralyzing tail backfill", func(t *testing.T) {
		out, facts, gids := runScenario(t, true)
		seen := facts.explainedSet()
		if seen[gids[0]] != 1 {
			t.Fatalf("expected failed Phase-2 group[0] NOT re-run by backfill, got %d calls", seen[gids[0]])
		}
		if seen[gids[maxPrehydrateExplainGroups]] != 1 {
			t.Fatalf("expected tail group[%d] still backfilled despite group[0] failure, got %d calls",
				maxPrehydrateExplainGroups, seen[gids[maxPrehydrateExplainGroups]])
		}
		foundTail := false
		for _, f := range out.findings {
			if f.sourceKey == "builtin.max-affect-rows" && f.groupID == gids[maxPrehydrateExplainGroups] {
				foundTail = true
			}
		}
		if !foundTail {
			t.Fatalf("expected tail group finding preserved, got %+v", out.findings)
		}
		if !out.evidenceIncomplete || !out.toolExecHardIncomplete || out.outcome != "partial" {
			t.Fatalf("expected fail-closed partial outcome when group[0] safe_explain failed, got outcome=%q inc=%v toolHard=%v reason=%q",
				out.outcome, out.evidenceIncomplete, out.toolExecHardIncomplete, out.incompleteReason)
		}
	})

	t.Run("default non-SAN live AI safe_explain failure is not re-run by post-AI backfill", func(t *testing.T) {
		runID := uuid.NewString()
		mapper := privacy.NewRunMapper()
		scTok, _ := mapper.Token(privacy.KindSchema, "shop")
		tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")
		gid := uuid.NewString()
		facts := newConfigurableExplainFactSource()
		facts.tableRows["orders"] = 50000
		facts.explainErrByGroup[gid] = errors.New("live explain failed")
		groups := []provider.AnonymizedGroup{{
			GroupID: gid, RepresentativeShape: "kind=dml op=update where=true",
			RepresentativeAnonymizedSQL: "UPDATE " + tbTok + " SET col_1 = ? WHERE col_2 = ?;",
			MetadataContextComplete:     true, StatementCount: 1, StatementOrdinal: 1,
			StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
			Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
		}}
		var turn atomic.Int64
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				seq := turn.Add(1)
				if seq == 1 {
					raw, _ := json.Marshal(map[string]any{
						"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "complete",
						"summary": "Collect metadata and explain", "findings": []any{},
						"tool_requests": []map[string]any{
							{"tool_call_id": uuid.NewString(), "tool_name": "schema_metadata", "arguments": map[string]any{"schema": scTok, "table": tbTok}},
							{"tool_call_id": uuid.NewString(), "tool_name": "table_statistics", "arguments": map[string]any{"schema": scTok, "table": tbTok}},
							{"tool_call_id": uuid.NewString(), "tool_name": "safe_explain", "arguments": map[string]any{"schema": scTok, "group_id": gid}},
						},
					})
					return raw, 200, nil
				}
				raw, _ := json.Marshal(map[string]any{
					"schema_version": 1, "review_run_id": req.ReviewRunID, "outcome": "partial",
					"summary": "Explain failed", "findings": []any{}, "tool_requests": []any{},
				})
				return raw, 200, nil
			}), nil
		}
		runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				facts.openCount.Add(1)
				return facts, func() {}, nil
			},
		})
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-def", Name: "def", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "gpt-4o-mini", PrivacyContractHash: provider.PrivacyContractHashDefault, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "sk",
			Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileDefault, "context_window": float64(65536)},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		skills := []agent.SkillInjection{{
			ToolID: "t-max", Name: "builtin.max-affect-rows", Engine: "all",
			FindingKey: "builtin.max-affect-rows", Parameters: map[string]any{"max_affect_rows": 1000},
		}}
		inj := &injections{
			Skills:                     skills,
			mandatorySeveritiesByStage: map[string]map[string]string{snap.ID: {"builtin.max-affect-rows": "critical"}},
			knowledgeScopeComplete:     map[string]bool{snap.ID: true},
		}
		binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
		ctx := withRepresentativeSQLResolver(context.Background(), func(_, _ string) (string, bool, error) {
			return "UPDATE shop.orders SET amount = 1 WHERE id = 1;", true, nil
		})
		var captured *stageOutcome
		outcome, rerr := runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
			BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
			func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
				return ValidityResult{Status: ValidityValid}, nil, map[string]any{"status": ValidityValid}, nil
			},
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				captured = out
				return nil
			})
		if rerr != nil {
			t.Fatalf("reviewStageCore failed: %v", rerr)
		}
		if seen := facts.explainedSet(); seen[gid] != 1 {
			t.Fatalf("expected failed live safe_explain NOT re-run by post-AI backfill, got %d calls", seen[gid])
		}
		if outcome != "partial" || captured == nil || !captured.toolExecHardIncomplete || len(captured.toolCalls) != 3 {
			t.Fatalf("expected fail-closed partial with 3 tool_calls (no duplicate backfill), got outcome=%q calls=%d out=%+v",
				outcome, func() int {
					if captured == nil {
						return 0
					}
					return len(captured.toolCalls)
				}(), captured)
		}
	})
}
