package application

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/cookieY/YearningX/backend/internal/changeorder/domain"
)

type mixedKindConnector struct {
	ddlOrdinals []int32
	dmlOrdinals []int32
	queryCount  int
}

func (c *mixedKindConnector) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *mixedKindConnector) Driver() driver.Driver                        { return mixedKindDriver{} }

type mixedKindDriver struct{}

func (mixedKindDriver) Open(string) (driver.Conn, error)          { return nil, errors.New("unused") }
func (c *mixedKindConnector) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *mixedKindConnector) Close() error                        { return nil }
func (c *mixedKindConnector) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func (c *mixedKindConnector) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.queryCount++
	lq := strings.ToLower(query)
	switch {
	case strings.Contains(lq, "statement_kind = 'ddl'"):
		return &mixedKindRows{ordinals: c.ddlOrdinals}, nil
	case strings.Contains(lq, "statement_kind = 'dml'"):
		return &mixedKindRows{ordinals: c.dmlOrdinals}, nil
	default:
		return nil, errors.New("unexpected query: " + query)
	}
}

type mixedKindRows struct {
	ordinals []int32
	idx      int
}

func (r *mixedKindRows) Columns() []string { return []string{"ordinal"} }
func (r *mixedKindRows) Close() error      { return nil }
func (r *mixedKindRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.ordinals) {
		return io.EOF
	}
	dest[0] = int64(r.ordinals[r.idx])
	r.idx++
	return nil
}

func openMixedKindDB(t *testing.T, c *mixedKindConnector) *gorm.DB {
	t.Helper()
	sqlDB := sql.OpenDB(c)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(gormpostgres.New(gormpostgres.Config{Conn: sqlDB}), &gorm.Config{
		Logger: gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		t.Fatalf("gorm.Open: %v", err)
	}
	return db
}

func TestCheckSingleStatementKind(t *testing.T) {
	ctx := context.Background()
	svc := &Services{}

	t.Run("pure_dml_skips_second_probe", func(t *testing.T) {
		c := &mixedKindConnector{ddlOrdinals: nil, dmlOrdinals: []int32{1}}
		if err := svc.checkSingleStatementKind(ctx, openMixedKindDB(t, c), "run-1"); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if c.queryCount != 1 {
			t.Fatalf("expected 1 probe query for pure DML, got %d", c.queryCount)
		}
	})

	t.Run("pure_ddl_passes", func(t *testing.T) {
		c := &mixedKindConnector{ddlOrdinals: []int32{1}, dmlOrdinals: nil}
		if err := svc.checkSingleStatementKind(ctx, openMixedKindDB(t, c), "run-2"); err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if c.queryCount != 2 {
			t.Fatalf("expected 2 probe queries for pure DDL, got %d", c.queryCount)
		}
	})

	t.Run("mixed_ddl_then_dml_blocked", func(t *testing.T) {
		c := &mixedKindConnector{ddlOrdinals: []int32{1}, dmlOrdinals: []int32{2}}
		err := svc.checkSingleStatementKind(ctx, openMixedKindDB(t, c), "run-3")
		var de *domain.Error
		if !errors.As(err, &de) || de.Code != domain.CodeSubmissionGateFailed {
			t.Fatalf("got %v, want CodeSubmissionGateFailed (%d)", err, domain.CodeSubmissionGateFailed)
		}
		if !strings.Contains(de.Name, "mixed_statement_kinds") || !strings.Contains(de.Name, "#1") || !strings.Contains(de.Name, "#2") {
			t.Fatalf("unexpected error name: %q", de.Name)
		}
	})

	t.Run("mixed_dml_then_ddl_blocked_with_ordinals", func(t *testing.T) {
		c := &mixedKindConnector{ddlOrdinals: []int32{3}, dmlOrdinals: []int32{1}}
		err := svc.checkSingleStatementKind(ctx, openMixedKindDB(t, c), "run-4")
		var de *domain.Error
		if !errors.As(err, &de) || de.Code != domain.CodeSubmissionGateFailed {
			t.Fatalf("got %v, want CodeSubmissionGateFailed (%d)", err, domain.CodeSubmissionGateFailed)
		}
		if !strings.Contains(de.Name, "statement #3") || !strings.Contains(de.Name, "statement #1") {
			t.Fatalf("unexpected error name: %q", de.Name)
		}
	})
}
