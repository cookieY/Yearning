package fingerprint

import (
	pgnode "github.com/pganalyze/pg_query_go/v6"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func projectPGRender(
	tree *pgnode.ParseResult,
	toks []Token,
	offsetShift int,
	rewrittenPG18 bool,
	bp *astSemanticBlueprint,
) {
	if tree == nil || len(tree.Stmts) != 1 || tree.Stmts[0] == nil || tree.Stmts[0].Stmt == nil || !bp.Supported {
		return
	}
	a := newTokenAnnotator(toks, offsetShift)
	a.markAllIntervals()
	stmt := tree.Stmts[0].Stmt
	switch n := stmt.Node.(type) {
	case *pgnode.Node_SelectStmt:
		a.pgRenderSelect(n.SelectStmt, newASTScope(nil), 0)
	case *pgnode.Node_InsertStmt:
		a.pgRenderInsert(n.InsertStmt, newASTScope(nil))
	case *pgnode.Node_UpdateStmt:
		a.pgRenderUpdate(n.UpdateStmt, newASTScope(nil))
	case *pgnode.Node_DeleteStmt:
		a.pgRenderDelete(n.DeleteStmt, newASTScope(nil))
	case *pgnode.Node_MergeStmt:
		a.pgRenderMerge(n.MergeStmt, newASTScope(nil))
	case *pgnode.Node_CreateStmt:
		a.pgRenderCreateTable(n.CreateStmt)
	case *pgnode.Node_CreateTableAsStmt:
		a.pgRenderCreateTableAs(n.CreateTableAsStmt)
	case *pgnode.Node_ViewStmt:
		a.pgRenderCreateView(n.ViewStmt)
	case *pgnode.Node_IndexStmt:
		a.pgRenderCreateIndex(n.IndexStmt)
	case *pgnode.Node_AlterTableStmt:
		a.pgRenderAlterTable(n.AlterTableStmt, rewrittenPG18)
	case *pgnode.Node_RenameStmt:
		a.pgRenderRename(n.RenameStmt)
	case *pgnode.Node_DropStmt:
		a.pgRenderDrop(n.DropStmt)
	case *pgnode.Node_TruncateStmt:
		a.pgRenderTruncate(n.TruncateStmt)
	case *pgnode.Node_CommentStmt:
		a.pgRenderComment(n.CommentStmt)
	}
	a.copyInto(bp)
}

func (a *tokenAnnotator) pgTableFromRangeVar(rv *pgnode.RangeVar) astTableIdent {
	if rv == nil {
		return astTableIdent{}
	}
	return astTableIdent{
		Schema: astIdent{Name: rv.Schemaname},
		Name:   astIdent{Name: rv.Relname},
	}
}

func (a *tokenAnnotator) pgPinRangeVar(rv *pgnode.RangeVar, scope *astScope, fallback int) int {
	if rv == nil || rv.Relname == "" {
		return fallback
	}
	tbl := a.pgTableFromRangeVar(rv)
	if tbl.Schema.Name == "" && scope != nil {
		if cte, ok := scope.lookupCTE(tbl.Name); ok {
			tbl = cte
		}
	}
	_, endIdx := a.pinTableChainAt(int(rv.Location), tbl, fallback)
	if rv.Alias != nil && rv.Alias.Aliasname != "" {
		colAliases := pgNodeIdents(rv.Alias.Colnames)
		endIdx = a.pinAliasAfter(endIdx, astIdent{Name: rv.Alias.Aliasname}, colAliases)
	}
	return endIdx
}

func pgNodeIdents(nodes []*pgnode.Node) []astIdent {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]astIdent, 0, len(nodes))
	for _, n := range nodes {
		if s := n.GetString_(); s != nil && s.Sval != "" {
			out = append(out, astIdent{Name: s.Sval})
		}
	}
	return out
}

func (a *tokenAnnotator) pgRegisterFromItem(node *pgnode.Node, scope *astScope) {
	if node == nil {
		return
	}
	switch n := node.Node.(type) {
	case *pgnode.Node_RangeVar:
		if n.RangeVar == nil || n.RangeVar.Relname == "" {
			return
		}
		tbl := a.pgTableFromRangeVar(n.RangeVar)
		if tbl.Schema.Name == "" {
			if cte, ok := scope.lookupCTE(tbl.Name); ok {
				tbl = cte
			}
		}
		var alias astIdent
		if n.RangeVar.Alias != nil {
			alias = astIdent{Name: n.RangeVar.Alias.Aliasname}
		}
		scope.addSource(tbl, alias)
	case *pgnode.Node_JoinExpr:
		if n.JoinExpr != nil {
			a.pgRegisterFromItem(n.JoinExpr.Larg, scope)
			a.pgRegisterFromItem(n.JoinExpr.Rarg, scope)
		}
	case *pgnode.Node_RangeSubselect:
		if n.RangeSubselect != nil && n.RangeSubselect.Alias != nil {
			alias := astIdent{Name: n.RangeSubselect.Alias.Aliasname}
			scope.addSource(astTableIdent{Name: alias, Namespace: "cte"}, alias)
		}
	case *pgnode.Node_RangeFunction:
		if n.RangeFunction != nil && n.RangeFunction.Alias != nil {
			alias := astIdent{Name: n.RangeFunction.Alias.Aliasname}
			scope.addSource(astTableIdent{Name: alias, Namespace: "cte"}, alias)
		}
	case *pgnode.Node_RangeTableSample:
		if n.RangeTableSample != nil {
			a.pgRegisterFromItem(n.RangeTableSample.Relation, scope)
		}
	case *pgnode.Node_JsonTable:
		if n.JsonTable != nil && n.JsonTable.Alias != nil {
			alias := astIdent{Name: n.JsonTable.Alias.Aliasname}
			scope.addSource(astTableIdent{Name: alias, Namespace: "cte"}, alias)
		}
	}
}

func (a *tokenAnnotator) pgRenderWith(wc *pgnode.WithClause, scope *astScope, start int) int {
	if wc == nil {
		return start
	}
	cur := start
	for _, raw := range wc.Ctes {
		cte := raw.GetCommonTableExpr()
		if cte == nil || cte.Ctename == "" {
			continue
		}
		cteID := astIdent{Name: cte.Ctename}
		idx, endIdx := a.pinChainAt(int(cte.Location), []annotatedPart{{id: cteID, kind: privacy.KindCTE, ns: "cte"}}, cur)
		if idx >= 0 {
			cur = endIdx
		}
		colAliases := pgNodeIdents(cte.Aliascolnames)
		if len(colAliases) > 0 && cur < len(a.toks) && a.toks[cur].IsPunct("(") {
			cur = a.pinAliasAfter(cur, astIdent{}, colAliases)
		}
		if wc.Recursive {
			scope.addCTE(cteID)
		}
		if cte.Ctequery != nil {
			a.pgRenderQuery(cte.Ctequery, newASTScope(scope), cur)
			if openIdx := a.findOpenParenAfter(cur); openIdx >= 0 {
				if closeIdx := matchingParen(a.toks, openIdx); closeIdx > openIdx {
					cur = closeIdx + 1
				}
			}
		}
		if !wc.Recursive {
			scope.addCTE(cteID)
		}
	}
	return cur
}

func (a *tokenAnnotator) pgRenderQuery(node *pgnode.Node, scope *astScope, start int) {
	if node == nil {
		return
	}
	switch n := node.Node.(type) {
	case *pgnode.Node_SelectStmt:
		a.pgRenderSelect(n.SelectStmt, scope, start)
	case *pgnode.Node_InsertStmt:
		a.pgRenderInsert(n.InsertStmt, scope)
	case *pgnode.Node_UpdateStmt:
		a.pgRenderUpdate(n.UpdateStmt, scope)
	case *pgnode.Node_DeleteStmt:
		a.pgRenderDelete(n.DeleteStmt, scope)
	}
}

func (a *tokenAnnotator) pgRenderSelect(s *pgnode.SelectStmt, parent *astScope, start int) {
	if s == nil || !a.enterDepth() {
		return
	}
	defer a.leaveDepth()
	scope := newASTScope(parent)
	cur := a.pgRenderWith(s.WithClause, scope, start)
	if len(s.ValuesLists) > 0 {
		for _, vl := range s.ValuesLists {
			a.pgRenderExpr(vl, scope, cur)
		}
		a.markSpecialValuesTuplesFrom(cur, len(s.ValuesLists))
		return
	}
	if s.Larg != nil || s.Rarg != nil {
		a.pgRenderSelect(s.Larg, scope, cur)
		a.pgRenderSelect(s.Rarg, scope, cur)
		a.pgRenderExprSlice(s.SortClause, scope, cur)
		a.pgRenderExpr(s.LimitCount, scope, cur)
		a.pgRenderExpr(s.LimitOffset, scope, cur)
		a.pgRenderLocking(s.LockingClause)
		return
	}
	for _, f := range s.FromClause {
		a.pgRegisterFromItem(f, scope)
	}
	a.pgRenderTargetList(s.TargetList, scope, cur)
	fromIdx := a.findWordFrom(cur, "from")
	if fromIdx < 0 {
		fromIdx = cur
	}
	for _, f := range s.FromClause {
		fromIdx = a.pgRenderFromItem(f, scope, fromIdx)
	}
	a.pgRenderExpr(s.WhereClause, scope, cur)
	a.pgRenderExprSlice(s.DistinctClause, scope, cur)
	a.pgRenderExprSlice(s.GroupClause, scope, cur)
	a.pgRenderExpr(s.HavingClause, scope, cur)
	a.pgRenderExprSlice(s.WindowClause, scope, cur)
	a.pgRenderExprSlice(s.SortClause, scope, cur)
	a.pgRenderExpr(s.LimitCount, scope, cur)
	a.pgRenderExpr(s.LimitOffset, scope, cur)
	a.pgRenderLocking(s.LockingClause)
}

func (a *tokenAnnotator) pgRenderTargetList(targets []*pgnode.Node, scope *astScope, start int) {
	for _, raw := range targets {
		rt := raw.GetResTarget()
		if rt == nil {
			continue
		}
		a.pgRenderExpr(rt.Val, scope, start)
		if rt.Name != "" {
			endIdx := len(a.toks)
			if fromIdx := a.findWordFrom(start, "from"); fromIdx >= 0 && fromIdx < endIdx {
				endIdx = fromIdx
			}
			a.pgPinResTargetAlias(rt, start, endIdx)
		}
	}
}

func (a *tokenAnnotator) pgPinResTargetAlias(rt *pgnode.ResTarget, start, limitEnd int) {
	targetID := astIdent{Name: rt.Name}
	baseStart := max(start, 0)
	if idx, ok := a.tokIdxAtByte(int(rt.Location)); ok && idx >= baseStart {
		baseStart = idx
	}
	spanEnd := limitEnd
	depth := 0
	for i := baseStart; i < limitEnd; i++ {
		if a.toks[i].IsPunct("(") {
			depth++
		} else if a.toks[i].IsPunct(")") {
			if depth == 0 {
				spanEnd = i
				break
			}
			depth--
		} else if depth == 0 && a.toks[i].IsPunct(",") {
			spanEnd = i
			break
		}
	}
	a.pinSelectAliasInSpan(baseStart, spanEnd, targetID)
}

func (a *tokenAnnotator) pgRenderFromItem(node *pgnode.Node, scope *astScope, cur int) int {
	if node == nil {
		return cur
	}
	switch n := node.Node.(type) {
	case *pgnode.Node_RangeVar:
		return a.pgPinRangeVar(n.RangeVar, scope, cur)
	case *pgnode.Node_JoinExpr:
		return a.pgRenderJoinExpr(n.JoinExpr, scope, cur)
	case *pgnode.Node_RangeSubselect:
		return a.pgRenderRangeSubselect(n.RangeSubselect, scope, cur)
	case *pgnode.Node_RangeFunction:
		return a.pgRenderRangeFunction(n.RangeFunction, scope, cur)
	case *pgnode.Node_RangeTableSample:
		return a.pgRenderRangeTableSample(n.RangeTableSample, scope, cur)
	case *pgnode.Node_JsonTable:
		return a.pgRenderJsonTable(n.JsonTable, scope, cur)
	}
	return cur
}

func (a *tokenAnnotator) pgRenderJoinExpr(je *pgnode.JoinExpr, scope *astScope, cur int) int {
	if je == nil {
		return cur
	}
	cur = a.pgRenderFromItem(je.Larg, scope, cur)
	cur = a.pgRenderFromItem(je.Rarg, scope, cur)
	for _, u := range je.UsingClause {
		if s := u.GetString_(); s != nil && s.Sval != "" {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: s.Sval}, kind: privacy.KindColumn}})
		}
	}
	a.pgRenderExpr(je.Quals, scope, cur)
	return cur
}

func (a *tokenAnnotator) pgRenderRangeSubselect(rs *pgnode.RangeSubselect, scope *astScope, cur int) int {
	if rs == nil {
		return cur
	}
	a.pgRenderQuery(rs.Subquery, scope, cur)
	if closeIdx := a.findClosingParenAfter(cur); closeIdx >= 0 {
		cur = closeIdx + 1
	}
	if rs.Alias != nil {
		cur = a.pinAliasAfter(cur, astIdent{Name: rs.Alias.Aliasname}, pgNodeIdents(rs.Alias.Colnames))
	}
	return cur
}

func (a *tokenAnnotator) pgRenderRangeFunction(rf *pgnode.RangeFunction, scope *astScope, cur int) int {
	if rf == nil {
		return cur
	}
	for _, f := range rf.Functions {
		a.pgRenderExpr(f, scope, cur)
	}
	if rf.Alias != nil {
		aliasStart := cur
		if closeIdx := a.findClosingParenAfter(cur); closeIdx >= 0 {
			aliasStart = closeIdx + 1
		}
		cur = a.pinAliasAfter(aliasStart, astIdent{Name: rf.Alias.Aliasname}, pgNodeIdents(rf.Alias.Colnames))
	}
	return cur
}

func (a *tokenAnnotator) pgRenderRangeTableSample(ts *pgnode.RangeTableSample, scope *astScope, cur int) int {
	if ts == nil {
		return cur
	}
	cur = a.pgRenderFromItem(ts.Relation, scope, cur)
	a.pgRenderExprSlice(ts.Args, scope, cur)
	a.pgRenderExpr(ts.Repeatable, scope, cur)
	return cur
}

func (a *tokenAnnotator) pgRenderJsonTable(jt *pgnode.JsonTable, scope *astScope, cur int) int {
	if jt == nil {
		return cur
	}
	jtIdx := a.findWordAnywhere(cur, "json_table")
	if jtIdx >= 0 {
		a.pinKeepRawAt(jtIdx)
		cur = jtIdx + 1
	}
	if jt.ContextItem != nil {
		a.pgRenderExpr(jt.ContextItem.RawExpr, scope, cur)
	}
	for _, p := range jt.Passing {
		if ja := p.GetJsonArgument(); ja != nil && ja.Val != nil {
			a.pgRenderExpr(ja.Val.RawExpr, scope, cur)
		}
	}
	a.pgRenderJsonTableCols(jt.Columns, scope, cur)
	if jtIdx >= 0 && jtIdx+1 < len(a.toks) && a.toks[jtIdx+1].IsPunct("(") {
		if closeIdx := matchingParen(a.toks, jtIdx+1); closeIdx > jtIdx+1 {
			cur = closeIdx + 1
		}
	}
	if jt.Alias != nil {
		cur = a.pinAliasAfter(cur, astIdent{Name: jt.Alias.Aliasname}, pgNodeIdents(jt.Alias.Colnames))
	}
	return cur
}

func (a *tokenAnnotator) pgRenderJsonTableCols(cols []*pgnode.Node, scope *astScope, cur int) {
	for _, raw := range cols {
		col := raw.GetJsonTableColumn()
		if col == nil {
			continue
		}
		if col.Name != "" {
			if idx, ok := a.tokIdxAtByte(int(col.Location)); ok {
				a.setRole(idx, idRole{kind: privacy.KindAlias, name: a.tokIdent(idx, col.Name).Name, quoted: a.toks[idx].Kind == TokQuotedIdent})
			}
		}
		if col.TypeName != nil {
			a.pgRenderTypeName(col.TypeName, cur)
		}
		if col.OnEmpty != nil {
			a.pgRenderExpr(col.OnEmpty.GetExpr(), scope, cur)
		}
		if col.OnError != nil {
			a.pgRenderExpr(col.OnError.GetExpr(), scope, cur)
		}
		a.pgRenderJsonTableCols(col.Columns, scope, cur)
	}
}

func (a *tokenAnnotator) pgRenderLocking(locks []*pgnode.Node) {
	for _, raw := range locks {
		lc := raw.GetLockingClause()
		if lc == nil {
			continue
		}
		switch lc.Strength {
		case pgnode.LockClauseStrength_LCS_FORUPDATE, pgnode.LockClauseStrength_LCS_FORNOKEYUPDATE:
			a.addFeature("lock:update")
		case pgnode.LockClauseStrength_LCS_FORSHARE, pgnode.LockClauseStrength_LCS_FORKEYSHARE:
			a.addFeature("lock:share")
		}
		switch lc.WaitPolicy {
		case pgnode.LockWaitPolicy_LockWaitError:
			a.addFeature("lock:nowait")
		case pgnode.LockWaitPolicy_LockWaitSkip:
			a.addFeature("lock:skip_locked")
		}
	}
}

func (a *tokenAnnotator) pgRenderInsert(s *pgnode.InsertStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	cur := a.pgRenderWith(s.WithClause, scope, 0)
	cur = a.pgPinRangeVar(s.Relation, nil, cur)
	for _, raw := range s.Cols {
		if rt := raw.GetResTarget(); rt != nil && rt.Name != "" {
			if idx := a.pinIdentAt(int(rt.Location), astIdent{Name: rt.Name}, privacy.KindColumn, ""); idx >= cur {
				cur = idx + 1
			}
		}
	}
	if cur < len(a.toks) && a.toks[cur].IsPunct(")") {
		cur++
	}
	if s.SelectStmt != nil {
		a.pgRenderQuery(s.SelectStmt, scope, cur)
	}
	if s.OnConflictClause != nil {
		a.addFeature("on_conflict")
		if inf := s.OnConflictClause.Infer; inf != nil {
			if inf.Conname != "" {
				a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: inf.Conname}, kind: privacy.KindConstraint}})
			}
			a.pgRenderExprSlice(inf.IndexElems, scope, cur)
			a.pgRenderExpr(inf.WhereClause, scope, cur)
		}
		for _, raw := range s.OnConflictClause.TargetList {
			if rt := raw.GetResTarget(); rt != nil {
				a.pinIdentAt(int(rt.Location), astIdent{Name: rt.Name}, privacy.KindColumn, "")
				a.pgRenderExpr(rt.Val, scope, cur)
			}
		}
		a.pgRenderExpr(s.OnConflictClause.WhereClause, scope, cur)
	}
	if len(s.ReturningList) > 0 {
		a.addFeature("returning")
		a.pgRenderTargetList(s.ReturningList, scope, cur)
	}
}

func (a *tokenAnnotator) pgRenderUpdate(s *pgnode.UpdateStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	cur := a.pgRenderWith(s.WithClause, scope, 0)
	a.pgRegisterFromItem(&pgnode.Node{Node: &pgnode.Node_RangeVar{RangeVar: s.Relation}}, scope)
	for _, f := range s.FromClause {
		a.pgRegisterFromItem(f, scope)
	}
	cur = a.pgPinRangeVar(s.Relation, nil, cur)
	for _, raw := range s.TargetList {
		rt := raw.GetResTarget()
		if rt == nil {
			continue
		}
		a.pgRenderSetTarget(rt, scope, cur)
	}
	fromIdx := a.findWordFrom(cur, "from")
	if fromIdx < 0 {
		fromIdx = cur
	}
	for _, f := range s.FromClause {
		fromIdx = a.pgRenderFromItem(f, scope, fromIdx)
	}
	a.pgRenderExpr(s.WhereClause, scope, cur)
	if len(s.ReturningList) > 0 {
		a.addFeature("returning")
		a.pgRenderTargetList(s.ReturningList, scope, cur)
	}
}

func (a *tokenAnnotator) pgRenderSetTarget(rt *pgnode.ResTarget, scope *astScope, cur int) {
	if rt.Name != "" {
		if len(rt.Indirection) > 0 {
			if field := rt.Indirection[0].GetString_(); field != nil && field.Sval != "" {
				qualKind := privacy.KindColumn
				if entry, ok := scope.lookupSource(astIdent{Name: rt.Name}); ok && entry.isAlias {
					qualKind = privacy.KindAlias
				}
				a.pinChainAt(int(rt.Location), []annotatedPart{
					{id: astIdent{Name: rt.Name}, kind: qualKind},
					{id: astIdent{Name: field.Sval}, kind: privacy.KindColumn},
				}, cur)
			}
		} else {
			a.pinIdentAt(int(rt.Location), astIdent{Name: rt.Name}, privacy.KindColumn, "")
		}
	}
	a.pgRenderExpr(rt.Val, scope, cur)
}

func (a *tokenAnnotator) pgRenderDelete(s *pgnode.DeleteStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	cur := a.pgRenderWith(s.WithClause, scope, 0)
	a.pgRegisterFromItem(&pgnode.Node{Node: &pgnode.Node_RangeVar{RangeVar: s.Relation}}, scope)
	for _, u := range s.UsingClause {
		a.pgRegisterFromItem(u, scope)
	}
	cur = a.pgPinRangeVar(s.Relation, nil, cur)
	for _, u := range s.UsingClause {
		cur = a.pgRenderFromItem(u, scope, cur)
	}
	a.pgRenderExpr(s.WhereClause, scope, cur)
	if len(s.ReturningList) > 0 {
		a.addFeature("returning")
		a.pgRenderTargetList(s.ReturningList, scope, cur)
	}
}

func (a *tokenAnnotator) pgRenderMerge(s *pgnode.MergeStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	cur := a.pgRenderWith(s.WithClause, scope, 0)
	a.pgRegisterFromItem(&pgnode.Node{Node: &pgnode.Node_RangeVar{RangeVar: s.Relation}}, scope)
	a.pgRegisterFromItem(s.SourceRelation, scope)
	cur = a.pgPinRangeVar(s.Relation, nil, cur)
	cur = a.pgRenderFromItem(s.SourceRelation, scope, cur)
	a.pgRenderExpr(s.JoinCondition, scope, cur)
	for _, raw := range s.MergeWhenClauses {
		mc := raw.GetMergeWhenClause()
		if mc == nil {
			continue
		}
		a.pgRenderExpr(mc.Condition, scope, cur)
		for _, t := range mc.TargetList {
			if rt := t.GetResTarget(); rt != nil {
				a.pgRenderSetTarget(rt, scope, cur)
			}
		}
		a.pgRenderExprSlice(mc.Values, scope, cur)
	}
}

func (a *tokenAnnotator) findOpenParenAfter(start int) int {
	for i := max(0, start); i < len(a.toks); i++ {
		if a.toks[i].IsPunct("(") {
			return i
		}
	}
	return -1
}

func (a *tokenAnnotator) findClosingParenAfter(start int) int {
	openIdx := a.findOpenParenAfter(start)
	if openIdx < 0 {
		return -1
	}
	return matchingParen(a.toks, openIdx)
}
