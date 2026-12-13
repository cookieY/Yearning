package database

import (
	"context"
	"database/sql/driver"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

func TestInspectMySQLTableRollbackMetadata_MySQL57Compat(t *testing.T) {
	versions := []struct {
		name           string
		version        string
		wantVersionNum int
	}{
		{name: "mysql_5_7_44", version: "5.7.44", wantVersionNum: 50744},
		{name: "polardb_5_7_28", version: "5.7.28-PolarDB-20230101", wantVersionNum: 50728},
	}

	for _, tc := range versions {
		t.Run(tc.name, func(t *testing.T) {
			var queries []string
			pool := openClassBReplayPool("mysql", &queries, func(query string) classBReplayResponse {
				up := strings.ToUpper(query)
				switch {
				case strings.Contains(up, "SELECT VERSION()"):
					return classBReplayResponse{
						cols: []string{"VERSION()"},
						rows: [][]driver.Value{{tc.version}},
					}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.TABLES"):
					return classBReplayResponse{
						cols: []string{"table_type", "table_rows", "create_options"},
						rows: [][]driver.Value{{"BASE TABLE", int64(42), ""}},
					}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.COLUMNS"):
					return classBReplayResponse{
						cols: []string{
							"column_name", "ordinal_position", "data_type", "column_type",
							"is_nullable", "column_default", "column_key", "extra",
							"generation_expression", "column_comment",
						},
						rows: [][]driver.Value{
							{"id", int64(1), "bigint", "bigint(20)", int64(0), nil, "PRI", "auto_increment", "", ""},
							{"amount", int64(2), "int", "int(11)", int64(0), "0", "", "", "", ""},
						},
					}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.STATISTICS"):
					if strings.Contains(up, "EXPRESSION") {
						return classBReplayResponse{
							err: &mysql.MySQLError{Number: 1054, Message: "Unknown column 'expression' in 'field list'"},
						}
					}
					return classBReplayResponse{
						cols: []string{"index_name", "non_unique", "seq_in_index", "column_name", "index_type"},
						rows: [][]driver.Value{
							{"PRIMARY", int64(0), int64(1), "id", "BTREE"},
						},
					}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS"):
					if strings.Contains(up, "CHECK_CONSTRAINTS") {
						return classBReplayResponse{
							err: &mysql.MySQLError{Number: 1146, Message: "Table 'information_schema.check_constraints' doesn't exist"},
						}
					}
					return classBReplayResponse{
						cols: []string{"constraint_name", "constraint_type", "check_clause"},
						rows: [][]driver.Value{
							{"PRIMARY", "PRIMARY KEY", ""},
						},
					}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.TRIGGERS"):
					return classBReplayResponse{
						cols: []string{"cnt"},
						rows: [][]driver.Value{{int64(0)}},
					}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.REFERENTIAL_CONSTRAINTS"):
					return classBReplayResponse{
						cols: []string{"table_schema", "table_name", "constraint_name", "update_rule", "delete_rule"},
					}
				case strings.Contains(up, "SHOW CREATE TABLE"):
					return classBReplayResponse{
						cols: []string{"Table", "Create Table"},
						rows: [][]driver.Value{{"orders", "CREATE TABLE `orders` (`id` bigint NOT NULL AUTO_INCREMENT, `amount` int NOT NULL DEFAULT '0', PRIMARY KEY (`id`))"}},
					}
				default:
					t.Fatalf("unexpected query: %s", query)
					return classBReplayResponse{}
				}
			})
			defer func() { _ = pool.Close() }()

			meta, err := InspectTableRollbackMetadata(context.Background(), pool, nil, "app_db", "orders")
			if err != nil {
				t.Fatalf("InspectTableRollbackMetadata(%s) failed: %v", tc.version, err)
			}
			if !meta.Exists {
				t.Fatalf("expected table to exist")
			}
			if meta.ServerVersionNum != tc.wantVersionNum {
				t.Fatalf("ServerVersionNum = %d, want %d", meta.ServerVersionNum, tc.wantVersionNum)
			}
			if !meta.HasExplicitPrimaryKey {
				t.Fatalf("expected HasExplicitPrimaryKey=true")
			}
			if !slices.Equal(meta.IdentityKeyColumns, []string{"id"}) {
				t.Fatalf("IdentityKeyColumns = %v, want [id]", meta.IdentityKeyColumns)
			}
			if len(meta.Constraints) != 1 || meta.Constraints[0].Name != "PRIMARY" || meta.Constraints[0].Definition != "" {
				t.Fatalf("unexpected constraints: %+v", meta.Constraints)
			}
			for _, q := range queries {
				up := strings.ToUpper(q)
				if strings.Contains(up, "FROM INFORMATION_SCHEMA.STATISTICS") && strings.Contains(up, "EXPRESSION") {
					t.Fatalf("MySQL 5.7 query must not reference statistics.expression: %s", q)
				}
				if strings.Contains(up, "CHECK_CONSTRAINTS") {
					t.Fatalf("MySQL 5.7 query must not reference information_schema.check_constraints: %s", q)
				}
			}
		})
	}
}

func TestInspectMySQLTableRollbackMetadata_MySQL80AndFallback(t *testing.T) {
	t.Run("mysql_8_0_16_uses_check_constraints_and_detects_expression_index", func(t *testing.T) {
		var queries []string
		pool := openClassBReplayPool("mysql", &queries, func(query string) classBReplayResponse {
			up := strings.ToUpper(query)
			switch {
			case strings.Contains(up, "SELECT VERSION()"):
				return classBReplayResponse{cols: []string{"VERSION()"}, rows: [][]driver.Value{{"8.0.36"}}}
			case strings.Contains(up, "FROM INFORMATION_SCHEMA.TABLES"):
				return classBReplayResponse{cols: []string{"table_type", "table_rows", "create_options"}, rows: [][]driver.Value{{"BASE TABLE", int64(10), ""}}}
			case strings.Contains(up, "FROM INFORMATION_SCHEMA.COLUMNS"):
				return classBReplayResponse{
					cols: []string{
						"column_name", "ordinal_position", "data_type", "column_type",
						"is_nullable", "column_default", "column_key", "extra",
						"generation_expression", "column_comment",
					},
					rows: [][]driver.Value{
						{"id", int64(1), "bigint", "bigint", int64(0), nil, "PRI", "auto_increment", "", ""},
						{"amount", int64(2), "int", "int", int64(0), "0", "", "", "", ""},
					},
				}
			case strings.Contains(up, "FROM INFORMATION_SCHEMA.STATISTICS"):
				return classBReplayResponse{
					cols: []string{"index_name", "non_unique", "seq_in_index", "column_name", "index_type"},
					rows: [][]driver.Value{
						{"PRIMARY", int64(0), int64(1), "id", "BTREE"},
						{"idx_expr", int64(0), int64(1), nil, "BTREE"},
					},
				}
			case strings.Contains(up, "FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS"):
				if !strings.Contains(up, "CHECK_CONSTRAINTS") {
					t.Fatalf("expected check_constraints join for MySQL 8.0.36: %s", query)
				}
				return classBReplayResponse{
					cols: []string{"constraint_name", "constraint_type", "check_clause"},
					rows: [][]driver.Value{
						{"PRIMARY", "PRIMARY KEY", ""},
						{"chk_amt", "CHECK", "(`amount` > 0)"},
					},
				}
			case strings.Contains(up, "FROM INFORMATION_SCHEMA.TRIGGERS"):
				return classBReplayResponse{cols: []string{"cnt"}, rows: [][]driver.Value{{int64(0)}}}
			case strings.Contains(up, "FROM INFORMATION_SCHEMA.REFERENTIAL_CONSTRAINTS"):
				return classBReplayResponse{cols: []string{"table_schema", "table_name", "constraint_name", "update_rule", "delete_rule"}}
			case strings.Contains(up, "SHOW CREATE TABLE"):
				return classBReplayResponse{cols: []string{"Table", "Create Table"}, rows: [][]driver.Value{{"orders", "CREATE TABLE `orders` (`id` bigint PRIMARY KEY)"}}}
			default:
				return classBReplayResponse{}
			}
		})
		defer func() { _ = pool.Close() }()

		meta, err := InspectTableRollbackMetadata(context.Background(), pool, nil, "app_db", "orders")
		if err != nil {
			t.Fatalf("InspectTableRollbackMetadata(8.0.36) failed: %v", err)
		}
		if !slices.Equal(meta.IdentityKeyColumns, []string{"id"}) {
			t.Fatalf("IdentityKeyColumns = %v, want [id]", meta.IdentityKeyColumns)
		}
		if len(meta.Indexes) != 2 || meta.Indexes[1].Name != "idx_expr" || meta.Indexes[1].CreateDDL != "" {
			t.Fatalf("expected functional index idx_expr to suppress CreateDDL: %+v", meta.Indexes)
		}
		if len(meta.Constraints) != 2 || meta.Constraints[1].Definition != "(`amount` > 0)" {
			t.Fatalf("expected check_clause to be populated: %+v", meta.Constraints)
		}
	})

	for _, errNum := range []uint16{1146, 1109} {
		t.Run(fmt.Sprintf("mysql_8_0_missing_check_constraints_falls_back_%d", errNum), func(t *testing.T) {
			var sawWithCheck, sawBasic bool
			pool := openClassBReplayPool("mysql", nil, func(query string) classBReplayResponse {
				up := strings.ToUpper(query)
				switch {
				case strings.Contains(up, "SELECT VERSION()"):
					return classBReplayResponse{cols: []string{"VERSION()"}, rows: [][]driver.Value{{"8.0.32-compat"}}}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.TABLES"):
					return classBReplayResponse{cols: []string{"table_type", "table_rows", "create_options"}, rows: [][]driver.Value{{"BASE TABLE", int64(5), ""}}}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.COLUMNS"):
					return classBReplayResponse{
						cols: []string{
							"column_name", "ordinal_position", "data_type", "column_type",
							"is_nullable", "column_default", "column_key", "extra",
							"generation_expression", "column_comment",
						},
						rows: [][]driver.Value{
							{"id", int64(1), "bigint", "bigint", int64(0), nil, "PRI", "auto_increment", "", ""},
						},
					}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.STATISTICS"):
					return classBReplayResponse{
						cols: []string{"index_name", "non_unique", "seq_in_index", "column_name", "index_type"},
						rows: [][]driver.Value{{"PRIMARY", int64(0), int64(1), "id", "BTREE"}},
					}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS"):
					if strings.Contains(up, "CHECK_CONSTRAINTS") {
						sawWithCheck = true
						return classBReplayResponse{
							err: &mysql.MySQLError{Number: errNum, Message: "Unknown table 'check_constraints' in information_schema"},
						}
					}
					sawBasic = true
					return classBReplayResponse{
						cols: []string{"constraint_name", "constraint_type", "check_clause"},
						rows: [][]driver.Value{{"PRIMARY", "PRIMARY KEY", ""}},
					}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.TRIGGERS"):
					return classBReplayResponse{cols: []string{"cnt"}, rows: [][]driver.Value{{int64(0)}}}
				case strings.Contains(up, "FROM INFORMATION_SCHEMA.REFERENTIAL_CONSTRAINTS"):
					return classBReplayResponse{cols: []string{"table_schema", "table_name", "constraint_name", "update_rule", "delete_rule"}}
				case strings.Contains(up, "SHOW CREATE TABLE"):
					return classBReplayResponse{cols: []string{"Table", "Create Table"}, rows: [][]driver.Value{{"orders", "CREATE TABLE `orders` (`id` bigint PRIMARY KEY)"}}}
				default:
					return classBReplayResponse{}
				}
			})
			defer func() { _ = pool.Close() }()

			meta, err := InspectTableRollbackMetadata(context.Background(), pool, nil, "app_db", "orders")
			if err != nil {
				t.Fatalf("InspectTableRollbackMetadata fallback failed for error %d: %v", errNum, err)
			}
			if !sawWithCheck || !sawBasic {
				t.Fatalf("expected check_constraints probe (%v) followed by basic fallback (%v)", sawWithCheck, sawBasic)
			}
			if len(meta.Constraints) != 1 || meta.Constraints[0].Name != "PRIMARY" {
				t.Fatalf("unexpected fallback constraints: %+v", meta.Constraints)
			}
		})
	}
}
