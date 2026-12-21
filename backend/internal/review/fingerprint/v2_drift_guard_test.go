package fingerprint

import (
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func TestV2ZeroDriftGuardCorpus(t *testing.T) {
	t.Parallel()

	cases := []struct {
		id         string
		profile    string
		sql        string
		quality    string
		kind       string
		canonical  string
		dialect    string
		shape      string
		anonymized string
	}{
		{
			id:         "select_as_alias",
			profile:    "mysql/mysql",
			sql:        "SELECT o.id, o.status AS st FROM shop.orders AS o WHERE o.id = 42",
			quality:    QualityExact,
			kind:       "select",
			canonical:  "55bc7f85e3071c147215ab1ebbfeb5a793f206358dc774be2c429d37d007b87e",
			dialect:    "dcb028d2be3251abbc9817605bb8804754697da30872b8abbbb23f65ebd46423",
			shape:      "ee955ae0d24101f01b7133260de419fb30a16e34af35df39f51051256c66b003",
			anonymized: "select alias_1 . column_1 , alias_1 . column_2 as alias_2 from schema_1 . table_1 as alias_1 where alias_1 . column_1 = :int",
		},
		{
			id:         "select_implicit_alias_join",
			profile:    "mysql/mysql",
			sql:        "SELECT o.id, c.name FROM shop.orders o INNER JOIN shop.customers c ON c.id = o.customer_id WHERE c.active = 1",
			quality:    QualityExact,
			kind:       "select",
			canonical:  "a801f279dbeb90275449dbaab477947c2a9f0bf57ad10ddf9aff96ac903706ad",
			dialect:    "6a52143e0226603fa07d5f14f6528e10a98b33adf520a30073960db378afa807",
			shape:      "cb1e034b955213b7afa6640e383dc708b1c9dd3c4bf3a28ace160e136a639521",
			anonymized: "select alias_1 . column_1 , alias_2 . column_2 from schema_1 . table_1 alias_1 inner join schema_1 . table_2 alias_2 on alias_2 . column_1 = alias_1 . column_3 where alias_2 . column_4 = :int",
		},
		{
			id:         "select_derived_as_alias",
			profile:    "mysql/mysql",
			sql:        "SELECT sub.id FROM (SELECT id FROM shop.orders WHERE status = 'paid') AS sub WHERE sub.id > 10",
			quality:    QualityExact,
			kind:       "select",
			canonical:  "7ca801a698a7e3e3baf16b19d029110e3154b93d10cd6bfb14da7e0203374015",
			dialect:    "8eeaf007219ff8e1f27049123d635eecaa1ece1fc349ba6eb5e360dffcc54578",
			shape:      "855c720d8c46bf23a98f6cc87707b4c02fbcabf13ff27b795573d188af883aa3",
			anonymized: "select alias_1 . column_1 from ( select column_1 from schema_1 . table_1 where column_2 = :string ) as alias_1 where alias_1 . column_1 > :int",
		},
		{
			id:         "select_derived_quoted_keyword_alias",
			profile:    "mysql/mysql",
			sql:        "SELECT `update`.id FROM (SELECT id FROM shop.orders) AS `update`",
			quality:    QualityExact,
			kind:       "select",
			canonical:  "0b8f79767e4d08abc6b58bb35dd848f8bdf060c276fd9ebc4353e6a7555fbb39",
			dialect:    "c10bae23c94d0d5cf7aead897af11a8a51eda8275b2609da3da60b450fa2cf2b",
			shape:      "113df177b30657a14197b36346a4c873d084fee45b68a05dce1ec808379a1a96",
			anonymized: "select alias_1 . column_1 from ( select column_1 from schema_1 . table_1 ) as alias_1",
		},
		{
			id:         "select_with_cte",
			profile:    "mysql/mysql",
			sql:        "WITH recent AS (SELECT id FROM shop.orders WHERE id > 10) SELECT r.id FROM recent AS r",
			quality:    QualityExact,
			kind:       "select",
			canonical:  "37fc2bcc5acdadf2f907a35416293fdccc428fd1f8e6df716b7c2d55e79a1879",
			dialect:    "fa558cb3bf45095847d69fb76ade411fa32640fc4e7b419e7b5d0e5426e10b69",
			shape:      "d0a6daadd74fb224d1b6bd6617b9b5c5d480986044fddf564f9b23f7466b4d89",
			anonymized: "with cte_1 as ( select column_1 from schema_1 . table_1 where column_1 > :int ) select alias_1 . column_1 from cte_1 as alias_1",
		},
		{
			id:         "update_as_alias",
			profile:    "mysql/mysql",
			sql:        "UPDATE shop.orders AS o SET o.status = 'done' WHERE o.id = 1",
			quality:    QualityExact,
			kind:       "update",
			canonical:  "48d8c22347640f4e9acd1f44464f06ab3ff4cb29e7532a84ae6a96c763c39365",
			dialect:    "10e91a4aa2843f9a97393af203d33ce27073f77af24aa493688534de62328649",
			shape:      "02fc43c55b62c2d8d315b5e0aa9fb0e5b6bcf68b51aed61b745ca944c1a5fb38",
			anonymized: "update schema_1 . table_1 as alias_1 set alias_1 . column_1 = :string where alias_1 . column_2 = :int",
		},
		{
			id:         "delete_as_alias",
			profile:    "mysql/mysql",
			sql:        "DELETE FROM shop.orders AS o WHERE o.id = 1",
			quality:    QualityExact,
			kind:       "delete",
			canonical:  "5148fb38c8722328e1f9708e5fc3adec13280af69d40fcdfe87b8ef0e5ccc28f",
			dialect:    "aed6a568cdc67013621bd63428606d6a63139a1ee9aad45753507929ae5d785b",
			shape:      "1f1654f0a0b83be657a62b5546eb690b898f386cf8bf5abc86a84eaaee00b7d1",
			anonymized: "delete from schema_1 . table_1 as alias_1 where alias_1 . column_1 = :int",
		},
		{
			id:         "insert_as_alias",
			profile:    "postgresql/postgresql",
			sql:        "INSERT INTO shop.orders AS o (id, status) VALUES (1, 'new')",
			quality:    QualityExact,
			kind:       "insert",
			canonical:  "b51cdb0ee7394b70ee8c3345814fde82806a523b69be32a07b9d229e2a559acb",
			dialect:    "e9aad53796fc4d85e39fbd5f6875060386c0c2cc54ac78c9ac7db9304ad28baa",
			shape:      "c5b511e52f9a1c1935e39627869d6bae13fd30807a9670ea3f85aa84082cb031",
			anonymized: "insert into schema_1 . table_1 as alias_1 ( column_1 , column_2 ) values ( :int , :string ) [1]",
		},
		{
			id:         "merge_as_alias",
			profile:    "postgresql/postgresql",
			sql:        "MERGE INTO shop.orders AS t USING shop.staging AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET status = s.status",
			quality:    QualityExact,
			kind:       "merge",
			canonical:  "f0eed1e0d2a9657152aa5bdc15f5f7c3356eb23d7d093593de390207a94c5ec2",
			dialect:    "ba714dd89d9f1f20cb90b97ac75cd4ac7db046496eca938dcd7047fdf883c4b5",
			shape:      "9e81c1ebea99167d2959f65f3ace8a802e29ac16ef56a6941e689a1bc15b0875",
			anonymized: "merge into schema_1 . table_1 as alias_1 using schema_1 . table_2 as alias_2 on alias_1 . column_1 = alias_2 . column_1 when matched then update set column_2 = alias_2 . column_2",
		},
		{
			id:         "create_table_plain",
			profile:    "mysql/mysql",
			sql:        "CREATE TABLE shop.shipments (id BIGINT PRIMARY KEY, order_id BIGINT NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4",
			quality:    QualityExact,
			kind:       "create",
			canonical:  "3dc787c957b2eaad2e285d2bc6ad6c7f51c17608f21cd24757f976254c0165b0",
			dialect:    "cfe22d2455ab780ea706193c7d79a5533ca2e7a5dd9288684758c3a15453579d",
			shape:      "161abe0c0936a611a65d6fdac7d1049548a6ef35dc44cb5980f1b93d7c922af9",
			anonymized: "create table schema_1 . table_1 ( column_1 bigint primary key , column_2 bigint not :null ) engine = innodb default charset = utf8mb4",
		},
		{
			id:         "create_table_like",
			profile:    "mysql/mysql",
			sql:        "CREATE TABLE shop.orders_copy LIKE shop.orders",
			quality:    QualityExact,
			kind:       "create",
			canonical:  "f35c17170e88bb64d740f8b29c77c4879093f0aaecc548a9b480c7f77b9fc663",
			dialect:    "694e1d3c67e03d1121b1841fa92a17b7d39eaea0781a4bc7c1bd107e40b44cbf",
			shape:      "85123fff74459d22f792d4cfcd127b4bf5adb5ff7186f7bc45ba7682d4c50b5c",
			anonymized: "create table schema_1 . table_1 like schema_1 . table_2",
		},
		{
			id:         "create_index",
			profile:    "mysql/mysql",
			sql:        "CREATE INDEX idx_orders_status ON shop.orders (status)",
			quality:    QualityExact,
			kind:       "create",
			canonical:  "630d68eb39afff2873066b463739b8c420fc8d860867827e75dab541b4955b23",
			dialect:    "87102d09d3c5cec3cf2610696b827765cc1ee3768061f76d4ccb5c702b4d98e9",
			shape:      "5c81bbd6003e18854e336252baed50a6b6804bbc4d8c0064f756134849ad8550",
			anonymized: "create index index_1 on schema_1 . table_1 ( column_1 )",
		},
		{
			id:         "create_view_with_columns",
			profile:    "mysql/mysql",
			sql:        "CREATE OR REPLACE VIEW shop.v_active_orders (id, status, amount) AS SELECT * FROM shop.orders WHERE status = 'active'",
			quality:    QualityExact,
			kind:       "create",
			canonical:  "030a253ef54de03f3144c798130e7cda343010f8318e0c14bd032b6932d5fa57",
			dialect:    "0230c8946611efd4a44298307ca00e5b8947b761f4a8b1ac4cb978923968dfc4",
			shape:      "2d61908f9f180984505dc46495938e0bcac8a907429805f8906bc9188ffa456c",
			anonymized: "create or replace view schema_1 . table_1 ( column_1 , column_2 , column_3 ) as select * from schema_1 . table_2 where column_2 = :string",
		},
		{
			id:         "alter_table_rename_to",
			profile:    "mysql/mysql",
			sql:        "ALTER TABLE shop.orders RENAME TO shop.orders_v2",
			quality:    QualityExact,
			kind:       "alter",
			canonical:  "71df820c2677df829e1fd745b246c688ef3ae5d141f22c776b1d1120575d726c",
			dialect:    "b77a2c5ef0fc4f524c4e39987596e31212e931c44b2805bc9ea656e666c275dc",
			shape:      "376c27304963167908ad2ce72fc73b5528d5df8f320ac5e65c87014113a42722",
			anonymized: "alter table schema_1 . table_1 rename ident_1 schema_1 . table_2",
		},
		{
			id:         "drop_table",
			profile:    "mysql/mysql",
			sql:        "DROP TABLE IF EXISTS shop.tmp_orders",
			quality:    QualityExact,
			kind:       "drop",
			canonical:  "613b9f95551bf6c8a26514f2e68c2cd72547a556afcec23e2c9450ad9297d04d",
			dialect:    "971397436f1c9709a48d01cb35f57890bd6341cca051233ea57a6e89bffa5225",
			shape:      "f060bc9fe874bb40676ced34796e95aaea510d1673286f42842a917849652987",
			anonymized: "drop table ident_1 exists schema_1 . table_1",
		},
		{
			id:         "truncate_table",
			profile:    "mysql/mysql",
			sql:        "TRUNCATE TABLE shop.staging_events",
			quality:    QualityExact,
			kind:       "truncate",
			canonical:  "2469a6cd966b4d5c42d17f8bbb61f363b09b3b2ec65111a715f704b14e7d907f",
			dialect:    "99cb9de863d2c24c25e7f81a479f589d9b6ca25c5e0ced0d9168c5a382fbd4bf",
			shape:      "c94b19468c62ecbb60e2ac60d2e1f8ebd4562f1ffe79a46175f9412789df4b55",
			anonymized: "truncate table schema_1 . table_1",
		},
	}

	e := testEngine(t)
	for _, tc := range cases {
		tc := tc
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			profile, err := ParseProfile(tc.profile)
			if err != nil {
				t.Fatalf("ParseProfile(%q): %v", tc.profile, err)
			}
			res, err := e.Analyze(profile, []byte(tc.sql), privacy.NewRunMapper())
			if err != nil {
				t.Fatalf("Analyze(%q): %v", tc.id, err)
			}
			if res.Quality != tc.quality {
				t.Fatalf("quality = %q, want %q", res.Quality, tc.quality)
			}
			if res.StatementKind != tc.kind {
				t.Fatalf("kind = %q, want %q", res.StatementKind, tc.kind)
			}
			if res.CanonicalFingerprintHMAC != tc.canonical {
				t.Fatalf("canonical hash drifted:\n got  %s\n want %s", res.CanonicalFingerprintHMAC, tc.canonical)
			}
			if res.DialectFingerprintHMAC != tc.dialect {
				t.Fatalf("dialect hash drifted:\n got  %s\n want %s", res.DialectFingerprintHMAC, tc.dialect)
			}
			if res.ExecutionShapeHMAC != tc.shape {
				t.Fatalf("shape hash drifted:\n got  %s\n want %s", res.ExecutionShapeHMAC, tc.shape)
			}
			if res.AnonymizedSQL != tc.anonymized {
				t.Fatalf("anonymized SQL drifted:\n got  %q\n want %q", res.AnonymizedSQL, tc.anonymized)
			}
		})
	}
}

func TestV2FixedRenameViewAndCTAS(t *testing.T) {
	t.Parallel()

	e := testEngine(t)
	mysqlProfile := Profile{Engine: "mysql", Mode: "mysql"}

	t.Run("rename_cross_db", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("RENAME TABLE shop.orders_old TO archive.orders_old"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze failed: %v", err)
		}
		if res.Quality != QualityExact {
			t.Fatalf("quality = %q, want %q", res.Quality, QualityExact)
		}
		if res.StatementKind != "rename" {
			t.Fatalf("kind = %q, want rename", res.StatementKind)
		}
		if !res.MetadataContextComplete {
			t.Fatal("expected MetadataContextComplete=true for RENAME TABLE")
		}
		if res.AnonymizedSQL != "rename table schema_1 . table_1 to schema_2 . table_1" {
			t.Fatalf("anonymized SQL = %q", res.AnonymizedSQL)
		}
		var hasTarget, hasDefine bool
		for _, obj := range res.Objects {
			if obj.Kind == "table" && obj.Relation == RelationTarget && obj.SchemaToken == "schema_1" {
				hasTarget = true
			}
			if obj.Kind == "table" && obj.Relation == RelationDefine && obj.SchemaToken == "schema_2" {
				hasDefine = true
			}
		}
		if !hasTarget || !hasDefine {
			t.Fatalf("expected target (schema_1) and define (schema_2) tables, got %+v", res.Objects)
		}
	})

	t.Run("rename_same_db_unqualified", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("RENAME TABLE orders_old TO orders_archive"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze failed: %v", err)
		}
		if res.Quality != QualityExact || res.StatementKind != "rename" || !res.MetadataContextComplete {
			t.Fatalf("unexpected result: quality=%q kind=%q complete=%v", res.Quality, res.StatementKind, res.MetadataContextComplete)
		}
		if res.AnonymizedSQL != "rename table table_1 to table_2" {
			t.Fatalf("anonymized SQL = %q", res.AnonymizedSQL)
		}
		var hasTarget, hasDefine bool
		for _, obj := range res.Objects {
			if obj.Kind == "table" && obj.Relation == RelationTarget && obj.Token == "table_1" {
				hasTarget = true
			}
			if obj.Kind == "table" && obj.Relation == RelationDefine && obj.Token == "table_2" {
				hasDefine = true
			}
		}
		if !hasTarget || !hasDefine {
			t.Fatalf("expected table_1 target and table_2 define, got %+v", res.Objects)
		}
	})

	t.Run("rename_multi_pair", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("RENAME TABLE shop.a TO shop.b, shop.c TO archive.d"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze failed: %v", err)
		}
		if res.Quality != QualityExact || res.StatementKind != "rename" || !res.MetadataContextComplete {
			t.Fatalf("unexpected result: quality=%q kind=%q complete=%v", res.Quality, res.StatementKind, res.MetadataContextComplete)
		}
		var targets, defines int
		for _, obj := range res.Objects {
			if obj.Kind == "table" && obj.Relation == RelationTarget {
				targets++
			}
			if obj.Kind == "table" && obj.Relation == RelationDefine {
				defines++
			}
		}
		if targets != 2 || defines != 2 {
			t.Fatalf("expected 2 target and 2 define tables, got targets=%d defines=%d (%+v)", targets, defines, res.Objects)
		}
	})

	t.Run("rename_user_fallback", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("RENAME USER 'old'@'localhost' TO 'new'@'localhost'"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze failed: %v", err)
		}
		if res.Quality != QualityLexer || res.MetadataContextComplete || len(res.Objects) != 0 {
			t.Fatalf("expected compatible_lexer fallback for RENAME USER, got quality=%q complete=%v objects=%d",
				res.Quality, res.MetadataContextComplete, len(res.Objects))
		}
	})

	t.Run("rename_malformed_fallback", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("RENAME TABLE shop.a"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze failed: %v", err)
		}
		if res.Quality != QualityLexer || res.MetadataContextComplete || len(res.Objects) != 0 {
			t.Fatalf("expected compatible_lexer fallback for malformed RENAME TABLE, got quality=%q complete=%v objects=%d",
				res.Quality, res.MetadataContextComplete, len(res.Objects))
		}
	})

	t.Run("bare_create_view", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("CREATE OR REPLACE VIEW shop.v_active_orders AS SELECT * FROM shop.orders WHERE status = 'active'"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze failed: %v", err)
		}
		if res.Quality != QualityExact || res.StatementKind != "create" {
			t.Fatalf("unexpected quality/kind: %q/%q", res.Quality, res.StatementKind)
		}
		if res.MetadataContextComplete {
			t.Fatal("expected MetadataContextComplete=false for CREATE VIEW")
		}
		if res.Validity.Complete || res.Validity.Unsupported != "unsupported_view" {
			t.Fatalf("unexpected validity: %+v", res.Validity)
		}
	})

	t.Run("bare_create_view_with", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("CREATE VIEW shop.v_recent AS WITH recent AS (SELECT id FROM shop.orders) SELECT id FROM recent"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze failed: %v", err)
		}
		if res.Quality != QualityExact || res.StatementKind != "create" || res.MetadataContextComplete {
			t.Fatalf("unexpected result: quality=%q kind=%q complete=%v", res.Quality, res.StatementKind, res.MetadataContextComplete)
		}
		if res.Validity.Unsupported != "unsupported_view" {
			t.Fatalf("unexpected validity: %+v", res.Validity)
		}
	})

	t.Run("ctas_select_star", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("CREATE TABLE shop.orders_bak AS SELECT * FROM shop.orders WHERE status = 'paid'"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze failed: %v", err)
		}
		if res.Quality != QualityExact || res.StatementKind != "create" || !res.MetadataContextComplete {
			t.Fatalf("unexpected result: quality=%q kind=%q complete=%v", res.Quality, res.StatementKind, res.MetadataContextComplete)
		}
		if res.Validity.Complete || res.Validity.Unsupported != "create_table_as_select" {
			t.Fatalf("unexpected validity: %+v", res.Validity)
		}
		if res.AnonymizedSQL != "create table schema_1 . table_1 as select * from schema_1 . table_2 where column_1 = :string" {
			t.Fatalf("anonymized SQL = %q", res.AnonymizedSQL)
		}
		var hasDefine, hasRead bool
		for _, obj := range res.Objects {
			if obj.Kind == "table" && obj.Relation == RelationDefine {
				hasDefine = true
			}
			if obj.Kind == "table" && obj.Relation == RelationRead {
				hasRead = true
			}
		}
		if !hasDefine || !hasRead {
			t.Fatalf("expected defined target table and read source table, got %+v", res.Objects)
		}
	})

	t.Run("ctas_nested_select", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("CREATE TABLE shop.orders_bak AS SELECT sub.id FROM (SELECT id FROM shop.orders WHERE status = 'paid') AS sub"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze nested CTAS failed: %v", err)
		}
		if res.Quality != QualityExact || res.StatementKind != "create" {
			t.Fatalf("unexpected quality/kind: %q/%q", res.Quality, res.StatementKind)
		}
		if res.Validity.Complete || res.Validity.Unsupported != "create_table_as_select" {
			t.Fatalf("unexpected validity: %+v", res.Validity)
		}
	})

	t.Run("ctas_with_options_and_select", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("CREATE TABLE shop.orders_bak (id BIGINT NOT NULL) ENGINE=InnoDB AS SELECT id FROM shop.orders"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze CTAS with options failed: %v", err)
		}
		if res.Quality != QualityExact || res.StatementKind != "create" || res.Validity.Unsupported != "create_table_as_select" {
			t.Fatalf("unexpected result: quality=%q kind=%q validity=%+v", res.Quality, res.StatementKind, res.Validity)
		}
	})

	t.Run("ctas_with", func(t *testing.T) {
		t.Parallel()
		res, err := e.Analyze(mysqlProfile, []byte("CREATE TABLE shop.orders_bak AS WITH recent AS (SELECT id FROM shop.orders) SELECT id FROM recent"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze CTAS WITH failed: %v", err)
		}
		if res.Quality != QualityExact || res.StatementKind != "create" {
			t.Fatalf("unexpected quality/kind: %q/%q", res.Quality, res.StatementKind)
		}
		if res.Validity.Complete || res.Validity.Unsupported != "create_table_as_select" {
			t.Fatalf("unexpected validity: %+v", res.Validity)
		}
	})
}
