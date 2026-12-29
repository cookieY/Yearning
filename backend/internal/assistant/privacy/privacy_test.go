package privacy_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/assistant/domain"
	"github.com/cookieY/YearningX/backend/internal/assistant/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
)

func TestTurnPrivacySession_AnonymizeAndRestoreSQL_MySQLAndPostgres(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	schemaTok, err := sess.RegisterSchema("logistics")
	if err != nil {
		t.Fatalf("RegisterSchema: %v", err)
	}
	tableTok, err := sess.RegisterTable("logistics", "warehouse_inventory")
	if err != nil {
		t.Fatalf("RegisterTable: %v", err)
	}
	colCodeTok, err := sess.RegisterColumn("logistics", "warehouse_inventory", "warehouse_code")
	if err != nil {
		t.Fatalf("RegisterColumn code: %v", err)
	}
	colNameTok, err := sess.RegisterColumn("logistics", "warehouse_inventory", "warehouse_name")
	if err != nil {
		t.Fatalf("RegisterColumn name: %v", err)
	}
	colCapTok, err := sess.RegisterColumn("logistics", "warehouse_inventory", "capacity_tons")
	if err != nil {
		t.Fatalf("RegisterColumn cap: %v", err)
	}

	rawSQL := `INSERT INTO logistics.warehouse_inventory (warehouse_code, warehouse_name, capacity_tons) -- secret comment
VALUES ('WH-HZ-01', 'Hangzhou Hub 01', 12000)`
	mysqlProfile := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}

	anonSQL, err := sess.AnonymizeSQL(rawSQL, mysqlProfile)
	if err != nil {
		t.Fatalf("AnonymizeSQL: %v", err)
	}

	// Verify that real table names, column names, comments, and business literals never appear in the anonymized SQL.
	for _, secret := range []string{"logistics", "warehouse_inventory", "warehouse_code", "warehouse_name", "capacity_tons", "WH-HZ-01", "Hangzhou Hub 01", "12000", "secret comment"} {
		if strings.Contains(anonSQL, secret) {
			t.Fatalf("anonymized SQL leaked %q: %s", secret, anonSQL)
		}
	}
	// Verify that two string literals of the same type receive distinguishable placeholders :val_str_1 and :val_str_2.
	if !strings.Contains(anonSQL, ":val_str_1") || !strings.Contains(anonSQL, ":val_str_2") || !strings.Contains(anonSQL, ":val_int_1") {
		t.Fatalf("expected distinguishable placeholders in anonymized SQL, got: %s", anonSQL)
	}
	if !strings.Contains(anonSQL, schemaTok) || !strings.Contains(anonSQL, tableTok) ||
		!strings.Contains(anonSQL, colCodeTok) || !strings.Contains(anonSQL, colNameTok) || !strings.Contains(anonSQL, colCapTok) {
		t.Fatalf("expected mapped object tokens in anonymized SQL, got: %s", anonSQL)
	}

	// Verify MySQL structured restoration.
	res, err := privacy.ValidateAndRestoreSQL(sess, anonSQL, mysqlProfile)
	if err != nil {
		t.Fatalf("ValidateAndRestoreSQL mysql: %v", err)
	}
	if res.StatementKind != domain.StmtInsert || res.RiskCategory != domain.RiskDML {
		t.Fatalf("unexpected statement classification: kind=%s risk=%s", res.StatementKind, res.RiskCategory)
	}
	wantMySQL := "INSERT INTO `logistics`.`warehouse_inventory` (`warehouse_code`, `warehouse_name`, `capacity_tons`) VALUES ('WH-HZ-01', 'Hangzhou Hub 01', 12000)"
	if res.RestoredSQL != wantMySQL {
		t.Fatalf("RestoredSQL mysql mismatch:\ngot:  %s\nwant: %s", res.RestoredSQL, wantMySQL)
	}

	// Verify PostgreSQL structured restoration (double-quoted identifiers).
	pgProfile := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}
	pgRes, err := privacy.ValidateAndRestoreSQL(sess, anonSQL, pgProfile)
	if err != nil {
		t.Fatalf("ValidateAndRestoreSQL pg: %v", err)
	}
	wantPG := `INSERT INTO "logistics"."warehouse_inventory" ("warehouse_code", "warehouse_name", "capacity_tons") VALUES ('WH-HZ-01', 'Hangzhou Hub 01', 12000)`
	if pgRes.RestoredSQL != wantPG {
		t.Fatalf("RestoredSQL pg mismatch:\ngot:  %s\nwant: %s", pgRes.RestoredSQL, wantPG)
	}
}

func TestTurnPrivacySession_AnonymizeNaturalLanguageAndZeroLeak(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	_, _ = sess.RegisterSchema("crm_prod")
	_, _ = sess.RegisterTable("crm_prod", "customer_orders")
	_, _ = sess.RegisterColumn("crm_prod", "customer_orders", "buyer_mobile")

	prompt := `Please insert a row into crm_prod.customer_orders with buyer_mobile='13800138000' and note "EastRegionVIPAccount"`
	anonPrompt, err := sess.AnonymizeNaturalLanguage(prompt)
	if err != nil {
		t.Fatalf("AnonymizeNaturalLanguage: %v", err)
	}
	for _, secret := range []string{"crm_prod", "customer_orders", "buyer_mobile", "13800138000", "EastRegionVIPAccount"} {
		if strings.Contains(anonPrompt, secret) {
			t.Fatalf("anonymized prompt leaked %q: %s", secret, anonPrompt)
		}
	}

	// Credential leakage must fail closed with 6003.
	_, err = sess.AnonymizeNaturalLanguage("Please connect to postgres://admin:SuperSecret123@10.0.0.1:5432/prod and query tables")
	var de *domain.Error
	if !errors.As(err, &de) || de.Code != domain.CodeAssistantAnonymizationFailed {
		t.Fatalf("expected 6003 ASSISTANT_ANONYMIZATION_FAILED on credential leak, got: %v", err)
	}
}

func TestValidateAndRestoreSQL_RejectsForbiddenAndUnboundConstructs(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	_, _ = sess.RegisterSchema("public")
	_, _ = sess.RegisterTable("public", "orders")
	_, _ = sess.RegisterColumn("public", "orders", "order_id")
	_, _ = sess.RegisterValue(privacy.ValInt, "42")

	pgProfile := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}

	cases := []struct {
		name string
		sql  string
	}{
		{
			name: "multi_statement_stacking",
			sql:  "SELECT column_1 FROM table_1 WHERE column_1 = :val_int_1; DROP TABLE table_1",
		},
		{
			name: "forbidden_truncate",
			sql:  "TRUNCATE TABLE table_1",
		},
		{
			name: "forbidden_drop_database",
			sql:  "DROP DATABASE schema_1",
		},
		{
			name: "forbidden_grant",
			sql:  "GRANT ALL ON table_1 TO column_1",
		},
		{
			name: "unknown_table_token",
			sql:  "SELECT column_1 FROM table_99 WHERE column_1 = :val_int_1",
		},
		{
			name: "unbound_value_placeholder",
			sql:  "SELECT column_1 FROM table_1 WHERE column_1 = :val_str_99",
		},
		{
			name: "unbound_question_mark",
			sql:  "SELECT column_1 FROM table_1 WHERE column_1 = ?",
		},
		{
			name: "unmapped_raw_identifier",
			sql:  "SELECT secret_col FROM table_1 WHERE column_1 = :val_int_1",
		},
		{
			name: "unparameterized_string_literal",
			sql:  "SELECT column_1 FROM table_1 WHERE column_1 = 'raw_literal'",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := privacy.ValidateAndRestoreSQL(sess, tc.sql, pgProfile)
			var de *domain.Error
			if !errors.As(err, &de) || de.Code != domain.CodeAssistantSQLRestorationInvalid {
				t.Fatalf("case %s: expected 6004 ASSISTANT_SQL_RESTORATION_INVALID, got %v", tc.name, err)
			}
		})
	}
}

func TestValidateAndRestoreSQL_EscapesInjectionPayloadSafely(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	_, _ = sess.RegisterTable("app", "users")
	_, _ = sess.RegisterColumn("app", "users", "nickname")
	ph, err := sess.RegisterValue(privacy.ValString, `admin'; DROP TABLE users; -- \`)
	if err != nil {
		t.Fatalf("RegisterValue: %v", err)
	}

	mysqlProfile := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}
	res, err := privacy.ValidateAndRestoreSQL(sess, "SELECT column_1 FROM table_1 WHERE column_1 = "+ph, mysqlProfile)
	if err != nil {
		t.Fatalf("ValidateAndRestoreSQL: %v", err)
	}
	// Both single quotes and backslashes are safely escaped, and re-lexing still yields a single SELECT.
	if !strings.Contains(res.RestoredSQL, `'admin''; DROP TABLE users; -- \\'`) {
		t.Fatalf("expected MySQL backslash and single-quote escaping, got: %s", res.RestoredSQL)
	}
}

func TestTurnPrivacySession_ZeroAndRelease(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	_, _ = sess.RegisterTable("public", "accounts")
	_, _ = sess.RegisterValue(privacy.ValString, "sensitive")
	sess.ZeroAndRelease()

	if !sess.IsReleased() {
		t.Fatalf("expected session to be marked released")
	}
	if _, _, ok := sess.LookupIdentifier("table_1"); ok {
		t.Fatalf("expected identifier lookup to fail after ZeroAndRelease")
	}
	if _, ok := sess.LookupValue(":val_str_1"); ok {
		t.Fatalf("expected value lookup to fail after ZeroAndRelease")
	}
}

func TestTurnPrivacySession_QuotedAndUnquotedConsistencyAcrossTurns(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	_, _ = sess.RegisterTable("core_db", "warehouses")
	_, _ = sess.RegisterColumn("core_db", "warehouses", "role")

	// Turn 1: user mentions a literal without quotes; Turn 2: user quotes the same literal and repeats it unquoted.
	turn1, err := sess.AnonymizeNaturalLanguage("Can AnalystGroup view the warehouses table and role column?")
	if err != nil {
		t.Fatalf("AnonymizeNaturalLanguage turn1: %v", err)
	}
	turn2, err := sess.AnonymizeNaturalLanguage(`Filter warehouses where role = "AnalystGroup" or AnalystGroup is active`)
	if err != nil {
		t.Fatalf("AnonymizeNaturalLanguage turn2: %v", err)
	}
	asstReply, err := sess.AnonymizeAssistantHistory(
		"In YearningX v4.0.0, fixed role names (\u201cAnalystGroup\u201d\u201cReadOnlyRole\u201d) and \u201cNoDatasourceVisible\u201d= MissingGrant do not trigger false-positive 6003.",
	)
	if err != nil {
		t.Fatalf("AnonymizeAssistantHistory: %v", err)
	}

	turn1 = sess.ScrubRegisteredTerms(turn1)
	asstReply = sess.ScrubRegisteredTerms(asstReply)

	for _, s := range []string{turn1, turn2, asstReply} {
		if err := sess.AssertZeroLeak(s); err != nil {
			t.Fatalf("AssertZeroLeak failed on %q: %v", s, err)
		}
	}
}

func TestTurnPrivacySession_NumberParameterizationBoundVsPlatformHelp(t *testing.T) {
	t.Run("bound tables parameterize platform caps and single-digit business numbers", func(t *testing.T) {
		sess := privacy.NewTurnPrivacySession()
		defer sess.ZeroAndRelease()

		_, _ = sess.RegisterSchema("shop")
		_, _ = sess.RegisterTable("shop", "accounts")
		_, _ = sess.RegisterColumn("shop", "accounts", "balance")
		_, _ = sess.RegisterColumn("shop", "accounts", "tier")
		_, _ = sess.RegisterColumn("shop", "accounts", "rate")

		prompt := "Optimize SQL:\n2. SELECT balance, tier FROM accounts WHERE balance >= 500 AND tier >= 3 AND rate > 0.5 LIMIT 0, 20 (v4.0.0)"
		anon, err := sess.AnonymizeNaturalLanguage(prompt)
		if err != nil {
			t.Fatalf("AnonymizeNaturalLanguage: %v", err)
		}
		// 500, 3, 0.5, 20 must all be parameterized; v4.0.0 and line-start "2. " must remain intact.
		for _, leaked := range []string{"500", "0.5", " 3 ", " 20 "} {
			if strings.Contains(anon, leaked) {
				t.Fatalf("expected numeric literal %q to be parameterized in: %s", leaked, anon)
			}
		}
		if !strings.Contains(anon, "v4.0.0") || !strings.Contains(anon, "\n2. ") {
			t.Fatalf("expected version triple and list marker to stay intact, got: %s", anon)
		}

		// Model returns anonymized SQL using the bound placeholders and LIMIT 0, 20.
		mysqlProf := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}
		res, err := privacy.ValidateAndRestoreSQL(
			sess,
			"SELECT column_1, column_2 FROM table_1 WHERE column_1 >= :val_int_1 AND column_2 >= :val_int_2 AND column_3 > :val_num_1 LIMIT 0, 20",
			mysqlProf,
			"zh-CN",
		)
		if err != nil {
			t.Fatalf("ValidateAndRestoreSQL failed: %v", err)
		}
		if !strings.Contains(res.RestoredSQL, "`balance` >= 500") ||
			!strings.Contains(res.RestoredSQL, "`tier` >= 3") ||
			!strings.Contains(res.RestoredSQL, "`rate` > 0.5") ||
			!strings.Contains(res.RestoredSQL, "LIMIT 0, 20") {
			t.Fatalf("unexpected restored SQL: %s", res.RestoredSQL)
		}
	})

	t.Run("platform_help without bound tables keeps public platform numbers and error codes", func(t *testing.T) {
		sess := privacy.NewTurnPrivacySession()
		defer sess.ZeroAndRelease()

		prompt := "In YearningX v4.0.0, why does error 6004 happen with limit 500 or 100000 on port 3306?"
		anon, err := sess.AnonymizeNaturalLanguage(prompt)
		if err != nil {
			t.Fatalf("AnonymizeNaturalLanguage: %v", err)
		}
		for _, kept := range []string{"v4.0.0", "6004", "500", "100000", "3306"} {
			if !strings.Contains(anon, kept) {
				t.Fatalf("expected platform_help constant %q to be preserved, got: %s", kept, anon)
			}
		}
	})
}

func TestValidateAndRestoreSQL_OptimizeConstructsAndSecurityBoundaries(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	_, _ = sess.RegisterSchema("app")
	_, _ = sess.RegisterTable("app", "orders")
	_, _ = sess.RegisterColumn("app", "orders", "id")
	_, _ = sess.RegisterColumn("app", "orders", "balance")
	_, _ = sess.RegisterColumn("app", "orders", "status")
	_, _ = sess.RegisterValue(privacy.ValInt, "500")
	_, _ = sess.RegisterValue(privacy.ValInt, "10")

	mysqlProf := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}
	pgProf := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}

	allowed := []struct {
		name    string
		profile fingerprint.Profile
		sql     string
		wantSub string
	}{
		{
			name:    "mysql_limit_offset_count_numbers",
			profile: mysqlProf,
			sql:     "SELECT column_1, column_2 FROM table_1 WHERE column_2 >= :val_int_1 LIMIT 0, 20",
			wantSub: "LIMIT 0, 20",
		},
		{
			name:    "mysql_limit_placeholder_offset_and_count",
			profile: mysqlProf,
			sql:     "SELECT column_1 FROM table_1 WHERE column_2 >= :val_int_1 LIMIT :val_int_2, 50",
			wantSub: "LIMIT 10, 50",
		},
		{
			name:    "create_index_with_new_name",
			profile: mysqlProf,
			sql:     "CREATE INDEX idx_orders_balance_status ON table_1 (column_2, column_3)",
			wantSub: "CREATE INDEX `idx_orders_balance_status` ON `orders` (`balance`, `status`)",
		},
		{
			name:    "create_unique_index_pg",
			profile: pgProf,
			sql:     "CREATE UNIQUE INDEX idx_orders_id_uniq ON table_1 (column_1)",
			wantSub: `CREATE UNIQUE INDEX "idx_orders_id_uniq" ON "orders" ("id")`,
		},
		{
			name:    "alter_table_add_index",
			profile: mysqlProf,
			sql:     "ALTER TABLE table_1 ADD INDEX idx_orders_bal (column_2)",
			wantSub: "ALTER TABLE `orders` ADD INDEX `idx_orders_bal` (`balance`)",
		},
		{
			name:    "drop_index_mysql",
			profile: mysqlProf,
			sql:     "DROP INDEX idx_legacy_bal ON table_1",
			wantSub: "DROP INDEX `idx_legacy_bal` ON `orders`",
		},
		{
			name:    "table_alias_and_derived_subquery_join",
			profile: mysqlProf,
			sql:     "SELECT a.column_1, a.column_2 FROM table_1 a JOIN (SELECT column_1 FROM table_1 WHERE column_2 >= :val_int_1 ORDER BY column_1 DESC LIMIT 0, 20) t ON a.column_1 = t.column_1",
			wantSub: "ON `a`.`id` = `t`.`id`",
		},
		{
			name:    "cte_with_alias_and_select_alias",
			profile: pgProf,
			sql:     "WITH high_balance AS (SELECT column_1, column_2 AS amt FROM table_1 WHERE column_2 >= :val_int_1) SELECT hb.column_1, hb.amt FROM high_balance AS hb ORDER BY hb.amt DESC FETCH NEXT 20 ROWS ONLY",
			wantSub: `WITH "high_balance" AS`,
		},
		{
			name:    "select_alias_unqualified_in_order_by",
			profile: mysqlProf,
			sql:     "SELECT column_1, column_2 AS amt FROM table_1 ORDER BY amt DESC LIMIT 0, 20",
			wantSub: "ORDER BY `amt` DESC",
		},
	}

	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			res, err := privacy.ValidateAndRestoreSQL(sess, tc.sql, tc.profile, "zh-CN")
			if err != nil {
				t.Fatalf("expected valid SQL, got err=%v", err)
			}
			if !strings.Contains(res.RestoredSQL, tc.wantSub) {
				t.Fatalf("restored SQL %q missing expected %q", res.RestoredSQL, tc.wantSub)
			}
		})
	}

	// Strict fail-closed security boundaries must reject unauthorized objects even with aliases/CTEs/indexes.
	rejected := []struct {
		name string
		sql  string
	}{
		{
			name: "table_alias_with_unmapped_column",
			sql:  "SELECT a.secret_col FROM table_1 a",
		},
		{
			name: "table_alias_name_collision_in_where",
			sql:  "SELECT column_1 FROM table_1 AS secret_col WHERE secret_col = :val_int_1",
		},
		{
			name: "cte_name_collision_in_column_pos",
			sql:  "WITH secret_col AS (SELECT column_1 FROM table_1) SELECT secret_col FROM table_1",
		},
		{
			name: "select_alias_collision_in_where",
			sql:  "SELECT column_1 AS secret_col FROM table_1 WHERE secret_col = :val_int_1",
		},
		{
			name: "index_name_collision_in_where",
			sql:  "CREATE INDEX secret_col ON table_1 (column_1) WHERE secret_col = :val_int_1",
		},
		{
			name: "cte_shadowed_by_table_alias",
			sql:  "WITH a AS (SELECT column_1 AS secret_col FROM table_1) SELECT a.secret_col FROM table_1 a",
		},
		{
			name: "join_unmapped_table",
			sql:  "SELECT a.column_1 FROM table_1 a JOIN secret_table b ON a.column_1 = b.column_1",
		},
		{
			name: "spoofed_unknown_table_token_as_alias",
			sql:  "SELECT column_1 FROM table_1 AS table_99",
		},
		{
			name: "create_index_on_unmapped_table",
			sql:  "CREATE INDEX idx_bad ON secret_table (column_1)",
		},
		{
			name: "non_limit_comma_number_still_forbidden",
			sql:  "SELECT column_1 FROM table_1 WHERE column_2 IN (500, 999)",
		},
	}

	for _, tc := range rejected {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			_, err := privacy.ValidateAndRestoreSQL(sess, tc.sql, mysqlProf, "zh-CN")
			var de *domain.Error
			if !errors.As(err, &de) || de.Code != domain.CodeAssistantSQLRestorationInvalid {
				t.Fatalf("expected 6004 ASSISTANT_SQL_RESTORATION_INVALID, got %v", err)
			}
		})
	}
}

func TestValidateAndRestoreSQL_LocalizedSemanticWarnings(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	_, _ = sess.RegisterTable("app", "users")
	_, _ = sess.RegisterColumn("app", "users", "status")
	_, _ = sess.RegisterValue(privacy.ValInt, "2")
	mysqlProf := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}

	zhSel, err := privacy.ValidateAndRestoreSQL(sess, "SELECT * FROM table_1 LIMIT 10", mysqlProf, "zh-CN")
	if err != nil {
		t.Fatalf("zh select: %v", err)
	}
	if len(zhSel.SemanticWarnings) != 1 || !strings.Contains(zhSel.SemanticWarnings[0], "`SELECT *`") || strings.Contains(zhSel.SemanticWarnings[0], "Statement uses") {
		t.Fatalf("expected localized zh-CN SELECT * warning, got: %v", zhSel.SemanticWarnings)
	}

	enSel, err := privacy.ValidateAndRestoreSQL(sess, "SELECT * FROM table_1 LIMIT 10", mysqlProf, "en-US")
	if err != nil {
		t.Fatalf("en select: %v", err)
	}
	if len(enSel.SemanticWarnings) != 1 || !strings.Contains(enSel.SemanticWarnings[0], "Statement uses `SELECT *`") {
		t.Fatalf("expected localized en-US SELECT * warning, got: %v", enSel.SemanticWarnings)
	}

	zhUpd, err := privacy.ValidateAndRestoreSQL(sess, "UPDATE table_1 SET column_1 = :val_int_1", mysqlProf, "zh-CN")
	if err != nil {
		t.Fatalf("zh update: %v", err)
	}
	if len(zhUpd.SemanticWarnings) != 1 || strings.Contains(zhUpd.SemanticWarnings[0], "Statement has no WHERE") {
		t.Fatalf("expected localized zh-CN no-WHERE warning, got: %v", zhUpd.SemanticWarnings)
	}

	enUpd, err := privacy.ValidateAndRestoreSQL(sess, "UPDATE table_1 SET column_1 = :val_int_1", mysqlProf, "en-US")
	if err != nil {
		t.Fatalf("en update: %v", err)
	}
	if len(enUpd.SemanticWarnings) != 1 || !strings.Contains(enUpd.SemanticWarnings[0], "Statement has no WHERE filter") {
		t.Fatalf("expected localized en-US no-WHERE warning, got: %v", enUpd.SemanticWarnings)
	}
}

func TestTurnPrivacySession_TrivialKeywordLiteralsBoundVsPlatformHelp(t *testing.T) {
	t.Run("bound tables parameterize quoted and kv platform enum literals without AssertZeroLeak false positives", func(t *testing.T) {
		sess := privacy.NewTurnPrivacySession()
		defer sess.ZeroAndRelease()

		_, _ = sess.RegisterSchema("app")
		_, _ = sess.RegisterTable("app", "orders")
		_, _ = sess.RegisterColumn("app", "orders", "status")
		_, _ = sess.RegisterColumn("app", "orders", "engine")

		prompt := "Optimize SELECT status, engine FROM orders WHERE status = 'failed' OR status = \"approved\" OR status = \u201cerror\u201d; check status = failed and engine = 'mysql', keep unquoted failed and mysql prose intact"
		anon, err := sess.AnonymizeNaturalLanguage(prompt)
		if err != nil {
			t.Fatalf("AnonymizeNaturalLanguage: %v", err)
		}
		for _, leaked := range []string{"'failed'", `"approved"`, "\u201cerror\u201d", "status = failed", "'mysql'"} {
			if strings.Contains(anon, leaked) {
				t.Fatalf("expected literal/kv %q to be bound as :val_str_n in: %s", leaked, anon)
			}
		}
		if err := sess.AssertZeroLeak(anon); err != nil {
			t.Fatalf("AssertZeroLeak unexpectedly failed: %v", err)
		}

		// Model returns anonymized SQL referencing all bound placeholders (:val_str_1='failed', :val_str_2='approved', :val_str_3='error', :val_str_4='mysql').
		mysqlProf := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}
		res, err := privacy.ValidateAndRestoreSQL(
			sess,
			"SELECT column_1, column_2 FROM table_1 WHERE column_1 IN (:val_str_1, :val_str_2, :val_str_3) AND column_2 = :val_str_4",
			mysqlProf,
			"zh-CN",
		)
		if err != nil {
			t.Fatalf("ValidateAndRestoreSQL failed: %v", err)
		}
		for _, wantLit := range []string{"'failed'", "'approved'", "'error'", "'mysql'"} {
			if !strings.Contains(res.RestoredSQL, wantLit) {
				t.Fatalf("restored SQL %q missing expected literal %s", res.RestoredSQL, wantLit)
			}
		}
	})

	t.Run("platform_help without bound tables keeps trivial keyword literals unmasked", func(t *testing.T) {
		sess := privacy.NewTurnPrivacySession()
		defer sess.ZeroAndRelease()

		anon, err := sess.AnonymizeNaturalLanguage("Why does 'failed' status show up on 'mysql' in 'draft' mode?")
		if err != nil {
			t.Fatalf("AnonymizeNaturalLanguage: %v", err)
		}
		for _, kept := range []string{"failed", "mysql", "draft"} {
			if !strings.Contains(anon, kept) {
				t.Fatalf("expected platform_help literal %q to stay unmasked, got: %s", kept, anon)
			}
		}
		if strings.Contains(anon, ":val_str_") {
			t.Fatalf("expected platform_help not to parameterize trivial keywords, got: %s", anon)
		}
	})
}

func TestTurnPrivacySession_AnonymizeKnowledgeEntryText(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	schTok, err := sess.RegisterSchema("app")
	if err != nil {
		t.Fatalf("RegisterSchema: %v", err)
	}
	tblTok, err := sess.RegisterTable("app", "orders")
	if err != nil {
		t.Fatalf("RegisterTable: %v", err)
	}
	colTok, err := sess.RegisterColumn("app", "orders", "status")
	if err != nil {
		t.Fatalf("RegisterColumn: %v", err)
	}

	rawText := `Check {{ref:table:["app","orders"]}} and {{ref:column:["app","orders","status"]}} plus extra table secret_audit; avoid status = 'pending' and keep LIMIT <= 1000.`
	anon, err := sess.AnonymizeKnowledgeEntryText(rawText, []string{"secret_audit"})
	if err != nil {
		t.Fatalf("AnonymizeKnowledgeEntryText: %v", err)
	}
	if !strings.Contains(anon, schTok+"."+tblTok) || !strings.Contains(anon, schTok+"."+tblTok+"."+colTok) {
		t.Fatalf("expected policy refs resolved to anonymous tokens, got: %s", anon)
	}
	if strings.Contains(anon, "secret_audit") || !strings.Contains(anon, "[redacted_table]") {
		t.Fatalf("expected un-described catalog table scrubbed to [redacted_table], got: %s", anon)
	}
	if strings.Contains(anon, ":val_") {
		t.Fatalf("knowledge thresholds/literals must not register turn placeholders, got: %s", anon)
	}
	if err := sess.AssertZeroLeak(anon); err != nil {
		t.Fatalf("AssertZeroLeak unexpectedly failed: %v", err)
	}
	if _, ok := sess.LookupValue(":val_str_1"); ok {
		t.Fatal("knowledge anonymization must not register :val_str_1 in turn session")
	}

	// Out-of-scope table reference must return ErrKnowledgeRefOutOfScope.
	if _, err := sess.AnonymizeKnowledgeEntryText(`See {{ref:table:["other_db","hidden_tbl"]}}`, nil); !errors.Is(err, privacy.ErrKnowledgeRefOutOfScope) {
		t.Fatalf("expected ErrKnowledgeRefOutOfScope, got: %v", err)
	}

	// Credential leak must fail closed with 6003 ASSISTANT_ANONYMIZATION_FAILED.
	_, err = sess.AnonymizeKnowledgeEntryText("Use api_key=sk-live-secret-token-1234567890 in app.orders", nil)
	var de *domain.Error
	if !errors.As(err, &de) || de.Code != domain.CodeAssistantAnonymizationFailed {
		t.Fatalf("expected 6003 ASSISTANT_ANONYMIZATION_FAILED, got: %v", err)
	}
}

func TestValidateAndRestoreSQL_NoSpaceBeforeFunctionCallParen(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	_, err := sess.RegisterSchema("shop")
	if err != nil {
		t.Fatalf("RegisterSchema: %v", err)
	}
	_, err = sess.RegisterTable("shop", "customers")
	if err != nil {
		t.Fatalf("RegisterTable customers: %v", err)
	}
	_, err = sess.RegisterTable("shop", "orders")
	if err != nil {
		t.Fatalf("RegisterTable orders: %v", err)
	}
	_, err = sess.RegisterColumn("shop", "customers", "country")
	if err != nil {
		t.Fatalf("RegisterColumn country: %v", err)
	}
	_, err = sess.RegisterColumn("shop", "orders", "customer_id")
	if err != nil {
		t.Fatalf("RegisterColumn customer_id: %v", err)
	}
	_, err = sess.RegisterColumn("shop", "orders", "total_cents")
	if err != nil {
		t.Fatalf("RegisterColumn total_cents: %v", err)
	}
	if _, err = sess.RegisterValue(privacy.ValString, "US"); err != nil {
		t.Fatalf("RegisterValue US: %v", err)
	}
	if _, err = sess.RegisterValue(privacy.ValString, "CN"); err != nil {
		t.Fatalf("RegisterValue CN: %v", err)
	}

	mysqlProf := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}
	pgProf := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}

	cases := []struct {
		name    string
		profile fingerprint.Profile
		sql     string
		want    string
	}{
		{
			name:    "mysql_issue_1282_count_star",
			profile: mysqlProf,
			sql:     "SELECT column_1, COUNT(*) AS customer_count FROM schema_1.table_1 GROUP BY column_1",
			want:    "SELECT `country`, COUNT(*) AS `customer_count` FROM `shop`.`customers` GROUP BY `country`",
		},
		{
			name:    "mysql_issue_1282_sum_column",
			profile: mysqlProf,
			sql:     "SELECT column_2, SUM(column_3) AS sum_total FROM schema_1.table_2 GROUP BY column_2",
			want:    "SELECT `customer_id`, SUM(`total_cents`) AS `sum_total` FROM `shop`.`orders` GROUP BY `customer_id`",
		},
		{
			name:    "mysql_spaced_input_round_trip",
			profile: mysqlProf,
			sql:     "SELECT column_1 , COUNT ( * ) AS customer_count FROM schema_1 . table_1 GROUP BY column_1",
			want:    "SELECT `country`, COUNT(*) AS `customer_count` FROM `shop`.`customers` GROUP BY `country`",
		},
		{
			name:    "mysql_builtin_nested_and_zero_arg_functions",
			profile: mysqlProf,
			sql:     "SELECT COALESCE(SUM(column_3), 0), AVG(column_3), MIN(column_3), MAX(column_3), NOW(), CAST(column_3 AS DECIMAL(10, 2)), LOWER(column_1), SUBSTRING(column_1, 1, 1) FROM schema_1.table_2",
			want:    "SELECT COALESCE(SUM(`total_cents`), 0), AVG(`total_cents`), MIN(`total_cents`), MAX(`total_cents`), NOW(), CAST(`total_cents` AS DECIMAL(10, 2)), LOWER(`country`), SUBSTRING(`country`, 1, 1) FROM `shop`.`orders`",
		},
		{
			name:    "mysql_window_function_keeps_over_space",
			profile: mysqlProf,
			sql:     "SELECT column_2, ROW_NUMBER() OVER (PARTITION BY column_1 ORDER BY column_2 DESC) AS rn FROM schema_1.table_2",
			want:    "SELECT `customer_id`, ROW_NUMBER() OVER (PARTITION BY `country` ORDER BY `customer_id` DESC) AS `rn` FROM `shop`.`orders`",
		},
		{
			name:    "pg_filter_and_type_cast",
			profile: pgProf,
			sql:     "SELECT COUNT(*) FILTER (WHERE column_1 = :val_str_1), column_1::VARCHAR(64) FROM schema_1.table_1",
			want:    `SELECT COUNT(*) FILTER (WHERE "country" = 'US'), "country"::VARCHAR(64) FROM "shop"."customers"`,
		},
		{
			name:    "mysql_create_table_parameterized_types",
			profile: mysqlProf,
			sql:     "CREATE TABLE table_1 (column_1 VARCHAR(64), column_3 DECIMAL(10, 2))",
			want:    "CREATE TABLE `customers` (`country` VARCHAR(64), `total_cents` DECIMAL(10, 2))",
		},
		{
			name:    "mysql_clause_and_operator_keywords_keep_space",
			profile: mysqlProf,
			sql:     "SELECT column_1 FROM schema_1.table_1 WHERE column_1 IN (:val_str_1, :val_str_2) AND (column_2 > 0 OR NOT (column_2 = 1))",
			want:    "SELECT `country` FROM `shop`.`customers` WHERE `country` IN ('US', 'CN') AND (`customer_id` > 0 OR NOT (`customer_id` = 1))",
		},
		{
			name:    "mysql_exists_subquery_keeps_space",
			profile: mysqlProf,
			sql:     "SELECT column_1 FROM schema_1.table_1 WHERE EXISTS (SELECT 1 FROM schema_1.table_2 WHERE column_2 = 1)",
			want:    "SELECT `country` FROM `shop`.`customers` WHERE EXISTS (SELECT 1 FROM `shop`.`orders` WHERE `customer_id` = 1)",
		},
		{
			name:    "pg_regex_operators_preserved",
			profile: pgProf,
			sql:     "SELECT column_1 FROM schema_1.table_1 WHERE column_1 ~* :val_str_1 AND column_1 !~ :val_str_2 AND column_1 !~* :val_str_1",
			want:    `SELECT "country" FROM "shop"."customers" WHERE "country" ~* 'US' AND "country" !~ 'CN' AND "country" !~* 'US'`,
		},
		{
			name:    "pg_jsonb_ops_and_array_brackets",
			profile: pgProf,
			sql:     "SELECT column_1[1], column_1::TEXT[], column_1::VARCHAR(64)[] FROM schema_1.table_1 WHERE column_1 ?| ARRAY[:val_str_1, :val_str_2] AND column_1 ?& ARRAY[:val_str_1]",
			want:    `SELECT "country"[1], "country"::TEXT[], "country"::VARCHAR(64)[] FROM "shop"."customers" WHERE "country" ?| ARRAY['US', 'CN'] AND "country" ?& ARRAY['US']`,
		},
		{
			name:    "mysql_insert_function_no_space",
			profile: mysqlProf,
			sql:     "SELECT INSERT(column_1, 1, 1, :val_str_1) FROM schema_1.table_1",
			want:    "SELECT INSERT(`country`, 1, 1, 'US') FROM `shop`.`customers`",
		},
		{
			name:    "mysql_insert_into_keeps_space",
			profile: mysqlProf,
			sql:     "INSERT INTO schema_1.table_1 (column_1) VALUES (:val_str_1)",
			want:    "INSERT INTO `shop`.`customers` (`country`) VALUES ('US')",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := privacy.ValidateAndRestoreSQL(sess, tc.sql, tc.profile)
			if err != nil {
				t.Fatalf("ValidateAndRestoreSQL failed: %v", err)
			}
			if res.RestoredSQL != tc.want {
				t.Fatalf("RestoredSQL mismatch:\ngot:  %s\nwant: %s", res.RestoredSQL, tc.want)
			}
			if tc.profile.IsPostgres() {
				if _, err := fingerprint.ParsePostgresAST(res.RestoredSQL); err != nil {
					t.Fatalf("ParsePostgresAST rejected restored SQL %q: %v", res.RestoredSQL, err)
				}
			} else {
				if _, _, err := fingerprint.ParseMySQLAST(nil, res.RestoredSQL); err != nil {
					t.Fatalf("ParseMySQLAST rejected restored SQL %q: %v", res.RestoredSQL, err)
				}
			}
		})
	}

	t.Run("mysql_question_pipe_still_rejected_as_unbound_param", func(t *testing.T) {
		_, err := privacy.ValidateAndRestoreSQL(sess, "SELECT column_1 FROM schema_1.table_1 WHERE column_1 ?| :val_str_1", mysqlProf)
		var de *domain.Error
		if !errors.As(err, &de) || de.Code != domain.CodeAssistantSQLRestorationInvalid {
			t.Fatalf("expected 6004 ASSISTANT_SQL_RESTORATION_INVALID, got %v", err)
		}
	})
}

func TestTurnPrivacySession_PostgresCastColonBoundaryAndRestoration(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	if _, err := sess.RegisterSchema("demo"); err != nil {
		t.Fatalf("RegisterSchema: %v", err)
	}
	if _, err := sess.RegisterTable("demo", "accounts"); err != nil {
		t.Fatalf("RegisterTable: %v", err)
	}
	for _, col := range []string{"id", "name", "balance"} {
		if _, err := sess.RegisterColumn("demo", "accounts", col); err != nil {
			t.Fatalf("RegisterColumn %s: %v", col, err)
		}
	}

	pgProf := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}
	prompt := "Query demo.accounts user LENGTH(name), COALESCE(SUM(balance), 0), cast id to text (id::text), accounts: balance order desc"
	anonPrompt, err := sess.AnonymizeNaturalLanguage(prompt)
	if err != nil {
		t.Fatalf("AnonymizeNaturalLanguage failed on :: cast: %v", err)
	}
	if !strings.Contains(anonPrompt, "::text") || strings.Contains(anonPrompt, "(id::text)") {
		t.Fatalf("expected anonymized column before ::text, got %q", anonPrompt)
	}

	valPh, err := sess.RegisterValue(privacy.ValString, "id")
	if err != nil {
		t.Fatalf("RegisterValue: %v", err)
	}
	scrubbed := sess.ScrubRegisteredTerms("Keep " + valPh + " and cast id::text")
	if !strings.Contains(scrubbed, valPh) {
		t.Fatalf("expected placeholder %s preserved, got %q", valPh, scrubbed)
	}

	rawSQL := "SELECT id::text AS user_id_text, LENGTH(name) AS name_length, COALESCE(SUM(balance), 0) AS total_balance FROM demo.accounts GROUP BY id, name ORDER BY total_balance DESC"
	anonSQL, err := sess.AnonymizeSQL(rawSQL, pgProf)
	if err != nil {
		t.Fatalf("AnonymizeSQL failed: %v", err)
	}
	res, err := privacy.ValidateAndRestoreSQL(sess, anonSQL, pgProf)
	if err != nil {
		t.Fatalf("ValidateAndRestoreSQL failed: %v", err)
	}
	want := `SELECT "id"::TEXT AS "user_id_text", LENGTH("name") AS "name_length", COALESCE(SUM("balance"), 0) AS "total_balance" FROM "demo"."accounts" GROUP BY "id", "name" ORDER BY "total_balance" DESC`
	if res.RestoredSQL != want {
		t.Fatalf("RestoredSQL mismatch:\ngot:  %s\nwant: %s", res.RestoredSQL, want)
	}
	if _, err := fingerprint.ParsePostgresAST(res.RestoredSQL); err != nil {
		t.Fatalf("ParsePostgresAST rejected restored SQL %q: %v", res.RestoredSQL, err)
	}
}

func TestValidateAndRestoreSQL_BuiltinFunctionsAndQuotedOrderByAliases(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	if _, err := sess.RegisterSchema("demo"); err != nil {
		t.Fatalf("RegisterSchema: %v", err)
	}
	if _, err := sess.RegisterTable("demo", "accounts"); err != nil {
		t.Fatalf("RegisterTable: %v", err)
	}
	for _, col := range []string{"id", "name", "balance", "age", "format"} {
		if _, err := sess.RegisterColumn("demo", "accounts", col); err != nil {
			t.Fatalf("RegisterColumn %s: %v", col, err)
		}
	}
	if _, err := sess.RegisterValue(privacy.ValString, "%Y-%m-%d"); err != nil {
		t.Fatalf("RegisterValue date fmt: %v", err)
	}
	if _, err := sess.RegisterValue(privacy.ValString, "0"); err != nil {
		t.Fatalf("RegisterValue zero: %v", err)
	}

	mysqlProf := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}
	pgProf := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}

	mysqlRes, err := privacy.ValidateAndRestoreSQL(
		sess,
		"SELECT CHAR_LENGTH(column_2) AS name_len, COALESCE(SUM(column_3), 0) AS total_bal, DATE_FORMAT(NOW(), :val_str_1) AS today_str FROM schema_1.table_1 GROUP BY column_2 ORDER BY total_bal DESC",
		mysqlProf,
	)
	if err != nil {
		t.Fatalf("mysql builtin restoration failed: %v", err)
	}
	wantMySQL := "SELECT CHAR_LENGTH(`name`) AS `name_len`, COALESCE(SUM(`balance`), 0) AS `total_bal`, DATE_FORMAT(NOW(), '%Y-%m-%d') AS `today_str` FROM `demo`.`accounts` GROUP BY `name` ORDER BY `total_bal` DESC"
	if mysqlRes.RestoredSQL != wantMySQL {
		t.Fatalf("mysql mismatch:\ngot:  %s\nwant: %s", mysqlRes.RestoredSQL, wantMySQL)
	}
	if _, _, err := fingerprint.ParseMySQLAST(nil, mysqlRes.RestoredSQL); err != nil {
		t.Fatalf("ParseMySQLAST failed: %v", err)
	}

	pgRes, err := privacy.ValidateAndRestoreSQL(
		sess,
		`SELECT column_1::TEXT AS "user_id_text", CHAR_LENGTH(column_2) AS "name_length", column_3::VARCHAR(64) AS "bal_str" FROM schema_1.table_1 ORDER BY COALESCE("bal_str", :val_str_2) DESC`,
		pgProf,
	)
	if err != nil {
		t.Fatalf("pg builtin/quoted-alias restoration failed: %v", err)
	}
	wantPG := `SELECT "id"::TEXT AS "user_id_text", CHAR_LENGTH("name") AS "name_length", "balance"::VARCHAR(64) AS "bal_str" FROM "demo"."accounts" ORDER BY COALESCE("bal_str", '0') DESC`
	if pgRes.RestoredSQL != wantPG {
		t.Fatalf("pg mismatch:\ngot:  %s\nwant: %s", pgRes.RestoredSQL, wantPG)
	}
	if _, err := fingerprint.ParsePostgresAST(pgRes.RestoredSQL); err != nil {
		t.Fatalf("ParsePostgresAST failed: %v", err)
	}

	// Columns sharing builtin function names stay anonymized when not called as functions.
	anonCols, err := sess.AnonymizeSQL("SELECT age, format FROM demo.accounts", pgProf)
	if err != nil {
		t.Fatalf("AnonymizeSQL age/format columns: %v", err)
	}
	if strings.Contains(strings.ToLower(anonCols), "age") || strings.Contains(strings.ToLower(anonCols), "format") {
		t.Fatalf("expected age/format columns anonymized, got %q", anonCols)
	}

	// Dangerous functions remain strictly rejected with 6004.
	for _, bad := range []struct {
		prof fingerprint.Profile
		sql  string
	}{
		{pgProf, "SELECT pg_sleep(1) FROM schema_1.table_1"},
		{mysqlProf, "SELECT sleep(1) FROM schema_1.table_1"},
	} {
		if _, err := privacy.ValidateAndRestoreSQL(sess, bad.sql, bad.prof); err == nil {
			t.Fatalf("expected 6004 rejection for %q", bad.sql)
		} else {
			var de *domain.Error
			if !errors.As(err, &de) || de.Code != domain.CodeAssistantSQLRestorationInvalid {
				t.Fatalf("expected 6004 for %q, got %v", bad.sql, err)
			}
		}
	}
}

func TestValidateAndRestoreSQL_ReservedKeywordSelectAliasesAndCastTypes(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	if _, err := sess.RegisterSchema("demo"); err != nil {
		t.Fatalf("RegisterSchema: %v", err)
	}
	if _, err := sess.RegisterTable("demo", "accounts"); err != nil {
		t.Fatalf("RegisterTable: %v", err)
	}
	for _, col := range []string{"id", "name", "balance"} {
		if _, err := sess.RegisterColumn("demo", "accounts", col); err != nil {
			t.Fatalf("RegisterColumn %s: %v", col, err)
		}
	}
	if _, err := sess.RegisterValue(privacy.ValString, "%Y-%m-%d"); err != nil {
		t.Fatalf("RegisterValue: %v", err)
	}

	mysqlProf := fingerprint.Profile{Engine: "mysql", Mode: "mysql"}
	pgProf := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}

	mysqlCases := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "reserved_aliases_quoted_in_select_and_order_by",
			sql:  "SELECT DATE_FORMAT(NOW(), :val_str_1) AS current_date, COUNT(*) AS count FROM schema_1.table_1 ORDER BY current_date DESC",
			want: "SELECT DATE_FORMAT(NOW(), '%Y-%m-%d') AS `current_date`, COUNT(*) AS `count` FROM `demo`.`accounts` ORDER BY `current_date` DESC",
		},
		{
			name: "cast_type_stays_unquoted_while_alias_quoted",
			sql:  "SELECT CAST(column_1 AS SIGNED) AS date FROM schema_1.table_1 ORDER BY date DESC",
			want: "SELECT CAST(`id` AS SIGNED) AS `date` FROM `demo`.`accounts` ORDER BY `date` DESC",
		},
		{
			name: "count_call_stays_unquoted_despite_count_alias",
			sql:  "SELECT COUNT(*) AS count FROM schema_1.table_1 GROUP BY column_2 ORDER BY COUNT(*) DESC",
			want: "SELECT COUNT(*) AS `count` FROM `demo`.`accounts` GROUP BY `name` ORDER BY COUNT(*) DESC",
		},
	}
	for _, tc := range mysqlCases {
		t.Run("mysql/"+tc.name, func(t *testing.T) {
			res, err := privacy.ValidateAndRestoreSQL(sess, tc.sql, mysqlProf)
			if err != nil {
				t.Fatalf("ValidateAndRestoreSQL failed: %v", err)
			}
			if res.RestoredSQL != tc.want {
				t.Fatalf("mismatch:\ngot:  %s\nwant: %s", res.RestoredSQL, tc.want)
			}
			if _, _, err := fingerprint.ParseMySQLAST(nil, res.RestoredSQL); err != nil {
				t.Fatalf("ParseMySQLAST rejected %q: %v", res.RestoredSQL, err)
			}
		})
	}

	pgRes, err := privacy.ValidateAndRestoreSQL(
		sess,
		"SELECT CAST(column_1 AS TEXT) AS current_date, CAST(column_3 AS VARCHAR(64)) AS date FROM schema_1.table_1 ORDER BY date DESC",
		pgProf,
	)
	if err != nil {
		t.Fatalf("pg ValidateAndRestoreSQL failed: %v", err)
	}
	wantPG := `SELECT CAST("id" AS TEXT) AS "current_date", CAST("balance" AS VARCHAR(64)) AS "date" FROM "demo"."accounts" ORDER BY "date" DESC`
	if pgRes.RestoredSQL != wantPG {
		t.Fatalf("pg mismatch:\ngot:  %s\nwant: %s", pgRes.RestoredSQL, wantPG)
	}
	if _, err := fingerprint.ParsePostgresAST(pgRes.RestoredSQL); err != nil {
		t.Fatalf("ParsePostgresAST rejected %q: %v", pgRes.RestoredSQL, err)
	}

	// CAST types and EXTRACT units inside ORDER BY / GROUP BY must stay unquoted even when
	// a SELECT alias shares the same keyword (REV-001 Medium #1), and clause-keyword aliases
	// like AS order stay quoted (Low #5).
	edgeCases := []struct {
		name string
		prof fingerprint.Profile
		sql  string
		want string
	}{
		{
			name: "mysql_cast_date_in_order_by",
			prof: mysqlProf,
			sql:  "SELECT CAST(column_1 AS DATE) AS date FROM schema_1.table_1 ORDER BY CAST(column_2 AS DATE) DESC",
			want: "SELECT CAST(`id` AS DATE) AS `date` FROM `demo`.`accounts` ORDER BY CAST(`name` AS DATE) DESC",
		},
		{
			name: "pg_cast_text_in_order_by",
			prof: pgProf,
			sql:  "SELECT CAST(column_1 AS TEXT) AS text FROM schema_1.table_1 ORDER BY CAST(column_2 AS TEXT) DESC",
			want: `SELECT CAST("id" AS TEXT) AS "text" FROM "demo"."accounts" ORDER BY CAST("name" AS TEXT) DESC`,
		},
		{
			name: "pg_extract_day_in_order_by",
			prof: pgProf,
			sql:  "SELECT EXTRACT(DAY FROM column_2) AS day FROM schema_1.table_1 ORDER BY EXTRACT(DAY FROM column_2) DESC",
			want: `SELECT EXTRACT(DAY FROM "name") AS "day" FROM "demo"."accounts" ORDER BY EXTRACT(DAY FROM "name") DESC`,
		},
		{
			name: "mysql_clause_keyword_alias_order",
			prof: mysqlProf,
			sql:  "SELECT column_1 AS order FROM schema_1.table_1 ORDER BY order DESC",
			want: "SELECT `id` AS `order` FROM `demo`.`accounts` ORDER BY `order` DESC",
		},
	}
	for _, tc := range edgeCases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := privacy.ValidateAndRestoreSQL(sess, tc.sql, tc.prof)
			if err != nil {
				t.Fatalf("ValidateAndRestoreSQL failed: %v", err)
			}
			if res.RestoredSQL != tc.want {
				t.Fatalf("mismatch:\ngot:  %s\nwant: %s", res.RestoredSQL, tc.want)
			}
			if tc.prof.Mode == "mysql" {
				if _, _, err := fingerprint.ParseMySQLAST(nil, res.RestoredSQL); err != nil {
					t.Fatalf("ParseMySQLAST rejected %q: %v", res.RestoredSQL, err)
				}
			} else {
				if _, err := fingerprint.ParsePostgresAST(res.RestoredSQL); err != nil {
					t.Fatalf("ParsePostgresAST rejected %q: %v", res.RestoredSQL, err)
				}
			}
		})
	}
}

func TestScrubRegisteredTerms_CastKeywordAndStrictValPlaceholder(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()

	if _, err := sess.RegisterSchema("demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.RegisterTable("demo", "notes"); err != nil {
		t.Fatal(err)
	}
	textTok, err := sess.RegisterColumn("demo", "notes", "text")
	if err != nil {
		t.Fatal(err)
	}
	valFlagTok, err := sess.RegisterColumn("demo", "notes", "val_flag")
	if err != nil {
		t.Fatal(err)
	}
	ph, err := sess.RegisterValue(privacy.ValString, "secret")
	if err != nil {
		t.Fatal(err)
	}

	// Keyword column "text" is scrubbed standalone, while PostgreSQL ::text cast stays intact.
	castScrubbed := sess.ScrubRegisteredTerms("Filter text and cast id::text")
	if !strings.Contains(castScrubbed, "Filter "+textTok) || !strings.Contains(castScrubbed, "id::text") {
		t.Fatalf("expected standalone text scrubbed and ::text preserved, got %q", castScrubbed)
	}

	// Strict :val_<kind>_<n> prefix check preserves real bound placeholders while still
	// scrubbing non-placeholder column names prefixed with val_ after a colon.
	phScrubbed := sess.ScrubRegisteredTerms("Keep " + ph + " and filter:val_flag")
	if !strings.Contains(phScrubbed, ph) || !strings.Contains(phScrubbed, "filter:"+valFlagTok) {
		t.Fatalf("expected placeholder preserved and val_flag scrubbed, got %q", phScrubbed)
	}
	if err := sess.AssertZeroLeak(phScrubbed); err != nil {
		t.Fatalf("expected zero leak after scrubbing val_flag, got %v", err)
	}
}

func TestAnonymizeSQL_PostgresCastSpacing(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()
	if _, err := sess.RegisterSchema("demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.RegisterTable("demo", "accounts"); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.RegisterColumn("demo", "accounts", "id"); err != nil {
		t.Fatal(err)
	}
	pgProf := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}
	anon, err := sess.AnonymizeSQL("SELECT id::TEXT FROM demo.accounts", pgProf)
	if err != nil {
		t.Fatalf("AnonymizeSQL failed: %v", err)
	}
	if !strings.Contains(anon, "column_1::TEXT") || !strings.Contains(anon, "schema_1.table_1") {
		t.Fatalf("expected compact cast and qualified table, got %q", anon)
	}
}

func TestRestoreTextTokens_QuotesSQLValueAndCollapsesCast(t *testing.T) {
	sess := privacy.NewTurnPrivacySession()
	defer sess.ZeroAndRelease()
	if _, err := sess.RegisterColumn("demo", "accounts", "name"); err != nil {
		t.Fatal(err)
	}
	idTok, err := sess.RegisterColumn("demo", "accounts", "id")
	if err != nil {
		t.Fatal(err)
	}
	ph, err := sess.RegisterValue(privacy.ValString, "alice")
	if err != nil {
		t.Fatal(err)
	}
	got := sess.RestoreTextTokens("`WHERE column_1 = " + ph + "` and cast " + idTok + " : : text; quoted '" + ph + "' and prose with " + ph)
	want := "`WHERE name = 'alice'` and cast id::text; quoted 'alice' and prose with alice"
	if got != want {
		t.Fatalf("mismatch:\ngot:  %q\nwant: %q", got, want)
	}
	bobPh, err := sess.RegisterValue(privacy.ValString, "bob")
	if err != nil {
		t.Fatal(err)
	}
	inGot := sess.RestoreTextTokens("WHERE name IN (" + ph + ", " + bobPh + ") and note: : something")
	inWant := "WHERE name IN ('alice', 'bob') and note: : something"
	if inGot != inWant {
		t.Fatalf("IN/note mismatch:\ngot:  %q\nwant: %q", inGot, inWant)
	}
}
