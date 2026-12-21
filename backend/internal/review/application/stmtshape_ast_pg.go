package application

import (
	"strings"

	pgnode "github.com/pganalyze/pg_query_go/v6"

	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
)

func parsePGSingleStmt(sql string) (*pgnode.Node, bool) {
	tree, err := fingerprint.ParsePostgresAST(sql)
	if err != nil || tree == nil || len(tree.Stmts) != 1 || tree.Stmts[0] == nil || tree.Stmts[0].Stmt == nil {
		return nil, false
	}
	return tree.Stmts[0].Stmt, true
}

func extractPGDDLFactsFromNode(node *pgnode.Node, rawSQL []byte, op string) (stmtFacts, bool) {
	var f stmtFacts
	switch n := node.Node.(type) {
	case *pgnode.Node_ViewStmt:
		if n.ViewStmt == nil {
			return stmtFacts{}, false
		}
		f.set("ddl_is_create_view", true)
		f.set("ddl_view_select_star", pgNodeHasAStar(n.ViewStmt.Query))
		return f, true
	case *pgnode.Node_IndexStmt:
		if n.IndexStmt == nil {
			return stmtFacts{}, false
		}
		initCreateIndexFacts(&f, n.IndexStmt.Idxname, len(n.IndexStmt.IndexParams))
		return f, true
	case *pgnode.Node_DropdbStmt:
		f.set("ddl_drop_target", "database")
		return f, true
	case *pgnode.Node_DropStmt:
		if n.DropStmt == nil {
			return stmtFacts{}, false
		}
		f.set("ddl_drop_target", pgDropTarget(n.DropStmt.RemoveType))
		return f, true
	case *pgnode.Node_AlterTableStmt:
		if n.AlterTableStmt == nil {
			return stmtFacts{}, false
		}
		altersType := false
		for _, rawCmd := range n.AlterTableStmt.Cmds {
			if rawCmd == nil {
				continue
			}
			cmd := rawCmd.GetAlterTableCmd()
			if cmd != nil && cmd.Subtype == pgnode.AlterTableType_AT_AlterColumnType {
				altersType = true
			}
		}
		f.set("ddl_alters_column_type", altersType)
		f.set("ddl_changes_column_position", false)
		return f, true
	case *pgnode.Node_CreateStmt:
		if n.CreateStmt == nil {
			return stmtFacts{}, false
		}
		extractPGCreateTableFacts(&f, n.CreateStmt, rawSQL)
		return f, true
	case *pgnode.Node_TruncateStmt:
		return stmtFacts{}, true
	default:
		if op == "truncate" {
			return stmtFacts{}, true
		}
		return stmtFacts{}, false
	}
}

func pgDropTarget(rt pgnode.ObjectType) string {
	switch rt {
	case pgnode.ObjectType_OBJECT_TABLE, pgnode.ObjectType_OBJECT_FOREIGN_TABLE:
		return "table"
	case pgnode.ObjectType_OBJECT_SCHEMA, pgnode.ObjectType_OBJECT_DATABASE:
		return "database"
	case pgnode.ObjectType_OBJECT_VIEW, pgnode.ObjectType_OBJECT_MATVIEW:
		return "view"
	case pgnode.ObjectType_OBJECT_INDEX:
		return "index"
	case pgnode.ObjectType_OBJECT_TRIGGER:
		return "trigger"
	case pgnode.ObjectType_OBJECT_PROCEDURE:
		return "procedure"
	case pgnode.ObjectType_OBJECT_FUNCTION:
		return "function"
	default:
		return "other"
	}
}

func pgNodeHasAStar(node *pgnode.Node) bool {
	if node == nil {
		return false
	}
	if _, ok := node.Node.(*pgnode.Node_AStar); ok {
		return true
	}
	switch v := node.Node.(type) {
	case *pgnode.Node_SelectStmt:
		if v.SelectStmt == nil {
			return false
		}
		for _, t := range v.SelectStmt.TargetList {
			if pgNodeHasAStar(t) {
				return true
			}
		}
		return pgNodeHasAStar(wrapPGSelect(v.SelectStmt.Larg)) || pgNodeHasAStar(wrapPGSelect(v.SelectStmt.Rarg))
	case *pgnode.Node_ResTarget:
		return v.ResTarget != nil && pgNodeHasAStar(v.ResTarget.Val)
	case *pgnode.Node_ColumnRef:
		if v.ColumnRef == nil {
			return false
		}
		for _, fld := range v.ColumnRef.Fields {
			if pgNodeHasAStar(fld) {
				return true
			}
		}
	}
	return false
}

func wrapPGSelect(s *pgnode.SelectStmt) *pgnode.Node {
	if s == nil {
		return nil
	}
	return &pgnode.Node{Node: &pgnode.Node_SelectStmt{SelectStmt: s}}
}

func pgTypeNameLower(tn *pgnode.TypeName) string {
	if tn == nil || len(tn.Names) == 0 {
		return ""
	}
	last := tn.Names[len(tn.Names)-1]
	if last == nil || last.GetString_() == nil {
		return ""
	}
	return strings.ToLower(last.GetString_().Sval)
}

func pgTypeFirstLenMod(tn *pgnode.TypeName) int64 {
	if tn == nil || len(tn.Typmods) == 0 {
		return 0
	}
	first := tn.Typmods[0]
	if first == nil || first.GetAConst() == nil {
		return 0
	}
	if iv := first.GetAConst().GetIval(); iv != nil {
		return int64(iv.Ival)
	}
	return 0
}

func isPGIntegerTypeName(name string) bool {
	switch name {
	case "int2", "int4", "int8", "tinyint", "smallint", "mediumint", "integer", "bigint", "smallserial", "serial", "bigserial", "serial2", "serial4", "serial8":
		return true
	}
	return false
}

func isPGFloatTypeName(name string) bool {
	switch name {
	case "float4", "float8", "real", "float", "double", "double precision":
		return true
	}
	return false
}

func isPGSpecialTypeName(name string) bool {
	switch name {
	case "bytea", "xml", "json", "jsonb", "text", "tinytext", "mediumtext", "longtext",
		"tinyblob", "mediumblob", "longblob", "blob", "enum", "set", "geometry", "point":
		return true
	}
	return false
}

type pgCreateTableAcc struct {
	colCount       int64
	notNullCount   int64
	defaultCount   int64
	indexCount     int64
	maxParts       int64
	unnamedCount   int64
	maxChar        int64
	maxVarChar     int64
	hasFloatDouble bool
	hasSpecial     bool
	hasPK          bool
	hasFK          bool
	prefixOK       bool
	pkColName      string
	colTypeByLower map[string]string
}

func (a *pgCreateTableAcc) scanColumnDef(col *pgnode.ColumnDef) {
	a.colCount++
	tName := pgTypeNameLower(col.TypeName)
	a.colTypeByLower[strings.ToLower(col.Colname)] = tName
	if isPGFloatTypeName(tName) {
		a.hasFloatDouble = true
	}
	if isPGSpecialTypeName(tName) {
		a.hasSpecial = true
	}
	switch tName {
	case "bpchar", "char":
		if n := pgTypeFirstLenMod(col.TypeName); n > a.maxChar {
			a.maxChar = n
		}
	case "varchar":
		if n := pgTypeFirstLenMod(col.TypeName); n > a.maxVarChar {
			a.maxVarChar = n
		}
	}
	var colNN, colDef bool
	for _, cNode := range col.Constraints {
		if cNode == nil {
			continue
		}
		if c := cNode.GetConstraint(); c != nil {
			a.scanColumnConstraint(col.Colname, c, &colNN, &colDef)
		}
	}
	if colNN {
		a.notNullCount++
	}
	if colDef {
		a.defaultCount++
	}
}

func (a *pgCreateTableAcc) scanColumnConstraint(colName string, c *pgnode.Constraint, colNN, colDef *bool) {
	switch c.Contype {
	case pgnode.ConstrType_CONSTR_NOTNULL:
		*colNN = true
	case pgnode.ConstrType_CONSTR_DEFAULT:
		*colDef = true
	case pgnode.ConstrType_CONSTR_PRIMARY:
		a.hasPK = true
		a.indexCount++
		if a.maxParts < 1 {
			a.maxParts = 1
		}
		if a.pkColName == "" {
			a.pkColName = colName
		}
	case pgnode.ConstrType_CONSTR_FOREIGN:
		a.hasFK = true
	case pgnode.ConstrType_CONSTR_UNIQUE:
		a.indexCount++
		if a.maxParts < 1 {
			a.maxParts = 1
		}
		a.recordUniqueName(c.Conname)
	}
}

func (a *pgCreateTableAcc) scanTableConstraint(c *pgnode.Constraint) {
	switch c.Contype {
	case pgnode.ConstrType_CONSTR_PRIMARY:
		a.hasPK = true
		a.indexCount++
		if parts := int64(len(c.Keys)); parts > a.maxParts {
			a.maxParts = parts
		}
		if a.pkColName == "" && len(c.Keys) > 0 && c.Keys[0].GetString_() != nil {
			a.pkColName = c.Keys[0].GetString_().Sval
		}
	case pgnode.ConstrType_CONSTR_FOREIGN:
		a.hasFK = true
	case pgnode.ConstrType_CONSTR_UNIQUE:
		a.indexCount++
		if parts := int64(len(c.Keys)); parts > a.maxParts {
			a.maxParts = parts
		}
		a.recordUniqueName(c.Conname)
	}
}

func (a *pgCreateTableAcc) recordUniqueName(name string) {
	if strings.TrimSpace(name) == "" {
		a.unnamedCount++
	} else if !isValidIndexNamePrefix(name) {
		a.prefixOK = false
	}
}

func extractPGCreateTableFacts(f *stmtFacts, cs *pgnode.CreateStmt, rawSQL []byte) {
	acc := pgCreateTableAcc{
		prefixOK:       true,
		colTypeByLower: make(map[string]string, len(cs.TableElts)),
	}
	for _, elt := range cs.TableElts {
		if elt == nil {
			continue
		}
		if col := elt.GetColumnDef(); col != nil {
			acc.scanColumnDef(col)
		} else if c := elt.GetConstraint(); c != nil {
			acc.scanTableConstraint(c)
		}
	}

	f.set("ddl_has_primary_key", acc.hasPK)
	f.set("ddl_has_foreign_key", acc.hasFK)
	f.set("ddl_has_partition", cs.Partspec != nil)
	f.set("ddl_table_comment_present", false)
	f.set("ddl_has_float_double", acc.hasFloatDouble)
	f.set("ddl_has_special_type", acc.hasSpecial)
	f.set("ddl_column_comment_count", int64(0))
	f.set("ddl_column_count", acc.colCount)
	f.set("ddl_not_null_count", acc.notNullCount)
	f.set("ddl_default_count", acc.defaultCount)
	f.set("ddl_index_count", acc.indexCount)
	f.set("ddl_index_max_key_parts", acc.maxParts)
	f.set("ddl_index_unnamed_count", acc.unnamedCount)
	f.set("ddl_index_prefix_conformant", acc.prefixOK)
	f.set("ddl_max_char_length", acc.maxChar)
	f.set("ddl_max_varchar_length", acc.maxVarChar)

	if acc.pkColName != "" {
		f.set("ddl_pk_named_id", strings.EqualFold(acc.pkColName, "id"))
		if tName, ok := acc.colTypeByLower[strings.ToLower(acc.pkColName)]; ok && tName != "" {
			f.set("ddl_pk_is_integer", isPGIntegerTypeName(tName))
		}
	}
	if cs.Relation != nil && cs.Relation.Relname != "" {
		tn := cs.Relation.Relname
		f.set("ddl_table_name_length", int64(len(tn)))
		f.set("ddl_table_identifier_not_keyword", !sqlKeywordSet[strings.ToLower(tn)])
		f.set("ddl_table_prefix_conformant", true)
	}
	applyControlledCharsetAndCollation(f, rawSQL)
}

func hasPGSpecialTypeAST(sql string) (bool, bool) {
	node, ok := parsePGSingleStmt(strings.TrimSpace(sql))
	if !ok {
		return false, false
	}
	cs := node.GetCreateStmt()
	if cs == nil {
		return false, false
	}
	for _, elt := range cs.TableElts {
		if elt == nil {
			continue
		}
		col := elt.GetColumnDef()
		if col == nil {
			continue
		}
		switch pgTypeNameLower(col.TypeName) {
		case "bytea", "xml", "json", "enum", "geometry", "point":
			return true, true
		}
	}
	return false, true
}

func countPGDefaultExemptColumnsAST(trimmed string) (int64, bool) {
	node, ok := parsePGSingleStmt(trimmed)
	if !ok {
		return 0, false
	}
	cs := node.GetCreateStmt()
	if cs == nil {
		return 0, false
	}
	var exempt int64
	for _, elt := range cs.TableElts {
		if elt == nil {
			continue
		}
		col := elt.GetColumnDef()
		if col == nil {
			continue
		}
		hasDefault, hasIdentity := false, false
		for _, cn := range col.Constraints {
			c := cn.GetConstraint()
			if c == nil {
				continue
			}
			if c.Contype == pgnode.ConstrType_CONSTR_DEFAULT {
				hasDefault = true
			} else if c.Contype == pgnode.ConstrType_CONSTR_IDENTITY {
				hasIdentity = true
			}
		}
		if hasDefault {
			continue
		}
		tName := pgTypeNameLower(col.TypeName)
		if hasIdentity || tName == "smallserial" || tName == "serial" || tName == "bigserial" || tName == "serial2" || tName == "serial4" || tName == "serial8" {
			exempt++
		}
	}
	return exempt, true
}

func countPGNotNullExemptColumnsAST(trimmed string) (int64, bool) {
	node, ok := parsePGSingleStmt(trimmed)
	if !ok {
		return 0, false
	}
	cs := node.GetCreateStmt()
	if cs == nil {
		return 0, false
	}
	pkCols := make(map[string]bool)
	for _, elt := range cs.TableElts {
		if c := elt.GetConstraint(); c != nil && c.Contype == pgnode.ConstrType_CONSTR_PRIMARY {
			for _, k := range c.Keys {
				if k != nil && k.GetString_() != nil {
					pkCols[strings.ToLower(k.GetString_().Sval)] = true
				}
			}
		}
	}
	var exempt int64
	for _, elt := range cs.TableElts {
		col := elt.GetColumnDef()
		if col == nil {
			continue
		}
		hasNN, inlinePK := false, false
		for _, cn := range col.Constraints {
			c := cn.GetConstraint()
			if c == nil {
				continue
			}
			if c.Contype == pgnode.ConstrType_CONSTR_NOTNULL {
				hasNN = true
			} else if c.Contype == pgnode.ConstrType_CONSTR_PRIMARY {
				inlinePK = true
			}
		}
		if !hasNN && (inlinePK || pkCols[strings.ToLower(col.Colname)]) {
			exempt++
		}
	}
	return exempt, true
}
