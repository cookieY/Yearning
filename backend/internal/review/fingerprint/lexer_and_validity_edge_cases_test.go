package fingerprint

import (
	"errors"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

type stubCrypterHMAC struct {
	keyID  string
	keyErr error
	mac    []byte
	macErr error
}

func (s stubCrypterHMAC) HMAC(_ string, _ []byte) ([]byte, error) {
	if s.macErr != nil {
		return nil, s.macErr
	}
	return s.mac, nil
}

func (s stubCrypterHMAC) HMACKeyID(_ string) (string, error) {
	if s.keyErr != nil {
		return "", s.keyErr
	}
	return s.keyID, nil
}

type stepFailSigner struct {
	keyID    string
	failCall int
	calls    int
}

func (s *stepFailSigner) KeyID() string { return s.keyID }

func (s *stepFailSigner) HMACSHA256(_ []byte) ([]byte, error) {
	s.calls++
	if s.calls == s.failCall {
		return nil, errors.New("hmac failure")
	}
	return []byte("0123456789abcdef0123456789abcdef"), nil
}

func TestCoverageBoostClassifyDDL(t *testing.T) {
	eng, err := NewEngine(&stepFailSigner{keyID: "k1"}, Options{})
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}
	mysqlProf := Profile{Engine: "mysql", Mode: "mysql"}
	pgProf := Profile{Engine: "postgresql", Mode: "postgresql"}

	ddlStatements := []string{
		// CREATE INDEX variants
		`CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_u ON app.users USING btree (email(10) ASC NULLS FIRST, ((lower(name))) DESC NULLS LAST) INCLUDE (id, status) WHERE status > 0`,
		`CREATE FULLTEXT INDEX idx_ft ON docs (body) USING custom_method`,
		`CREATE SPATIAL INDEX idx_sp ON places (geom) USING gist`,
		`CREATE INDEX idx_expr ON users (lower(email))`,
		`CREATE INDEX IF NOT EXISTS idx_simple ON app.users (email, created_at DESC)`,

		// CREATE VIEW / DATABASE / SCHEMA
		`CREATE OR REPLACE TEMPORARY VIEW IF NOT EXISTS v_users (id, email) AS SELECT id, email FROM app.users`,
		`CREATE MATERIALIZED VIEW IF NOT EXISTS mv_users (id) AS SELECT id FROM users`,
		`CREATE DATABASE IF NOT EXISTS app_db DEFAULT CHARACTER SET = utf8mb4`,
		`CREATE SCHEMA IF NOT EXISTS app_schema`,

		// CREATE TABLE LIKE / AS SELECT / prefixes
		`CREATE TABLE IF NOT EXISTS app.orders LIKE app.orders_tpl`,
		`CREATE GLOBAL TEMPORARY TABLE IF NOT EXISTS app.temp_orders (id INT)`,
		`CREATE LOCAL TEMP TABLE app.local_temp (id INT)`,
		`CREATE UNLOGGED TABLE app.unlogged_tbl (id INT)`,

		// Focused CREATE TABLE statements covering each column attribute & table element cleanly
		`CREATE TABLE app.t_cols1 (
			id BIGINT GENERATED ALWAYS AS (1 + 1) STORED PRIMARY KEY COMMENT 'pk' COLLATE utf8mb4_bin CHARACTER SET utf8mb4,
			code VARCHAR(32) COLLATE custom_collation AS (lower(id)) VIRTUAL FIRST,
			label CHARACTER VARYING COLLATE 'str_coll' CHARSET 'custom_cs' AFTER code,
			amount DOUBLE PRECISION DEFAULT 0,
			checked_col INT CHECK (checked_col > 0) USING btree,
			custom_method_col INT USING custom_idx_method,
			updated_at TIMESTAMP ON UPDATE CURRENT_TIMESTAMP,
			arr_col INT[10] CUSTOM_VENDOR_ATTR 42 'opt_str',
			dom_col app.custom_domain
		) ENGINE = InnoDB DEFAULT CHARSET = utf8mb4 COLLATE = utf8mb4_bin CUSTOM_TBL_OPT = 'val'`,

		`CREATE TABLE app.t_refs (
			id BIGINT PRIMARY KEY,
			parent_id BIGINT REFERENCES app.t_refs (id) ON DELETE SET NULL ON UPDATE SET DEFAULT,
			ext1_id BIGINT REFERENCES app.users (id) ON DELETE NO ACTION ON UPDATE CASCADE,
			ext2_id BIGINT REFERENCES app.users (id) ON DELETE RESTRICT ON UPDATE NO ACTION,
			ext3_id BIGINT REFERENCES app.users (id) ON DELETE CASCADE ON UPDATE RESTRICT
		)`,

		`CREATE TABLE app.t_elements (
			id BIGINT,
			code VARCHAR(32),
			label VARCHAR(32),
			ext_id BIGINT,
			PRIMARY KEY (id) USING btree,
			UNIQUE KEY uk_code (code) USING custom_method,
			UNIQUE (label),
			INDEX idx_code (code),
			KEY (ext_id),
			FULLTEXT ft_label (label),
			SPATIAL sp_label (label),
			FOREIGN KEY fk_ext (ext_id) REFERENCES app.users (id) ON DELETE CASCADE,
			CONSTRAINT pk_con PRIMARY KEY (id),
			CONSTRAINT uk_con UNIQUE KEY uk_con_idx (code),
			CONSTRAINT fk_con FOREIGN KEY fk_con_name (ext_id) REFERENCES app.users (id) ON DELETE SET NULL,
			CONSTRAINT chk_con CHECK (id > 0) NO INHERIT,
			CONSTRAINT excl_con EXCLUDE USING gist (id WITH =),
			CHECK (id > 0),
			LIKE app.tpl_table INCLUDING ALL
		)`,

		// Self-referencing FK with unresolved column
		`CREATE TABLE app.self_bad (id INT, parent_id INT REFERENCES app.self_bad (missing_col))`,

		// Single-action ALTER TABLE statements matching classify_ddl.go and validityfacts_ddl.go grammar
		`ALTER TABLE IF EXISTS app.users ADD COLUMN IF NOT EXISTS nick VARCHAR(32) FIRST`,
		`ALTER TABLE app.users ADD IF NOT EXISTS nick VARCHAR(32) AFTER id`,
		`ALTER TABLE app.users ADD PRIMARY KEY (id)`,
		`ALTER TABLE app.users ADD UNIQUE KEY IF NOT EXISTS uk_nick (nick)`,
		`ALTER TABLE app.users ADD UNIQUE (nick)`,
		`ALTER TABLE app.users ADD FULLTEXT KEY ft_nick (nick)`,
		`ALTER TABLE app.users ADD SPATIAL INDEX sp_nick (nick)`,
		`ALTER TABLE app.users ADD INDEX IF NOT EXISTS idx_nick (nick)`,
		`ALTER TABLE app.users ADD KEY (nick)`,
		`ALTER TABLE app.users ADD CONSTRAINT fk_u FOREIGN KEY (org_id) REFERENCES app.orgs (id)`,
		`ALTER TABLE app.users ADD CONSTRAINT uk_u UNIQUE KEY (nick)`,
		`ALTER TABLE app.users ADD CONSTRAINT chk_u CHECK (id > 0)`,
		`ALTER TABLE app.users ADD FOREIGN KEY (org_id) REFERENCES app.orgs (id)`,
		`ALTER TABLE app.users ADD CHECK (id > 0)`,
		`ALTER TABLE app.users DROP COLUMN IF EXISTS nick CASCADE`,
		`ALTER TABLE app.users DROP PRIMARY KEY`,
		`ALTER TABLE app.users DROP INDEX IF EXISTS idx_nick`,
		`ALTER TABLE app.users DROP KEY IF EXISTS idx_nick`,
		`ALTER TABLE app.users DROP FOREIGN KEY IF EXISTS fk_u`,
		`ALTER TABLE app.users DROP CONSTRAINT IF EXISTS chk_u RESTRICT`,
		`ALTER TABLE app.users DROP CHECK IF EXISTS chk_u`,
		`ALTER TABLE app.users DROP IF EXISTS nick`,
		`ALTER TABLE app.users MODIFY COLUMN nick VARCHAR(64) NOT NULL AFTER id`,
		`ALTER TABLE app.users CHANGE COLUMN nick nickname VARCHAR(64) FIRST`,
		`ALTER TABLE app.users RENAME COLUMN nick TO nickname`,
		`ALTER TABLE app.users RENAME INDEX idx_nick TO idx_nickname`,
		`ALTER TABLE app.users RENAME KEY idx_nick TO idx_nickname`,
		`ALTER TABLE app.users RENAME TO app.users_v2`,
		`ALTER TABLE app.users RENAME AS app.users_v2`,
		`ALTER TABLE app.users RENAME app.users_v2`,
		`ALTER TABLE app.users ALTER COLUMN nick SET DEFAULT 'anon'`,
		`ALTER TABLE app.users ALTER COLUMN nick SET NOT NULL`,
		`ALTER TABLE app.users ALTER COLUMN nick DROP DEFAULT`,
		`ALTER TABLE app.users ALTER COLUMN nick DROP NOT NULL`,
		`ALTER TABLE app.users ALTER COLUMN nick DROP EXPRESSION`,
		`ALTER TABLE app.users ALTER COLUMN nick DROP IDENTITY`,
		`ALTER TABLE app.users ALTER COLUMN nick TYPE VARCHAR(128)`,
		`ALTER TABLE app.users ALTER COLUMN id ADD GENERATED`,
		`ALTER TABLE app.users CONVERT TO CHARACTER SET utf8mb4 COLLATE utf8mb4_bin`,
		`ALTER TABLE app.users ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE app.users DISABLE TRIGGER ALL`,
		`ALTER TABLE app.users VALIDATE CONSTRAINT chk_u`,
		`ALTER TABLE app.users OWNER TO new_owner`,
		`ALTER TABLE app.users CLUSTER ON idx_nick`,
		`ALTER TABLE app.users SET WITHOUT OIDS`,
		`ALTER TABLE app.users ATTACH PARTITION part_1 FOR VALUES IN (1)`,
		`ALTER TABLE app.users DETACH PARTITION part_1`,
		`ALTER TABLE app.users REPLICA IDENTITY FULL`,
		`ALTER TABLE app.users ADD COLUMN extra_col INT, DROP COLUMN old_col`,

		// Non-table ALTER statements
		`ALTER INDEX idx_u RENAME TO idx_u2`,
		`ALTER VIEW v_users RENAME TO v_users2`,
		`ALTER DATABASE app_db SET timezone = 'UTC'`,
		`ALTER SCHEMA app_schema RENAME TO app_schema2`,

		// DROP and TRUNCATE variants matching parseDropBody and parseTruncateBody
		`DROP TABLE IF EXISTS app.t1, t2, "quoted_t3" CASCADE`,
		`DROP INDEX IF EXISTS app.idx1, idx2, "quoted_idx3" RESTRICT`,
		`DROP VIEW IF EXISTS v1, v2`,
		`DROP DATABASE IF EXISTS db1`,
		`DROP SCHEMA IF EXISTS s1 CASCADE`,
		`DROP SEQUENCE IF EXISTS seq1`,
		`DROP CONSTRAINT IF EXISTS con1`,
		`TRUNCATE TABLE app.t1, app.t2 RESTART IDENTITY CASCADE`,
		`TRUNCATE ONLY app.t1 CONTINUE IDENTITY RESTRICT`,

		// Malformed / fallback DDL shapes to exercise failure paths in classify_ddl_create.go and classify_ddl.go
		`CREATE`,
		`CREATE UNKNOWN_KIND foo`,
		`CREATE UNIQUE UNKNOWN_KIND foo`,
		`CREATE DATABASE`,
		`CREATE TABLE`,
		`CREATE TABLE app.t_empty (`,
		`CREATE TABLE app.t_bad (123)`,
		`CREATE TABLE app.t_bad_pk (PRIMARY (id))`,
		`CREATE TABLE app.t_bad_fk0 (FOREIGN (id))`,
		`CREATE TABLE app.t_bad_fk1 (FOREIGN KEY (id) INVALID_REF)`,
		`CREATE TABLE app.t_bad_con1 (CONSTRAINT c1 PRIMARY (id))`,
		`CREATE TABLE app.t_bad_con2 (CONSTRAINT c1 FOREIGN (id))`,
		`CREATE TABLE app.t_bad_con3 (CONSTRAINT c1 FOREIGN KEY (id))`,
		`CREATE TABLE app.t_bad_con4 (CONSTRAINT c1 CHECK 123)`,
		`CREATE TABLE app.t_bad_con5 (CONSTRAINT c1 UNKNOWN_CON)`,
		`CREATE TABLE app.t_bad_like (LIKE 123)`,
		`CREATE TABLE app.t_bad_col1 (c1 INT PRIMARY)`,
		`CREATE TABLE app.t_bad_col2 (c1 INT COMMENT 123)`,
		`CREATE TABLE app.t_bad_col3 (c1 INT COLLATE 123)`,
		`CREATE TABLE app.t_bad_col4 (c1 INT GENERATED 123)`,
		`CREATE TABLE app.t_bad_col5 (c1 INT GENERATED ALWAYS 123)`,
		`CREATE TABLE app.t_bad_col6 (c1 INT GENERATED ALWAYS AS 123)`,
		`CREATE TABLE app.t_bad_col7 (c1 INT AS 123)`,
		`CREATE TABLE app.t_bad_col8 (c1 INT CHECK 123)`,
		`CREATE TABLE app.t_bad_col9 (c1 INT REFERENCES 123)`,
		`CREATE TABLE app.t_bad_col10 (c1 INT ON DELETE)`,
		`CREATE TABLE app.t_bad_col11 (c1 INT USING 123)`,
		`CREATE TABLE app.t_bad_col12 (c1 INT @)`,
		`CREATE TABLE app.t_bad_ref1 (c1 INT REFERENCES t2 (id) ON INVALID_EVT)`,
		`CREATE TABLE app.t_bad_ref2 (c1 INT REFERENCES t2 (id) ON DELETE SET INVALID_SET)`,
		`CREATE TABLE app.t_bad_ref3 (c1 INT REFERENCES t2 (id) ON DELETE NO INVALID_ACT)`,
		`CREATE TABLE app.t_bad_ref4 (c1 INT REFERENCES t2 (123))`,
		`CREATE TABLE app.t_bad_type1 (c1 s.123)`,
		`CREATE TABLE app.t_bad_type2 (c1 VARCHAR(123`,
		`CREATE TABLE app.t_bad_type3 (c1 INT[10)`,
		`CREATE TABLE app.t_bad_idx1 (PRIMARY KEY (123))`,
		`CREATE TABLE app.t_bad_idx2 (PRIMARY KEY ((123`,
		`CREATE TABLE app.t_bad_idx3 (PRIMARY KEY (c1(10`,
		`CREATE TABLE app.t_bad_idx4 (PRIMARY KEY (c1 NULLS 123))`,
		`CREATE TABLE app.t_bad_idx5 (PRIMARY KEY (c1`,
		`CREATE TABLE app.t_opt_punct (c1 INT) ;`,
		`CREATE TABLE app.t_opt_param (c1 INT) $1`,
		`CREATE INDEX`,
		`CREATE INDEX IF EXISTS idx_x ON t1 (id)`,
		`CREATE INDEX IF NOT idx_x ON t1 (id)`,
		`CREATE INDEX 123 ON t1 (id)`,
		`CREATE INDEX idx_no_on (id)`,
		`CREATE INDEX idx_bad_on ON 123 (id)`,
		`CREATE INDEX idx_bad_using ON t1 USING 123 (id)`,
		`CREATE INDEX idx_bad_tail ON t1 123`,
		`CREATE INDEX idx_bad_inc ON t1 (id) INCLUDE 123`,
		`CREATE VIEW`,
		`CREATE VIEW IF EXISTS v1 AS SELECT 1`,
		`CREATE VIEW IF NOT v1 AS SELECT 1`,
		`CREATE VIEW 123 AS SELECT 1`,
		`CREATE VIEW v1 (123) AS SELECT 1`,
		`CREATE VIEW v1 SELECT 1`,
		`CREATE VIEW v1 AS 123`,
		`ALTER`,
		`ALTER UNKNOWN_OBJ foo`,
		`ALTER INDEX 123`,
		`ALTER VIEW 123`,
		`ALTER TABLE 123`,
		`ALTER TABLE app.users ADD COLUMN 123`,
		`ALTER TABLE app.users ADD PRIMARY (id)`,
		`ALTER TABLE app.users ADD PRIMARY KEY 123`,
		`ALTER TABLE app.users ADD UNIQUE 123`,
		`ALTER TABLE app.users ADD INDEX 123`,
		`ALTER TABLE app.users ADD CONSTRAINT c1 FOREIGN (id)`,
		`ALTER TABLE app.users ADD CONSTRAINT c1 FOREIGN KEY 123`,
		`ALTER TABLE app.users ADD CONSTRAINT c1 FOREIGN KEY (id) 123`,
		`ALTER TABLE app.users ADD CONSTRAINT c1 UNIQUE 123`,
		`ALTER TABLE app.users ADD CONSTRAINT c1 CHECK 123`,
		`ALTER TABLE app.users ADD CONSTRAINT c1 UNKNOWN_CON`,
		`ALTER TABLE app.users ADD FOREIGN (id)`,
		`ALTER TABLE app.users ADD FOREIGN KEY 123`,
		`ALTER TABLE app.users ADD FOREIGN KEY (id) 123`,
		`ALTER TABLE app.users ADD CHECK 123`,
		`ALTER TABLE app.users ADD 123`,
		`ALTER TABLE app.users DROP PRIMARY`,
		`ALTER TABLE app.users DROP INDEX 123`,
		`ALTER TABLE app.users DROP FOREIGN 123`,
		`ALTER TABLE app.users DROP FOREIGN KEY 123`,
		`ALTER TABLE app.users DROP CONSTRAINT 123`,
		`ALTER TABLE app.users DROP CHECK 123`,
		`ALTER TABLE app.users DROP 123`,
		`ALTER TABLE app.users MODIFY 123`,
		`ALTER TABLE app.users MODIFY c1 123`,
		`ALTER TABLE app.users CHANGE c1 123`,
		`ALTER TABLE app.users RENAME COLUMN 123`,
		`ALTER TABLE app.users RENAME COLUMN c1 123`,
		`ALTER TABLE app.users RENAME COLUMN c1 TO 123`,
		`ALTER TABLE app.users RENAME INDEX 123`,
		`ALTER TABLE app.users RENAME INDEX i1 123`,
		`ALTER TABLE app.users RENAME INDEX i1 TO 123`,
		`ALTER TABLE app.users RENAME TO 123`,
		`ALTER TABLE app.users RENAME 123`,
		`ALTER TABLE app.users ALTER COLUMN 123`,
		`ALTER TABLE app.users ALTER COLUMN c1 SET NOT 123`,
		`ALTER TABLE app.users ALTER COLUMN c1 SET 123`,
		`ALTER TABLE app.users ALTER COLUMN c1 DROP 123`,
		`ALTER TABLE app.users ALTER COLUMN c1 TYPE 123`,
		`ALTER TABLE app.users ALTER COLUMN c1 ADD 123`,
		`ALTER TABLE app.users ALTER COLUMN c1 UNKNOWN_OP`,
		`ALTER TABLE app.users CONVERT 123`,
		`ALTER TABLE app.users UNKNOWN_ACTION`,
		`DROP`,
		`DROP UNKNOWN_KIND foo`,
		`DROP TABLE IF EXISTS 123`,
		`DROP TABLE app.123`,
		`TRUNCATE TABLE 123`,
	}

	for _, sql := range ddlStatements {
		mapper := privacy.NewRunMapper()
		for _, prof := range []Profile{mysqlProf, pgProf} {
			res, err := eng.Analyze(prof, []byte(sql), mapper)
			if err != nil && res.CanonicalFingerprintHMAC != "" {
				t.Fatalf("Analyze(%s, %q) returned HMAC on error: %v", prof.Engine, sql, err)
			}
			if err == nil && res.CanonicalFingerprintHMAC == "" {
				t.Fatalf("Analyze(%s, %q) succeeded with empty CanonicalFingerprintHMAC", prof.Engine, sql)
			}
		}
	}
}

func TestCoverageBoostClassifyDMLAndSelect(t *testing.T) {
	eng, err := NewEngine(&stepFailSigner{keyID: "k1"}, Options{})
	if err != nil {
		t.Fatalf("NewEngine failed: %v", err)
	}
	mysqlProf := Profile{Engine: "mysql", Mode: "mysql"}
	pgProf := Profile{Engine: "postgresql", Mode: "postgresql"}

	dmlStatements := []string{
		// Focused SELECT statements so every clause in parseSelectBodyWithParent is reached cleanly
		`EXPLAIN SELECT id FROM app.users`,
		`SELECT DISTINCT ON (u.id) u.id, u.*, app.users.email, "u".name AS "alias_n" FROM app.users AS u`,
		`SELECT u.id FROM app.users AS u WHERE u.id = 1 GROUP BY u.id HAVING count(*) > 1 WINDOW w1 AS (PARTITION BY u.id), w2 AS (ORDER BY u.id) ORDER BY u.id ASC NULLS FIRST, u.email DESC NULLS LAST LIMIT 10, 20`,
		`SELECT ALL CAST(u.age AS INT), CONVERT(u.age AS VARCHAR(10)), INTERVAL 1 DAY, u.meta->'k'->>0, u.meta->col_key, u.meta#>'{a,b}'#>>'{c}', u.meta@>'{}', u.meta<@'{}', u.meta@?'$.a', u.meta#-'a', u.meta#?'$.b', u.arr[1], u.val::varchar(10), custom_fn(u.id), app.pkg_fn(u.id), "quoted_fn"(u.id) FROM app.users u`,
		`SELECT u.id FROM app.users u, app.orgs o NATURAL LEFT OUTER JOIN app.depts d USING (org_id) WHERE u.id IN (1, 2, 3, 'a', TRUE, NULL, $1) AND u.id IN (SELECT user_id FROM app.orders) AND u.name IN ('x', "col_ref")`,
		`SELECT a FROM t1 LIMIT ALL OFFSET 5 ROWS UNION ALL SELECT a FROM t2 UNION DISTINCT SELECT a FROM t3 FOR UPDATE OF t1, t2 NOWAIT`,
		`SELECT a FROM t1 LIMIT 5 OFFSET 10 ROW FOR SHARE OF t1 SKIP LOCKED`,
		`SELECT -a, +b, ~c, !d, [1, 2] FROM (SELECT 1 AS a, 2 AS b, 3 AS c, 4 AS d) AS sub`,
		`WITH "QuotedCTE" AS (SELECT 1 AS id) SELECT id FROM "QuotedCTE"`,

		// CTEs and nested scopes
		`WITH cte1 (c1, c2) AS NOT MATERIALIZED (SELECT 1, 2 FROM t1), cte2 AS MATERIALIZED (SELECT c1 FROM cte1) SELECT cte1.c1, c2 FROM cte1 JOIN cte2 ON cte1.c1 = cte2.c1`,
		`WITH RECURSIVE rcte (n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM rcte WHERE n < 10) SELECT n FROM rcte`,
		`SELECT * FROM (WITH inner_cte AS (SELECT 1 AS a) SELECT a FROM inner_cte) sub`,
		`SELECT u.id, t1.id, id FROM t1 u JOIN t2 u ON t1.id = t2.id`,
		`SELECT t1.id, id FROM s1.t1 JOIN s2.t1 ON s1.t1.id = s2.t1.id`,
		`SELECT (SELECT outer_alias.id FROM inner_tbl) FROM outer_tbl outer_alias`,
		`SELECT (SELECT id FROM (SELECT 1) sub_no_cols) FROM outer_tbl`,

		// INSERT / REPLACE variants matching parseInsertBody
		`INSERT IGNORE INTO app.users (id, name) VALUES (1, 'a'), (2, 'b') ON DUPLICATE KEY UPDATE name = 'x' RETURNING id, name`,
		`INSERT INTO app.users SET id = 1, name := 'a' ON DUPLICATE KEY UPDATE id = 1`,
		`INSERT INTO app.users (id) VALUES (1) ON CONFLICT (id) ON CONSTRAINT users_pkey DO NOTHING RETURNING *`,
		`INSERT INTO app.users (id, name) SELECT id, name FROM app.staging ON CONFLICT (id) DO UPDATE SET name = 'x'`,
		`REPLACE INTO app.users (id, name) VALUES (1, (1 + 2))`,

		// UPDATE variants matching parseUpdateBody
		`UPDATE ONLY app.users u, app.profiles p SET u.name = 'x', p.bio := 'y' FROM app.extra e WHERE u.id = e.id RETURNING u.id`,

		// DELETE variants matching parseDeleteBody
		`DELETE FROM app.users u, app.profiles p USING app.orgs o WHERE u.org_id = o.id RETURNING *`,

		// MERGE variants matching parseMergeBody
		`MERGE INTO app.target AS t USING app.source s ON t.id = s.id WHEN MATCHED AND s.active = 1 THEN UPDATE SET t.name = s.name, t.updated_at = NOW() WHEN NOT MATCHED AND s.id > 0 THEN INSERT (id, name) VALUES (s.id, s.name) WHEN MATCHED THEN DELETE`,
		`MERGE INTO app.target USING (SELECT 1 AS id) s ON target.id = s.id WHEN NOT MATCHED THEN INSERT VALUES (s.id)`,

		// Malformed / fallback DML & query shapes
		`SELECT DISTINCT ON 123 a FROM t1`,
		`SELECT a FROM 123`,
		`SELECT a FROM t1, 123`,
		`SELECT a FROM t1 JOIN 123`,
		`SELECT a FROM t1 JOIN t2 USING 123`,
		`SELECT a FROM t1 GROUP 123`,
		`SELECT a FROM t1 WINDOW 123`,
		`SELECT a FROM t1 WINDOW w1 123`,
		`SELECT a FROM t1 WINDOW w1 AS 123`,
		`SELECT a FROM t1 ORDER 123`,
		`SELECT a FROM t1 ORDER BY a NULLS 123`,
		`SELECT a FROM t1 LIMIT ident_not_lit`,
		`SELECT a FROM t1 LIMIT 10, ident_not_lit`,
		`SELECT a FROM t1 OFFSET ident_not_lit`,
		`SELECT a FROM t1 UNION 123`,
		`SELECT a FROM t1 FOR 123`,
		`SELECT a FROM t1 FOR UPDATE OF 123`,
		`SELECT a FROM t1 FOR UPDATE SKIP 123`,
		`SELECT CAST(a AS 123) FROM t1`,
		`SELECT a AS 123 FROM t1`,
		`SELECT a IN 123 FROM t1`,
		`SELECT a::123 FROM t1`,
		`WITH 123 AS (SELECT 1) SELECT 1`,
		`WITH c (123) AS (SELECT 1) SELECT 1`,
		`WITH c AS 123 SELECT 1`,
		`WITH c AS (SELECT 1) UNKNOWN_HEAD 1`,
		`INSERT INTO 123`,
		`INSERT INTO t1 (123) VALUES (1)`,
		`INSERT INTO t1 VALUES 123`,
		`INSERT INTO t1 VALUES (1) ON CONFLICT (123) DO NOTHING`,
		`INSERT INTO t1 VALUES (1) ON CONFLICT (id) 123`,
		`INSERT INTO t1 VALUES (1) ON CONFLICT (id) DO UNKNOWN_ACT`,
		`INSERT INTO t1 VALUES (1) ON CONFLICT (id) DO UPDATE 123`,
		`INSERT INTO t1 VALUES (1) ON DUPLICATE 123`,
		`INSERT INTO t1 VALUES (1) ON DUPLICATE KEY 123`,
		`INSERT INTO t1 VALUES (1) ON UNKNOWN_CLAUSE`,
		`INSERT INTO t1 UNKNOWN_SOURCE`,
		`UPDATE 123`,
		`UPDATE t1 123`,
		`UPDATE t1 SET 123 = 1`,
		`UPDATE t1 SET a 123`,
		`DELETE 123`,
		`DELETE FROM 123`,
		`MERGE 123`,
		`MERGE INTO 123`,
		`MERGE INTO t1 123`,
		`MERGE INTO t1 USING 123`,
		`MERGE INTO t1 USING t2 123`,
		`MERGE INTO t1 USING t2 ON a = b WHEN UNKNOWN_MATCH`,
		`MERGE INTO t1 USING t2 ON a = b WHEN MATCHED 123`,
		`MERGE INTO t1 USING t2 ON a = b WHEN MATCHED THEN UNKNOWN_ACT`,
		`MERGE INTO t1 USING t2 ON a = b WHEN MATCHED THEN UPDATE 123`,
		`MERGE INTO t1 USING t2 ON a = b WHEN NOT MATCHED THEN INSERT (123) VALUES (1)`,
		`SELECT (WITH c AS (INSERT INTO t VALUES (1)) SELECT 1)`,
		`SELECT (SELECT 1`,
		`SELECT (1 + 2`,
		`SELECT a[1`,
		`SELECT a IN (1, 2`,
		`INSERT INTO t1 VALUES (1, 2`,
		`UNKNOWN_STATEMENT_HEAD foo bar`,
	}

	for _, sql := range dmlStatements {
		mapper := privacy.NewRunMapper()
		for _, prof := range []Profile{mysqlProf, pgProf} {
			res, err := eng.Analyze(prof, []byte(sql), mapper)
			if err != nil && res.CanonicalFingerprintHMAC != "" {
				t.Fatalf("Analyze(%s, %q) returned HMAC on error: %v", prof.Engine, sql, err)
			}
			if err == nil && res.CanonicalFingerprintHMAC == "" {
				t.Fatalf("Analyze(%s, %q) succeeded with empty CanonicalFingerprintHMAC", prof.Engine, sql)
			}
		}
	}
}

func TestCoverageBoostLexerLiteralsProfilesAndEngine(t *testing.T) {
	// Profile helpers
	for _, s := range []string{"mysql/mysql", "postgresql/postgresql", "tidb/mysql", "oceanbase/mysql", "polardb/mysql", "polardb/postgresql"} {
		p, err := ParseProfile(s)
		if err != nil {
			t.Fatalf("ParseProfile(%q) failed: %v", s, err)
		}
		if err := p.Validate(); err != nil {
			t.Fatalf("Validate(%q) failed: %v", s, err)
		}
		if p.IsPostgres() != (p.Mode == "postgresql") {
			t.Fatalf("IsPostgres mismatch for %q", s)
		}
		if flags := p.Flags(); !flags.BacktickIdent && !flags.DoubleQuoteIdent {
			t.Fatalf("Flags(%q) unexpected: %+v", s, flags)
		}
	}
	if _, err := ParseProfile("invalid"); err == nil {
		t.Fatal("expected ParseProfile error")
	}
	if p, err := ParseProfile("unknown/mode"); err != nil || p.Validate() == nil {
		t.Fatal("expected Validate unknown profile error")
	}

	// CardinalityBucket all branches
	for _, n := range []int{-1, 0, 1, 2, 4, 5, 16, 17, 64, 65, 256, 257, 1024, 1025} {
		if b := CardinalityBucket(n); b == "" {
			t.Fatalf("CardinalityBucket(%d) returned empty string", n)
		}
	}

	// Literal classification
	if got := ClassifyString("550e8400-e29b-41d4-a716-446655440000", 0); got != LitUUID {
		t.Fatalf("ClassifyString UUID = %v", got)
	}
	if got := ClassifyString("2026-10-01", 0); got != LitDate {
		t.Fatalf("ClassifyString Date = %v", got)
	}
	if got := ClassifyString("2026-10-01 12:30:00Z", 0); got != LitTimestamp {
		t.Fatalf("ClassifyString Timestamp = %v", got)
	}
	if got := ClassifyString("plain", 0); got != LitString {
		t.Fatalf("ClassifyString plain = %v", got)
	}
	if got := ClassifyString("1F", 'X'); got != LitBinary {
		t.Fatalf("ClassifyString hex = %v", got)
	}
	if got := ClassifyString("01", 'B'); got != LitBinary {
		t.Fatalf("ClassifyString bit = %v", got)
	}
	if got := ClassifyNumber("0x1F"); got != LitBinary {
		t.Fatalf("ClassifyNumber hex = %v", got)
	}
	if got := ClassifyNumber("12.34"); got != LitDecimal {
		t.Fatalf("ClassifyNumber float = %v", got)
	}
	if got := ClassifyNumber("1e5"); got != LitDecimal {
		t.Fatalf("ClassifyNumber exp = %v", got)
	}
	if got := ClassifyNumber("42"); got != LitInt {
		t.Fatalf("ClassifyNumber int = %v", got)
	}
	if typ, ok := LiteralTypeOf(Token{Kind: TokDollarString, Text: "2026-10-01"}); !ok || typ != LitDate {
		t.Fatalf("LiteralTypeOf DollarString = (%v, %v)", typ, ok)
	}
	if _, ok := LiteralTypeOf(Token{Kind: TokPunct, Text: "+"}); ok {
		t.Fatal("LiteralTypeOf TokPunct expected false")
	}

	// Tokenize edge cases
	mysqlProf := Profile{Engine: "mysql", Mode: "mysql"}
	mysqlFlags := mysqlProf.Flags()
	pgFlags := Profile{Engine: "postgresql", Mode: "postgresql"}.Flags()

	validLexCases := []struct {
		sql   string
		flags DialectFlags
	}{
		{"SELECT 'a\\nb', \"c\\nd\", `e``f`, X'1F', B'01', E'\\n', N'nat', 0x1A, 1.5e+2, 1.5e-2, .5 -- comment", mysqlFlags},
		{"SELECT # hash comment without newline", mysqlFlags},
		{"SELECT # hash comment\n 1", mysqlFlags},
		{"SELECT /*!50000 'a*/b', \"c*/d\", `e*/f`, -- line\n 1 # hash\n */", mysqlFlags},
		{"SELECT /*M!100100 1 */ /*m! 2 */ /*+   */ /*+ BKA(t1) */", mysqlFlags},
		{"SELECT /* outer /* inner */ still outer */ $tag$2026-10-01$tag$, $$hello$$, $1, \"q\"\"id\" -- pg comment\n", pgFlags},
	}
	for _, tc := range validLexCases {
		if _, err := Tokenize([]byte(tc.sql), tc.flags); err != nil {
			t.Fatalf("Tokenize(%q) failed: %v", tc.sql, err)
		}
	}

	invalidLexCases := []struct {
		sql   string
		flags DialectFlags
	}{
		{string([]byte{0xff, 0xfe}), mysqlFlags},
		{"SELECT 'unterminated", mysqlFlags},
		{"SELECT \"unterminated", mysqlFlags},
		{"SELECT \"unterminated_ident", pgFlags},
		{"SELECT `unterminated_bt", mysqlFlags},
		{"SELECT ``", mysqlFlags},
		{"SELECT E'unterminated", pgFlags},
		{"SELECT /* unterminated comment", mysqlFlags},
		{"SELECT /*!50000 'unterminated */", mysqlFlags},
		{"SELECT /*!50000 \"unterminated */", mysqlFlags},
		{"SELECT /*!50000 `unterminated */", mysqlFlags},
		{"SELECT /*!50000 -- no newline", mysqlFlags},
		{"SELECT /*!50000 # no newline", mysqlFlags},
		{"SELECT /*!50000 1", mysqlFlags},
		{"SELECT $tag$unterminated", pgFlags},
		{"SELECT $invalid", pgFlags},
		{"SELECT 0x", mysqlFlags},
		{"SELECT 0x1G", mysqlFlags},
		{"SELECT 123abc", mysqlFlags},
		{"SELECT \x01", mysqlFlags},
	}
	for _, tc := range invalidLexCases {
		if _, err := Tokenize([]byte(tc.sql), tc.flags); err == nil {
			t.Fatalf("expected Tokenize(%q) to fail", tc.sql)
		}
	}

	// CryptoSigner & Engine error branches
	cs := CryptoSigner{C: stubCrypterHMAC{keyID: "k1", mac: []byte("mac")}}
	if cs.KeyID() != "k1" {
		t.Fatalf("unexpected KeyID: %s", cs.KeyID())
	}
	if _, err := cs.HMACSHA256([]byte("x")); err != nil {
		t.Fatalf("unexpected HMACSHA256 error: %v", err)
	}
	csErr := CryptoSigner{C: stubCrypterHMAC{keyErr: errors.New("no key"), macErr: errors.New("no mac")}}
	if csErr.KeyID() != "" {
		t.Fatalf("expected empty KeyID on error")
	}

	if _, err := NewEngine(nil, Options{}); err == nil {
		t.Fatal("expected error for nil signer")
	}
	if _, err := NewEngine(&stepFailSigner{keyID: ""}, Options{}); err == nil {
		t.Fatal("expected error for empty keyID signer")
	}

	for failStep := 1; failStep <= 3; failStep++ {
		engStep, _ := NewEngine(&stepFailSigner{keyID: "k1", failCall: failStep}, Options{MaxStatementBytes: 64})
		if _, err := engStep.Analyze(mysqlProf, []byte("SELECT 1"), nil); err == nil {
			t.Fatalf("expected error at HMAC step %d", failStep)
		}
	}

	engSmall, _ := NewEngine(&stepFailSigner{keyID: "k1"}, Options{MaxStatementBytes: 8})
	if _, err := engSmall.Analyze(mysqlProf, []byte("SELECT 123456789"), nil); err == nil {
		t.Fatal("expected batch too large error")
	}
	if _, err := engSmall.Analyze(Profile{Engine: "bad", Mode: "bad"}, []byte("SELECT 1"), nil); err == nil {
		t.Fatal("expected invalid profile error")
	}
	if _, err := engSmall.Analyze(mysqlProf, []byte("/* only comment */"), nil); err == nil {
		t.Fatal("expected empty statement error")
	}
	if _, err := engSmall.Analyze(mysqlProf, []byte("SELECT 'unterminated"), nil); err == nil {
		t.Fatal("expected lexical error")
	}
}

func TestCoverageBoostInternalValidityAndWalkerBranches(t *testing.T) {
	mapper := privacy.NewRunMapper()

	// ValidityConditionSupported matrix
	if !ValidityConditionSupported("mysql", ValidityOperationCreate, ValidityObjectTable, ValidityConditionIfNotExists) {
		t.Fatal("expected mysql CREATE TABLE IF NOT EXISTS supported")
	}
	if ValidityConditionSupported("unknown", ValidityOperationCreate, ValidityObjectTable, ValidityConditionIfNotExists) {
		t.Fatal("expected unknown engine condition unsupported")
	}

	// Direct materializeBlueprint and RenderAnonymized edge cases.
	lex, _ := Tokenize([]byte("SELECT a FROM t1"), mysqlFlags)
	if _, val, err := materializeBlueprint(astSemanticBlueprint{Supported: true}, nil, "mysql"); err != nil || val.Unsupported != "mapper_unavailable" {
		t.Fatalf("expected mapper_unavailable with nil error, got %+v, %v", val, err)
	}
	if _, val, err := materializeBlueprint(astSemanticBlueprint{Supported: false}, mapper, "mysql"); err != nil || val.Unsupported != "parser_fallback" {
		t.Fatalf("expected parser_fallback, got %+v, %v", val, err)
	}

	// tokenAnnotator defensive bounds checks.
	ann := newTokenAnnotator(lex.Tokens, 0)
	ann.setRole(-1, idRole{kind: privacy.KindTable, name: "t1"})
	ann.setRole(999, idRole{kind: privacy.KindTable, name: "t1"})
	ann.pinKeepRawAt(-1)
	ann.pinKeepRawAt(999)
	if idx := ann.pinIdentAt(-1, astIdent{Name: "a"}, privacy.KindColumn, ""); idx != -1 {
		t.Fatalf("expected -1 from pinIdentAt(-1), got %d", idx)
	}
	if idx := ann.findWordFrom(len(lex.Tokens), "from"); idx != -1 {
		t.Fatalf("expected -1 from findWordFrom at EOF, got %d", idx)
	}
	if got := matchingParen(lex.Tokens, -1); got != -1 {
		t.Fatalf("expected -1 from matchingParen(-1), got %d", got)
	}

	// Template rendering direct & fail-closed error paths.
	if rendered, err := RenderAnonymized(lex.Tokens, renderPlan{}, mapper); err != nil || rendered == "" {
		t.Fatalf("RenderAnonymized unexpected result: %q err=%v", rendered, err)
	}
	if rs := newRenderState(lex.Tokens, renderPlan{}); rs == nil {
		t.Fatal("newRenderState returned nil")
	}

	badToks := []Token{
		{Kind: TokWord, Text: "bad\nword", Literal: "bad\nword"},
		{Kind: TokQuotedIdent, Text: "bad\nquoted", Literal: "bad\nquoted"},
	}
	if _, err := RenderAnonymized(badToks[:1], renderPlan{roles: []idRole{{kind: privacy.KindTable, name: "bad\nrole"}}}, mapper); err == nil {
		t.Fatal("expected RenderAnonymized error for invalid role identifier")
	}
	if _, err := RenderAnonymized(badToks[:1], renderPlan{}, mapper); err == nil {
		t.Fatal("expected RenderAnonymized error for invalid bare word")
	}
	if _, err := RenderAnonymized(badToks[1:], renderPlan{}, mapper); err == nil {
		t.Fatal("expected RenderAnonymized error for invalid quoted identifier")
	}
	if _, err := RenderAnonymized(
		[]Token{{Kind: TokPunct, Text: "("}, {Kind: TokWord, Text: "bad\nw", Literal: "bad\nw"}, {Kind: TokPunct, Text: ")"}},
		renderPlan{specials: []specialSpan{{kind: specialValuesTuples, tokStart: 0, tokEnd: 3, count: 1}}},
		mapper,
	); err == nil {
		t.Fatal("expected error for bad tuple token")
	}
	if _, err := RenderAnonymized(
		[]Token{{Kind: TokWord, Text: "bad\nw", Literal: "bad\nw"}},
		renderPlan{specials: []specialSpan{{kind: specialLimitComma, tokStart: 0, tokEnd: 1}}},
		mapper,
	); err == nil {
		t.Fatal("expected error for bad limit token")
	}
	if _, err := RenderFallbackAnonymized(LexOutput{Tokens: badToks[:1]}, mapper); err == nil {
		t.Fatal("expected RenderFallbackAnonymized error for bad word")
	}
	if _, err := RenderFallbackAnonymized(LexOutput{Tokens: badToks[1:]}, mapper); err == nil {
		t.Fatal("expected RenderFallbackAnonymized error for bad quoted ident")
	}

	// ValidityObject.String formatting check.
	if got := (ValidityObject{Kind: ValidityObjectColumn, SchemaToken: "s", ParentToken: "p", Token: "c"}).String(); got == "" {
		t.Fatal("expected non-empty ValidityObject.String()")
	}

	// fallbackKind edge cases.
	if got := fallbackKind([]Token{{Kind: TokNumber, Text: "1"}}); got != "other" {
		t.Fatalf("expected fallbackKind(number) = other, got %q", got)
	}
	if got := fallbackKind([]Token{{Kind: TokQuotedIdent, Text: "q"}, {Kind: TokPunct, Text: "("}}); got != "other" {
		t.Fatalf("expected fallbackKind(quoted+punct) = other, got %q", got)
	}

	// Deep subquery recursion exceeding maxASTWalkDepth degrades cleanly.
	deepSQL := "SELECT " + strings.Repeat("(SELECT ", maxASTWalkDepth+5) + "1" + strings.Repeat(")", maxASTWalkDepth+5)
	deepRes, deepErr := testEngine(t).Analyze(Profile{Engine: "mysql", Mode: "mysql"}, []byte(deepSQL), privacy.NewRunMapper())
	if deepErr == nil && deepRes.Quality != QualityLexer {
		t.Fatalf("expected lexer fallback or error on deep subquery recursion, got quality=%q", deepRes.Quality)
	}

	// RenderState defensive paths.
	st := newRenderState(lex.Tokens, renderPlan{})
	if st.literalEvent(0) != "l:?" {
		t.Fatalf("expected l:?, got %q", st.literalEvent(0))
	}
	stWithQuoted := newRenderState([]Token{{Kind: TokQuotedIdent, Text: "unclassified_q"}}, renderPlan{})
	if len(stWithQuoted.CanonicalSequence()) == 0 {
		t.Fatal("expected non-empty CanonicalSequence")
	}
}

func TestAlterModifyAndFirstAfterParseCleanly(t *testing.T) {
	sqls := []string{
		"ALTER TABLE accounts MODIFY COLUMN name VARCHAR(128) NOT NULL AFTER id",
		"ALTER TABLE accounts ADD COLUMN remark VARCHAR(64) NOT NULL DEFAULT '' FIRST",
		"ALTER TABLE accounts CHANGE COLUMN name full_name VARCHAR(128) NOT NULL AFTER id",
	}
	eng := testEngine(t)
	for _, sql := range sqls {
		res, err := eng.Analyze(Profile{Engine: "mysql", Mode: "mysql"}, []byte(sql), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze(%q): %v", sql, err)
		}
		if !res.MetadataContextComplete {
			t.Fatalf("Analyze(%q) MetadataContextComplete=false, want true", sql)
		}
		if len(res.Objects) == 0 {
			t.Fatalf("Analyze(%q) Objects empty, want extracted objects", sql)
		}
	}
}

func TestTokenize_PostgresRegexAndJSONBOperators(t *testing.T) {
	pgFlags := Profile{Engine: "postgresql", Mode: "postgresql"}.Flags()
	mysqlFlags := Profile{Engine: "mysql", Mode: "mysql"}.Flags()

	pgOps := []string{"~*", "!~", "!~*", "?|", "?&", "!~~*", "!~~", "~~*", "~~"}
	for _, op := range pgOps {
		sql := "SELECT a " + op + " b"
		lex, err := Tokenize([]byte(sql), pgFlags)
		if err != nil {
			t.Fatalf("Tokenize(pg, %q) failed: %v", sql, err)
		}
		if len(lex.Tokens) != 4 || lex.Tokens[2].Kind != TokPunct || lex.Tokens[2].Text != op {
			t.Fatalf("Tokenize(pg, %q) got tokens %+v, want single TokPunct %q at index 2", sql, lex.Tokens, op)
		}
	}

	mysqlCases := []struct {
		sql  string
		want []string
	}{
		{sql: "SELECT !~1", want: []string{"select", "!", "~", "1"}},
		{sql: "SELECT a ?| 1", want: []string{"select", "a", "?", "|", "1"}},
	}
	for _, tc := range mysqlCases {
		lex, err := Tokenize([]byte(tc.sql), mysqlFlags)
		if err != nil {
			t.Fatalf("Tokenize(mysql, %q) failed: %v", tc.sql, err)
		}
		if len(lex.Tokens) != len(tc.want) {
			t.Fatalf("Tokenize(mysql, %q) got %d tokens (%+v), want %v", tc.sql, len(lex.Tokens), lex.Tokens, tc.want)
		}
		for i, w := range tc.want {
			if lex.Tokens[i].Text != w {
				t.Fatalf("Tokenize(mysql, %q) token[%d]=%q, want %q", tc.sql, i, lex.Tokens[i].Text, w)
			}
		}
	}
}
