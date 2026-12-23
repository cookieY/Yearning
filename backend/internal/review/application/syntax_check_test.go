package application

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/changeset"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
)

func TestCountAndValidateStatements_RejectsSyntaxErrorsWithLocation(t *testing.T) {
	svc := &Services{}
	pgProfile, err := fingerprint.ParseProfile("postgresql/postgresql")
	if err != nil {
		t.Fatalf("parse pg profile: %v", err)
	}
	mysqlProfile, err := fingerprint.ParseProfile("mysql/mysql")
	if err != nil {
		t.Fatalf("parse mysql profile: %v", err)
	}

	cases := []struct {
		name       string
		profile    fingerprint.Profile
		sql        string
		wantSubstr []string
	}{
		{
			name:       "pg create table missing column list",
			profile:    pgProfile,
			sql:        "create table x",
			wantSubstr: []string{"line 1, col 1", "statement #1", "postgresql/postgresql", "syntax error"},
		},
		{
			name:       "pg second statement syntax error preserves line and ordinal",
			profile:    pgProfile,
			sql:        "CREATE TABLE demo.ok (id INT PRIMARY KEY);\nCREATE TABLE demo.bad",
			wantSubstr: []string{"line 2, col 1", "statement #2", "postgresql/postgresql", "syntax error"},
		},
		{
			name:       "mysql create table missing column list",
			profile:    mysqlProfile,
			sql:        "create table x",
			wantSubstr: []string{"line 1, col 1", "statement #1", "mysql/mysql"},
		},
		{
			name:       "mysql create table empty column list",
			profile:    mysqlProfile,
			sql:        "CREATE TABLE x ()",
			wantSubstr: []string{"line 1, col 1", "statement #1", "mysql/mysql"},
		},
		{
			name:       "mysql update missing set clause",
			profile:    mysqlProfile,
			sql:        "UPDATE orders WHERE id = 1;",
			wantSubstr: []string{"line 1, col 1", "statement #1", "mysql/mysql"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.countAndValidateStatements([]byte(tc.sql), tc.profile)
			if err == nil {
				t.Fatalf("expected SQL_PARSE_FAILED for %q", tc.sql)
			}
			var de *domain.Error
			if !errors.As(err, &de) || de.Code != domain.CodeSQLParseFailed {
				t.Fatalf("expected 2003 SQL_PARSE_FAILED, got %v", err)
			}
			for _, sub := range tc.wantSubstr {
				if !strings.Contains(de.Detail, sub) {
					t.Fatalf("detail %q missing %q", de.Detail, sub)
				}
			}
		})
	}
}

func TestCountAndValidateStatements_AcceptsValidDialectsAndCatchesLateBulkSyntaxError(t *testing.T) {
	svc := &Services{}
	pgProfile, _ := fingerprint.ParseProfile("postgresql/postgresql")
	mysqlProfile, _ := fingerprint.ParseProfile("mysql/mysql")

	validPG := "CREATE TABLE demo.x (id INT PRIMARY KEY, name TEXT NOT NULL);\n" +
		"CREATE INDEX idx_x_name ON demo.x (name);\n" +
		"UPDATE demo.x SET name = 'ok' WHERE id = 1;"
	cnt, err := svc.countAndValidateStatements([]byte(validPG), pgProfile)
	if err != nil {
		t.Fatalf("valid PG batch rejected: %v", err)
	}
	if cnt != 3 {
		t.Fatalf("got count=%d want 3", cnt)
	}

	validMySQL := "CREATE TABLE `orders` (`id` BIGINT PRIMARY KEY AUTO_INCREMENT, `status` TINYINT NOT NULL) ENGINE=InnoDB;\n" +
		"CREATE TABLE `orders_copy` LIKE `orders`;\n" +
		"ALTER TABLE `orders` ADD COLUMN `note` VARCHAR(255) DEFAULT NULL;\n" +
		"UPDATE `orders` SET `status` = 1 WHERE `id` = 42;"
	cnt, err = svc.countAndValidateStatements([]byte(validMySQL), mysqlProfile)
	if err != nil {
		t.Fatalf("valid MySQL batch rejected: %v", err)
	}
	if cnt != 4 {
		t.Fatalf("got count=%d want 4", cnt)
	}

	// Bulk batch (> syntaxCheckDirectLimit): 220 homogeneous valid INSERTs followed by 1 malformed DDL.
	var bulk strings.Builder
	for i := 1; i <= 220; i++ {
		fmt.Fprintf(&bulk, "INSERT INTO demo.logs (id, msg) VALUES (%d, 'row-%d');\n", i, i)
	}
	bulk.WriteString("CREATE TABLE broken_late_stmt;")
	_, err = svc.countAndValidateStatements([]byte(bulk.String()), pgProfile)
	if err == nil {
		t.Fatal("expected malformed statement #221 after bulk prefix to fail")
	}
	var de *domain.Error
	if !errors.As(err, &de) || de.Code != domain.CodeSQLParseFailed {
		t.Fatalf("expected 2003 SQL_PARSE_FAILED, got %v", err)
	}
	if !strings.Contains(de.Detail, "statement #221") {
		t.Fatalf("expected statement #221 in detail, got %q", de.Detail)
	}
}

func TestQuickSyntaxShapeAndValidateStatementWithLexParity(t *testing.T) {
	mysqlProfile, _ := fingerprint.ParseProfile("mysql/mysql")
	pgProfile, _ := fingerprint.ParseProfile("postgresql/postgresql")

	for _, tc := range []struct {
		profile fingerprint.Profile
		sql     string
	}{
		{mysqlProfile, "INSERT INTO `orders` (`id`, `note`) VALUES (1, 'hello'), (2, 'world')"},
		{pgProfile, `UPDATE "app"."orders" SET amount = $1 WHERE id = 42 AND tag = $$abc$$`},
	} {
		raw := []byte(tc.sql)
		want, ok := quickSyntaxShape(raw, tc.profile.Flags())
		if !ok {
			t.Fatalf("quickSyntaxShape(%q) failed", tc.sql)
		}
		lex, err := fingerprint.Tokenize(raw, tc.profile.Flags())
		if err != nil {
			t.Fatalf("Tokenize(%q): %v", tc.sql, err)
		}
		got := fingerprint.QuickSyntaxShapeFromTokens(lex.Tokens)
		if got != want {
			t.Fatalf("quickSyntaxShapeFromTokens(%q) = %q, want %q", tc.sql, got, want)
		}
	}

	// Bulk ValidateStatementWithLex catches bad statement past syntaxCheckDirectLimit.
	v := newStatementSyntaxValidator([]byte("SELECT 1;\n"), pgProfile)
	for i := 1; i <= syntaxCheckDirectLimit; i++ {
		sql := []byte("INSERT INTO demo.logs (id, msg) VALUES (1, 'a')")
		lex, err := fingerprint.Tokenize(sql, pgProfile.Flags())
		if err != nil {
			t.Fatal(err)
		}
		if err := v.ValidateStatementWithLex(i, changeset.Statement{SQL: sql}, &lex); err != nil {
			t.Fatalf("stmt %d failed: %v", i, err)
		}
	}
	dup := []byte("INSERT INTO demo.logs (id, msg) VALUES (999, 'dup')")
	dupLex, _ := fingerprint.Tokenize(dup, pgProfile.Flags())
	if err := v.ValidateStatementWithLex(syntaxCheckDirectLimit+1, changeset.Statement{SQL: dup}, &dupLex); err != nil {
		t.Fatalf("duplicate bulk stmt failed: %v", err)
	}
	bad := []byte("CREATE TABLE broken_late")
	badLex, _ := fingerprint.Tokenize(bad, pgProfile.Flags())
	if err := v.ValidateStatementWithLex(syntaxCheckDirectLimit+2, changeset.Statement{SQL: bad}, &badLex); err == nil {
		t.Fatal("expected late malformed statement with lex to fail")
	}
}

func TestCountAndValidateStatements_MySQL8019RowAliasAndPG18NotNull(t *testing.T) {
	svc := &Services{}
	mysqlProfile, _ := fingerprint.ParseProfile("mysql/mysql")
	pgProfile, _ := fingerprint.ParseProfile("postgresql/postgresql")

	validMySQL := []string{
		`INSERT INTO t (a, b) VALUES (1, 2) AS new_row ON DUPLICATE KEY UPDATE b = new_row.b`,
		`INSERT INTO t (a, b) VALUES (1, 2) AS new_row(x, y) ON DUPLICATE KEY UPDATE b = new_row.y`,
		`INSERT INTO t (a, b) VALUES (1, 2), (3, 4) AS new_row ON DUPLICATE KEY UPDATE a = new_row.a, b = new_row.b`,
		`INSERT INTO t SET a = 1, b = 2 AS new_row ON DUPLICATE KEY UPDATE b = new_row.b`,
	}
	for _, sql := range validMySQL {
		if _, err := svc.countAndValidateStatements([]byte(sql), mysqlProfile); err != nil {
			t.Fatalf("valid MySQL 8.0.19+ row-alias rejected for %q: %v", sql, err)
		}
	}

	invalidMySQL := []string{
		`INSERT INTO t (a, b) VALUES (1, 2) AS ON DUPLICATE KEY UPDATE b = 1`,
		`INSERT INTO t (a, b) VALUES (1, 2) AS new_row() ON DUPLICATE KEY UPDATE b = 1`,
		`INSERT INTO t (a, b) VALUES (1, 2) AS new_row(x, y) extra_clause ON DUPLICATE KEY UPDATE b = new_row.y`,
		`INSERT INTO t (a, b) VALUES (1, 2) AS new_row ON DUPLICATE KEY UPDATE`,
		`INSERT INTO t (a, b) VALUES (1, 2) ON DUPLICATE KEY UPDATE b = 1 AS bogus`,
		`INSERT INTO t SET a = 1 AS new_row(x) ON DUPLICATE KEY UPDATE a = 2`,
	}
	for _, sql := range invalidMySQL {
		_, err := svc.countAndValidateStatements([]byte(sql), mysqlProfile)
		var de *domain.Error
		if !errors.As(err, &de) || de.Code != domain.CodeSQLParseFailed {
			t.Fatalf("expected 2003 SQL_PARSE_FAILED for invalid MySQL %q, got %v", sql, err)
		}
	}

	validPG := []string{
		`ALTER TABLE app.orders ADD CONSTRAINT nn_email NOT NULL email NOT VALID`,
		`ALTER TABLE app.orders ADD CONSTRAINT nn_email NOT NULL email`,
		`ALTER TABLE app.orders ADD NOT NULL email NOT VALID`,
		`ALTER TABLE "app"."orders" ADD CONSTRAINT "nn_email" NOT NULL "email" NO INHERIT NOT VALID`,
		`ALTER TABLE app.orders ADD CONSTRAINT nn_email NOT NULL email NOT VALID, ADD COLUMN note TEXT`,
		`ALTER TABLE app.orders ADD CONSTRAINT chk_amt CHECK (amount >= 0) NOT VALID`,
	}
	for _, sql := range validPG {
		if _, err := svc.countAndValidateStatements([]byte(sql), pgProfile); err != nil {
			t.Fatalf("valid PG 18 statement rejected for %q: %v", sql, err)
		}
	}
	// Verify DDL AST fact extraction also handles PG 18 ADD CONSTRAINT ... NOT NULL.
	if _, ok := extractDDLStmtFactsAST([]byte(`ALTER TABLE app.orders ADD CONSTRAINT nn_email NOT NULL email NOT VALID`), "alter"); !ok {
		t.Fatal("expected extractDDLStmtFactsAST to succeed for PG 18 ADD CONSTRAINT ... NOT NULL")
	}

	invalidPG := []string{
		`ALTER TABLE app.orders ALTER COLUMN email SET NOT NULL NOT VALID`,
		`ALTER TABLE app.orders ADD CONSTRAINT nn_email NOT NULL`,
		`ALTER TABLE app.orders ADD CONSTRAINT nn_email NOT NULL email NOT VALID trailing`,
		`UPDATE app.orders SET status = 'done' RETURNING WITH (OLD AS o, NEW AS n) o.status, n.status`,
	}
	for _, sql := range invalidPG {
		_, err := svc.countAndValidateStatements([]byte(sql), pgProfile)
		var de *domain.Error
		if !errors.As(err, &de) || de.Code != domain.CodeSQLParseFailed {
			t.Fatalf("expected 2003 SQL_PARSE_FAILED for invalid PG %q, got %v", sql, err)
		}
		if !strings.Contains(de.Detail, "SQL parse failed") || !strings.Contains(de.Detail, "unsupported syntax") {
			t.Fatalf("expected unsupported-syntax reminder in detail for %q, got %q", sql, de.Detail)
		}
	}
}

func TestValidateStatementsAndKinds_PrecheckMixedDDLDML(t *testing.T) {
	svc := &Services{}
	pgProfile, _ := fingerprint.ParseProfile("postgresql/postgresql")

	t.Run("mixed_ddl_dml_detected_with_ordinals", func(t *testing.T) {
		cnt, firstDDL, firstDML, err := svc.validateStatementsAndKinds(
			[]byte("CREATE TABLE public.t (id INT PRIMARY KEY);\nINSERT INTO public.t VALUES (1);"),
			pgProfile,
		)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if cnt != 2 || firstDDL != 1 || firstDML != 2 {
			t.Fatalf("got cnt=%d firstDDL=%d firstDML=%d, want 2/1/2", cnt, firstDDL, firstDML)
		}
		var de *domain.Error
		if merr := mixedStatementKindsPrecheckError(firstDDL, firstDML); !errors.As(merr, &de) ||
			de.Code != 1001 || !strings.Contains(de.Detail, "mixed_statement_kinds") ||
			!strings.Contains(de.Detail, "#1") || !strings.Contains(de.Detail, "#2") ||
			de.BizMeta()["detail"] != de.Detail {
			t.Fatalf("unexpected mixed error: %+v", merr)
		}
	})

	t.Run("pg_create_table_with_comments_stays_pure_ddl", func(t *testing.T) {
		sqlText := "CREATE TABLE public.comment_demo (id INTEGER NOT NULL, CONSTRAINT comment_demo_pkey PRIMARY KEY (id));\n" +
			"COMMENT ON TABLE public.comment_demo IS 'Demo table';\n" +
			"COMMENT ON COLUMN public.comment_demo.id IS 'PK';"
		cnt, firstDDL, firstDML, err := svc.validateStatementsAndKinds([]byte(sqlText), pgProfile)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if cnt != 3 || firstDDL != 1 || firstDML != 0 {
			t.Fatalf("got cnt=%d firstDDL=%d firstDML=%d, want 3/1/0", cnt, firstDDL, firstDML)
		}
	})

	t.Run("syntax_error_not_masked_by_mixed_kinds", func(t *testing.T) {
		_, _, _, err := svc.validateStatementsAndKinds(
			[]byte("CREATE TABLE public.t (id INT PRIMARY KEY);\nINSERT INTO public.t VALUES (1);\nSELEC BROKEN ???;"),
			pgProfile,
		)
		var de *domain.Error
		if !errors.As(err, &de) || de.Code != domain.CodeSQLParseFailed {
			t.Fatalf("expected 2003 SQL_PARSE_FAILED, got %v", err)
		}
	})
}
