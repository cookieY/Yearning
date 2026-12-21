package fingerprint

import (
	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func projectMySQLRender(
	stmts []ast.StmtNode,
	rowAlias MySQLInsertRowAliasMeta,
	toks []Token,
	offsetShift int,
	bp *astSemanticBlueprint,
) {
	if len(stmts) != 1 || stmts[0] == nil || !bp.Supported {
		return
	}
	a := newTokenAnnotator(toks, offsetShift)
	a.markAllIntervals()
	switch s := stmts[0].(type) {
	case *ast.SelectStmt:
		a.myRenderSelect(s, newASTScope(nil), 0)
	case *ast.SetOprStmt:
		a.myRenderSetOpr(s, newASTScope(nil), 0)
	case *ast.InsertStmt:
		a.myRenderInsert(s, rowAlias, newASTScope(nil))
	case *ast.UpdateStmt:
		a.myRenderUpdate(s, newASTScope(nil))
	case *ast.DeleteStmt:
		a.myRenderDelete(s, newASTScope(nil))
	case *ast.CreateTableStmt:
		a.myRenderCreateTable(s)
	case *ast.CreateIndexStmt:
		a.myRenderCreateIndex(s)
	case *ast.AlterTableStmt:
		a.myRenderAlterTable(s)
	case *ast.DropTableStmt:
		a.myRenderDropTable(s)
	case *ast.DropIndexStmt:
		a.myRenderDropIndex(s)
	case *ast.RenameTableStmt:
		a.myRenderRenameTable(s)
	case *ast.TruncateTableStmt:
		a.myRenderTruncateTable(s)
	case *ast.CreateViewStmt:
		a.myRenderCreateView(s)
	}
	a.copyInto(bp)
}

func (a *tokenAnnotator) myTableIdent(tn *ast.TableName) astTableIdent {
	if tn == nil {
		return astTableIdent{}
	}
	return astTableIdent{
		Schema: astIdent{Name: tn.Schema.O},
		Name:   astIdent{Name: tn.Name.O},
	}
}

func (a *tokenAnnotator) myPinTableName(tn *ast.TableName, scope *astScope, start int) int {
	if tn == nil || tn.Name.O == "" {
		return start
	}
	tbl := a.myTableIdent(tn)
	if tbl.Schema.Name == "" && scope != nil {
		if cte, ok := scope.lookupCTE(tbl.Name); ok {
			tbl = cte
		}
	}
	_, endIdx := a.pinTableChainAt(tn.OriginTextPosition(), tbl, start)
	return endIdx
}

func (a *tokenAnnotator) myRegisterFromClause(tr *ast.TableRefsClause, scope *astScope) {
	if tr == nil || tr.TableRefs == nil {
		return
	}
	a.myRegisterJoin(tr.TableRefs, scope)
}

func (a *tokenAnnotator) myRegisterJoin(j *ast.Join, scope *astScope) {
	if j == nil {
		return
	}
	a.myRegisterResultSet(j.Left, scope)
	a.myRegisterResultSet(j.Right, scope)
}

func (a *tokenAnnotator) myRegisterResultSet(rs ast.ResultSetNode, scope *astScope) {
	if rs == nil {
		return
	}
	switch n := rs.(type) {
	case *ast.Join:
		a.myRegisterJoin(n, scope)
	case *ast.TableSource:
		var alias astIdent
		if n.AsName.O != "" {
			alias = astIdent{Name: n.AsName.O}
		}
		switch src := n.Source.(type) {
		case *ast.TableName:
			tbl := a.myTableIdent(src)
			if tbl.Schema.Name == "" {
				if cte, ok := scope.lookupCTE(tbl.Name); ok {
					tbl = cte
				}
			}
			scope.addSource(tbl, alias)
		default:
			if alias.Name != "" {
				scope.addSource(astTableIdent{Name: alias, Namespace: "cte"}, alias)
			}
		}
	case *ast.TableName:
		tbl := a.myTableIdent(n)
		if tbl.Schema.Name == "" {
			if cte, ok := scope.lookupCTE(tbl.Name); ok {
				tbl = cte
			}
		}
		scope.addSource(tbl, astIdent{})
	}
}

func (a *tokenAnnotator) myRenderWith(wc *ast.WithClause, scope *astScope, start int) int {
	if wc == nil {
		return start
	}
	cur := start
	for _, cte := range wc.CTEs {
		if cte == nil || cte.Name.O == "" {
			continue
		}
		cteID := astIdent{Name: cte.Name.O}
		idx, endIdx := a.pinChainFrom(cur, []annotatedPart{{id: cteID, kind: privacy.KindCTE, ns: "cte"}})
		if idx >= 0 {
			cur = endIdx
		}
		if len(cte.ColNameList) > 0 && cur < len(a.toks) && a.toks[cur].IsPunct("(") {
			cols := make([]astIdent, 0, len(cte.ColNameList))
			for _, c := range cte.ColNameList {
				cols = append(cols, astIdent{Name: c.O})
			}
			cur = a.pinAliasAfter(cur, astIdent{}, cols)
		}
		if wc.IsRecursive {
			scope.addCTE(cteID)
		}
		if cte.Query != nil {
			a.myRenderResultSet(cte.Query.Query, newASTScope(scope), cur)
			if openIdx := a.findOpenParenAfter(cur); openIdx >= 0 {
				if closeIdx := matchingParen(a.toks, openIdx); closeIdx > openIdx {
					cur = closeIdx + 1
				}
			}
		}
		if !wc.IsRecursive {
			scope.addCTE(cteID)
		}
	}
	return cur
}

func (a *tokenAnnotator) myRenderResultSet(rs ast.ResultSetNode, scope *astScope, start int) int {
	if rs == nil {
		return start
	}
	switch n := rs.(type) {
	case *ast.SelectStmt:
		return a.myRenderSelect(n, scope, start)
	case *ast.SetOprStmt:
		return a.myRenderSetOpr(n, scope, start)
	case *ast.Join:
		return a.myRenderJoin(n, scope, start)
	case *ast.TableSource:
		return a.myRenderTableSource(n, scope, start)
	case *ast.TableName:
		return a.myPinTableName(n, scope, start)
	}
	return start
}

func (a *tokenAnnotator) myRenderSetOpr(s *ast.SetOprStmt, parent *astScope, start int) int {
	if s == nil || !a.enterDepth() {
		return start
	}
	defer a.leaveDepth()
	scope := newASTScope(parent)
	cur := a.myRenderWith(s.With, scope, start)
	if s.SelectList != nil {
		for _, sel := range s.SelectList.Selects {
			for cur < len(a.toks) && isAnyWord(a.toks[cur], "union", "all", "distinct", "intersect", "except") {
				cur++
			}
			if cur < len(a.toks) && a.toks[cur].IsPunct("(") {
				closeIdx := matchingParen(a.toks, cur)
				if rs, ok := sel.(ast.ResultSetNode); ok {
					a.myRenderResultSet(rs, scope, cur+1)
				}
				if closeIdx > cur {
					cur = closeIdx + 1
				}
				continue
			}
			if rs, ok := sel.(ast.ResultSetNode); ok {
				cur = a.myRenderResultSet(rs, scope, cur)
			}
		}
	}
	if s.OrderBy != nil {
		for _, item := range s.OrderBy.Items {
			a.myRenderExpr(item.Expr, scope, cur)
		}
	}
	a.myRenderLimit(s.Limit, scope, cur)
	return cur
}

func (a *tokenAnnotator) myRenderSelect(s *ast.SelectStmt, parent *astScope, start int) int {
	if s == nil || !a.enterDepth() {
		return start
	}
	defer a.leaveDepth()
	scope := newASTScope(parent)
	cur := a.myRenderWith(s.With, scope, start)
	if selIdx := a.findWordAnywhere(cur, "select"); selIdx >= 0 {
		cur = selIdx + 1
	}
	a.myRegisterFromClause(s.From, scope)
	fromIdx := a.findWordFrom(cur, "from")
	fieldEnd := len(a.toks)
	if fromIdx >= 0 {
		fieldEnd = fromIdx
	} else if whereIdx := a.findWordFrom(cur, "where"); whereIdx >= 0 {
		fieldEnd = whereIdx
	}
	if s.Fields != nil {
		a.myRenderSelectFields(s.Fields.Fields, scope, cur, fieldEnd)
	}
	if fromIdx >= 0 && s.From != nil {
		cur = fromIdx + 1
		cur = a.myRenderJoin(s.From.TableRefs, scope, cur)
	}
	if s.Where != nil {
		a.myRenderExpr(s.Where, scope, cur)
	}
	if s.GroupBy != nil {
		for _, item := range s.GroupBy.Items {
			a.myRenderExpr(item.Expr, scope, cur)
		}
	}
	if s.Having != nil {
		a.myRenderExpr(s.Having.Expr, scope, cur)
	}
	for _, ws := range s.WindowSpecs {
		a.myRenderWindowSpec(ws, scope, cur)
	}
	if s.OrderBy != nil {
		for _, item := range s.OrderBy.Items {
			a.myRenderExpr(item.Expr, scope, cur)
		}
	}
	a.myRenderLimit(s.Limit, scope, cur)
	a.myRenderLockInfo(s.LockInfo)
	return cur
}

func (a *tokenAnnotator) myRenderSelectFields(fields []*ast.SelectField, scope *astScope, start, end int) {
	spans := topLevelCommaSpans(a.toks, start, end)
	for i, f := range fields {
		if f == nil {
			continue
		}
		spStart, spEnd := start, end
		if i < len(spans) {
			spStart, spEnd = spans[i][0], spans[i][1]
		}
		if f.WildCard != nil {
			if f.WildCard.Table.O != "" {
				var parts []annotatedPart
				if f.WildCard.Schema.O != "" {
					parts = append(parts, annotatedPart{id: astIdent{Name: f.WildCard.Schema.O}, kind: privacy.KindSchema})
				}
				qualKind := privacy.KindTable
				ns := ""
				if entry, ok := scope.lookupSource(astIdent{Name: f.WildCard.Table.O}); ok {
					if entry.isAlias {
						qualKind = privacy.KindAlias
					} else if entry.table.isVirtual() {
						qualKind = privacy.KindCTE
						ns = "cte"
					}
				}
				parts = append(parts, annotatedPart{id: astIdent{Name: f.WildCard.Table.O}, kind: qualKind, ns: ns})
				a.pinChainFrom(spStart, parts)
			}
			continue
		}
		a.myRenderExpr(f.Expr, scope, spStart)
		if f.AsName.O != "" {
			a.pinSelectAliasInSpan(spStart, spEnd, astIdent{Name: f.AsName.O})
		}
	}
}

func (a *tokenAnnotator) myRenderJoin(j *ast.Join, scope *astScope, cur int) int {
	if j == nil {
		return cur
	}
	cur = a.myRenderResultSet(j.Left, scope, cur)
	if j.Right != nil {
		cur = a.myRenderResultSet(j.Right, scope, cur)
	}
	for _, u := range j.Using {
		if u != nil && u.Name.O != "" {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: u.Name.O}, kind: privacy.KindColumn}})
		}
	}
	if j.On != nil && j.On.Expr != nil {
		a.myRenderExpr(j.On.Expr, scope, cur)
	}
	return cur
}

func (a *tokenAnnotator) myRenderTableSource(ts *ast.TableSource, scope *astScope, cur int) int {
	if ts == nil {
		return cur
	}
	switch src := ts.Source.(type) {
	case *ast.TableName:
		cur = a.myPinTableName(src, scope, cur)
	default:
		if rs, ok := src.(ast.ResultSetNode); ok {
			openIdx := a.findOpenParenAfter(cur)
			a.myRenderResultSet(rs, scope, max(cur, openIdx))
			if openIdx >= 0 {
				if closeIdx := matchingParen(a.toks, openIdx); closeIdx > openIdx {
					cur = closeIdx + 1
				}
			}
		}
	}
	if ts.AsName.O != "" {
		cur = a.pinAliasAfter(cur, astIdent{Name: ts.AsName.O}, nil)
	}
	return cur
}

func (a *tokenAnnotator) myRenderLimit(lim *ast.Limit, scope *astScope, cur int) {
	if lim == nil {
		return
	}
	if lim.Offset != nil {
		a.markSpecialLimitCommaFrom(cur)
	}
	a.myRenderExpr(lim.Count, scope, cur)
	a.myRenderExpr(lim.Offset, scope, cur)
}

func (a *tokenAnnotator) myRenderLockInfo(li *ast.SelectLockInfo) {
	if li == nil {
		return
	}
	switch li.LockType {
	case ast.SelectLockForUpdate, ast.SelectLockForUpdateNoWait, ast.SelectLockForUpdateWaitN, ast.SelectLockForUpdateSkipLocked:
		a.addFeature("lock:update")
	case ast.SelectLockForShare, ast.SelectLockForShareNoWait, ast.SelectLockForShareSkipLocked:
		a.addFeature("lock:share")
	}
	switch li.LockType {
	case ast.SelectLockForUpdateNoWait, ast.SelectLockForShareNoWait:
		a.addFeature("lock:nowait")
	case ast.SelectLockForUpdateSkipLocked, ast.SelectLockForShareSkipLocked:
		a.addFeature("lock:skip_locked")
	}
}

func (a *tokenAnnotator) myRenderInsert(s *ast.InsertStmt, rowAlias MySQLInsertRowAliasMeta, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	cur := 0
	if s.Table != nil && s.Table.TableRefs != nil {
		a.myRegisterJoin(s.Table.TableRefs, scope)
		cur = a.myRenderJoin(s.Table.TableRefs, scope, cur)
	}
	cur = a.myRenderInsertSource(s, scope, cur)
	cur = a.myRenderInsertRowAlias(rowAlias, scope, cur)
	if len(s.OnDuplicate) > 0 {
		a.addFeature("on_duplicate_key_update")
		if upIdx := a.findWordAnywhere(cur, "update"); upIdx >= 0 {
			cur = upIdx + 1
		}
		a.myRenderAssignments(s.OnDuplicate, scope, cur)
	}
}

func (a *tokenAnnotator) myRenderInsertSource(s *ast.InsertStmt, scope *astScope, cur int) int {
	if s.Setlist {
		cur = a.myRenderInsertSetlist(s, scope, cur)
	} else {
		cur = a.myRenderInsertValues(s, scope, cur)
	}
	if rs, ok := s.Select.(ast.ResultSetNode); ok {
		cur = a.myRenderResultSet(rs, scope, cur)
	}
	return cur
}

func (a *tokenAnnotator) myRenderInsertSetlist(s *ast.InsertStmt, scope *astScope, cur int) int {
	if setIdx := a.findWordFrom(cur, "set"); setIdx >= 0 {
		cur = setIdx + 1
	}
	for i, col := range s.Columns {
		if col != nil && col.Name.O != "" {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: col.Name.O}, kind: privacy.KindColumn}})
		}
		if len(s.Lists) > 0 && i < len(s.Lists[0]) {
			a.myRenderExpr(s.Lists[0][i], scope, cur)
		}
	}
	// Advance past the last assignment RHS expression to a top-level AS (row alias) or ON (ODKU).
	if asIdx := a.findWordFrom(cur, "as"); asIdx >= 0 {
		if onIdx := a.findWordFrom(cur, "on"); onIdx < 0 || asIdx < onIdx {
			return asIdx
		}
	}
	return cur
}

func (a *tokenAnnotator) myRenderInsertValues(s *ast.InsertStmt, scope *astScope, cur int) int {
	for _, col := range s.Columns {
		if col != nil && col.Name.O != "" {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: col.Name.O}, kind: privacy.KindColumn}})
		}
	}
	for _, row := range s.Lists {
		for _, expr := range row {
			a.myRenderExpr(expr, scope, cur)
		}
	}
	if len(s.Lists) > 0 {
		return a.markSpecialValuesTuplesFrom(cur, len(s.Lists))
	}
	return cur
}

func (a *tokenAnnotator) myRenderInsertRowAlias(rowAlias MySQLInsertRowAliasMeta, scope *astScope, cur int) int {
	if rowAlias.RowAlias == "" {
		return cur
	}
	colAliases := make([]astIdent, 0, len(rowAlias.ColAliases))
	for _, c := range rowAlias.ColAliases {
		colAliases = append(colAliases, astIdent{Name: c})
	}
	raID := astIdent{Name: rowAlias.RowAlias, Quoted: rowAlias.RowAliasQuoted}
	cur = a.pinAliasAfter(cur, raID, colAliases)
	scope.addSource(astTableIdent{Name: raID, Namespace: "cte"}, raID)
	return cur
}

func (a *tokenAnnotator) myRenderAssignments(list []*ast.Assignment, scope *astScope, cur int) int {
	for _, assign := range list {
		if assign == nil {
			continue
		}
		if assign.Column != nil {
			_, cur = a.myPinColumnName(assign.Column, scope, cur)
		}
		a.myRenderExpr(assign.Expr, scope, cur)
	}
	return cur
}

func (a *tokenAnnotator) myRenderUpdate(s *ast.UpdateStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	cur := 0
	if s.TableRefs != nil {
		a.myRegisterFromClause(s.TableRefs, scope)
		cur = a.myRenderJoin(s.TableRefs.TableRefs, scope, cur)
	}
	if setIdx := a.findWordFrom(cur, "set"); setIdx >= 0 {
		cur = setIdx + 1
	}
	cur = a.myRenderAssignments(s.List, scope, cur)
	a.myRenderExpr(s.Where, scope, cur)
	if s.Order != nil {
		for _, item := range s.Order.Items {
			a.myRenderExpr(item.Expr, scope, cur)
		}
	}
	a.myRenderLimit(s.Limit, scope, cur)
}

func (a *tokenAnnotator) myRenderDelete(s *ast.DeleteStmt, parent *astScope) {
	if s == nil {
		return
	}
	scope := newASTScope(parent)
	cur := 0
	if s.TableRefs != nil {
		a.myRegisterFromClause(s.TableRefs, scope)
	}
	if s.Tables != nil {
		for _, tn := range s.Tables.Tables {
			cur = a.myPinTableName(tn, scope, cur)
		}
	}
	if s.TableRefs != nil && s.TableRefs.TableRefs != nil {
		cur = a.myRenderJoin(s.TableRefs.TableRefs, scope, cur)
	}
	a.myRenderExpr(s.Where, scope, cur)
	if s.Order != nil {
		for _, item := range s.Order.Items {
			a.myRenderExpr(item.Expr, scope, cur)
		}
	}
	a.myRenderLimit(s.Limit, scope, cur)
}
