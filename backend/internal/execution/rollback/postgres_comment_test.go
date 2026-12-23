package rollback

import (
	"testing"

	"github.com/cookieY/YearningX/backend/internal/database"
)

func TestPostgresCommentRollback(t *testing.T) {
	for _, tc := range []struct{ sql, column, old, after, inverse string }{
		{"COMMENT ON TABLE demo IS 'new'", "", "", "new", "COMMENT ON TABLE \"public\".\"demo\" IS NULL;"},
		{"COMMENT ON COLUMN public.demo.\"Id\" IS NULL", "Id", "O'Brien\\data", "", "COMMENT ON COLUMN \"public\".\"demo\".\"Id\" IS E'O''Brien\\\\data';"},
		{"COMMENT ON COLUMN public.demo.id IS 'x'", "id", "", "x", "COMMENT ON COLUMN \"public\".\"demo\".\"id\" IS NULL;"},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			p, err := AnalyzeStatement("postgresql", "public", tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			if p.Kind != KindComment || p.OperationType != OperationTypeDDL || p.SchemaName != "public" || p.TableName != "demo" || p.ColumnName != tc.column || p.Comment != tc.after {
				t.Fatalf("unexpected target: %+v", p)
			}
			snapshot := func(value string) *database.TableRollbackMetadata {
				m := &database.TableRollbackMetadata{Exists: true}
				if tc.column == "" {
					m.TableComment = value
				} else {
					m.Columns = []database.RollbackColumnMeta{{Name: "ID", Comment: "other"}, {Name: tc.column, Comment: value}}
				}
				return m
			}
			before, after := snapshot(tc.old), snapshot(tc.after)
			inv, err := verifyDiffAndGenerateInverseDDL("postgresql", p, before, after)
			if err != nil || len(inv) != 1 || inv[0] != tc.inverse {
				t.Fatalf("got %q, %v", inv, err)
			}
			rev, err := AnalyzeStatement("postgresql", "public", inv[0])
			if err != nil || rev.Comment != tc.old || rev.ColumnName != tc.column {
				t.Fatalf("inverse did not round trip: %+v %v", rev, err)
			}
			if err := verifyCommentUnchanged(after, snapshot(tc.after), tc.column); err != nil {
				t.Fatal(err)
			}
			for _, changed := range []*database.TableRollbackMetadata{snapshot("changed"), nil, {}} {
				if verifyCommentUnchanged(after, changed, tc.column) == nil {
					t.Fatal("accepted drift")
				}
				if _, err := inverseComment(p, before, changed); err == nil {
					t.Fatal("accepted unverified post-image")
				}
			}
		})
	}
	for _, sql := range []string{"COMMENT ON INDEX idx IS 'no'", "COMMENT ON SCHEMA public IS 'no'", "COMMENT ON TABLE db.public.demo IS 'no'"} {
		if _, err := AnalyzeStatement("postgresql", "public", sql); err == nil {
			t.Errorf("unexpected support: %s", sql)
		}
	}
}
