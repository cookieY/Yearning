package fingerprint

import (
	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func extractMySQLSemanticBlueprint(
	stmts []ast.StmtNode,
	rowAlias MySQLInsertRowAliasMeta,
	toks []Token,
	offsetShift int,
) astSemanticBlueprint {
	b := newBPBuilder(toks, offsetShift)
	if len(stmts) != 1 || stmts[0] == nil {
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_operation")
		return b.out
	}
	b.myDispatchStmt(stmts[0], rowAlias, toks)
	return b.out
}

func (b *bpBuilder) myDispatchStmt(stmt ast.StmtNode, rowAlias MySQLInsertRowAliasMeta, toks []Token) {
	switch s := stmt.(type) {
	case *ast.SelectStmt:
		b.out.Operation = ValidityOperationSelect
		b.out.StatementKind = "select"
		b.mySelect(s, newASTScope(nil))
	case *ast.SetOprStmt:
		b.out.Operation = ValidityOperationSelect
		b.out.StatementKind = "select"
		b.mySetOpr(s, newASTScope(nil))
	case *ast.InsertStmt:
		b.out.Operation = ValidityOperationInsert
		b.out.StatementKind = "insert"
		if s.IsReplace {
			b.out.StatementKind = "replace"
		}
		b.myInsert(s, rowAlias, newASTScope(nil))
	case *ast.UpdateStmt:
		b.out.Operation = ValidityOperationUpdate
		b.out.StatementKind = "update"
		b.myUpdate(s, newASTScope(nil))
	case *ast.DeleteStmt:
		b.out.Operation = ValidityOperationDelete
		b.out.StatementKind = "delete"
		b.myDelete(s, newASTScope(nil))
	case *ast.SetStmt:
		b.out.Operation = ValidityOperationSet
		b.out.StatementKind = "set"
	case *ast.BeginStmt, *ast.CommitStmt, *ast.RollbackStmt, *ast.SavepointStmt, *ast.ReleaseSavepointStmt:
		b.out.Operation = ValidityOperationTransaction
		b.out.StatementKind = myTransactionKind(s, toks)
	default:
		b.myDispatchDDLStmt(stmt)
	}
}

func (b *bpBuilder) myDispatchDDLStmt(stmt ast.StmtNode) {
	switch s := stmt.(type) {
	case *ast.ExplainStmt:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("explain_or_analyze_prefix")
	case *ast.CreateTableStmt:
		b.out.Operation = ValidityOperationCreate
		b.out.StatementKind = "create"
		b.myCreateTable(s)
	case *ast.CreateIndexStmt:
		b.out.Operation = ValidityOperationCreate
		b.out.StatementKind = "create"
		b.myCreateIndex(s)
	case *ast.AlterTableStmt:
		b.out.Operation = ValidityOperationAlter
		b.out.StatementKind = "alter"
		b.myAlterTable(s)
	case *ast.DropTableStmt:
		b.out.Operation = ValidityOperationDrop
		b.out.StatementKind = "drop"
		b.myDropTable(s)
	case *ast.DropIndexStmt:
		b.out.Operation = ValidityOperationDrop
		b.out.StatementKind = "drop"
		b.myDropIndex(s)
	case *ast.RenameTableStmt:
		b.out.Operation = ValidityOperationAlter
		b.out.StatementKind = "rename"
		b.myRenameTable(s)
	case *ast.TruncateTableStmt:
		b.out.Operation = ValidityOperationTruncate
		b.out.StatementKind = "truncate"
		b.myTruncateTable(s)
	case *ast.CreateViewStmt:
		b.out.MetadataComplete = false
		b.out.Operation = ValidityOperationCreate
		b.out.StatementKind = "create"
		if s.ViewName != nil {
			target := b.myTableIdent(s.ViewName)
			b.addTableRef(target, RelationDefine, false, ValidityConditionNone)
			b.addEff(ValidityEffectCreate, b.tableValidityObj(target), nil, ValidityConditionNone)
			for _, col := range s.Cols {
				if col.O != "" {
					b.addColumnRef(b.qt.ident(col.O), target, RelationDefine, false)
				}
			}
		}
		if rs, ok := s.Select.(ast.ResultSetNode); ok {
			b.myResultSet(rs, newASTScope(nil))
		}
		b.invalidate("unsupported_view")
	case *ast.CreateDatabaseStmt, *ast.DropDatabaseStmt:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_schema_object")
	default:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("parser_fallback")
	}
}

func myTransactionKind(s ast.StmtNode, toks []Token) string {
	if len(toks) > 0 && toks[0].Kind == TokWord {
		switch toks[0].Text {
		case "begin", "start", "commit", "rollback", "savepoint", "release":
			return toks[0].Text
		}
	}
	switch s.(type) {
	case *ast.CommitStmt:
		return "commit"
	case *ast.RollbackStmt:
		return "rollback"
	case *ast.SavepointStmt:
		return "savepoint"
	case *ast.ReleaseSavepointStmt:
		return "release"
	default:
		return "begin"
	}
}

func (b *bpBuilder) myTableIdent(tn *ast.TableName) astTableIdent {
	if tn == nil {
		return astTableIdent{}
	}
	var schema astIdent
	if tn.Schema.O != "" {
		schema = b.qt.ident(tn.Schema.O)
	}
	return astTableIdent{
		Schema: schema,
		Name:   b.qt.ident(tn.Name.O),
	}
}

func (b *bpBuilder) myWithClause(wc *ast.WithClause, scope *astScope) {
	if wc == nil {
		return
	}
	for _, cte := range wc.CTEs {
		if cte == nil || cte.Name.O == "" {
			continue
		}
		cteID := b.qt.ident(cte.Name.O)
		b.addObject(astObjectSpec{
			Kind:      privacy.KindCTE,
			Relation:  RelationDefine,
			Name:      cteID,
			Namespace: "cte",
		})
		if wc.IsRecursive {
			scope.addCTE(cteID)
		}
		if cte.Query != nil {
			b.myResultSet(cte.Query.Query, newASTScope(scope))
		}
		if !wc.IsRecursive {
			scope.addCTE(cteID)
		}
	}
}

func (b *bpBuilder) myResultSet(node ast.ResultSetNode, scope *astScope) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *ast.SelectStmt:
		b.mySelect(n, scope)
	case *ast.SetOprStmt:
		b.mySetOpr(n, scope)
	case *ast.TableSource:
		b.myTableSource(n, scope, RelationRead)
	case *ast.Join:
		b.myJoin(n, scope, RelationRead)
	case *ast.TableName:
		t := b.myTableIdent(n)
		if n.Schema.O == "" {
			if cteT, ok := scope.lookupCTE(t.Name); ok {
				t = cteT
			}
		}
		b.addTableRef(t, RelationRead, !t.isVirtual(), ValidityConditionNone)
		scope.addSource(t, astIdent{})
	}
}

func (b *bpBuilder) mySetOpr(s *ast.SetOprStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	b.myWithClause(s.With, scope)
	if s.SelectList != nil {
		for _, sel := range s.SelectList.Selects {
			if rs, ok := sel.(ast.ResultSetNode); ok {
				b.myResultSet(rs, scope)
			}
		}
	}
	if s.OrderBy != nil {
		for _, item := range s.OrderBy.Items {
			b.myExpr(item.Expr, scope, RelationRead)
		}
	}
	if s.Limit != nil {
		b.myExpr(s.Limit.Count, scope, RelationRead)
		b.myExpr(s.Limit.Offset, scope, RelationRead)
	}
}

func (b *bpBuilder) mySelect(s *ast.SelectStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	b.myWithClause(s.With, scope)
	if s.From != nil && s.From.TableRefs != nil {
		b.myJoin(s.From.TableRefs, scope, RelationRead)
	}
	if s.Fields != nil {
		for _, f := range s.Fields.Fields {
			if f != nil && f.Expr != nil {
				b.myExpr(f.Expr, scope, RelationRead)
			}
		}
	}
	b.myExpr(s.Where, scope, RelationFilter)
	if s.GroupBy != nil {
		for _, item := range s.GroupBy.Items {
			b.myExpr(item.Expr, scope, RelationRead)
		}
	}
	if s.Having != nil {
		b.myExpr(s.Having.Expr, scope, RelationFilter)
	}
	for _, ws := range s.WindowSpecs {
		if ws.PartitionBy != nil {
			for _, item := range ws.PartitionBy.Items {
				b.myExpr(item.Expr, scope, RelationRead)
			}
		}
		if ws.OrderBy != nil {
			for _, item := range ws.OrderBy.Items {
				b.myExpr(item.Expr, scope, RelationRead)
			}
		}
	}
	if s.OrderBy != nil {
		for _, item := range s.OrderBy.Items {
			b.myExpr(item.Expr, scope, RelationRead)
		}
	}
	if s.Limit != nil {
		b.myExpr(s.Limit.Count, scope, RelationRead)
		b.myExpr(s.Limit.Offset, scope, RelationRead)
	}
}

func (b *bpBuilder) myJoin(j *ast.Join, scope *astScope, rel Relation) {
	if j == nil {
		return
	}
	if j.Left != nil {
		b.myTableOrJoin(j.Left, scope, rel)
	}
	if j.Right != nil {
		b.myTableOrJoin(j.Right, scope, RelationJoin)
	}
	if j.On != nil {
		b.myExpr(j.On.Expr, scope, RelationJoin)
	}
	for _, col := range j.Using {
		b.myColumnName(col, astTableIdent{}, scope, RelationJoin)
	}
}

func (b *bpBuilder) myTableOrJoin(rs ast.ResultSetNode, scope *astScope, rel Relation) {
	switch n := rs.(type) {
	case *ast.TableSource:
		b.myTableSource(n, scope, rel)
	case *ast.Join:
		b.myJoin(n, scope, rel)
	case *ast.TableName:
		t := b.myTableIdent(n)
		if n.Schema.O == "" {
			if cteT, ok := scope.lookupCTE(t.Name); ok {
				t = cteT
			}
		}
		b.addTableRef(t, rel, !t.isVirtual(), ValidityConditionNone)
		scope.addSource(t, astIdent{})
	}
}

func (b *bpBuilder) myTableSource(ts *ast.TableSource, scope *astScope, rel Relation) {
	if ts == nil {
		return
	}
	alias := astIdent{}
	if ts.AsName.O != "" {
		alias = b.qt.ident(ts.AsName.O)
	}
	switch src := ts.Source.(type) {
	case *ast.TableName:
		t := b.myTableIdent(src)
		if src.Schema.O == "" {
			if cteT, ok := scope.lookupCTE(t.Name); ok {
				t = cteT
			}
		}
		b.addTableRef(t, rel, !t.isVirtual(), ValidityConditionNone)
		scope.addSource(t, alias)
		if alias.Name != "" && !t.isVirtual() {
			b.addAliasRef(alias, t)
		}
	case *ast.SelectStmt:
		b.mySelect(src, scope)
		if alias.Name != "" {
			scope.addSource(astTableIdent{Name: alias, Namespace: "cte"}, alias)
		}
	case *ast.SetOprStmt:
		b.mySetOpr(src, scope)
		if alias.Name != "" {
			scope.addSource(astTableIdent{Name: alias, Namespace: "cte"}, alias)
		}
	case *ast.Join:
		b.myJoin(src, scope, rel)
	}
}

func (b *bpBuilder) myInsert(s *ast.InsertStmt, rowAlias MySQLInsertRowAliasMeta, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	var target astTableIdent
	if s.Table != nil && s.Table.TableRefs != nil {
		b.myJoin(s.Table.TableRefs, scope, RelationWrite)
		if src, ok := scope.soleSource(); ok {
			target = src
		}
	}
	for _, col := range s.Columns {
		b.myColumnName(col, target, scope, RelationWrite)
	}
	for _, row := range s.Lists {
		for _, expr := range row {
			b.myExpr(expr, scope, RelationRead)
		}
	}
	if s.Select != nil {
		b.myResultSet(s.Select, scope)
	}
	if len(s.OnDuplicate) > 0 {
		odkuScope := newASTScope(scope)
		if rowAlias.RowAlias != "" {
			raID := astIdent{Name: rowAlias.RowAlias, Quoted: rowAlias.RowAliasQuoted}
			if len(rowAlias.ColAliases) > 0 {
				odkuScope.addSource(astTableIdent{Name: raID, Namespace: "cte"}, raID)
			} else if target.Name.Name != "" {
				odkuScope.addSource(target, raID)
			}
		}
		for _, assign := range s.OnDuplicate {
			if assign == nil {
				continue
			}
			b.myColumnName(assign.Column, target, odkuScope, RelationWrite)
			b.myExpr(assign.Expr, odkuScope, RelationRead)
		}
	}
}

func (b *bpBuilder) myUpdate(s *ast.UpdateStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	b.myWithClause(s.With, scope)
	if s.TableRefs != nil && s.TableRefs.TableRefs != nil {
		b.myJoin(s.TableRefs.TableRefs, scope, RelationTarget)
	}
	target, _ := scope.soleSource()
	for _, assign := range s.List {
		if assign == nil {
			continue
		}
		b.myColumnName(assign.Column, target, scope, RelationWrite)
		b.myExpr(assign.Expr, scope, RelationRead)
	}
	b.myExpr(s.Where, scope, RelationFilter)
	if s.Order != nil {
		for _, item := range s.Order.Items {
			b.myExpr(item.Expr, scope, RelationRead)
		}
	}
	if s.Limit != nil {
		b.myExpr(s.Limit.Count, scope, RelationRead)
		b.myExpr(s.Limit.Offset, scope, RelationRead)
	}
}

func (b *bpBuilder) myDelete(s *ast.DeleteStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	b.myWithClause(s.With, scope)
	if s.TableRefs != nil && s.TableRefs.TableRefs != nil {
		b.myJoin(s.TableRefs.TableRefs, scope, RelationTarget)
	}
	if s.Tables != nil {
		for _, tn := range s.Tables.Tables {
			t := b.myTableIdent(tn)
			if tn.Schema.O == "" {
				if entry, ok := scope.lookupSource(t.Name); ok {
					if entry.isAlias && !entry.table.isVirtual() {
						b.addAliasRef(t.Name, entry.table)
					}
					continue
				}
			}
			b.addTableRef(t, RelationTarget, !t.isVirtual(), ValidityConditionNone)
		}
	}
	b.myExpr(s.Where, scope, RelationFilter)
	if s.Order != nil {
		for _, item := range s.Order.Items {
			b.myExpr(item.Expr, scope, RelationRead)
		}
	}
	if s.Limit != nil {
		b.myExpr(s.Limit.Count, scope, RelationRead)
		b.myExpr(s.Limit.Offset, scope, RelationRead)
	}
}

func (b *bpBuilder) myColumnName(cn *ast.ColumnName, fallbackParent astTableIdent, scope *astScope, rel Relation) {
	if cn == nil || cn.Name.O == "" {
		return
	}
	colID := b.qt.ident(cn.Name.O)
	if cn.Schema.O != "" && cn.Table.O != "" {
		tbl := astTableIdent{Schema: b.qt.ident(cn.Schema.O), Name: b.qt.ident(cn.Table.O)}
		b.addTableRef(tbl, RelationReference, true, ValidityConditionNone)
		b.addColumnRef(colID, tbl, rel, true)
		return
	}
	if cn.Table.O != "" {
		qual := b.qt.ident(cn.Table.O)
		if entry, ok := scope.lookupSource(qual); ok {
			if entry.isAlias && !entry.table.isVirtual() {
				b.addAliasRef(qual, entry.table)
			}
			b.addColumnRef(colID, entry.table, rel, true)
			return
		}
		tbl := astTableIdent{Name: qual}
		b.addTableRef(tbl, RelationReference, true, ValidityConditionNone)
		b.addColumnRef(colID, tbl, rel, true)
		return
	}
	parent := fallbackParent
	if parent.Name.Name == "" {
		parent, _ = scope.soleSource()
	}
	b.addColumnRef(colID, parent, rel, true)
}

func (b *bpBuilder) myExpr(node ast.ExprNode, scope *astScope, rel Relation) {
	if node == nil {
		return
	}
	switch n := node.(type) {
	case *ast.ColumnNameExpr:
		b.myColumnName(n.Name, astTableIdent{}, scope, rel)
	case *ast.FuncCallExpr:
		if n.Schema.O != "" || !isBuiltinFunction(n.FnName.L) {
			b.markMetadataIncomplete()
		}
		for _, arg := range n.Args {
			b.myExpr(arg, scope, rel)
		}
	case *ast.AggregateFuncExpr:
		if !isBuiltinFunction(n.F) {
			b.markMetadataIncomplete()
		}
		for _, arg := range n.Args {
			b.myExpr(arg, scope, rel)
		}
		if n.Order != nil {
			for _, item := range n.Order.Items {
				b.myExpr(item.Expr, scope, rel)
			}
		}
	case *ast.WindowFuncExpr:
		b.myWindowFuncExpr(n, scope, rel)
	case *ast.SubqueryExpr, *ast.ExistsSubqueryExpr, *ast.CompareSubqueryExpr, *ast.BinaryOperationExpr, *ast.UnaryOperationExpr:
		b.mySubqueryOrLogicExpr(n, scope, rel)
	case *ast.PatternInExpr:
		b.myExpr(n.Expr, scope, rel)
		b.myExpr(n.Sel, scope, rel)
		for _, item := range n.List {
			b.myExpr(item, scope, rel)
		}
	case *ast.PatternLikeOrIlikeExpr:
		b.myExpr(n.Expr, scope, rel)
		b.myExpr(n.Pattern, scope, rel)
	case *ast.PatternRegexpExpr:
		b.myExpr(n.Expr, scope, rel)
		b.myExpr(n.Pattern, scope, rel)
	case *ast.MatchAgainst:
		for _, col := range n.ColumnNames {
			b.myColumnName(col, astTableIdent{}, scope, rel)
		}
		b.myExpr(n.Against, scope, rel)
	case *ast.VariableExpr:
		b.myExpr(n.Value, scope, rel)
	case *ast.DefaultExpr:
		b.myColumnName(n.Name, astTableIdent{}, scope, rel)
	case *ast.BetweenExpr:
		b.myExpr(n.Expr, scope, rel)
		b.myExpr(n.Left, scope, rel)
		b.myExpr(n.Right, scope, rel)
	case *ast.IsNullExpr:
		b.myExpr(n.Expr, scope, rel)
	case *ast.IsTruthExpr:
		b.myExpr(n.Expr, scope, rel)
	case *ast.CaseExpr:
		b.myExpr(n.Value, scope, rel)
		for _, w := range n.WhenClauses {
			b.myExpr(w.Expr, scope, rel)
			b.myExpr(w.Result, scope, rel)
		}
		b.myExpr(n.ElseClause, scope, rel)
	case *ast.ValuesExpr:
		b.myExpr(n.Column, scope, rel)
	case *ast.FuncCastExpr:
		b.myExpr(n.Expr, scope, rel)
	case *ast.ParenthesesExpr:
		b.myExpr(n.Expr, scope, rel)
	case *ast.RowExpr:
		for _, v := range n.Values {
			b.myExpr(v, scope, rel)
		}
	case *ast.SetCollationExpr:
		b.myExpr(n.Expr, scope, rel)
		if n.Collate != "" && !isControlledCollation(n.Collate) {
			b.markMetadataIncomplete()
		}
	}
}

func (b *bpBuilder) myWindowFuncExpr(n *ast.WindowFuncExpr, scope *astScope, rel Relation) {
	if !isBuiltinFunction(n.Name) {
		b.markMetadataIncomplete()
	}
	for _, arg := range n.Args {
		b.myExpr(arg, scope, rel)
	}
	if n.Spec.PartitionBy != nil {
		for _, item := range n.Spec.PartitionBy.Items {
			b.myExpr(item.Expr, scope, rel)
		}
	}
	if n.Spec.OrderBy != nil {
		for _, item := range n.Spec.OrderBy.Items {
			b.myExpr(item.Expr, scope, rel)
		}
	}
}

func (b *bpBuilder) mySubqueryOrLogicExpr(node ast.ExprNode, scope *astScope, rel Relation) {
	switch n := node.(type) {
	case *ast.SubqueryExpr:
		if n.Query != nil {
			b.myResultSet(n.Query, scope)
		}
	case *ast.ExistsSubqueryExpr:
		b.myExpr(n.Sel, scope, rel)
	case *ast.CompareSubqueryExpr:
		b.myExpr(n.L, scope, rel)
		b.myExpr(n.R, scope, rel)
	case *ast.BinaryOperationExpr:
		b.myExpr(n.L, scope, rel)
		b.myExpr(n.R, scope, rel)
	case *ast.UnaryOperationExpr:
		b.myExpr(n.V, scope, rel)
	}
}
