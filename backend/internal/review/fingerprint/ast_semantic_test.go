package fingerprint

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func TestASTExtractsExoticValidPostgresStatements(t *testing.T) {
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}
	cases := []struct {
		name      string
		sql       string
		wantOp    ValidityOperation
		wantTable string
	}{
		{
			name:      "multi_column_row_update",
			sql:       "UPDATE app.orders SET (status, amount) = ('paid', 100) WHERE id = 1",
			wantOp:    ValidityOperationUpdate,
			wantTable: "orders",
		},
		{
			name:      "aggregate_filter_clause",
			sql:       "SELECT count(*) FILTER (WHERE active) FROM app.orders",
			wantOp:    ValidityOperationSelect,
			wantTable: "orders",
		},
		{
			name:      "lateral_unnest_srf",
			sql:       "SELECT o.id, u.tag FROM app.orders o, LATERAL unnest(o.tags) AS u(tag)",
			wantOp:    ValidityOperationSelect,
			wantTable: "orders",
		},
		{
			name:      "alter_column_type_using",
			sql:       "ALTER TABLE app.orders ALTER COLUMN amount TYPE NUMERIC(12,2) USING amount::numeric(12,2)",
			wantOp:    ValidityOperationAlter,
			wantTable: "orders",
		},
		{
			name:      "create_table_partition_of",
			sql:       "CREATE TABLE app.orders_2026 PARTITION OF app.orders FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')",
			wantOp:    ValidityOperationCreate,
			wantTable: "orders_2026",
		},
		{
			name:      "insert_on_conflict_where_excluded",
			sql:       "INSERT INTO app.orders (id, status) VALUES (1, 'new') ON CONFLICT (id) WHERE status <> 'deleted' DO UPDATE SET status = EXCLUDED.status RETURNING id",
			wantOp:    ValidityOperationInsert,
			wantTable: "orders",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapper := privacy.NewRunMapper()
			res, err := e.Analyze(pg, []byte(tc.sql), mapper)
			if err != nil {
				t.Fatalf("Analyze(%q): %v", tc.sql, err)
			}
			if !res.Validity.Complete || res.Validity.Operation != tc.wantOp {
				t.Fatalf("validity = %+v, want complete op=%s", res.Validity, tc.wantOp)
			}
			if res.PostgresPathUnsafe {
				t.Fatalf("expected PostgresPathUnsafe=false for %q", tc.sql)
			}
			if len(res.Objects) == 0 {
				t.Fatalf("expected extracted objects for %q", tc.sql)
			}
			foundTable := false
			for _, obj := range res.Objects {
				if obj.Kind == "table" {
					if _, orig, _ := mapper.Original(obj.Token); orig == tc.wantTable {
						foundTable = true
					}
				}
			}
			if !foundTable {
				t.Fatalf("missing table %q in objects=%+v", tc.wantTable, res.Objects)
			}
		})
	}
}

func TestASTDetectsHiddenSetConfigPathUnsafe(t *testing.T) {
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}
	for _, sql := range []string{
		"UPDATE app.orders SET note = set_config('search_path', 'evil', false)",
		"WITH x AS (SELECT set_config('search_path', 'evil', false)) SELECT * FROM x",
		"INSERT INTO app.orders (note) VALUES (pg_catalog.set_config('search_path', 'evil', false))",
	} {
		res, err := e.Analyze(pg, []byte(sql), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze(%q): %v", sql, err)
		}
		if !res.PostgresPathUnsafe {
			t.Fatalf("expected PostgresPathUnsafe=true for %q", sql)
		}
	}
	safe, err := e.Analyze(pg, []byte("SET LOCAL lock_timeout = '3s'"), privacy.NewRunMapper())
	if err != nil {
		t.Fatalf("Analyze safe SET LOCAL: %v", err)
	}
	if safe.PostgresPathUnsafe || !safe.Validity.Complete || safe.Validity.Operation != ValidityOperationSet {
		t.Fatalf("safe SET LOCAL = pathUnsafe:%v validity:%+v", safe.PostgresPathUnsafe, safe.Validity)
	}
}

func TestASTMySQLInsertRowAliasScoping(t *testing.T) {
	e := testEngine(t)
	mysql := Profile{Engine: "mysql", Mode: "mysql"}

	t.Run("without_col_aliases_maps_to_physical_column", func(t *testing.T) {
		mapper := privacy.NewRunMapper()
		sql := "INSERT INTO orders (id, status) VALUES (1, 'new') AS new_row ON DUPLICATE KEY UPDATE status = new_row.status"
		res, err := e.Analyze(mysql, []byte(sql), mapper)
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		if !res.Validity.Complete {
			t.Fatalf("validity = %+v, want complete", res.Validity)
		}
		foundOrdersStatus := false
		for _, req := range res.Validity.Requirements {
			if req.Object.Kind == ValidityObjectColumn {
				_, col, _ := mapper.Original(req.Object.Token)
				_, parent, _ := mapper.Original(req.Object.ParentToken)
				if col == "status" && parent == "orders" {
					foundOrdersStatus = true
				}
			}
		}
		if !foundOrdersStatus {
			t.Fatalf("expected physical status requirement on orders, got %+v", res.Validity.Requirements)
		}
	})

	t.Run("with_col_aliases_treats_alias_as_virtual", func(t *testing.T) {
		mapper := privacy.NewRunMapper()
		sql := "INSERT INTO orders (id, status) VALUES (1, 'new') AS new_row(a, b) ON DUPLICATE KEY UPDATE status = new_row.b"
		res, err := e.Analyze(mysql, []byte(sql), mapper)
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		if !res.Validity.Complete {
			t.Fatalf("validity = %+v, want complete", res.Validity)
		}
		for _, req := range res.Validity.Requirements {
			if req.Object.Kind == ValidityObjectColumn {
				_, col, _ := mapper.Original(req.Object.Token)
				if col == "b" {
					t.Fatalf("virtual column alias b leaked into physical requirements: %+v", res.Validity.Requirements)
				}
			}
		}
	})
}

func TestASTBlueprintCacheParityAcrossMappers(t *testing.T) {
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}
	sql1 := "SELECT o.id FROM app.orders o WHERE o.status = 'open'"
	sql2 := "SELECT o.id FROM app.orders o WHERE o.status = 'closed'"

	m1 := privacy.NewRunMapper()
	r1, err := e.Analyze(pg, []byte(sql1), m1)
	if err != nil {
		t.Fatalf("Analyze 1: %v", err)
	}
	m2 := privacy.NewRunMapper()
	r2, err := e.Analyze(pg, []byte(sql2), m2)
	if err != nil {
		t.Fatalf("Analyze 2: %v", err)
	}
	if len(r1.Objects) != len(r2.Objects) || len(r1.Validity.Requirements) != len(r2.Validity.Requirements) {
		t.Fatalf("cache parity mismatch: r1=%+v/%+v r2=%+v/%+v", r1.Objects, r1.Validity, r2.Objects, r2.Validity)
	}
	if r1.CanonicalFingerprintHMAC != r2.CanonicalFingerprintHMAC {
		t.Fatalf("expected identical canonical HMAC across literals")
	}
}

func TestREV001Finding1_ExhaustivePostgresPathUnsafe(t *testing.T) {
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}
	for _, sql := range []string{
		"SELECT id FROM app.orders ORDER BY pg_catalog.set_config('search_path', 'evil', false)",
		"SELECT count(*) OVER (PARTITION BY pg_catalog.set_config('search_path', 'evil', false)) FROM app.orders",
		"SELECT count(*) OVER w FROM app.orders WINDOW w AS (ORDER BY pg_catalog.set_config('search_path', 'evil', false))",
		"SELECT DISTINCT ON (pg_catalog.set_config('search_path', 'evil', false)) id FROM app.orders",
		"UPDATE app.orders SET (status, amount) = (SELECT pg_catalog.set_config('search_path', 'evil', false), 100)",
		"UPDATE app.orders SET tags[pg_catalog.set_config('search_path', 'evil', false)::int] = 'x'",
		"ALTER TABLE app.orders ALTER COLUMN status TYPE text USING pg_catalog.set_config('search_path', 'evil', false)",
		"INSERT INTO app.orders (id) VALUES (1) ON CONFLICT (id) WHERE pg_catalog.set_config('search_path', 'evil', false) IS NOT NULL DO NOTHING",
		"CREATE INDEX idx ON app.orders (id) WHERE pg_catalog.set_config('search_path', 'evil', false) IS NOT NULL",
		"SELECT id FROM app.orders WHERE pg_catalog.set_config('search_path', 'evil', false) COLLATE \"C\" = 'x'",
		"DO $$ BEGIN PERFORM 1; END $$",
		"CALL app.do_something()",
		"PREPARE p AS SELECT 1",
		"EXECUTE p",
		"CREATE TABLE pg_temp.orders (id int)",
	} {
		t.Run(sql, func(t *testing.T) {
			res, err := e.Analyze(pg, []byte(sql), privacy.NewRunMapper())
			if err != nil {
				t.Fatalf("Analyze(%q): %v", sql, err)
			}
			if !res.PostgresPathUnsafe {
				t.Fatalf("expected PostgresPathUnsafe=true for %q", sql)
			}
		})
	}
}

func TestREV001Finding2_PostgresQualifiedWildcardsNoBogusCols(t *testing.T) {
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}
	for _, tc := range []struct {
		sql    string
		banned []string
	}{
		{"SELECT o.* FROM app.orders o", []string{"o"}},
		{"UPDATE app.orders o SET status = 'paid' RETURNING o.*", []string{"o"}},
		{"SELECT app.orders.* FROM app.orders", []string{"app"}},
	} {
		mapper := privacy.NewRunMapper()
		res, err := e.Analyze(pg, []byte(tc.sql), mapper)
		if err != nil {
			t.Fatalf("Analyze(%q): %v", tc.sql, err)
		}
		for _, req := range res.Validity.Requirements {
			_, orig, _ := mapper.Original(req.Object.Token)
			for _, b := range tc.banned {
				if orig == b {
					t.Fatalf("%q emitted bogus requirement %q (%+v)", tc.sql, b, req)
				}
			}
		}
	}
}

func TestREV001Finding3_CacheKeyNoCollisions(t *testing.T) {
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}
	mysql := Profile{Engine: "mysql", Mode: "mysql"}

	// 1. Quoted identifier with embedded quote/space must not collide with two identifiers.
	m1 := privacy.NewRunMapper()
	r1, err := e.Analyze(pg, []byte(`SELECT "a" "b" FROM app.orders`), m1)
	if err != nil {
		t.Fatalf("Analyze 1: %v", err)
	}
	m2 := privacy.NewRunMapper()
	r2, err := e.Analyze(pg, []byte(`SELECT "a"" ""b" FROM app.orders`), m2)
	if err != nil {
		t.Fatalf("Analyze 2: %v", err)
	}
	foundEmbedded := false
	for _, req := range r2.Validity.Requirements {
		if req.Object.Kind == ValidityObjectColumn {
			_, orig, _ := m2.Original(req.Object.Token)
			if orig == `a" "b` {
				foundEmbedded = true
			}
		}
	}
	if !foundEmbedded || len(r1.Validity.Requirements) == 0 {
		t.Fatalf("quoted-ident cache collision: r2 reqs=%+v", r2.Validity.Requirements)
	}

	// 2. DDL string ENGINE option must not share cache entries.
	okRes, err := e.Analyze(mysql, []byte("CREATE TABLE shop.t (id INT) ENGINE = 'InnoDB'"), privacy.NewRunMapper())
	if err != nil {
		t.Fatalf("Analyze InnoDB: %v", err)
	}
	badRes, err := e.Analyze(mysql, []byte("CREATE TABLE shop.t (id INT) ENGINE = 'CustomEngine'"), privacy.NewRunMapper())
	if err != nil {
		t.Fatalf("Analyze CustomEngine: %v", err)
	}
	if !okRes.MetadataContextComplete || badRes.MetadataContextComplete {
		t.Fatalf("DDL ENGINE cache collision: ok=%v bad=%v", okRes.MetadataContextComplete, badRes.MetadataContextComplete)
	}

	// 3. Integer vs float literal must produce distinct cache keys (and fail-closed on invalid float).
	lexInt, err := Tokenize([]byte("SELECT id FROM app.orders FETCH FIRST 1 ROWS ONLY"), pg.Flags())
	if err != nil {
		t.Fatal(err)
	}
	lexFlt, err := Tokenize([]byte("SELECT id FROM app.orders FETCH FIRST 1.5 ROWS ONLY"), pg.Flags())
	if err != nil {
		t.Fatal(err)
	}
	kInt, okInt := astBlueprintCacheKey(pg.Mode, lexInt.Tokens)
	kFlt, okFlt := astBlueprintCacheKey(pg.Mode, lexFlt.Tokens)
	if !okInt || !okFlt || kInt == kFlt {
		t.Fatalf("numeric literal cache keys collided: int=(%q,%v) flt=(%q,%v)", kInt, okInt, kFlt, okFlt)
	}
	lexMyInt, err := Tokenize([]byte("SELECT id FROM orders LIMIT 1"), mysql.Flags())
	if err != nil {
		t.Fatal(err)
	}
	lexMyFlt, err := Tokenize([]byte("SELECT id FROM orders LIMIT 1.5"), mysql.Flags())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := e.extractASTBlueprint(mysql, []byte("SELECT id FROM orders LIMIT 1"), lexMyInt); !ok {
		t.Fatal("expected MySQL LIMIT 1 AST parse to succeed")
	}
	if _, ok := e.extractASTBlueprint(mysql, []byte("SELECT id FROM orders LIMIT 1.5"), lexMyFlt); ok {
		t.Fatal("numeric literal cache collision: MySQL LIMIT 1.5 unexpectedly hit LIMIT 1 AST cache")
	}
}

func TestREV001Finding4_QuotedKeywordsAndLeadingWhitespace(t *testing.T) {
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}
	mysql := Profile{Engine: "mysql", Mode: "mysql"}

	// Quote tracker must not let SQL keywords pollute quoted identifier detection.
	kwLex, err := Tokenize([]byte(`ALTER TABLE app.orders DROP COLUMN "Drop"`), pg.Flags())
	if err != nil {
		t.Fatal(err)
	}
	qt := newASTQuoteTracker(kwLex.Tokens, 0)
	if !qt.ident("Drop").Quoted {
		t.Fatalf("quoted identifier matching reserved keyword DROP was folded to unquoted")
	}

	// PG leading whitespace must not break byte-offset quoting lookup.
	mWS := privacy.NewRunMapper()
	rWS, err := e.Analyze(pg, []byte("\n  SELECT \"CustomerCode\" FROM app.orders ORDER BY id"), mWS)
	if err != nil {
		t.Fatalf("Analyze PG leading ws: %v", err)
	}
	codeTok, err := mWS.ScopedToken(privacy.KindColumn, privacy.ScopeCaseSensitive, "CustomerCode")
	if err != nil {
		t.Fatal(err)
	}
	if !containsObjectToken(rWS.Objects, codeTok) {
		t.Fatalf("expected case-sensitive token %q in Objects=%+v (anon=%s)", codeTok, rWS.Objects, rWS.AnonymizedSQL)
	}

	// MySQL mixed quoted/unquoted sibling identifiers must remain distinct.
	mMy := privacy.NewRunMapper()
	rMy, err := e.Analyze(mysql, []byte("SELECT `Status`, status FROM orders"), mMy)
	if err != nil {
		t.Fatalf("Analyze MySQL mixed case: %v", err)
	}
	myQuotedTok, _ := mMy.ScopedToken(privacy.KindColumn, privacy.ScopeCaseSensitive, "Status")
	myUnquotedTok, _ := mMy.ScopedToken(privacy.KindColumn, "", "status")
	if !containsObjectToken(rMy.Objects, myQuotedTok) || !containsObjectToken(rMy.Objects, myUnquotedTok) {
		t.Fatalf("expected distinct quoted=%q and unquoted=%q in Objects=%+v", myQuotedTok, myUnquotedTok, rMy.Objects)
	}
}

func containsObjectToken(objs []ObjectReference, tok string) bool {
	for _, o := range objs {
		if o.Token == tok {
			return true
		}
	}
	return false
}

func TestREV001Finding5And6_DDLValidityAndPartitionCompleteness(t *testing.T) {
	e := testEngine(t)
	mysql := Profile{Engine: "mysql", Mode: "mysql"}
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}

	// Finding #5a: MySQL generated column must not emit Present req on table being created.
	mGen := privacy.NewRunMapper()
	rGen, err := e.Analyze(mysql, []byte("CREATE TABLE shop.orders (a INT, b INT GENERATED ALWAYS AS (a + 1) STORED)"), mGen)
	if err != nil {
		t.Fatalf("Analyze generated col: %v", err)
	}
	for _, req := range rGen.Validity.Requirements {
		if req.State == ValidityRequirementPresent && req.Object.Kind == ValidityObjectColumn {
			t.Fatalf("CREATE TABLE emitted Present column req: %+v", req)
		}
	}

	// Finding #5b: MySQL forward self-FK must resolve against later declared column.
	rSFK, err := e.Analyze(mysql, []byte("CREATE TABLE shop.t (a INT REFERENCES shop.t(b), b INT)"), privacy.NewRunMapper())
	if err != nil {
		t.Fatalf("Analyze forward self-FK: %v", err)
	}
	if !rSFK.Validity.Complete {
		t.Fatalf("forward self-FK validity = %+v, want complete", rSFK.Validity)
	}

	// Finding #5c: PG ADD COLUMN ... CHECK (...) must not require the newly added column to exist.
	mAdd := privacy.NewRunMapper()
	rAdd, err := e.Analyze(pg, []byte("ALTER TABLE app.orders ADD COLUMN status TEXT NOT NULL CHECK (status IN ('open', 'closed'))"), mAdd)
	if err != nil {
		t.Fatalf("Analyze ADD COLUMN CHECK: %v", err)
	}
	for _, req := range rAdd.Validity.Requirements {
		if req.State == ValidityRequirementPresent && req.Object.Kind == ValidityObjectColumn {
			_, orig, _ := mAdd.Original(req.Object.Token)
			if orig == "status" {
				t.Fatalf("ADD COLUMN CHECK emitted contradictory Present req on status: %+v", req)
			}
		}
	}

	// Finding #6: PG PARTITION OF and INHERITS must set DefinitionsComplete = false.
	for _, sql := range []string{
		"CREATE TABLE app.orders_2026 PARTITION OF app.orders FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')",
		"CREATE TABLE app.child (extra TEXT) INHERITS (app.parent)",
	} {
		res, err := e.Analyze(pg, []byte(sql), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze(%q): %v", sql, err)
		}
		if res.Validity.DefinitionsComplete {
			t.Fatalf("expected DefinitionsComplete=false for %q, got %+v", sql, res.Validity)
		}
	}
}

func TestREV001Finding7_ExplicitSchemasPreservedInObjects(t *testing.T) {
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}
	for _, sql := range []string{
		"CREATE TABLE app.orders_bak AS SELECT id FROM disallowed_schema.users",
		"ALTER INDEX disallowed_schema.idx1 RENAME TO idx2",
		"CREATE INDEX ON disallowed_schema.orders (id)",
		"SELECT id FROM disallowed_schema.orders TABLESAMPLE SYSTEM (10)",
	} {
		mapper := privacy.NewRunMapper()
		res, err := e.Analyze(pg, []byte(sql), mapper)
		if err != nil {
			t.Fatalf("Analyze(%q): %v", sql, err)
		}
		found := false
		for _, obj := range res.Objects {
			if obj.Kind == "schema" {
				if _, orig, _ := mapper.Original(obj.Token); orig == "disallowed_schema" {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("%q dropped disallowed_schema from Objects=%+v", sql, res.Objects)
		}
	}
}

func TestREV001Finding9_MissingExprAndDDLWalkers(t *testing.T) {
	e := testEngine(t)
	mysql := Profile{Engine: "mysql", Mode: "mysql"}
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}

	hasCol := func(res Result, mapper *privacy.RunMapper, col string) bool {
		for _, req := range res.Validity.Requirements {
			if req.Object.Kind == ValidityObjectColumn {
				if _, orig, _ := mapper.Original(req.Object.Token); orig == col {
					return true
				}
			}
		}
		return false
	}

	for _, sql := range []string{
		"SELECT ROW_NUMBER() OVER (PARTITION BY bad_col ORDER BY id) FROM orders",
		"SELECT id FROM orders WHERE bad_col REGEXP '^a'",
		"SELECT id FROM orders WHERE MATCH(bad_col) AGAINST ('foo')",
		"SELECT a.id FROM orders a JOIN items b USING (bad_col)",
		"ALTER TABLE orders CHANGE COLUMN a b INT AFTER bad_col",
	} {
		m := privacy.NewRunMapper()
		res, err := e.Analyze(mysql, []byte(sql), m)
		if err != nil {
			t.Fatalf("Analyze(%q): %v", sql, err)
		}
		if !hasCol(res, m, "bad_col") {
			t.Fatalf("MySQL %q dropped bad_col requirement: %+v", sql, res.Validity.Requirements)
		}
	}

	resExprIdx, err := e.Analyze(mysql, []byte("ALTER TABLE orders ADD INDEX idx ((my_udf(bad_col)))"), privacy.NewRunMapper())
	if err != nil {
		t.Fatalf("Analyze expr index: %v", err)
	}
	if resExprIdx.Validity.Complete || resExprIdx.MetadataContextComplete {
		t.Fatalf("MySQL expression index must stay incomplete: mcc=%v val=%+v", resExprIdx.MetadataContextComplete, resExprIdx.Validity)
	}

	for _, sql := range []string{
		"SELECT DISTINCT ON (bad_col) id FROM app.orders",
		"SELECT a.id FROM app.orders a JOIN app.items b USING (bad_col)",
		"SELECT arr[bad_col] FROM app.orders",
	} {
		m := privacy.NewRunMapper()
		res, err := e.Analyze(pg, []byte(sql), m)
		if err != nil {
			t.Fatalf("Analyze(%q): %v", sql, err)
		}
		if !hasCol(res, m, "bad_col") {
			t.Fatalf("PG %q dropped bad_col requirement: %+v", sql, res.Validity.Requirements)
		}
	}

	for _, sql := range []string{
		"CREATE INDEX idx ON app.orders USING custom_am (id)",
		"ALTER TABLE app.orders ALTER COLUMN note SET DEFAULT my_udf()",
	} {
		res, err := e.Analyze(pg, []byte(sql), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze(%q): %v", sql, err)
		}
		if res.MetadataContextComplete {
			t.Fatalf("PG %q must mark MetadataContextComplete=false", sql)
		}
	}
}

func TestREV001Finding10_11_12_NoLeakMetadataAndSetSessionAuth(t *testing.T) {
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}

	// Finding #10: Non-reserved SQL words in columns/literals must not trip AssertNoLeak.
	for _, sql := range []string{
		"SELECT o.time AT TIME ZONE 'UTC' FROM app.orders o",
		"UPDATE app.orders SET note = 'at', ts = created_at AT TIME ZONE 'UTC' WHERE id = 1",
		"CREATE TABLE app.events (id INT, time TIMESTAMP WITH TIME ZONE)",
		"UPDATE app.orders SET date = DATE '2026-01-01' WHERE id = 1",
	} {
		if _, err := e.Analyze(pg, []byte(sql), privacy.NewRunMapper()); err != nil {
			t.Fatalf("Finding #10 failed for %q: %v", sql, err)
		}
	}

	// Multi-column PG UPDATE now parses end-to-end as QualityExact with complete metadata.
	exactRes, err := e.Analyze(pg, []byte("UPDATE app.orders SET (status, amount) = ('paid', 100) WHERE id = 1"), privacy.NewRunMapper())
	if err != nil {
		t.Fatalf("Analyze multi-col UPDATE: %v", err)
	}
	if exactRes.Quality != QualityExact || !exactRes.Validity.Complete || len(exactRes.Objects) == 0 || !exactRes.MetadataContextComplete {
		t.Fatalf("Multi-col UPDATE unexpected state: quality=%s mcc=%v val=%+v objs=%d",
			exactRes.Quality, exactRes.MetadataContextComplete, exactRes.Validity, len(exactRes.Objects))
	}
	// Finding #11: QualityLexer must always keep MetadataContextComplete=false.
	lexRes, err := e.Analyze(pg, []byte("CHECKPOINT"), privacy.NewRunMapper())
	if err != nil {
		t.Fatalf("Analyze CHECKPOINT: %v", err)
	}
	if lexRes.Quality != QualityLexer || lexRes.MetadataContextComplete {
		t.Fatalf("Finding #11 unexpected state: quality=%s mcc=%v val=%+v",
			lexRes.Quality, lexRes.MetadataContextComplete, lexRes.Validity)
	}

	// Finding #12: SET SESSION AUTHORIZATION parses exact and remains path-unsafe.
	saRes, err := e.Analyze(pg, []byte("SET SESSION AUTHORIZATION 'alice'"), privacy.NewRunMapper())
	if err != nil {
		t.Fatalf("Analyze SET SESSION AUTHORIZATION: %v", err)
	}
	if saRes.Quality != QualityExact || !saRes.PostgresPathUnsafe {
		t.Fatalf("Finding #12 unexpected state: quality=%s pathUnsafe=%v", saRes.Quality, saRes.PostgresPathUnsafe)
	}
}

func TestStage2REV001Regressions(t *testing.T) {
	t.Parallel()
	e := testEngine(t)
	pg := Profile{Engine: "postgresql", Mode: "postgresql"}
	mysql := Profile{Engine: "mysql", Mode: "mysql"}

	// #1: Non-literal IN list must still visit remaining elements (other_col stays column_*, nested IN collapses).
	r1, err := e.Analyze(pg, []byte("SELECT id FROM orders WHERE id IN (1, other_col)"), privacy.NewRunMapper())
	if err != nil || !strings.Contains(r1.AnonymizedSQL, "column_2") || strings.Contains(r1.AnonymizedSQL, "ident_") {
		t.Fatalf("#1 failed: err=%v anon=%s", err, r1.AnonymizedSQL)
	}

	// #2: Nested IN in subquery LHS must record distinct [2, 3] sizes and collapse outer IN (1, 2, 3).
	for _, p := range []Profile{pg, mysql} {
		r2, err := e.Analyze(p, []byte("SELECT id FROM orders WHERE (SELECT count(*) FROM items WHERE status IN ('a', 'b')) IN (1, 2, 3)"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("#2 (%s) err=%v", p.Mode, err)
		}
		if len(r2.InListSizes) != 2 || r2.InListSizes[0] != 2 || r2.InListSizes[1] != 3 {
			t.Fatalf("#2 (%s) inSizes=%v want [2 3] (anon=%s)", p.Mode, r2.InListSizes, r2.AnonymizedSQL)
		}
	}
	r2cte, err := e.Analyze(pg, []byte("WITH c AS (SELECT id FROM t1 WHERE id IN (10, 20)) SELECT id FROM t2 WHERE (a + b) IN (1, 2, 3)"), privacy.NewRunMapper())
	if err != nil || len(r2cte.InListSizes) != 2 || r2cte.InListSizes[0] != 2 || r2cte.InListSizes[1] != 3 {
		t.Fatalf("#2 CTE failed: err=%v inSizes=%v anon=%s", err, r2cte.InListSizes, r2cte.AnonymizedSQL)
	}

	// #3: MySQL 8.0.19 INSERT ... SET ... AS new_row pins both declaration and reference as alias_1.
	r3, err := e.Analyze(mysql, []byte("INSERT INTO orders SET id = 1, status = 'new' AS new_row ON DUPLICATE KEY UPDATE status = new_row.status"), privacy.NewRunMapper())
	if err != nil || strings.Contains(r3.AnonymizedSQL, "ident_") || !strings.Contains(r3.AnonymizedSQL, "as alias_1") {
		t.Fatalf("#3 failed: err=%v anon=%s", err, r3.AnonymizedSQL)
	}

	// #4: Multiple CAST / COLLATE clauses keep all controlled types and collations.
	r4, err := e.Analyze(mysql, []byte("SELECT id FROM t WHERE CAST(a AS SIGNED) = 1 AND CAST(b AS DECIMAL(10, 2)) = 2"), privacy.NewRunMapper())
	if err != nil || !strings.Contains(r4.AnonymizedSQL, "signed") || !strings.Contains(r4.AnonymizedSQL, "decimal") || strings.Contains(r4.AnonymizedSQL, "ident_") {
		t.Fatalf("#4 CAST failed: err=%v anon=%s", err, r4.AnonymizedSQL)
	}
	r4c, err := e.Analyze(mysql, []byte("SELECT id FROM t WHERE a COLLATE utf8mb4_bin = 'x' AND b COLLATE utf8mb4_bin = 'y'"), privacy.NewRunMapper())
	if err != nil || strings.Count(r4c.AnonymizedSQL, "utf8mb4_bin") != 2 {
		t.Fatalf("#4 COLLATE failed: err=%v anon=%s", err, r4c.AnonymizedSQL)
	}

	// #5: PG INSERT with column named "value" still collapses VALUES tuples.
	r5, err := e.Analyze(pg, []byte("INSERT INTO kv (key, value) VALUES ('a', 1), ('b', 2)"), privacy.NewRunMapper())
	if err != nil || r5.TupleCount != 2 || !strings.Contains(r5.AnonymizedSQL, "[2]") {
		t.Fatalf("#5 failed: err=%v tuples=%d anon=%s", err, r5.TupleCount, r5.AnonymizedSQL)
	}

	// #6: MySQL parenthesized UNION with outer LIMIT off, cnt matches LIMIT cnt OFFSET off canonically.
	for _, pair := range [][2]string{
		{"(SELECT id FROM t1) UNION (SELECT id FROM t2) LIMIT 10, 20", "(SELECT id FROM t1) UNION (SELECT id FROM t2) LIMIT 20 OFFSET 10"},
		{"SELECT id FROM t1 UNION (SELECT id FROM t2) LIMIT 10, 20", "SELECT id FROM t1 UNION (SELECT id FROM t2) LIMIT 20 OFFSET 10"},
		{"(SELECT id FROM t1) UNION ALL (SELECT id FROM t2) LIMIT 10, 20", "(SELECT id FROM t1) UNION ALL (SELECT id FROM t2) LIMIT 20 OFFSET 10"},
	} {
		u1, err := e.Analyze(mysql, []byte(pair[0]), privacy.NewRunMapper())
		if err != nil || u1.Quality != QualityExact {
			t.Fatalf("#6 u1 %q err=%v quality=%q", pair[0], err, u1.Quality)
		}
		u2, err := e.Analyze(mysql, []byte(pair[1]), privacy.NewRunMapper())
		if err != nil || u2.Quality != QualityExact {
			t.Fatalf("#6 u2 %q err=%v quality=%q", pair[1], err, u2.Quality)
		}
		if u1.CanonicalFingerprintHMAC != u2.CanonicalFingerprintHMAC {
			t.Fatalf("#6 canonical mismatch for %q:\n u1=%s\n u2=%s", pair[0], u1.AnonymizedSQL, u2.AnonymizedSQL)
		}
	}

	// #7: PG 18 multi-action ALTER TABLE keeps later constraint names and column types typed.
	r7, err := e.Analyze(pg, []byte("ALTER TABLE app.orders ADD CONSTRAINT nn_status NOT NULL status, ADD CONSTRAINT chk_amt CHECK (amt > 0)"), privacy.NewRunMapper())
	if err != nil || !strings.Contains(r7.AnonymizedSQL, "constraint_2") || strings.Contains(r7.AnonymizedSQL, "ident_") {
		t.Fatalf("#7 constraint failed: err=%v anon=%s", err, r7.AnonymizedSQL)
	}
	r7t, err := e.Analyze(pg, []byte("ALTER TABLE app.orders ADD CONSTRAINT nn_status NOT NULL status, ALTER COLUMN note TYPE BIGINT"), privacy.NewRunMapper())
	if err != nil || !strings.Contains(r7t.AnonymizedSQL, "bigint") || !strings.Contains(r7t.AnonymizedSQL, "column_2") || strings.Contains(r7t.AnonymizedSQL, "note") {
		t.Fatalf("#7 type failed: err=%v anon=%s", err, r7t.AnonymizedSQL)
	}

	// #8: PG ALTER COLUMN TYPE ... USING visits columns inside USING expression.
	r8, err := e.Analyze(pg, []byte("ALTER TABLE app.orders ALTER COLUMN amount TYPE BIGINT USING other_col::BIGINT"), privacy.NewRunMapper())
	if err != nil || !strings.Contains(r8.AnonymizedSQL, "column_2") || !strings.Contains(r8.AnonymizedSQL, "bigint") || strings.Contains(r8.AnonymizedSQL, "other_col") {
		t.Fatalf("#8 failed: err=%v anon=%s", err, r8.AnonymizedSQL)
	}

	// #10: MySQL CONSTRAINT foo CHECK (...) + INDEX foo (id) must classify index foo as KindIndex.
	r10, err := e.Analyze(mysql, []byte("CREATE TABLE t (id INT, CONSTRAINT foo CHECK (id > 0), INDEX foo (id))"), privacy.NewRunMapper())
	if err != nil || !strings.Contains(r10.AnonymizedSQL, "index index_1") {
		t.Fatalf("#10 failed: err=%v anon=%s", err, r10.AnonymizedSQL)
	}
}

func TestEngineAnalyzeMySQLConcurrentPoolNoRace(t *testing.T) {
	e := testEngine(t)
	mysql := Profile{Engine: "mysql", Mode: "mysql"}
	stmts := []string{
		"CREATE TABLE app.orders (id BIGINT PRIMARY KEY AUTO_INCREMENT, user_id BIGINT NOT NULL, status VARCHAR(32) NOT NULL)",
		"ALTER TABLE app.customers ADD COLUMN note VARCHAR(128) NOT NULL DEFAULT ''",
		"UPDATE app.invoices SET paid_at = NOW(), state = 'paid' WHERE invoice_id = 42",
		"DELETE FROM app.sessions WHERE expired_at < '2026-01-01'",
		"INSERT INTO app.audit_events (actor_id, action) VALUES (1, 'login'), (2, 'logout')",
		"SELECT o.id, c.email FROM app.orders o JOIN app.customers c ON c.id = o.user_id WHERE o.status = 'open'",
	}

	type baseline struct {
		anon string
		objs []ObjectReference
	}
	want := make([]baseline, len(stmts))
	for i, sql := range stmts {
		res, err := e.Analyze(mysql, []byte(sql), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("baseline Analyze(%q): %v", sql, err)
		}
		want[i] = baseline{anon: res.AnonymizedSQL, objs: res.Objects}
	}

	const workers = 16
	const iters = 100
	errCh := make(chan error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				idx := (id + i) % len(stmts)
				res, err := e.Analyze(mysql, []byte(stmts[idx]), privacy.NewRunMapper())
				if err != nil {
					errCh <- fmt.Errorf("worker=%d iter=%d stmt=%d err=%w", id, i, idx, err)
					return
				}
				if res.AnonymizedSQL != want[idx].anon || !reflect.DeepEqual(res.Objects, want[idx].objs) {
					errCh <- fmt.Errorf("worker=%d iter=%d stmt=%d mismatch: got anon=%q objs=%+v want anon=%q objs=%+v",
						id, i, idx, res.AnonymizedSQL, res.Objects, want[idx].anon, want[idx].objs)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}
