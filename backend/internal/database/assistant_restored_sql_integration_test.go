//go:build integration

package database_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/assistant/privacy"
	"github.com/cookieY/YearningX/backend/internal/database"
	querydomain "github.com/cookieY/YearningX/backend/internal/query/domain"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
)

// TestAdapterSuite_AssistantRestoredSQLCursor runs end-to-end verification across
// default-track AI Assistant SQL restoration (privacy.ValidateAndRestoreSQL),
// Query Workspace safety checks (querydomain.CheckSingleSelect), and real MySQL 8.0 /
// PostgreSQL 17 read-only cursor execution (Issue #1282 and related operator/bracket fixes).
func TestAdapterSuite_AssistantRestoredSQLCursor(t *testing.T) {
	runBothEngines(t, func(t *testing.T, env *suiteEnv) {
		ctx := context.Background()
		execCursorPage := func(sqlText string) *database.QueryPage {
			t.Helper()
			cur, err := env.adapter.OpenSelectCursor(ctx, env.query, database.OpenCursorOptions{
				StatementSQL: sqlText,
				SchemaName:   env.schema,
				PageSize:     20,
			})
			if err != nil {
				t.Fatalf("OpenSelectCursor(%q): %v", sqlText, err)
			}
			defer func() { _ = env.adapter.CloseCursor(ctx, env.query, cur) }()
			page, err := env.adapter.FetchCursorPage(ctx, env.query, cur, 0)
			if err != nil {
				t.Fatalf("FetchCursorPage(%q): %v", sqlText, err)
			}
			return page
		}

		assertRowsText := func(label string, page *database.QueryPage, want [][]string) {
			t.Helper()
			if len(page.Rows) != len(want) {
				t.Fatalf("%s: got %d rows (%+v), want %d (%v)", label, len(page.Rows), page.Rows, len(want), want)
			}
			for rIdx, wantRow := range want {
				if len(page.Rows[rIdx]) != len(wantRow) {
					t.Fatalf("%s: row[%d] got %d cols (%+v), want %d (%v)", label, rIdx, len(page.Rows[rIdx]), page.Rows[rIdx], len(wantRow), wantRow)
				}
				for cIdx, wantVal := range wantRow {
					gotVal := page.Rows[rIdx][cIdx].Text
					if gotVal != wantVal {
						t.Fatalf("%s: row[%d][%d] got %q (%+v), want %q", label, rIdx, cIdx, gotVal, page.Rows[rIdx][cIdx], wantVal)
					}
				}
			}
		}

		if env.target.mode == "mysql" {
			verifyAssistantRestoredMySQL(t, ctx, env, execCursorPage, assertRowsText)
			return
		}
		verifyAssistantRestoredPostgres(t, ctx, env, execCursorPage, assertRowsText)
	})
}

func verifyAssistantRestoredMySQL(
	t *testing.T,
	ctx context.Context,
	env *suiteEnv,
	execCursorPage func(string) *database.QueryPage,
	assertRowsText func(string, *database.QueryPage, [][]string),
) {
	t.Helper()
	ddls := []string{
		fmt.Sprintf("CREATE TABLE `%s`.`customers` (`id` INT PRIMARY KEY, `country` VARCHAR(16) NOT NULL)", env.schema),
		fmt.Sprintf("CREATE TABLE `%s`.`orders` (`id` INT PRIMARY KEY, `customer_id` INT NOT NULL, `total_cents` INT NOT NULL)", env.schema),
		fmt.Sprintf("INSERT INTO `%s`.`customers` (`id`, `country`) VALUES (1, 'CN'), (2, 'NG'), (3, 'PT'), (4, 'US')", env.schema),
		fmt.Sprintf("INSERT INTO `%s`.`orders` (`id`, `customer_id`, `total_cents`) VALUES (1, 1, 5000), (2, 1, 2480), (3, 2, 1990), (4, 3, 2490), (5, 4, 4990)", env.schema),
	}
	for _, stmt := range ddls {
		if _, err := env.admin.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed mysql (%q): %v", stmt, err)
		}
	}

	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()
	mustRegister := func(err error, label string) {
		t.Helper()
		if err != nil {
			t.Fatalf("register %s: %v", label, err)
		}
	}
	_, err := sess.RegisterSchema(env.schema)
	mustRegister(err, "schema")
	_, err = sess.RegisterTable(env.schema, "customers")
	mustRegister(err, "customers")
	_, err = sess.RegisterTable(env.schema, "orders")
	mustRegister(err, "orders")
	_, err = sess.RegisterColumn(env.schema, "customers", "country")
	mustRegister(err, "country")
	_, err = sess.RegisterColumn(env.schema, "orders", "customer_id")
	mustRegister(err, "customer_id")
	_, err = sess.RegisterColumn(env.schema, "orders", "total_cents")
	mustRegister(err, "total_cents")
	_, err = sess.RegisterColumn(env.schema, "customers", "id")
	mustRegister(err, "id")
	_, err = sess.RegisterValue(privacy.ValString, "X")
	mustRegister(err, "val X")
	_, err = sess.RegisterValue(privacy.ValString, "US")
	mustRegister(err, "val US")

	mysqlProfile := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}
	cases := []struct {
		name     string
		anonSQL  string
		wantSub  string
		wantRows [][]string
	}{
		{
			name:    "issue_1282_count_star",
			anonSQL: "SELECT column_1, COUNT(*) AS customer_count FROM schema_1.table_1 GROUP BY column_1 ORDER BY column_1",
			wantSub: "COUNT(*) AS `customer_count`",
			wantRows: [][]string{
				{"CN", "1"},
				{"NG", "1"},
				{"PT", "1"},
				{"US", "1"},
			},
		},
		{
			name:    "issue_1282_spaced_count_input",
			anonSQL: "SELECT column_1 , COUNT ( * ) AS customer_count FROM schema_1 . table_1 GROUP BY column_1 ORDER BY column_1",
			wantSub: "COUNT(*) AS `customer_count`",
			wantRows: [][]string{
				{"CN", "1"},
				{"NG", "1"},
				{"PT", "1"},
				{"US", "1"},
			},
		},
		{
			name:    "issue_1282_sum_column",
			anonSQL: "SELECT column_2, SUM(column_3) AS sum_total FROM schema_1.table_2 GROUP BY column_2 ORDER BY column_2",
			wantSub: "SUM(`total_cents`) AS `sum_total`",
			wantRows: [][]string{
				{"1", "7480"},
				{"2", "1990"},
				{"3", "2490"},
				{"4", "4990"},
			},
		},
		{
			name:     "mysql_insert_coalesce_cast_functions",
			anonSQL:  "SELECT INSERT(column_1, 1, 1, :val_str_1) AS patched, COALESCE(SUM(column_3), 0) AS total, CAST(SUM(column_3) AS DECIMAL(10, 2)) AS dec_total FROM schema_1.table_1 JOIN schema_1.table_2 ON table_1.column_4 = table_2.column_2 WHERE column_1 = :val_str_2 GROUP BY column_1",
			wantSub:  "INSERT(`country`, 1, 1, 'X')",
			wantRows: [][]string{{"XS", "4990", "4990.00"}},
		},
	}

	for _, tc := range cases {
		res, rerr := privacy.ValidateAndRestoreSQL(sess, tc.anonSQL, mysqlProfile)
		if rerr != nil {
			t.Fatalf("%s: ValidateAndRestoreSQL: %v", tc.name, rerr)
		}
		if !strings.Contains(res.RestoredSQL, tc.wantSub) {
			t.Fatalf("%s: restored SQL %q missing %q", tc.name, res.RestoredSQL, tc.wantSub)
		}
		if serr := querydomain.CheckSingleSelect(res.RestoredSQL, false); serr != nil {
			t.Fatalf("%s: CheckSingleSelect(%q): %v", tc.name, res.RestoredSQL, serr)
		}
		assertRowsText(tc.name, execCursorPage(res.RestoredSQL), tc.wantRows)
	}

	// Prove the same live MySQL 8.0 session (IGNORE_SPACE off) rejects pre-fix spaced function calls.
	prefixCountSQL := fmt.Sprintf("SELECT `country`, COUNT (*) AS `customer_count` FROM `%s`.`customers` GROUP BY `country`", env.schema)
	_, err = env.adapter.OpenSelectCursor(ctx, env.query, database.OpenCursorOptions{
		StatementSQL: prefixCountSQL,
		SchemaName:   env.schema,
		PageSize:     20,
	})
	var seCount *database.SanitizedError
	if !errors.As(err, &seCount) || seCount.FailureName != "cursor_rejected_parse_error" || database.SanitizedErrorCode(err) != "1064" {
		t.Fatalf("expected pre-fix COUNT (*) to fail with cursor_rejected_parse_error (MySQL 1064), got %v (code=%q)", err, database.SanitizedErrorCode(err))
	}

	prefixSumSQL := fmt.Sprintf("SELECT `customer_id`, SUM (`total_cents`) AS `sum_total` FROM `%s`.`orders` GROUP BY `customer_id`", env.schema)
	_, err = env.adapter.OpenSelectCursor(ctx, env.query, database.OpenCursorOptions{
		StatementSQL: prefixSumSQL,
		SchemaName:   env.schema,
		PageSize:     20,
	})
	var seSum *database.SanitizedError
	if !errors.As(err, &seSum) || seSum.FailureName != "cursor_rejected_driver_error" || database.SanitizedErrorCode(err) != "1630" {
		t.Fatalf("expected pre-fix SUM (...) to fail with cursor_rejected_driver_error (MySQL 1630), got %v (code=%q)", err, database.SanitizedErrorCode(err))
	}
}

func verifyAssistantRestoredPostgres(
	t *testing.T,
	ctx context.Context,
	env *suiteEnv,
	execCursorPage func(string) *database.QueryPage,
	assertRowsText func(string, *database.QueryPage, [][]string),
) {
	t.Helper()
	ddls := []string{
		fmt.Sprintf(`CREATE TABLE "%s"."docs" ("id" INT PRIMARY KEY, "country" VARCHAR(16) NOT NULL, "tags" TEXT[] NOT NULL, "meta" JSONB NOT NULL)`, env.schema),
		fmt.Sprintf(`INSERT INTO "%s"."docs" ("id", "country", "tags", "meta") VALUES (1, 'US', ARRAY['vip', 'beta'], '{"us":1,"cn":2}'::jsonb), (2, 'CN', ARRAY['std'], '{"cn":1}'::jsonb)`, env.schema),
	}
	for _, stmt := range ddls {
		if _, err := env.admin.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed postgres (%q): %v", stmt, err)
		}
	}

	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()
	mustRegister := func(err error, label string) {
		t.Helper()
		if err != nil {
			t.Fatalf("register %s: %v", label, err)
		}
	}
	_, err := sess.RegisterSchema(env.schema)
	mustRegister(err, "schema")
	_, err = sess.RegisterTable(env.schema, "docs")
	mustRegister(err, "docs")
	_, err = sess.RegisterColumn(env.schema, "docs", "country")
	mustRegister(err, "country")
	_, err = sess.RegisterColumn(env.schema, "docs", "tags")
	mustRegister(err, "tags")
	_, err = sess.RegisterColumn(env.schema, "docs", "meta")
	mustRegister(err, "meta")
	_, err = sess.RegisterValue(privacy.ValString, "US")
	mustRegister(err, "val US")
	_, err = sess.RegisterValue(privacy.ValString, "CN")
	mustRegister(err, "val CN")
	_, err = sess.RegisterValue(privacy.ValString, "us")
	mustRegister(err, "val us")
	_, err = sess.RegisterValue(privacy.ValString, "cn")
	mustRegister(err, "val cn")

	pgProfile := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}
	cases := []struct {
		name     string
		anonSQL  string
		wantSub  string
		wantRows [][]string
	}{
		{
			name:     "pg_count_filter",
			anonSQL:  "SELECT COUNT(*) AS total_cnt, COUNT(*) FILTER (WHERE column_1 = :val_str_1) AS us_cnt FROM schema_1.table_1",
			wantSub:  "COUNT(*) FILTER (WHERE",
			wantRows: [][]string{{"2", "1"}},
		},
		{
			name:     "pg_regex_ops_and_array_subscript",
			anonSQL:  "SELECT column_2[1] AS first_tag, column_1::VARCHAR(64) AS code FROM schema_1.table_1 WHERE column_1 ~* :val_str_3 AND column_1 !~ :val_str_2 AND column_1 !~* :val_str_4",
			wantSub:  `"tags"[1]`,
			wantRows: [][]string{{"vip", "US"}},
		},
		{
			name:     "pg_jsonb_ops_and_array_brackets",
			anonSQL:  "SELECT column_1 FROM schema_1.table_1 WHERE column_3 ?| ARRAY[:val_str_3, :val_str_4] AND column_3 ?& ARRAY[:val_str_3] AND column_2::TEXT[] IS NOT NULL ORDER BY column_1",
			wantSub:  `?| ARRAY['us', 'cn']`,
			wantRows: [][]string{{"US"}},
		},
	}

	for _, tc := range cases {
		res, rerr := privacy.ValidateAndRestoreSQL(sess, tc.anonSQL, pgProfile)
		if rerr != nil {
			t.Fatalf("%s: ValidateAndRestoreSQL: %v", tc.name, rerr)
		}
		if !strings.Contains(res.RestoredSQL, tc.wantSub) {
			t.Fatalf("%s: restored SQL %q missing %q", tc.name, res.RestoredSQL, tc.wantSub)
		}
		if serr := querydomain.CheckSingleSelect(res.RestoredSQL, true); serr != nil {
			t.Fatalf("%s: CheckSingleSelect(%q): %v", tc.name, res.RestoredSQL, serr)
		}
		assertRowsText(tc.name, execCursorPage(res.RestoredSQL), tc.wantRows)
	}

	// Prove the same live PostgreSQL session rejects pre-fix spaced regex operators.
	prefixRegexSQL := fmt.Sprintf(`SELECT "country" FROM "%s"."docs" WHERE "country" ~ * 'us'`, env.schema)
	_, err = env.adapter.OpenSelectCursor(ctx, env.query, database.OpenCursorOptions{
		StatementSQL: prefixRegexSQL,
		SchemaName:   env.schema,
		PageSize:     20,
	})
	var seRegex *database.SanitizedError
	if !errors.As(err, &seRegex) || seRegex.FailureName != "cursor_rejected_parse_error" || database.SanitizedErrorCode(err) != "42601" {
		t.Fatalf("expected pre-fix ~ * operator to fail with cursor_rejected_parse_error (PG 42601), got %v (code=%q)", err, database.SanitizedErrorCode(err))
	}
}
