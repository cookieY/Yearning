package fingerprint

import (
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func analyzeWithProfile(t *testing.T, profile Profile, sql string) (Result, *privacy.RunMapper) {
	t.Helper()
	mapper := privacy.NewRunMapper()
	res, err := testEngine(t).Analyze(profile, []byte(sql), mapper)
	if err != nil {
		t.Fatalf("Analyze(%s/%s, %q) failed: %v", profile.Engine, profile.Mode, sql, err)
	}
	return res, mapper
}

func requirementOriginals(t *testing.T, mapper *privacy.RunMapper, facts StatementValidity) []string {
	t.Helper()
	out := make([]string, 0, len(facts.Requirements))
	for _, req := range facts.Requirements {
		_, orig, ok := mapper.Original(req.Object.Token)
		if !ok {
			t.Fatalf("unmapped requirement token %+v", req.Object)
		}
		out = append(out, string(req.Object.Kind)+":"+strings.ToLower(orig))
	}
	return out
}

func assertNoRequirementNamed(t *testing.T, reqs []string, forbidden ...string) {
	t.Helper()
	bad := map[string]bool{}
	for _, f := range forbidden {
		bad[strings.ToLower(f)] = true
	}
	for _, r := range reqs {
		_, name, _ := strings.Cut(r, ":")
		if bad[name] {
			t.Fatalf("unexpected false-positive requirement %q in %v", r, reqs)
		}
	}
}

func assertHasRequirement(t *testing.T, reqs []string, want string) {
	t.Helper()
	want = strings.ToLower(want)
	for _, r := range reqs {
		if r == want {
			return
		}
	}
	t.Fatalf("missing expected requirement %q in %v", want, reqs)
}

func TestPGFalsePositiveWordLiteralsNiladicAndTypedLiterals(t *testing.T) {
	t.Parallel()
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}

	cases := []struct {
		name      string
		sql       string
		wantReqs  []string
		forbidReq []string
	}{
		{
			name:      "update_bool_current_timestamp_and_typed_literals",
			sql:       `UPDATE app.orders SET record_enabled = false, active = true, updated_at = CURRENT_TIMESTAMP, created_at = TIMESTAMPTZ '2026-01-01 00:00:00+00', note_date = DATE '2026-01-01', meta = JSONB '{"a":1}', ref_id = UUID '550e8400-e29b-41d4-a716-446655440000' WHERE id = 1`,
			wantReqs:  []string{"table:orders", "column:record_enabled", "column:active", "column:updated_at", "column:created_at", "column:note_date", "column:meta", "column:ref_id", "column:id"},
			forbidReq: []string{"false", "true", "current_timestamp", "timestamptz", "date", "jsonb", "uuid"},
		},
		{
			name:      "timestamp_with_and_without_time_zone_and_at_time_zone",
			sql:       `UPDATE app.orders SET created_at = TIMESTAMP WITH TIME ZONE '2026-01-01 00:00:00+00', updated_at = TIMESTAMP(6) WITHOUT TIME ZONE '2026-01-01 00:00:00', sync_at = CURRENT_TIMESTAMP AT TIME ZONE 'UTC', flag = false::boolean WHERE id = 1`,
			wantReqs:  []string{"table:orders", "column:created_at", "column:updated_at", "column:sync_at", "column:flag", "column:id"},
			forbidReq: []string{"timestamp", "with", "without", "time", "zone", "current_timestamp", "at", "false", "boolean"},
		},
		{
			name:      "select_is_false_is_not_unknown_and_niladic_alias_safety",
			sql:       `SELECT col IS FALSE, col IS NOT UNKNOWN, CURRENT_TIMESTAMP FROM app.orders`,
			wantReqs:  []string{"table:orders", "column:col"},
			forbidReq: []string{"false", "unknown", "current_timestamp"},
		},
		{
			name:      "niladic_user_and_date_functions",
			sql:       `UPDATE app.orders SET updated_by = CURRENT_USER, note_date = CURRENT_DATE, local_ts = LOCALTIMESTAMP WHERE id = 1`,
			wantReqs:  []string{"table:orders", "column:updated_by", "column:note_date", "column:local_ts", "column:id"},
			forbidReq: []string{"current_user", "current_date", "localtimestamp"},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, mapper := analyzeWithProfile(t, pg, tc.sql)
			if res.Quality != QualityExact {
				t.Fatalf("Quality = %q, want exact (anon=%s)", res.Quality, res.AnonymizedSQL)
			}
			if !res.MetadataContextComplete {
				t.Fatalf("MetadataContextComplete = false (anon=%s)", res.AnonymizedSQL)
			}
			if !res.Validity.Complete {
				t.Fatalf("Validity.Complete = false (validity=%+v)", res.Validity)
			}
			reqs := requirementOriginals(t, mapper, res.Validity)
			assertNoRequirementNamed(t, reqs, tc.forbidReq...)
			for _, want := range tc.wantReqs {
				assertHasRequirement(t, reqs, want)
			}
		})
	}

	// Privacy guard: type words and constraint/session words used as real column names stay anonymized.
	sel, mapper := analyzeWithProfile(t, pg, `SELECT timestamptz, date, text, json, valid, local FROM secret_tbl`)
	if sel.Quality != QualityExact || !sel.MetadataContextComplete {
		t.Fatalf("column privacy check unexpected quality=%q complete=%v", sel.Quality, sel.MetadataContextComplete)
	}
	lowerAnon := strings.ToLower(sel.AnonymizedSQL)
	for _, banned := range []string{"timestamptz", "date", "text", "json", "valid", "local", "secret_tbl"} {
		if strings.Contains(lowerAnon, banned) {
			t.Fatalf("anonymized SQL leaked %q: %s", banned, sel.AnonymizedSQL)
		}
	}
	reqs := requirementOriginals(t, mapper, sel.Validity)
	for _, want := range []string{"column:timestamptz", "column:date", "column:text", "column:json", "column:valid", "column:local"} {
		assertHasRequirement(t, reqs, want)
	}
}

func TestPGGrammarGapsModeledCleanly(t *testing.T) {
	t.Parallel()
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}

	simpleExact := []struct {
		name      string
		sql       string
		wantReqs  []string
		forbidReq []string
	}{
		{
			name:      "alter_check_not_valid",
			sql:       `ALTER TABLE app.orders ADD CONSTRAINT chk_amt CHECK (amount >= 0) NOT VALID`,
			wantReqs:  []string{"table:orders", "constraint:chk_amt", "column:amount"},
			forbidReq: []string{"valid"},
		},
		{
			name:      "alter_check_not_valid_with_column_named_valid",
			sql:       `ALTER TABLE app.orders ADD CONSTRAINT chk_valid CHECK (valid > 0) NOT VALID`,
			wantReqs:  []string{"table:orders", "constraint:chk_valid", "column:valid"},
			forbidReq: nil,
		},
		{
			name:      "alter_validate_constraint",
			sql:       `ALTER TABLE app.orders VALIDATE CONSTRAINT chk_amt`,
			wantReqs:  []string{"table:orders"},
			forbidReq: nil,
		},
		{
			name: "set_local_lock_timeout",
			sql:  `SET LOCAL lock_timeout = '3s'`,
		},
		{
			name: "set_statement_timeout_to",
			sql:  `SET statement_timeout TO '10s'`,
		},
		{
			name: "set_time_zone",
			sql:  `SET TIME ZONE 'UTC'`,
		},
		{
			name: "set_local_app_name_leak_check",
			sql:  `SET LOCAL application_name = 'lock_timeout'`,
		},
		{
			name: "reset_lock_timeout",
			sql:  `RESET lock_timeout`,
		},
		{
			name: "begin",
			sql:  `BEGIN`,
		},
		{
			name: "begin_isolation_level",
			sql:  `BEGIN ISOLATION LEVEL READ COMMITTED`,
		},
		{
			name: "start_transaction",
			sql:  `START TRANSACTION READ WRITE`,
		},
		{
			name: "commit",
			sql:  `COMMIT`,
		},
		{
			name: "commit_and_no_chain",
			sql:  `COMMIT AND NO CHAIN`,
		},
		{
			name: "rollback",
			sql:  `ROLLBACK`,
		},
		{
			name: "savepoint",
			sql:  `SAVEPOINT sp1`,
		},
		{
			name: "rollback_to_savepoint",
			sql:  `ROLLBACK TO SAVEPOINT sp1`,
		},
		{
			name: "release_savepoint",
			sql:  `RELEASE SAVEPOINT sp1`,
		},
		{
			name:      "merge_using_values_explicit_target_alias",
			sql:       `MERGE INTO app.orders AS t USING (VALUES (1, 'paid'), (2, 'open')) AS s(id, status) ON t.id = s.id WHEN MATCHED THEN UPDATE SET status = s.status WHEN NOT MATCHED THEN INSERT (id, status) VALUES (s.id, s.status)`,
			wantReqs:  []string{"table:orders", "column:id", "column:status"},
			forbidReq: []string{"s"},
		},
		{
			name:      "merge_using_values_implicit_target_alias",
			sql:       `MERGE INTO app.orders t USING (VALUES (1, 'paid')) AS s(id, status) ON t.id = s.id WHEN MATCHED THEN UPDATE SET status = s.status`,
			wantReqs:  []string{"table:orders", "column:id", "column:status"},
			forbidReq: []string{"s"},
		},
		{
			name:      "json_table_comma_join",
			sql:       `SELECT o.id, jt.sku FROM app.orders o, JSON_TABLE(o.payload, '$.items[*]' COLUMNS (ord FOR ORDINALITY, sku TEXT PATH '$.sku', qty INT PATH '$.qty' DEFAULT 0 ON EMPTY ERROR ON ERROR, NESTED PATH '$.tags[*]' COLUMNS (tag TEXT PATH '$'))) AS jt WHERE jt.qty > 0`,
			wantReqs:  []string{"table:orders", "column:id", "column:payload"},
			forbidReq: []string{"json_table", "jt", "ord", "sku", "qty", "tag"},
		},
		{
			name:      "json_table_cross_join_lateral",
			sql:       `SELECT o.id, jt.sku FROM app.orders o CROSS JOIN LATERAL JSON_TABLE(o.payload, '$.items[*]' COLUMNS (sku TEXT PATH '$.sku')) AS jt`,
			wantReqs:  []string{"table:orders", "column:id", "column:payload"},
			forbidReq: []string{"json_table", "jt", "sku"},
		},
		{
			name:      "pg18_add_named_not_null_not_valid",
			sql:       `ALTER TABLE app.orders ADD CONSTRAINT nn_email NOT NULL email NOT VALID`,
			wantReqs:  []string{"table:orders", "constraint:nn_email", "column:email"},
			forbidReq: []string{"valid"},
		},
		{
			name:      "pg18_add_unnamed_not_null_not_valid",
			sql:       `ALTER TABLE app.orders ADD NOT NULL email NOT VALID`,
			wantReqs:  []string{"table:orders", "column:email"},
			forbidReq: []string{"valid"},
		},
	}

	for _, tc := range simpleExact {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, mapper := analyzeWithProfile(t, pg, tc.sql)
			if res.Quality != QualityExact {
				t.Fatalf("Quality = %q, want exact (anon=%s)", res.Quality, res.AnonymizedSQL)
			}
			if !res.MetadataContextComplete {
				t.Fatalf("MetadataContextComplete = false (anon=%s)", res.AnonymizedSQL)
			}
			if !res.Validity.Complete {
				t.Fatalf("Validity.Complete = false (validity=%+v)", res.Validity)
			}
			reqs := requirementOriginals(t, mapper, res.Validity)
			assertNoRequirementNamed(t, reqs, tc.forbidReq...)
			for _, want := range tc.wantReqs {
				assertHasRequirement(t, reqs, want)
			}
		})
	}
}

func TestMySQL8019InsertRowAliasModeledCleanly(t *testing.T) {
	t.Parallel()
	mysql := Profile{Engine: "mysql", Mode: "mysql"}

	cases := []struct {
		name      string
		sql       string
		wantReqs  []string
		forbidReq []string
	}{
		{
			name:      "values_row_alias",
			sql:       `INSERT INTO shop.orders (id, status) VALUES (1, 'paid') AS new_row ON DUPLICATE KEY UPDATE status = new_row.status`,
			wantReqs:  []string{"table:orders", "column:id", "column:status"},
			forbidReq: []string{"new_row"},
		},
		{
			name:      "values_row_alias_with_col_aliases",
			sql:       `INSERT INTO shop.orders (id, status) VALUES (1, 'paid') AS new_row(x, y) ON DUPLICATE KEY UPDATE status = new_row.y`,
			wantReqs:  []string{"table:orders", "column:id", "column:status"},
			forbidReq: []string{"new_row", "x", "y"},
		},
		{
			name:      "set_row_alias",
			sql:       `INSERT INTO shop.orders SET id = 1, status = 'paid' AS new_row ON DUPLICATE KEY UPDATE status = new_row.status`,
			wantReqs:  []string{"table:orders", "column:id", "column:status"},
			forbidReq: []string{"new_row"},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, mapper := analyzeWithProfile(t, mysql, tc.sql)
			if res.Quality != QualityExact {
				t.Fatalf("Quality = %q, want exact (anon=%s)", res.Quality, res.AnonymizedSQL)
			}
			if !res.MetadataContextComplete {
				t.Fatalf("MetadataContextComplete = false (anon=%s)", res.AnonymizedSQL)
			}
			if !res.Validity.Complete {
				t.Fatalf("Validity.Complete = false (validity=%+v)", res.Validity)
			}
			reqs := requirementOriginals(t, mapper, res.Validity)
			assertNoRequirementNamed(t, reqs, tc.forbidReq...)
			for _, want := range tc.wantReqs {
				assertHasRequirement(t, reqs, want)
			}
		})
	}
}
