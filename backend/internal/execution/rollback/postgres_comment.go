package rollback

import (
	"fmt"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/database"
	pgnode "github.com/pganalyze/pg_query_go/v6"
)

func analyzePostgresComment(schema, raw, trimmed string, stmt *pgnode.CommentStmt) (*ParsedStatement, error) {
	unsupported := &CapabilityError{Reason: "unsupported_postgres_comment_target", Message: "expected COMMENT ON TABLE or COLUMN with an optional schema"}
	parts := stmt.GetObject().GetList().GetItems()
	p := &ParsedStatement{RawSQL: raw, TrimmedSQL: trimmed, OperationType: OperationTypeDDL, Kind: KindComment, SchemaName: schema, Comment: stmt.GetComment()}
	switch stmt.GetObjtype() {
	case pgnode.ObjectType_OBJECT_COLUMN:
		if len(parts) < 2 {
			return nil, unsupported
		}
		p.ColumnName = parts[len(parts)-1].GetString_().GetSval()
		if p.ColumnName == "" {
			return nil, unsupported
		}
		parts = parts[:len(parts)-1]
	case pgnode.ObjectType_OBJECT_TABLE:
	default:
		return nil, unsupported
	}
	if len(parts) == 2 {
		p.SchemaName = parts[0].GetString_().GetSval()
		if p.SchemaName == "" {
			return nil, unsupported
		}
		p.SchemaExplicit = true
		parts = parts[1:]
	}
	if len(parts) != 1 {
		return nil, unsupported
	}
	p.TableName = parts[0].GetString_().GetSval()
	if p.TableName == "" {
		return nil, unsupported
	}
	return p, nil
}

// PostgreSQL permits quoted columns that differ only in case.
func objectComment(meta *database.TableRollbackMetadata, column string) (string, bool) {
	if meta == nil || !meta.Exists {
		return "", false
	}
	if column == "" {
		return meta.TableComment, true
	}
	for _, c := range meta.Columns {
		if c.Name == column {
			return c.Comment, true
		}
	}
	return "", false
}

func inverseComment(p *ParsedStatement, before, after *database.TableRollbackMetadata) ([]string, error) {
	old, found := objectComment(before, p.ColumnName)
	current, ok := objectComment(after, p.ColumnName)
	if !found || !ok || current != p.Comment {
		return nil, fmt.Errorf("rollback: cannot verify PostgreSQL comment change")
	}
	name := QualifiedTable("postgresql", p.SchemaName, p.TableName)
	target := "TABLE " + name
	if p.ColumnName != "" {
		target = "COLUMN " + name + "." + QuoteIdent("postgresql", p.ColumnName)
	}
	// PostgreSQL treats empty comments as NULL. Escape both backslashes and
	// quotes explicitly so the inverse is independent of standard_conforming_strings.
	literal := "NULL"
	if old != "" {
		literal = "E'" + strings.NewReplacer("\\", "\\\\", "'", "''").Replace(old) + "'"
	}
	return []string{"COMMENT ON " + target + " IS " + literal + ";"}, nil
}

func verifyCommentUnchanged(after, current *database.TableRollbackMetadata, column string) error {
	want, found := objectComment(after, column)
	got, ok := objectComment(current, column)
	if !found || !ok || got != want {
		return &ConflictError{Reason: "comment_changed", Message: "comment target missing or changed since execution"}
	}
	return nil
}
