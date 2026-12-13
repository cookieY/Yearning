package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
)

type pgIndexCatalogEntry struct {
	schema     string
	table      string
	indexName  string
	nonUnique  bool
	primary    bool
	column     string
	seq        int
	role       string
	expression bool
	indisvalid bool
	indisready bool
}

type pgIndexStubConnector struct {
	entries []pgIndexCatalogEntry
	queries *[]string
}

func (c *pgIndexStubConnector) Connect(context.Context) (driver.Conn, error) {
	return &pgIndexStubConn{entries: c.entries, queries: c.queries}, nil
}

func (c *pgIndexStubConnector) Driver() driver.Driver { return ctxStreamDriver{} }

type pgIndexStubConn struct {
	entries []pgIndexCatalogEntry
	queries *[]string
}

func (c *pgIndexStubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare unused")
}
func (c *pgIndexStubConn) Close() error              { return nil }
func (c *pgIndexStubConn) Begin() (driver.Tx, error) { return noopTx{}, nil }
func (c *pgIndexStubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return noopTx{}, nil
}
func (c *pgIndexStubConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(0), nil
}

func (c *pgIndexStubConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	*c.queries = append(*c.queries, query)
	if len(args) != 2 {
		return nil, errors.New("expected 2 query arguments")
	}
	schema, _ := args[0].Value.(string)
	table, _ := args[1].Value.(string)
	upper := strings.ToUpper(query)
	filterValid := strings.Contains(upper, "INDISVALID")
	filterReady := strings.Contains(upper, "INDISREADY")

	data := make([][]driver.Value, 0, len(c.entries))
	for _, entry := range c.entries {
		if entry.schema != schema || entry.table != table {
			continue
		}
		if filterValid && !entry.indisvalid {
			continue
		}
		if filterReady && !entry.indisready {
			continue
		}
		data = append(data, []driver.Value{
			entry.indexName,
			entry.nonUnique,
			entry.primary,
			entry.column,
			int64(entry.seq),
			entry.role,
			entry.expression,
			nil,
		})
	}
	return &ctxStreamRows{
		cols: []string{"relname", "non_unique", "indisprimary", "attname", "ord", "role", "is_expr", "prefix"},
		data: data,
	}, nil
}

func TestPostgresListIndexesSQLFiltersInvalidAndUnready(t *testing.T) {
	if got := listIndexesSQL("postgresql"); got != pgListIndexesSQL {
		t.Fatalf("listIndexesSQL(postgresql) mismatch")
	}
	whereIdx := strings.Index(strings.ToUpper(pgListIndexesSQL), "WHERE ")
	if whereIdx < 0 {
		t.Fatalf("pgListIndexesSQL missing WHERE clause: %s", pgListIndexesSQL)
	}
	whereClause := pgListIndexesSQL[whereIdx:]
	for _, want := range []string{"$1", "$2", "i.indisvalid", "i.indisready"} {
		if !strings.Contains(whereClause, want) {
			t.Fatalf("pgListIndexesSQL WHERE clause missing %q: %s", want, whereClause)
		}
	}

	// PolicyCatalog intentionally inventories all catalog identifiers (including invalid/unready
	// indexes) for privacy collision scanning and object existence, not usable-index detection.
	policySQL := postgresPolicyCatalogSQL(1)
	if strings.Contains(strings.ToLower(policySQL), "indisvalid") || strings.Contains(strings.ToLower(policySQL), "indisready") {
		t.Fatalf("postgresPolicyCatalogSQL must preserve full index identifier inventory without indisvalid/indisready filtering: %s", policySQL)
	}
}

func TestPostgresListIndexesExcludesInvalidAndUnreadyIndexes(t *testing.T) {
	var queries []string
	sqlDB := sql.OpenDB(&pgIndexStubConnector{
		queries: &queries,
		entries: []pgIndexCatalogEntry{
			{
				schema: "demo", table: "orders", indexName: "idx_valid_user_id",
				nonUnique: true, column: "user_id", seq: 1, role: "key",
				indisvalid: true, indisready: true,
			},
			{
				schema: "demo", table: "orders", indexName: "idx_invalid_concurrent",
				nonUnique: true, column: "status", seq: 1, role: "key",
				indisvalid: false, indisready: true,
			},
			{
				schema: "demo", table: "orders", indexName: "idx_unready_build",
				nonUnique: true, column: "created_at", seq: 1, role: "key",
				indisvalid: true, indisready: false,
			},
		},
	})
	t.Cleanup(func() { _ = sqlDB.Close() })

	pool := &PurposePool{engine: "postgresql", purpose: PurposeReview, db: sqlDB}
	adapter := &baseAdapter{ep: Endpoint{CompatibilityMod: "postgresql"}}
	got, err := adapter.ListIndexes(context.Background(), pool, "demo", "orders")
	if err != nil {
		t.Fatalf("ListIndexes: %v", err)
	}
	if len(queries) != 1 || queries[0] != pgListIndexesSQL {
		t.Fatalf("executed queries = %v, want [pgListIndexesSQL]", queries)
	}
	if len(got) != 1 || got[0].IndexName != "idx_valid_user_id" {
		t.Fatalf("ListIndexes returned %+v, want only idx_valid_user_id", got)
	}
	if len(got[0].ColumnNames) != 1 || got[0].ColumnNames[0] != "user_id" {
		t.Fatalf("unexpected columns on valid index: %+v", got[0].ColumnNames)
	}
}
