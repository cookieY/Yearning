package fingerprint

import (
	"strings"

	pgnode "github.com/pganalyze/pg_query_go/v6"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func extractPGSemanticBlueprint(tree *pgnode.ParseResult, toks []Token, offsetShift int) astSemanticBlueprint {
	b := newBPBuilder(toks, offsetShift)
	for _, raw := range tree.Stmts {
		if raw == nil || raw.Stmt == nil {
			continue
		}
		if pgNodeHasPathUnsafe(raw.Stmt) {
			b.out.PathUnsafe = true
		}
	}
	if len(tree.Stmts) != 1 || tree.Stmts[0] == nil || tree.Stmts[0].Stmt == nil {
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_operation")
		return b.out
	}
	stmt := tree.Stmts[0].Stmt
	b.pgDispatchStmt(stmt, toks)
	return b.out
}

func (b *bpBuilder) pgDispatchStmt(stmt *pgnode.Node, toks []Token) {
	switch n := stmt.Node.(type) {
	case *pgnode.Node_SelectStmt:
		b.out.Operation = ValidityOperationSelect
		b.out.StatementKind = "select"
		b.pgSelect(n.SelectStmt, newASTScope(nil), false)
	case *pgnode.Node_InsertStmt:
		b.out.Operation = ValidityOperationInsert
		b.out.StatementKind = "insert"
		b.pgInsert(n.InsertStmt, newASTScope(nil))
	case *pgnode.Node_UpdateStmt:
		b.out.Operation = ValidityOperationUpdate
		b.out.StatementKind = "update"
		b.pgUpdate(n.UpdateStmt, newASTScope(nil))
	case *pgnode.Node_DeleteStmt:
		b.out.Operation = ValidityOperationDelete
		b.out.StatementKind = "delete"
		b.pgDelete(n.DeleteStmt, newASTScope(nil))
	case *pgnode.Node_MergeStmt:
		b.out.Operation = ValidityOperationMerge
		b.out.StatementKind = "merge"
		b.pgMerge(n.MergeStmt, newASTScope(nil))
	case *pgnode.Node_VariableSetStmt:
		b.out.Operation = ValidityOperationSet
		b.out.StatementKind = "set"
		if n.VariableSetStmt != nil && (n.VariableSetStmt.Kind == pgnode.VariableSetKind_VAR_RESET || n.VariableSetStmt.Kind == pgnode.VariableSetKind_VAR_RESET_ALL) {
			b.out.StatementKind = "reset"
		}
	case *pgnode.Node_TransactionStmt:
		b.out.Operation = ValidityOperationTransaction
		b.out.StatementKind = pgTransactionKind(n.TransactionStmt, toks)
	default:
		b.pgDispatchDDLStmt(stmt)
	}
}

func (b *bpBuilder) pgDispatchDDLStmt(stmt *pgnode.Node) {
	switch n := stmt.Node.(type) {
	case *pgnode.Node_DiscardStmt:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.out.PathUnsafe = true
		b.invalidate("parser_fallback")
	case *pgnode.Node_ExplainStmt:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("explain_or_analyze_prefix")
	case *pgnode.Node_CreateStmt:
		b.out.Operation = ValidityOperationCreate
		b.out.StatementKind = "create"
		b.pgCreateTable(n.CreateStmt)
	case *pgnode.Node_CreateTableAsStmt:
		b.out.Operation = ValidityOperationCreate
		b.out.StatementKind = "create"
		b.pgCreateTableAs(n.CreateTableAsStmt)
	case *pgnode.Node_ViewStmt:
		b.out.Operation = ValidityOperationCreate
		b.out.StatementKind = "create"
		b.pgCreateView(n.ViewStmt)
	case *pgnode.Node_IndexStmt:
		b.out.Operation = ValidityOperationCreate
		b.out.StatementKind = "create"
		b.pgCreateIndex(n.IndexStmt)
	case *pgnode.Node_AlterTableStmt:
		b.out.Operation = ValidityOperationAlter
		b.out.StatementKind = "alter"
		b.pgAlterTable(n.AlterTableStmt)
	case *pgnode.Node_RenameStmt:
		b.out.Operation = ValidityOperationAlter
		b.out.StatementKind = "alter"
		b.pgRename(n.RenameStmt)
	case *pgnode.Node_DropStmt:
		b.out.Operation = ValidityOperationDrop
		b.out.StatementKind = "drop"
		b.pgDrop(n.DropStmt)
	case *pgnode.Node_TruncateStmt:
		b.out.Operation = ValidityOperationTruncate
		b.out.StatementKind = "truncate"
		b.pgTruncate(n.TruncateStmt)
	case *pgnode.Node_CommentStmt:
		b.out.StatementKind = "comment"
		b.pgComment(n.CommentStmt)
	case *pgnode.Node_CreateSchemaStmt, *pgnode.Node_CreatedbStmt, *pgnode.Node_DropdbStmt:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_schema_object")
	default:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("parser_fallback")
	}
}

func pgTransactionKind(s *pgnode.TransactionStmt, toks []Token) string {
	if len(toks) > 0 && toks[0].Kind == TokWord {
		switch toks[0].Text {
		case "begin", "start", "commit", "rollback", "savepoint", "release":
			return toks[0].Text
		}
	}
	if s == nil {
		return "begin"
	}
	switch s.Kind {
	case pgnode.TransactionStmtKind_TRANS_STMT_START:
		return "start"
	case pgnode.TransactionStmtKind_TRANS_STMT_COMMIT:
		return "commit"
	case pgnode.TransactionStmtKind_TRANS_STMT_ROLLBACK, pgnode.TransactionStmtKind_TRANS_STMT_ROLLBACK_TO:
		return "rollback"
	case pgnode.TransactionStmtKind_TRANS_STMT_SAVEPOINT:
		return "savepoint"
	case pgnode.TransactionStmtKind_TRANS_STMT_RELEASE:
		return "release"
	default:
		return "begin"
	}
}

func pgNodeHasPathUnsafe(node *pgnode.Node) bool {
	if node == nil {
		return false
	}
	return pgProtoHasPathUnsafe(node.ProtoReflect())
}

// pgProtoHasPathUnsafe recursively inspects every nested protobuf message in a parsed PG AST
// so no clause wrapper (ORDER BY, WINDOW, DISTINCT ON, MultiAssignRef, USING, etc.) can hide
// session-mutating calls or temporary relations.
func pgProtoHasPathUnsafe(msg protoreflect.Message) bool {
	if !msg.IsValid() {
		return false
	}
	if pgProtoMessageIsPathUnsafe(msg) {
		return true
	}
	unsafe := false
	msg.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if pgProtoFieldHasPathUnsafe(fd, v) {
			unsafe = true
			return false
		}
		return true
	})
	return unsafe
}

func pgProtoMessageIsPathUnsafe(msg protoreflect.Message) bool {
	switch n := msg.Interface().(type) {
	case *pgnode.FuncCall:
		names := pgNameList(n.Funcname)
		return len(names) > 0 && strings.EqualFold(names[len(names)-1], "set_config")
	case *pgnode.VariableSetStmt:
		if n.Kind == pgnode.VariableSetKind_VAR_RESET_ALL {
			return true
		}
		switch strings.ToLower(n.Name) {
		case "search_path", "role", "session_authorization":
			return true
		}
	case *pgnode.DiscardStmt, *pgnode.IntoClause, *pgnode.DoStmt, *pgnode.CallStmt, *pgnode.PrepareStmt, *pgnode.ExecuteStmt:
		return true
	case *pgnode.RangeVar:
		schema := strings.ToLower(n.Schemaname)
		return n.Relpersistence == "t" || schema == "pg_temp" || strings.HasPrefix(schema, "pg_temp_")
	}
	return false
}

func pgProtoFieldHasPathUnsafe(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
	if fd.Kind() != protoreflect.MessageKind {
		return false
	}
	if fd.IsList() {
		list := v.List()
		for i := 0; i < list.Len(); i++ {
			if pgProtoHasPathUnsafe(list.Get(i).Message()) {
				return true
			}
		}
		return false
	}
	if fd.IsMap() {
		if fd.MapValue().Kind() != protoreflect.MessageKind {
			return false
		}
		found := false
		v.Map().Range(func(_ protoreflect.MapKey, mv protoreflect.Value) bool {
			if pgProtoHasPathUnsafe(mv.Message()) {
				found = true
				return false
			}
			return true
		})
		return found
	}
	return pgProtoHasPathUnsafe(v.Message())
}

func pgNameList(nodes []*pgnode.Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if n != nil {
			if s := n.GetString_(); s != nil {
				out = append(out, s.Sval)
			}
		}
	}
	return out
}

func (b *bpBuilder) pgTableFromRangeVar(rv *pgnode.RangeVar) astTableIdent {
	if rv == nil {
		return astTableIdent{}
	}
	if rv.Schemaname != "" {
		chain := b.qt.identChainAt(int(rv.Location), []string{rv.Schemaname, rv.Relname})
		return astTableIdent{Schema: chain[0], Name: chain[1]}
	}
	return astTableIdent{Name: b.qt.identAt(int(rv.Location), rv.Relname)}
}

func (b *bpBuilder) pgWithClause(wc *pgnode.WithClause, scope *astScope) {
	if wc == nil {
		return
	}
	for _, raw := range wc.Ctes {
		cte := raw.GetCommonTableExpr()
		if cte == nil || cte.Ctename == "" {
			continue
		}
		cteID := b.qt.identAt(int(cte.Location), cte.Ctename)
		b.addObject(astObjectSpec{
			Kind:      privacy.KindCTE,
			Relation:  RelationDefine,
			Name:      cteID,
			Namespace: "cte",
		})
		if wc.Recursive {
			scope.addCTE(cteID)
		}
		if cte.Ctequery != nil {
			b.pgQueryNode(cte.Ctequery, newASTScope(scope))
		}
		if !wc.Recursive {
			scope.addCTE(cteID)
		}
	}
}

func (b *bpBuilder) pgQueryNode(node *pgnode.Node, scope *astScope) {
	if node == nil {
		return
	}
	switch n := node.Node.(type) {
	case *pgnode.Node_SelectStmt:
		b.pgSelect(n.SelectStmt, scope, false)
	case *pgnode.Node_InsertStmt:
		b.pgInsert(n.InsertStmt, scope)
	case *pgnode.Node_UpdateStmt:
		b.pgUpdate(n.UpdateStmt, scope)
	case *pgnode.Node_DeleteStmt:
		b.pgDelete(n.DeleteStmt, scope)
	case *pgnode.Node_MergeStmt:
		b.pgMerge(n.MergeStmt, scope)
	}
}

func (b *bpBuilder) pgSelect(s *pgnode.SelectStmt, parent *astScope, isSubquery bool) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	b.pgWithClause(s.WithClause, scope)
	if s.Larg != nil || s.Rarg != nil {
		if s.Larg != nil {
			b.pgSelect(s.Larg, scope, isSubquery)
		}
		if s.Rarg != nil {
			b.pgSelect(s.Rarg, scope, isSubquery)
		}
		b.pgExprSlice(s.SortClause, scope, RelationRead)
		b.pgExpr(s.LimitCount, scope, RelationRead)
		b.pgExpr(s.LimitOffset, scope, RelationRead)
		return
	}
	for _, row := range s.ValuesLists {
		b.pgExpr(row, scope, RelationRead)
	}
	for i, from := range s.FromClause {
		rel := RelationRead
		if i > 0 {
			rel = RelationJoin
		}
		b.pgFromItem(from, scope, rel)
	}
	b.pgExprSlice(s.DistinctClause, scope, RelationRead)
	b.pgExprSlice(s.TargetList, scope, RelationRead)
	b.pgExpr(s.WhereClause, scope, RelationFilter)
	b.pgExprSlice(s.GroupClause, scope, RelationRead)
	b.pgExpr(s.HavingClause, scope, RelationFilter)
	b.pgExprSlice(s.WindowClause, scope, RelationRead)
	b.pgExprSlice(s.SortClause, scope, RelationRead)
	b.pgExpr(s.LimitCount, scope, RelationRead)
	b.pgExpr(s.LimitOffset, scope, RelationRead)
}

func (b *bpBuilder) pgFromItem(node *pgnode.Node, scope *astScope, rel Relation) {
	if node == nil {
		return
	}
	switch n := node.Node.(type) {
	case *pgnode.Node_RangeVar:
		b.pgFromRangeVar(n.RangeVar, scope, rel)
	case *pgnode.Node_JoinExpr:
		if n.JoinExpr == nil {
			return
		}
		b.pgFromItem(n.JoinExpr.Larg, scope, rel)
		b.pgFromItem(n.JoinExpr.Rarg, scope, RelationJoin)
		b.pgExpr(n.JoinExpr.Quals, scope, RelationJoin)
		for _, u := range n.JoinExpr.UsingClause {
			if s := u.GetString_(); s != nil && s.Sval != "" {
				b.addColumnRef(b.qt.ident(s.Sval), astTableIdent{}, RelationJoin, true)
			}
		}
	case *pgnode.Node_RangeTableSample:
		if n.RangeTableSample != nil {
			b.pgFromItem(n.RangeTableSample.Relation, scope, rel)
			b.pgExprSlice(n.RangeTableSample.Args, scope, RelationRead)
			b.pgExpr(n.RangeTableSample.Repeatable, scope, RelationRead)
		}
	default:
		b.pgFromDerivedOrFunc(node, scope)
	}
}

func (b *bpBuilder) pgFromRangeVar(rv *pgnode.RangeVar, scope *astScope, rel Relation) {
	if rv == nil {
		return
	}
	table := b.pgTableFromRangeVar(rv)
	if rv.Schemaname == "" {
		if cteTable, ok := scope.lookupCTE(table.Name); ok {
			table = cteTable
		}
	}
	alias := astIdent{}
	if rv.Alias != nil && rv.Alias.Aliasname != "" {
		alias = b.qt.ident(rv.Alias.Aliasname)
	}
	b.addTableRef(table, rel, !table.isVirtual(), ValidityConditionNone)
	scope.addSource(table, alias)
	if alias.Name != "" && !table.isVirtual() {
		b.addAliasRef(alias, table)
	}
}

func (b *bpBuilder) pgFromDerivedOrFunc(node *pgnode.Node, scope *astScope) {
	var aliasNode *pgnode.Alias
	switch n := node.Node.(type) {
	case *pgnode.Node_RangeSubselect:
		if n.RangeSubselect == nil {
			return
		}
		b.pgQueryNode(n.RangeSubselect.Subquery, scope)
		aliasNode = n.RangeSubselect.Alias
	case *pgnode.Node_RangeFunction:
		if n.RangeFunction == nil {
			return
		}
		b.pgExprSlice(n.RangeFunction.Functions, scope, RelationRead)
		aliasNode = n.RangeFunction.Alias
	case *pgnode.Node_RangeTableFunc:
		if n.RangeTableFunc == nil {
			return
		}
		b.pgExpr(n.RangeTableFunc.Docexpr, scope, RelationRead)
		aliasNode = n.RangeTableFunc.Alias
	case *pgnode.Node_JsonTable:
		if n.JsonTable == nil {
			return
		}
		if n.JsonTable.ContextItem != nil {
			b.pgExpr(n.JsonTable.ContextItem.RawExpr, scope, RelationRead)
		}
		aliasNode = n.JsonTable.Alias
	}
	if aliasNode != nil && aliasNode.Aliasname != "" {
		alias := b.qt.ident(aliasNode.Aliasname)
		scope.addSource(astTableIdent{Name: alias, Namespace: "cte"}, alias)
	}
}

func (b *bpBuilder) pgInsert(s *pgnode.InsertStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	b.pgWithClause(s.WithClause, scope)
	target := b.pgTableFromRangeVar(s.Relation)
	alias := astIdent{}
	if s.Relation != nil && s.Relation.Alias != nil && s.Relation.Alias.Aliasname != "" {
		alias = b.qt.ident(s.Relation.Alias.Aliasname)
	}
	b.addTableRef(target, RelationWrite, true, ValidityConditionNone)
	scope.addSource(target, alias)
	if alias.Name != "" {
		b.addAliasRef(alias, target)
	}
	for _, raw := range s.Cols {
		if rt := raw.GetResTarget(); rt != nil && rt.Name != "" {
			b.addColumnRef(b.qt.identAt(int(rt.Location), rt.Name), target, RelationWrite, true)
		}
	}
	if s.SelectStmt != nil {
		b.pgSelect(s.SelectStmt.GetSelectStmt(), scope, false)
	}
	if oc := s.OnConflictClause; oc != nil {
		ocScope := newASTScope(scope)
		excludedID := astIdent{Name: "excluded", Quoted: false}
		ocScope.addSource(target, excludedID)
		if oc.Infer != nil {
			for _, elem := range oc.Infer.IndexElems {
				if ie := elem.GetIndexElem(); ie != nil {
					if ie.Name != "" {
						b.addColumnRef(b.qt.ident(ie.Name), target, RelationFilter, true)
					}
					b.pgExpr(ie.Expr, scope, RelationFilter)
				}
			}
			b.pgExpr(oc.Infer.WhereClause, scope, RelationFilter)
		}
		b.pgUpdateTargetList(oc.TargetList, target, alias, ocScope)
		b.pgExpr(oc.WhereClause, ocScope, RelationFilter)
	}
	b.pgExprSlice(s.ReturningList, scope, RelationRead)
}

func (b *bpBuilder) pgEnterDMLTarget(wc *pgnode.WithClause, rv *pgnode.RangeVar, rel Relation, parent *astScope) (astTableIdent, astIdent, *astScope) {
	scope := newASTScope(parent)
	b.pgWithClause(wc, scope)
	target := b.pgTableFromRangeVar(rv)
	var alias astIdent
	if rv != nil && rv.Alias != nil && rv.Alias.Aliasname != "" {
		alias = b.qt.ident(rv.Alias.Aliasname)
	}
	b.addTableRef(target, rel, true, ValidityConditionNone)
	scope.addSource(target, alias)
	if alias.Name != "" {
		b.addAliasRef(alias, target)
	}
	return target, alias, scope
}

func (b *bpBuilder) pgUpdate(s *pgnode.UpdateStmt, parent *astScope) {
	if s == nil {
		return
	}
	target, alias, scope := b.pgEnterDMLTarget(s.WithClause, s.Relation, RelationTarget, parent)
	for _, from := range s.FromClause {
		b.pgFromItem(from, scope, RelationJoin)
	}
	b.pgUpdateTargetList(s.TargetList, target, alias, scope)
	b.pgExpr(s.WhereClause, scope, RelationFilter)
	b.pgExprSlice(s.ReturningList, scope, RelationRead)
}

func (b *bpBuilder) pgUpdateTargetList(list []*pgnode.Node, target astTableIdent, targetAlias astIdent, scope *astScope) {
	for _, raw := range list {
		rt := raw.GetResTarget()
		if rt == nil {
			continue
		}
		if rt.Name != "" {
			if len(rt.Indirection) == 1 {
				if sub := rt.Indirection[0].GetString_(); sub != nil && sub.Sval != "" {
					if targetAlias.Name != "" && strings.EqualFold(rt.Name, targetAlias.Name) {
						b.addAliasRef(b.qt.identAt(int(rt.Location), rt.Name), target)
						b.addColumnRef(b.qt.ident(sub.Sval), target, RelationWrite, true)
						b.pgExpr(rt.Val, scope, RelationRead)
						continue
					}
				}
			}
			b.addColumnRef(b.qt.identAt(int(rt.Location), rt.Name), target, RelationWrite, true)
		}
		b.pgExpr(rt.Val, scope, RelationRead)
	}
}

func (b *bpBuilder) pgDelete(s *pgnode.DeleteStmt, parent *astScope) {
	if s == nil {
		return
	}
	_, _, scope := b.pgEnterDMLTarget(s.WithClause, s.Relation, RelationTarget, parent)
	for _, u := range s.UsingClause {
		b.pgFromItem(u, scope, RelationJoin)
	}
	b.pgExpr(s.WhereClause, scope, RelationFilter)
	b.pgExprSlice(s.ReturningList, scope, RelationRead)
}

func (b *bpBuilder) pgMerge(s *pgnode.MergeStmt, parent *astScope) {
	if s == nil {
		return
	}
	target, alias, scope := b.pgEnterDMLTarget(s.WithClause, s.Relation, RelationTarget, parent)
	b.pgFromItem(s.SourceRelation, scope, RelationJoin)
	b.pgExpr(s.JoinCondition, scope, RelationJoin)
	for _, raw := range s.MergeWhenClauses {
		wc := raw.GetMergeWhenClause()
		if wc == nil {
			continue
		}
		b.pgExpr(wc.Condition, scope, RelationFilter)
		switch wc.CommandType {
		case pgnode.CmdType_CMD_UPDATE:
			b.pgUpdateTargetList(wc.TargetList, target, alias, scope)
		case pgnode.CmdType_CMD_INSERT:
			for _, t := range wc.TargetList {
				if rt := t.GetResTarget(); rt != nil && rt.Name != "" {
					b.addColumnRef(b.qt.identAt(int(rt.Location), rt.Name), target, RelationWrite, true)
				}
			}
			b.pgExprSlice(wc.Values, scope, RelationRead)
		}
	}
	b.pgExprSlice(s.ReturningList, scope, RelationRead)
}

func (b *bpBuilder) pgExprSlice(nodes []*pgnode.Node, scope *astScope, rel Relation) {
	for _, n := range nodes {
		b.pgExpr(n, scope, rel)
	}
}

func (b *bpBuilder) pgExpr(node *pgnode.Node, scope *astScope, rel Relation) {
	if node == nil {
		return
	}
	switch n := node.Node.(type) {
	case *pgnode.Node_ColumnRef:
		b.pgColumnRef(n.ColumnRef, scope, rel)
	case *pgnode.Node_FuncCall:
		b.pgFuncCallExpr(n.FuncCall, scope, rel)
	case *pgnode.Node_JsonValueExpr, *pgnode.Node_JsonObjectConstructor, *pgnode.Node_JsonKeyValue,
		*pgnode.Node_JsonArrayConstructor, *pgnode.Node_JsonFuncExpr, *pgnode.Node_JsonIsPredicate:
		b.pgJSONExpr(node, scope, rel)
	case *pgnode.Node_SqlvalueFunction, *pgnode.Node_AConst, *pgnode.Node_ParamRef:
		// Literals, parameters, and niladic SQL value functions produce no catalog objects.
	default:
		b.pgCompoundExpr(node, scope, rel)
	}
}

func (b *bpBuilder) pgFuncCallExpr(fc *pgnode.FuncCall, scope *astScope, rel Relation) {
	if fc == nil {
		return
	}
	if !isControlledPGFunc(pgNameList(fc.Funcname)) {
		b.markMetadataIncomplete()
	}
	b.pgExprSlice(fc.Args, scope, rel)
	b.pgExpr(fc.AggFilter, scope, RelationFilter)
	b.pgExprSlice(fc.AggOrder, scope, rel)
	if fc.Over != nil {
		b.pgExprSlice(fc.Over.PartitionClause, scope, rel)
		b.pgExprSlice(fc.Over.OrderClause, scope, rel)
	}
}

func (b *bpBuilder) pgJSONExpr(node *pgnode.Node, scope *astScope, rel Relation) {
	switch n := node.Node.(type) {
	case *pgnode.Node_JsonValueExpr:
		if n.JsonValueExpr != nil {
			b.pgExpr(n.JsonValueExpr.RawExpr, scope, rel)
		}
	case *pgnode.Node_JsonObjectConstructor:
		if n.JsonObjectConstructor != nil {
			b.pgExprSlice(n.JsonObjectConstructor.Exprs, scope, rel)
		}
	case *pgnode.Node_JsonKeyValue:
		if n.JsonKeyValue != nil {
			b.pgExpr(n.JsonKeyValue.Key, scope, rel)
			if n.JsonKeyValue.Value != nil {
				b.pgExpr(n.JsonKeyValue.Value.RawExpr, scope, rel)
			}
		}
	case *pgnode.Node_JsonArrayConstructor:
		if n.JsonArrayConstructor != nil {
			b.pgExprSlice(n.JsonArrayConstructor.Exprs, scope, rel)
		}
	case *pgnode.Node_JsonFuncExpr:
		b.pgJsonFuncExpr(n.JsonFuncExpr, scope, rel)
	case *pgnode.Node_JsonIsPredicate:
		if n.JsonIsPredicate != nil {
			b.pgExpr(n.JsonIsPredicate.Expr, scope, rel)
		}
	}
}

func (b *bpBuilder) pgJsonFuncExpr(jf *pgnode.JsonFuncExpr, scope *astScope, rel Relation) {
	if jf == nil {
		return
	}
	if jf.ContextItem != nil {
		b.pgExpr(jf.ContextItem.RawExpr, scope, rel)
	}
	for _, p := range jf.Passing {
		if ja := p.GetJsonArgument(); ja != nil && ja.Val != nil {
			b.pgExpr(ja.Val.RawExpr, scope, rel)
		}
	}
}

func (b *bpBuilder) pgCompoundExpr(node *pgnode.Node, scope *astScope, rel Relation) {
	switch n := node.Node.(type) {
	case *pgnode.Node_ResTarget:
		b.pgExpr(n.ResTarget.GetVal(), scope, rel)
	case *pgnode.Node_AExpr:
		b.pgExpr(n.AExpr.GetLexpr(), scope, rel)
		b.pgExpr(n.AExpr.GetRexpr(), scope, rel)
	case *pgnode.Node_BoolExpr:
		b.pgExprSlice(n.BoolExpr.GetArgs(), scope, rel)
	case *pgnode.Node_NullTest:
		b.pgExpr(n.NullTest.GetArg(), scope, rel)
	case *pgnode.Node_BooleanTest:
		b.pgExpr(n.BooleanTest.GetArg(), scope, rel)
	case *pgnode.Node_SubLink:
		b.pgExpr(n.SubLink.GetTestexpr(), scope, rel)
		b.pgQueryNode(n.SubLink.GetSubselect(), scope)
	case *pgnode.Node_TypeCast:
		b.pgExpr(n.TypeCast.GetArg(), scope, rel)
		b.pgCheckTypeName(n.TypeCast.GetTypeName())
	case *pgnode.Node_CaseExpr:
		b.pgExpr(n.CaseExpr.GetArg(), scope, rel)
		b.pgExprSlice(n.CaseExpr.GetArgs(), scope, rel)
		b.pgExpr(n.CaseExpr.GetDefresult(), scope, rel)
	case *pgnode.Node_CaseWhen:
		b.pgExpr(n.CaseWhen.GetExpr(), scope, rel)
		b.pgExpr(n.CaseWhen.GetResult(), scope, rel)
	case *pgnode.Node_CoalesceExpr:
		b.pgExprSlice(n.CoalesceExpr.GetArgs(), scope, rel)
	case *pgnode.Node_MinMaxExpr:
		b.pgExprSlice(n.MinMaxExpr.GetArgs(), scope, rel)
	case *pgnode.Node_AArrayExpr:
		b.pgExprSlice(n.AArrayExpr.GetElements(), scope, rel)
	case *pgnode.Node_RowExpr:
		b.pgExprSlice(n.RowExpr.GetArgs(), scope, rel)
	case *pgnode.Node_MultiAssignRef:
		b.pgExpr(n.MultiAssignRef.GetSource(), scope, rel)
	case *pgnode.Node_AIndirection:
		b.pgExpr(n.AIndirection.GetArg(), scope, rel)
		for _, ind := range n.AIndirection.GetIndirection() {
			if idx := ind.GetAIndices(); idx != nil {
				b.pgExpr(idx.Lidx, scope, rel)
				b.pgExpr(idx.Uidx, scope, rel)
			}
		}
	case *pgnode.Node_NamedArgExpr:
		b.pgExpr(n.NamedArgExpr.GetArg(), scope, rel)
	case *pgnode.Node_GroupingSet:
		b.pgExprSlice(n.GroupingSet.GetContent(), scope, rel)
	case *pgnode.Node_SortBy:
		b.pgExpr(n.SortBy.GetNode(), scope, rel)
	case *pgnode.Node_WindowDef:
		b.pgExprSlice(n.WindowDef.GetPartitionClause(), scope, rel)
		b.pgExprSlice(n.WindowDef.GetOrderClause(), scope, rel)
		b.pgExpr(n.WindowDef.GetStartOffset(), scope, rel)
		b.pgExpr(n.WindowDef.GetEndOffset(), scope, rel)
	case *pgnode.Node_CollateClause:
		b.pgExpr(n.CollateClause.GetArg(), scope, rel)
	case *pgnode.Node_List:
		b.pgExprSlice(n.List.GetItems(), scope, rel)
	case *pgnode.Node_XmlExpr:
		b.pgExprSlice(n.XmlExpr.GetArgs(), scope, rel)
		b.pgExprSlice(n.XmlExpr.GetNamedArgs(), scope, rel)
	}
}

func (b *bpBuilder) pgCheckTypeName(tn *pgnode.TypeName) {
	if tn == nil {
		return
	}
	if !isControlledPGType(pgNameList(tn.Names)) {
		b.markMetadataIncomplete()
	}
}

func (b *bpBuilder) pgColumnRef(cr *pgnode.ColumnRef, scope *astScope, rel Relation) {
	if cr == nil || len(cr.Fields) == 0 {
		return
	}
	rawNames := make([]string, 0, len(cr.Fields))
	hasStar := false
	for _, f := range cr.Fields {
		if f == nil {
			continue
		}
		if _, isStar := f.Node.(*pgnode.Node_AStar); isStar {
			hasStar = true
			break
		}
		if s := f.GetString_(); s != nil {
			rawNames = append(rawNames, s.Sval)
		}
	}
	if len(rawNames) == 0 {
		return
	}
	ids := b.qt.identChainAt(int(cr.Location), rawNames)
	if hasStar {
		if len(ids) == 1 {
			if entry, ok := scope.lookupSource(ids[0]); ok {
				if entry.isAlias && !entry.table.isVirtual() {
					b.addAliasRef(ids[0], entry.table)
				}
				return
			}
			b.addTableRef(astTableIdent{Name: ids[0]}, RelationReference, true, ValidityConditionNone)
			return
		}
		b.addTableRef(astTableIdent{Schema: ids[len(ids)-2], Name: ids[len(ids)-1]}, RelationReference, true, ValidityConditionNone)
		return
	}
	switch len(ids) {
	case 1:
		parent, _ := scope.soleSource()
		b.addColumnRef(ids[0], parent, rel, true)
	case 2:
		qual, col := ids[0], ids[1]
		if entry, ok := scope.lookupSource(qual); ok {
			if entry.isAlias && !entry.table.isVirtual() {
				b.addAliasRef(qual, entry.table)
			}
			b.addColumnRef(col, entry.table, rel, true)
			return
		}
		tbl := astTableIdent{Name: qual}
		b.addTableRef(tbl, RelationReference, true, ValidityConditionNone)
		b.addColumnRef(col, tbl, rel, true)
	default:
		schema, tblName, col := ids[len(ids)-3], ids[len(ids)-2], ids[len(ids)-1]
		tbl := astTableIdent{Schema: schema, Name: tblName}
		b.addTableRef(tbl, RelationReference, true, ValidityConditionNone)
		b.addColumnRef(col, tbl, rel, true)
	}
}
