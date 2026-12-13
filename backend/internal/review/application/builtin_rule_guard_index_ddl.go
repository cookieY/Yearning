package application

import (
	"strings"

	"github.com/cookieY/YearningX/backend/internal/review/provider"
	pgnode "github.com/pganalyze/pg_query_go/v6"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/pingcap/tidb/pkg/parser/model"
)

type addedIndexSpec struct {
	columns  []string
	included []string
	unique   bool
}

func analyzeDDLDuplicateIndex(
	g provider.AnonymizedGroup,
	op string,
	engine string,
	idxMeta indexMetadataIndex,
) indexCheckResult {
	if (op != "create" && op != "alter") || strings.TrimSpace(g.RepresentativeAnonymizedSQL) == "" {
		return indexCheckUnknown
	}
	if op == "create" && !isCreateIndexGroup(g) {
		return indexCheckUnknown
	}
	tables := uniqueGroupTableObjects(g)
	if len(tables) != 1 {
		return indexCheckUnknown
	}
	tableIndexes, ok := idxMeta.lookup(tables[0])
	if !ok {
		return indexCheckUnknown
	}
	specs, hasIndexDDL, hasSkipped := extractAddedIndexesAST(g.RepresentativeAnonymizedSQL, engine)
	if !hasIndexDDL {
		return indexCheckUnknown
	}
	if hasSkipped {
		// Fail open when an ALTER combines ADD INDEX with DROP/RENAME/column changes or
		// adds non-standard/expression/opclass/ordered index parts we cannot verify safely.
		return indexCheckUnknown
	}

	seen := append([]indexedTableEntry(nil), tableIndexes...)
	for _, added := range specs {
		for _, existing := range seen {
			if isDuplicateIndexSpec(added, existing) {
				return indexCheckViolation
			}
		}
		seen = append(seen, indexedTableEntry{
			columns:   added.columns,
			included:  added.included,
			nonUnique: !added.unique,
		})
	}
	if len(specs) == 0 {
		return indexCheckUnknown
	}
	return indexCheckCompliant
}

func isDuplicateIndexSpec(added addedIndexSpec, existing indexedTableEntry) bool {
	if len(added.columns) == 0 || !equalStringSlices(added.columns, existing.columns) {
		return false
	}
	if added.unique && existing.nonUnique {
		return false
	}
	if hasExtraIncludedColumns(added.included, existing) {
		return false
	}
	return true
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func hasExtraIncludedColumns(addedIncluded []string, existing indexedTableEntry) bool {
	if len(addedIncluded) == 0 {
		return false
	}
	covered := make(map[string]bool, len(existing.columns)+len(existing.included))
	for _, c := range existing.columns {
		covered[c] = true
	}
	for _, c := range existing.included {
		covered[c] = true
	}
	for _, c := range addedIncluded {
		if !covered[c] {
			return true
		}
	}
	return false
}

func extractAddedIndexesAST(sql, engine string) ([]addedIndexSpec, bool, bool) {
	trimmed := strings.TrimSpace(sql)
	if trimmed == "" {
		return nil, false, false
	}
	if strings.EqualFold(engine, "postgresql") {
		if node, ok := parsePGSingleStmt(trimmed); ok {
			if specs, hasDDL, skipped := extractPGAddedIndexes(node); hasDDL {
				return specs, true, skipped
			}
		}
		if node, ok := parseTiDBSingleStmt(trimmed); ok {
			if specs, hasDDL, skipped := extractMySQLAddedIndexes(node); hasDDL {
				return specs, true, skipped
			}
		}
		return nil, false, false
	}
	if node, ok := parseTiDBSingleStmt(trimmed); ok {
		if specs, hasDDL, skipped := extractMySQLAddedIndexes(node); hasDDL {
			return specs, true, skipped
		}
	}
	if node, ok := parsePGSingleStmt(trimmed); ok {
		if specs, hasDDL, skipped := extractPGAddedIndexes(node); hasDDL {
			return specs, true, skipped
		}
	}
	return nil, false, false
}

func extractMySQLIndexPartColumns(parts []*ast.IndexPartSpecification) ([]string, bool) {
	if len(parts) == 0 {
		return nil, false
	}
	cols := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == nil || part.Expr != nil || part.Column == nil || part.Length > 0 || part.Desc {
			return nil, false
		}
		col := strings.ToLower(strings.TrimSpace(part.Column.Name.L))
		if col == "" {
			return nil, false
		}
		cols = append(cols, col)
	}
	return cols, true
}

func isUnsupportedMySQLIndexOption(opt *ast.IndexOption) bool {
	return opt != nil && opt.Tp != model.IndexTypeInvalid && opt.Tp != model.IndexTypeBtree
}

func extractMySQLAddedIndexes(node ast.StmtNode) ([]addedIndexSpec, bool, bool) {
	switch stmt := node.(type) {
	case *ast.CreateIndexStmt:
		if stmt.KeyType == ast.IndexKeyTypeFullText || stmt.KeyType == ast.IndexKeyTypeSpatial || isUnsupportedMySQLIndexOption(stmt.IndexOption) {
			return nil, true, true
		}
		cols, ok := extractMySQLIndexPartColumns(stmt.IndexPartSpecifications)
		if !ok {
			return nil, true, true
		}
		return []addedIndexSpec{{columns: cols, unique: stmt.KeyType == ast.IndexKeyTypeUnique}}, true, false
	case *ast.AlterTableStmt:
		return extractMySQLAlterAddedIndexes(stmt)
	default:
		return nil, false, false
	}
}

func extractMySQLAlterAddedIndexes(stmt *ast.AlterTableStmt) ([]addedIndexSpec, bool, bool) {
	var (
		specs        []addedIndexSpec
		hasDDL       bool
		hasSkipped   bool
		altersSchema bool
	)
	for _, spec := range stmt.Specs {
		if spec == nil {
			continue
		}
		switch spec.Tp {
		case ast.AlterTableDropIndex, ast.AlterTableDropPrimaryKey, ast.AlterTableRenameIndex,
			ast.AlterTableDropColumn, ast.AlterTableModifyColumn, ast.AlterTableChangeColumn:
			altersSchema = true
		case ast.AlterTableAddConstraint:
			if spec.Constraint == nil {
				continue
			}
			added, ddl, skipped := extractMySQLConstraintIndex(spec.Constraint)
			if ddl {
				hasDDL = true
			}
			if skipped {
				hasSkipped = true
				continue
			}
			if ddl {
				specs = append(specs, added)
			}
		}
	}
	return specs, hasDDL, hasSkipped || altersSchema
}

func extractMySQLConstraintIndex(c *ast.Constraint) (addedIndexSpec, bool, bool) {
	switch c.Tp {
	case ast.ConstraintFulltext:
		return addedIndexSpec{}, true, true
	case ast.ConstraintPrimaryKey, ast.ConstraintUniq, ast.ConstraintUniqKey,
		ast.ConstraintUniqIndex, ast.ConstraintKey, ast.ConstraintIndex:
		if isUnsupportedMySQLIndexOption(c.Option) {
			return addedIndexSpec{}, true, true
		}
		cols, ok := extractMySQLIndexPartColumns(c.Keys)
		if !ok {
			return addedIndexSpec{}, true, true
		}
		unique := c.Tp == ast.ConstraintPrimaryKey || c.Tp == ast.ConstraintUniq ||
			c.Tp == ast.ConstraintUniqKey || c.Tp == ast.ConstraintUniqIndex
		return addedIndexSpec{columns: cols, unique: unique}, true, false
	default:
		return addedIndexSpec{}, false, false
	}
}

func extractPGIndexElems(nodes []*pgnode.Node) ([]string, bool) {
	cols := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n == nil {
			return nil, false
		}
		elem := n.GetIndexElem()
		if elem == nil || elem.Expr != nil || strings.TrimSpace(elem.Name) == "" ||
			len(elem.Opclass) > 0 || len(elem.Collation) > 0 ||
			elem.Ordering != pgnode.SortByDir_SORTBY_DEFAULT ||
			elem.NullsOrdering != pgnode.SortByNulls_SORTBY_NULLS_DEFAULT {
			return nil, false
		}
		cols = append(cols, strings.ToLower(strings.TrimSpace(elem.Name)))
	}
	return cols, true
}

func extractPGStringNodes(nodes []*pgnode.Node) ([]string, bool) {
	cols := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n == nil || n.GetString_() == nil {
			return nil, false
		}
		col := strings.ToLower(strings.TrimSpace(n.GetString_().Sval))
		if col == "" {
			return nil, false
		}
		cols = append(cols, col)
	}
	return cols, true
}

func extractPGAddedIndexes(node *pgnode.Node) ([]addedIndexSpec, bool, bool) {
	if node == nil {
		return nil, false, false
	}
	switch n := node.Node.(type) {
	case *pgnode.Node_IndexStmt:
		ix := n.IndexStmt
		if ix == nil {
			return nil, false, false
		}
		am := strings.ToLower(strings.TrimSpace(ix.AccessMethod))
		if ix.WhereClause != nil || (am != "" && am != "btree") {
			return nil, true, true
		}
		cols, okCols := extractPGIndexElems(ix.IndexParams)
		inc, okInc := extractPGIndexElems(ix.IndexIncludingParams)
		if !okCols || !okInc || len(cols) == 0 {
			return nil, true, true
		}
		return []addedIndexSpec{{columns: cols, included: inc, unique: ix.Unique}}, true, false
	case *pgnode.Node_AlterTableStmt:
		return extractPGAlterAddedIndexes(n.AlterTableStmt)
	default:
		return nil, false, false
	}
}

func extractPGAlterAddedIndexes(stmt *pgnode.AlterTableStmt) ([]addedIndexSpec, bool, bool) {
	if stmt == nil {
		return nil, false, false
	}
	var (
		specs        []addedIndexSpec
		hasDDL       bool
		hasSkipped   bool
		altersSchema bool
	)
	for _, rawCmd := range stmt.Cmds {
		cmd := rawCmd.GetAlterTableCmd()
		if cmd == nil {
			continue
		}
		switch cmd.Subtype {
		case pgnode.AlterTableType_AT_DropConstraint, pgnode.AlterTableType_AT_DropColumn,
			pgnode.AlterTableType_AT_AlterColumnType:
			altersSchema = true
		case pgnode.AlterTableType_AT_AddConstraint:
			if cmd.Def == nil {
				continue
			}
			added, ddl, skipped := extractPGConstraintIndex(cmd.Def.GetConstraint())
			if ddl {
				hasDDL = true
			}
			if skipped {
				hasSkipped = true
				continue
			}
			if ddl {
				specs = append(specs, added)
			}
		}
	}
	return specs, hasDDL, hasSkipped || altersSchema
}

func extractPGConstraintIndex(c *pgnode.Constraint) (addedIndexSpec, bool, bool) {
	if c == nil || (c.Contype != pgnode.ConstrType_CONSTR_UNIQUE && c.Contype != pgnode.ConstrType_CONSTR_PRIMARY) {
		return addedIndexSpec{}, false, false
	}
	am := strings.ToLower(strings.TrimSpace(c.AccessMethod))
	if c.WhereClause != nil || strings.TrimSpace(c.Indexname) != "" || (am != "" && am != "btree") {
		return addedIndexSpec{}, true, true
	}
	cols, okCols := extractPGStringNodes(c.Keys)
	inc, okInc := extractPGStringNodes(c.Including)
	if !okCols || !okInc || len(cols) == 0 {
		return addedIndexSpec{}, true, true
	}
	return addedIndexSpec{columns: cols, included: inc, unique: true}, true, false
}
