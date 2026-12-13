package application

import (
	"fmt"
	"strings"

	"github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/mysql"
	_ "github.com/pingcap/tidb/pkg/parser/test_driver"
)

func preferMySQLParser(sql string) bool {
	if strings.ContainsRune(sql, '`') {
		return true
	}
	low := strings.ToLower(sql)
	for _, marker := range []string{
		"auto_increment",
		"unsigned",
		"engine=",
		"engine =",
		"default charset",
		"character set",
		"collate=",
		"collate =",
		"modify ",
		"change ",
		"rename table",
		" comment '",
		" comment='",
	} {
		if strings.Contains(low, marker) {
			return true
		}
	}
	return false
}

func parseTiDBSingleStmt(sql string) (ast.StmtNode, bool) {
	p := parser.New()
	stmts, _, err := p.ParseSQL(sql)
	if err != nil || len(stmts) != 1 || stmts[0] == nil {
		return nil, false
	}
	return stmts[0], true
}

// extractDDLStmtFactsAST extracts structural DDL statistics via dialect-native AST
// parsers (TiDB parser for MySQL, libpg_query for PostgreSQL), avoiding fragile regexes
// on quoted identifiers, UNLOGGED/TEMPORARY qualifiers, and comment literals.
func extractDDLStmtFactsAST(sql []byte, op string) (stmtFacts, bool) {
	s := strings.TrimSpace(string(sql))
	if s == "" {
		return stmtFacts{}, false
	}
	if preferMySQLParser(s) {
		if node, ok := parseTiDBSingleStmt(s); ok {
			if f, matched := extractMySQLDDLFactsFromNode(node, sql, op); matched {
				return f, true
			}
		}
		if node, ok := parsePGSingleStmt(s); ok {
			if f, matched := extractPGDDLFactsFromNode(node, sql, op); matched {
				return f, true
			}
		}
		return stmtFacts{}, false
	}
	if node, ok := parsePGSingleStmt(s); ok {
		if f, matched := extractPGDDLFactsFromNode(node, sql, op); matched {
			return f, true
		}
	}
	if node, ok := parseTiDBSingleStmt(s); ok {
		if f, matched := extractMySQLDDLFactsFromNode(node, sql, op); matched {
			return f, true
		}
	}
	return stmtFacts{}, false
}

func applyControlledCharsetAndCollation(f *stmtFacts, sql []byte) {
	s := string(sql)
	charset, charsetComplete := controlledDDLWord(sql, false, len(reCharset.FindAllStringSubmatch(s, -1)) > 0)
	collation, collationComplete := controlledDDLWord(sql, true, len(reCollation.FindAllStringSubmatch(s, -1)) > 0)
	if charsetComplete {
		f.set("ddl_charset", charset)
	} else if len(reCharset.FindAllStringSubmatch(s, -1)) > 0 {
		f.set("ddl_charset_status", "unknown")
		f.incomplete = true
	}
	if collationComplete {
		f.set("ddl_collation", collation)
	} else if len(reCollation.FindAllStringSubmatch(s, -1)) > 0 {
		f.set("ddl_collation_status", "unknown")
		f.incomplete = true
	}
	if f.incomplete {
		f.set("metadata_context_complete", false)
	}
}

func isValidIndexNamePrefix(name string) bool {
	low := strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(low, "idx_") || strings.HasPrefix(low, "uniq_")
}

func initCreateIndexFacts(f *stmtFacts, idxName string, parts int) {
	if parts < 1 {
		parts = 1
	}
	unnamed := int64(0)
	prefixOK := true
	if idxName == "" {
		unnamed = 1
	} else if !isValidIndexNamePrefix(idxName) {
		prefixOK = false
	}
	f.set("ddl_has_primary_key", false)
	f.set("ddl_has_foreign_key", false)
	f.set("ddl_has_partition", false)
	f.set("ddl_table_comment_present", false)
	f.set("ddl_has_float_double", false)
	f.set("ddl_has_special_type", false)
	f.set("ddl_column_comment_count", int64(0))
	f.set("ddl_column_count", int64(0))
	f.set("ddl_not_null_count", int64(0))
	f.set("ddl_default_count", int64(0))
	f.set("ddl_index_count", int64(1))
	f.set("ddl_index_max_key_parts", int64(parts))
	f.set("ddl_index_unnamed_count", unnamed)
	f.set("ddl_index_prefix_conformant", prefixOK)
	f.set("ddl_max_char_length", int64(0))
	f.set("ddl_max_varchar_length", int64(0))
}

// ---- MySQL (TiDB Parser AST) ----

func extractMySQLDDLFactsFromNode(node ast.StmtNode, rawSQL []byte, op string) (stmtFacts, bool) {
	var f stmtFacts
	switch stmt := node.(type) {
	case *ast.CreateViewStmt:
		f.set("ddl_is_create_view", true)
		f.set("ddl_view_select_star", mysqlSelectHasWildcard(stmt.Select))
		return f, true
	case *ast.CreateIndexStmt:
		initCreateIndexFacts(&f, stmt.IndexName, len(stmt.IndexPartSpecifications))
		return f, true
	case *ast.DropDatabaseStmt:
		f.set("ddl_drop_target", "database")
		return f, true
	case *ast.DropTableStmt:
		if stmt.IsView {
			f.set("ddl_drop_target", "view")
		} else {
			f.set("ddl_drop_target", "table")
		}
		return f, true
	case *ast.DropIndexStmt:
		f.set("ddl_drop_target", "index")
		return f, true
	case *ast.DropProcedureStmt:
		f.set("ddl_drop_target", "procedure")
		return f, true
	case *ast.DropSequenceStmt:
		f.set("ddl_drop_target", "other")
		return f, true
	case *ast.RenameTableStmt:
		f.set("ddl_is_rename_table", true)
		acrossDB := false
		for _, pair := range stmt.TableToTables {
			if pair == nil || pair.OldTable == nil || pair.NewTable == nil {
				continue
			}
			oldSchema := pair.OldTable.Schema.L
			newSchema := pair.NewTable.Schema.L
			if oldSchema != "" && newSchema != "" && oldSchema != newSchema {
				acrossDB = true
				break
			}
		}
		f.set("ddl_across_db_rename", acrossDB)
		return f, true
	case *ast.AlterTableStmt:
		altersType := false
		changesPos := false
		for _, spec := range stmt.Specs {
			if spec == nil {
				continue
			}
			switch spec.Tp {
			case ast.AlterTableModifyColumn, ast.AlterTableChangeColumn:
				altersType = true
			}
			if spec.Position != nil && (spec.Position.Tp == ast.ColumnPositionFirst || spec.Position.Tp == ast.ColumnPositionAfter) {
				changesPos = true
			}
		}
		f.set("ddl_alters_column_type", altersType)
		f.set("ddl_changes_column_position", changesPos)
		return f, true
	case *ast.CreateTableStmt:
		extractMySQLCreateTableFacts(&f, stmt, rawSQL)
		return f, true
	default:
		if op == "truncate" {
			return stmtFacts{}, true
		}
		return stmtFacts{}, false
	}
}

type wildcardFinder struct{ found bool }

func (w *wildcardFinder) Enter(in ast.Node) (ast.Node, bool) {
	if _, ok := in.(*ast.WildCardField); ok {
		w.found = true
		return in, true
	}
	return in, false
}

func (w *wildcardFinder) Leave(in ast.Node) (ast.Node, bool) {
	return in, !w.found
}

func mysqlSelectHasWildcard(node ast.Node) bool {
	if node == nil {
		return false
	}
	w := &wildcardFinder{}
	node.Accept(w)
	return w.found
}

func isMySQLIntegerTypeCode(tp byte) bool {
	switch tp {
	case mysql.TypeTiny, mysql.TypeShort, mysql.TypeInt24, mysql.TypeLong, mysql.TypeLonglong:
		return true
	}
	return false
}

func isMySQLSpecialTypeCode(tp byte) bool {
	switch tp {
	case mysql.TypeTinyBlob, mysql.TypeBlob, mysql.TypeMediumBlob, mysql.TypeLongBlob,
		mysql.TypeJSON, mysql.TypeEnum, mysql.TypeSet, mysql.TypeGeometry:
		return true
	}
	return false
}

func mysqlColOptionCommentPresent(opt *ast.ColumnOption) bool {
	if opt == nil || opt.Expr == nil {
		return false
	}
	if ve, ok := opt.Expr.(ast.ValueExpr); ok {
		return fmt.Sprint(ve.GetValue()) != ""
	}
	return true
}

type mysqlCreateTableAcc struct {
	tableComment   bool
	hasAutoInc     bool
	hasAutoIncInit bool
	autoIncInitOne bool
	colComments    int64
	notNullCount   int64
	defaultCount   int64
	maxChar        int64
	maxVarChar     int64
	hasFloatDouble bool
	hasSpecial     bool
	hasPK          bool
	autoIncUnsign  bool
	pkColName      string
	indexCount     int64
	maxParts       int64
	unnamedCount   int64
	prefixOK       bool
	hasFK          bool
	colByLower     map[string]*ast.ColumnDef
}

func scanMySQLTableOptions(acc *mysqlCreateTableAcc, options []*ast.TableOption) {
	for _, opt := range options {
		if opt == nil {
			continue
		}
		switch opt.Tp {
		case ast.TableOptionComment:
			acc.tableComment = acc.tableComment || opt.StrValue != ""
		case ast.TableOptionAutoIncrement:
			acc.hasAutoIncInit = true
			acc.autoIncInitOne = opt.UintValue == 1
		}
	}
}

func scanMySQLColumnType(acc *mysqlCreateTableAcc, col *ast.ColumnDef) {
	if col.Tp == nil {
		return
	}
	switch col.Tp.GetType() {
	case mysql.TypeFloat, mysql.TypeDouble:
		acc.hasFloatDouble = true
	case mysql.TypeString:
		if flen := int64(col.Tp.GetFlen()); flen > acc.maxChar {
			acc.maxChar = flen
		}
	case mysql.TypeVarchar:
		if flen := int64(col.Tp.GetFlen()); flen > acc.maxVarChar {
			acc.maxVarChar = flen
		}
	}
	if isMySQLSpecialTypeCode(col.Tp.GetType()) {
		acc.hasSpecial = true
	}
}

func scanMySQLColumnOptions(acc *mysqlCreateTableAcc, col *ast.ColumnDef) {
	var colAutoInc, colComment, colNotNull, colDefault, colPK bool
	for _, opt := range col.Options {
		if opt == nil {
			continue
		}
		switch opt.Tp {
		case ast.ColumnOptionAutoIncrement:
			colAutoInc, acc.hasAutoInc = true, true
		case ast.ColumnOptionComment:
			colComment = colComment || mysqlColOptionCommentPresent(opt)
		case ast.ColumnOptionNotNull:
			colNotNull = true
		case ast.ColumnOptionDefaultValue:
			colDefault = true
		case ast.ColumnOptionPrimaryKey:
			colPK = true
		}
	}
	if colComment {
		acc.colComments++
	}
	if colNotNull {
		acc.notNullCount++
	}
	if colDefault {
		acc.defaultCount++
	}
	if colAutoInc && col.Tp != nil && mysql.HasUnsignedFlag(col.Tp.GetFlag()) {
		acc.autoIncUnsign = true
	}
	if colPK {
		acc.hasPK = true
		if acc.pkColName == "" {
			acc.pkColName = col.Name.Name.O
		}
	}
}

func scanMySQLTableConstraints(acc *mysqlCreateTableAcc, constraints []*ast.Constraint) {
	for _, c := range constraints {
		if c == nil {
			continue
		}
		switch c.Tp {
		case ast.ConstraintForeignKey:
			acc.hasFK = true
		case ast.ConstraintPrimaryKey:
			acc.hasPK = true
			acc.indexCount++
			if parts := int64(len(c.Keys)); parts > acc.maxParts {
				acc.maxParts = parts
			}
			if acc.pkColName == "" && len(c.Keys) > 0 && c.Keys[0].Column != nil {
				acc.pkColName = c.Keys[0].Column.Name.O
			}
		case ast.ConstraintUniq, ast.ConstraintUniqKey, ast.ConstraintUniqIndex,
			ast.ConstraintKey, ast.ConstraintIndex, ast.ConstraintFulltext:
			acc.indexCount++
			if parts := int64(len(c.Keys)); parts > acc.maxParts {
				acc.maxParts = parts
			}
			if strings.TrimSpace(c.Name) == "" {
				acc.unnamedCount++
			} else if !isValidIndexNamePrefix(c.Name) {
				acc.prefixOK = false
			}
		}
	}
}

func extractMySQLCreateTableFacts(f *stmtFacts, ct *ast.CreateTableStmt, rawSQL []byte) {
	acc := mysqlCreateTableAcc{
		prefixOK:   true,
		colByLower: make(map[string]*ast.ColumnDef, len(ct.Cols)),
	}
	scanMySQLTableOptions(&acc, ct.Options)
	for _, col := range ct.Cols {
		if col == nil || col.Name == nil {
			continue
		}
		acc.colByLower[col.Name.Name.L] = col
		scanMySQLColumnType(&acc, col)
		scanMySQLColumnOptions(&acc, col)
	}
	if acc.hasPK {
		acc.indexCount = 1
		acc.maxParts = 1
	}
	scanMySQLTableConstraints(&acc, ct.Constraints)

	f.set("ddl_has_primary_key", acc.hasPK)
	f.set("ddl_has_foreign_key", acc.hasFK)
	f.set("ddl_has_partition", ct.Partition != nil)
	f.set("ddl_table_comment_present", acc.tableComment)
	f.set("ddl_has_float_double", acc.hasFloatDouble)
	f.set("ddl_has_special_type", acc.hasSpecial)
	f.set("ddl_column_comment_count", acc.colComments)
	f.set("ddl_column_count", int64(len(ct.Cols)))
	f.set("ddl_not_null_count", acc.notNullCount)
	f.set("ddl_default_count", acc.defaultCount)
	f.set("ddl_index_count", acc.indexCount)
	f.set("ddl_index_max_key_parts", acc.maxParts)
	f.set("ddl_index_unnamed_count", acc.unnamedCount)
	f.set("ddl_index_prefix_conformant", acc.prefixOK)
	f.set("ddl_max_char_length", acc.maxChar)
	f.set("ddl_max_varchar_length", acc.maxVarChar)

	if acc.hasAutoInc {
		f.set("ddl_has_auto_increment", true)
		f.set("ddl_autoincrement_unsigned", acc.autoIncUnsign)
		if acc.hasAutoIncInit {
			f.set("ddl_autoincrement_init_one", acc.autoIncInitOne)
		}
	}
	if acc.pkColName != "" {
		f.set("ddl_pk_named_id", strings.EqualFold(acc.pkColName, "id"))
		if pkCol, ok := acc.colByLower[strings.ToLower(acc.pkColName)]; ok && pkCol.Tp != nil {
			f.set("ddl_pk_is_integer", isMySQLIntegerTypeCode(pkCol.Tp.GetType()))
		}
	}
	if ct.Table != nil && ct.Table.Name.O != "" {
		tn := ct.Table.Name.O
		f.set("ddl_table_name_length", int64(len(tn)))
		f.set("ddl_table_identifier_not_keyword", !sqlKeywordSet[strings.ToLower(tn)])
		f.set("ddl_table_prefix_conformant", true)
	}
	applyControlledCharsetAndCollation(f, rawSQL)
}

// ---- AST Helpers for Deterministic Guard ----

func countDefaultExemptColumnsAST(sql, engine string) (int64, bool) {
	trimmed := strings.TrimSpace(sql)
	if trimmed == "" {
		return 0, false
	}
	if strings.EqualFold(engine, "postgresql") {
		return countPGDefaultExemptColumnsAST(trimmed)
	}
	node, ok := parseTiDBSingleStmt(trimmed)
	if !ok {
		return 0, false
	}
	ct, ok := node.(*ast.CreateTableStmt)
	if !ok {
		return 0, false
	}
	var exempt int64
	for _, col := range ct.Cols {
		if col == nil {
			continue
		}
		hasDefault, hasAutoInc := false, false
		for _, opt := range col.Options {
			if opt == nil {
				continue
			}
			if opt.Tp == ast.ColumnOptionDefaultValue {
				hasDefault = true
			} else if opt.Tp == ast.ColumnOptionAutoIncrement {
				hasAutoInc = true
			}
		}
		if hasDefault {
			continue
		}
		if hasAutoInc || (col.Tp != nil && isMySQLSpecialTypeCode(col.Tp.GetType()) && col.Tp.GetType() != mysql.TypeEnum && col.Tp.GetType() != mysql.TypeSet) {
			exempt++
		}
	}
	return exempt, true
}

func mysqlPrimaryKeyColSet(constraints []*ast.Constraint) map[string]bool {
	pkCols := make(map[string]bool)
	for _, c := range constraints {
		if c == nil || c.Tp != ast.ConstraintPrimaryKey {
			continue
		}
		for _, k := range c.Keys {
			if k != nil && k.Column != nil {
				pkCols[k.Column.Name.L] = true
			}
		}
	}
	return pkCols
}

func mysqlColExemptFromNotNull(col *ast.ColumnDef, pkCols map[string]bool) bool {
	if col == nil || col.Name == nil {
		return false
	}
	hasNN, inlinePK := false, false
	for _, opt := range col.Options {
		if opt == nil {
			continue
		}
		if opt.Tp == ast.ColumnOptionNotNull {
			hasNN = true
		} else if opt.Tp == ast.ColumnOptionPrimaryKey {
			inlinePK = true
		}
	}
	return !hasNN && (inlinePK || pkCols[col.Name.Name.L])
}

func countNotNullExemptColumnsAST(sql string) (int64, bool) {
	trimmed := strings.TrimSpace(sql)
	if trimmed == "" {
		return 0, false
	}
	if exempt, ok := countPGNotNullExemptColumnsAST(trimmed); ok {
		return exempt, true
	}
	node, ok := parseTiDBSingleStmt(trimmed)
	if !ok {
		return 0, false
	}
	ct, ok := node.(*ast.CreateTableStmt)
	if !ok {
		return 0, false
	}
	pkCols := mysqlPrimaryKeyColSet(ct.Constraints)
	var exempt int64
	for _, col := range ct.Cols {
		if mysqlColExemptFromNotNull(col, pkCols) {
			exempt++
		}
	}
	return exempt, true
}
