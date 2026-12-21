package fingerprint

import (
	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func (a *tokenAnnotator) myRenderCreateTable(s *ast.CreateTableStmt) {
	if s == nil {
		return
	}
	cur := a.myPinTableName(s.Table, nil, 0)
	if s.Select != nil {
		if rs, ok := s.Select.(ast.ResultSetNode); ok {
			a.myRenderResultSet(rs, newASTScope(nil), cur)
		}
		return
	}
	if s.ReferTable != nil {
		a.myPinTableName(s.ReferTable, nil, cur)
		return
	}
	if cur < len(a.toks) && a.toks[cur].IsPunct("(") {
		closeIdx := matchingParen(a.toks, cur)
		if closeIdx > cur {
			spans := topLevelCommaSpans(a.toks, cur+1, closeIdx)
			a.myRenderCreateTableItems(s, spans)
			cur = closeIdx + 1
		}
	}
	a.markControlledOptionSpan(cur, len(a.toks))
}

func (a *tokenAnnotator) myRenderCreateTableItems(s *ast.CreateTableStmt, spans [][2]int) {
	scope := newASTScope(nil)
	colIdx, conIdx := 0, 0
	for _, sp := range spans {
		spStart, spEnd := sp[0], sp[1]
		if spStart >= spEnd {
			continue
		}
		head := a.toks[spStart]
		isCon := isAnyWord(head, "primary", "unique", "key", "index", "constraint", "foreign", "check", "fulltext", "spatial")
		if isCon && conIdx < len(s.Constraints) {
			a.myRenderConstraintSpan(s.Constraints[conIdx], scope, spStart, spEnd)
			conIdx++
			continue
		}
		if colIdx < len(s.Cols) {
			a.myRenderColumnDefSpan(s.Cols[colIdx], scope, spStart, spEnd)
			colIdx++
		}
	}
}

func (a *tokenAnnotator) myRenderColumnDefSpan(col *ast.ColumnDef, scope *astScope, spStart, spEnd int) {
	if col == nil || col.Name == nil {
		return
	}
	_, cur := a.pinChainFrom(spStart, []annotatedPart{{id: astIdent{Name: col.Name.Name.O}, kind: privacy.KindColumn}})
	cur = a.pinControlledTypeAt(cur)
	a.markControlledOptionSpan(cur, spEnd)
	for _, opt := range col.Options {
		if opt == nil {
			continue
		}
		if opt.Tp == ast.ColumnOptionReference && opt.Refer != nil && opt.Refer.Table != nil {
			refEnd := a.myPinTableName(opt.Refer.Table, nil, cur)
			for _, k := range opt.Refer.IndexPartSpecifications {
				if k != nil && k.Column != nil {
					_, refEnd = a.pinChainFrom(refEnd, []annotatedPart{{id: astIdent{Name: k.Column.Name.O}, kind: privacy.KindColumn}})
				}
			}
		}
		if opt.Expr != nil {
			a.myRenderExpr(opt.Expr, scope, cur)
		}
	}
}

func (a *tokenAnnotator) myRenderConstraintSpan(con *ast.Constraint, scope *astScope, spStart, spEnd int) {
	if con == nil {
		return
	}
	cur := spStart
	if con.Name != "" {
		kind := privacy.KindIndex
		if con.Tp == ast.ConstraintCheck || con.Tp == ast.ConstraintForeignKey || hasExplicitConstraintName(a.toks[spStart:spEnd], con.Name) {
			kind = privacy.KindConstraint
		}
		_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: con.Name}, kind: kind}})
	}
	for _, k := range con.Keys {
		if k != nil && k.Column != nil {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: k.Column.Name.O}, kind: privacy.KindColumn}})
		}
	}
	if con.Refer != nil && con.Refer.Table != nil {
		refEnd := a.myPinTableName(con.Refer.Table, nil, cur)
		for _, k := range con.Refer.IndexPartSpecifications {
			if k != nil && k.Column != nil {
				_, refEnd = a.pinChainFrom(refEnd, []annotatedPart{{id: astIdent{Name: k.Column.Name.O}, kind: privacy.KindColumn}})
			}
		}
	}
	a.markControlledOptionSpan(spStart, spEnd)
	if con.Expr != nil {
		a.myRenderExpr(con.Expr, scope, spStart)
	}
}

func (a *tokenAnnotator) myRenderCreateIndex(s *ast.CreateIndexStmt) {
	if s == nil {
		return
	}
	cur := 0
	if s.IndexName != "" {
		_, cur = a.pinChainFrom(0, []annotatedPart{{id: astIdent{Name: s.IndexName}, kind: privacy.KindIndex}})
	}
	cur = a.myPinTableName(s.Table, nil, cur)
	for _, spec := range s.IndexPartSpecifications {
		if spec != nil && spec.Column != nil {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: spec.Column.Name.O}, kind: privacy.KindColumn}})
		}
	}
	a.markControlledOptionSpan(cur, len(a.toks))
}

func (a *tokenAnnotator) myRenderAlterTable(s *ast.AlterTableStmt) {
	if s == nil {
		return
	}
	cur := a.myPinTableName(s.Table, nil, 0)
	spans := topLevelCommaSpans(a.toks, cur, len(a.toks))
	scope := newASTScope(nil)
	for i, spec := range s.Specs {
		if spec == nil {
			continue
		}
		spStart, spEnd := cur, len(a.toks)
		if i < len(spans) {
			spStart, spEnd = spans[i][0], spans[i][1]
		}
		a.myRenderAlterSpec(spec, scope, spStart, spEnd)
	}
}

func (a *tokenAnnotator) myRenderAlterSpec(spec *ast.AlterTableSpec, scope *astScope, spStart, spEnd int) {
	switch spec.Tp {
	case ast.AlterTableAddColumns, ast.AlterTableModifyColumn:
		for _, col := range spec.NewColumns {
			a.myRenderColumnDefSpan(col, scope, spStart, spEnd)
		}
		if spec.Position != nil && spec.Position.RelativeColumn != nil {
			a.pinChainFrom(spStart, []annotatedPart{{id: astIdent{Name: spec.Position.RelativeColumn.Name.O}, kind: privacy.KindColumn}})
		}
	case ast.AlterTableChangeColumn:
		cur := spStart
		if spec.OldColumnName != nil {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: spec.OldColumnName.Name.O}, kind: privacy.KindColumn}})
		}
		for _, col := range spec.NewColumns {
			a.myRenderColumnDefSpan(col, scope, cur, spEnd)
		}
		if spec.Position != nil && spec.Position.RelativeColumn != nil {
			a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: spec.Position.RelativeColumn.Name.O}, kind: privacy.KindColumn}})
		}
	case ast.AlterTableRenameColumn:
		cur := spStart
		if spec.OldColumnName != nil {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: spec.OldColumnName.Name.O}, kind: privacy.KindColumn}})
		}
		if spec.NewColumnName != nil {
			a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: spec.NewColumnName.Name.O}, kind: privacy.KindColumn}})
		}
	case ast.AlterTableDropColumn, ast.AlterTableAlterColumn:
		if spec.OldColumnName != nil {
			a.pinChainFrom(spStart, []annotatedPart{{id: astIdent{Name: spec.OldColumnName.Name.O}, kind: privacy.KindColumn}})
		}
	case ast.AlterTableAddConstraint:
		a.myRenderConstraintSpan(spec.Constraint, scope, spStart, spEnd)
	case ast.AlterTableDropIndex:
		a.pinChainFrom(spStart, []annotatedPart{{id: astIdent{Name: spec.Name}, kind: privacy.KindIndex}})
	case ast.AlterTableDropForeignKey, ast.AlterTableDropCheck:
		a.pinChainFrom(spStart, []annotatedPart{{id: astIdent{Name: spec.Name}, kind: privacy.KindConstraint}})
	case ast.AlterTableRenameIndex:
		_, cur := a.pinChainFrom(spStart, []annotatedPart{{id: astIdent{Name: spec.FromKey.O}, kind: privacy.KindIndex}})
		a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: spec.ToKey.O}, kind: privacy.KindIndex}})
	case ast.AlterTableRenameTable:
		if spec.NewTable != nil {
			a.myPinTableName(spec.NewTable, nil, spStart)
		}
	case ast.AlterTableOption:
		a.markControlledOptionSpan(spStart, spEnd)
	}
}

func (a *tokenAnnotator) myRenderDropTable(s *ast.DropTableStmt) {
	if s == nil {
		return
	}
	cur := 0
	for _, tn := range s.Tables {
		cur = a.myPinTableName(tn, nil, cur)
	}
}

func (a *tokenAnnotator) myRenderDropIndex(s *ast.DropIndexStmt) {
	if s == nil {
		return
	}
	cur := 0
	if s.IndexName != "" {
		_, cur = a.pinChainFrom(0, []annotatedPart{{id: astIdent{Name: s.IndexName}, kind: privacy.KindIndex}})
	}
	a.myPinTableName(s.Table, nil, cur)
}

func (a *tokenAnnotator) myRenderRenameTable(s *ast.RenameTableStmt) {
	if s == nil {
		return
	}
	cur := 0
	for _, pair := range s.TableToTables {
		if pair == nil {
			continue
		}
		cur = a.myPinTableName(pair.OldTable, nil, cur)
		if toIdx := a.findWordFrom(cur, "to"); toIdx >= 0 {
			a.pinKeepRawAt(toIdx)
			cur = toIdx + 1
		}
		cur = a.myPinTableName(pair.NewTable, nil, cur)
	}
}

func (a *tokenAnnotator) myRenderTruncateTable(s *ast.TruncateTableStmt) {
	if s == nil {
		return
	}
	a.myPinTableName(s.Table, nil, 0)
}

func (a *tokenAnnotator) myRenderCreateView(s *ast.CreateViewStmt) {
	if s == nil {
		return
	}
	cur := a.myPinTableName(s.ViewName, nil, 0)
	for _, col := range s.Cols {
		if col.O != "" {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: col.O}, kind: privacy.KindColumn}})
		}
	}
	if rs, ok := s.Select.(ast.ResultSetNode); ok {
		a.myRenderResultSet(rs, newASTScope(nil), cur)
	}
}

func (a *tokenAnnotator) myPinColumnName(cn *ast.ColumnName, scope *astScope, start int) (int, int) {
	if cn == nil || cn.Name.O == "" {
		return -1, start
	}
	var parts []annotatedPart
	if cn.Schema.O != "" && cn.Table.O != "" {
		parts = append(parts,
			annotatedPart{id: astIdent{Name: cn.Schema.O}, kind: privacy.KindSchema},
			annotatedPart{id: astIdent{Name: cn.Table.O}, kind: privacy.KindTable},
			annotatedPart{id: astIdent{Name: cn.Name.O}, kind: privacy.KindColumn},
		)
	} else if cn.Table.O != "" {
		qualKind := privacy.KindTable
		ns := ""
		if scope != nil {
			if entry, ok := scope.lookupSource(astIdent{Name: cn.Table.O}); ok {
				if entry.isAlias {
					qualKind = privacy.KindAlias
				} else if entry.table.isVirtual() {
					qualKind = privacy.KindCTE
					ns = "cte"
				}
			}
		}
		parts = append(parts,
			annotatedPart{id: astIdent{Name: cn.Table.O}, kind: qualKind, ns: ns},
			annotatedPart{id: astIdent{Name: cn.Name.O}, kind: privacy.KindColumn},
		)
	} else {
		parts = append(parts, annotatedPart{id: astIdent{Name: cn.Name.O}, kind: privacy.KindColumn})
	}
	return a.pinChainAt(cn.OriginTextPosition(), parts, start)
}

func (a *tokenAnnotator) myRenderWindowSpec(ws ast.WindowSpec, scope *astScope, start int) {
	if ws.PartitionBy != nil {
		for _, item := range ws.PartitionBy.Items {
			a.myRenderExpr(item.Expr, scope, start)
		}
	}
	if ws.OrderBy != nil {
		for _, item := range ws.OrderBy.Items {
			a.myRenderExpr(item.Expr, scope, start)
		}
	}
}

func (a *tokenAnnotator) myRenderExpr(node ast.ExprNode, scope *astScope, start int) {
	if node == nil || !a.enterDepth() {
		return
	}
	defer a.leaveDepth()
	switch n := node.(type) {
	case *ast.ColumnNameExpr:
		a.myPinColumnName(n.Name, scope, start)
	case *ast.FuncCallExpr:
		a.myRenderFuncCall(n, scope, start)
	case *ast.AggregateFuncExpr:
		a.myRenderAggFunc(n, scope, start)
	case *ast.WindowFuncExpr:
		a.myRenderWindowFunc(n, scope, start)
	case *ast.PatternInExpr:
		a.myRenderPatternIn(n, scope, start)
	case *ast.SubqueryExpr:
		if n.Query != nil {
			a.myRenderResultSet(n.Query, scope, start)
		}
	default:
		a.myRenderCompoundExpr(node, scope, start)
	}
}

func (a *tokenAnnotator) myRenderFuncCall(n *ast.FuncCallExpr, scope *astScope, start int) {
	if n.Schema.O != "" || !isBuiltinFunction(n.FnName.L) {
		var names []string
		if n.Schema.O != "" {
			names = append(names, n.Schema.O)
		}
		names = append(names, n.FnName.O)
		a.pinChainGenericAt(n.OriginTextPosition(), names, start)
	}
	for _, arg := range n.Args {
		a.myRenderExpr(arg, scope, start)
	}
}

func (a *tokenAnnotator) myRenderAggFunc(n *ast.AggregateFuncExpr, scope *astScope, start int) {
	if !isBuiltinFunction(n.F) {
		a.pinChainGenericAt(n.OriginTextPosition(), []string{n.F}, start)
	}
	for _, arg := range n.Args {
		a.myRenderExpr(arg, scope, start)
	}
	if n.Order != nil {
		for _, item := range n.Order.Items {
			a.myRenderExpr(item.Expr, scope, start)
		}
	}
}

func (a *tokenAnnotator) myRenderWindowFunc(n *ast.WindowFuncExpr, scope *astScope, start int) {
	if !isBuiltinFunction(n.Name) {
		a.pinChainGenericAt(n.OriginTextPosition(), []string{n.Name}, start)
	}
	for _, arg := range n.Args {
		a.myRenderExpr(arg, scope, start)
	}
	a.myRenderWindowSpec(n.Spec, scope, start)
}

func (a *tokenAnnotator) myRenderPatternIn(n *ast.PatternInExpr, scope *astScope, start int) {
	a.myRenderExpr(n.Expr, scope, start)
	if n.Sel != nil {
		a.myRenderExpr(n.Sel, scope, start)
		return
	}
	if len(n.List) == 0 {
		return
	}
	searchFrom := max(start, 0)
	if n.Expr != nil {
		if idx, ok := a.tokIdxAtByte(n.Expr.OriginTextPosition()); ok {
			searchFrom = idx
		}
	}
	inIdx := a.findInKeywordAfterExpr(searchFrom)
	if inIdx < 0 {
		inIdx = a.findUnusedWordFrom(searchFrom, "in")
	}
	if inIdx >= 0 {
		a.markSpecialInListAt(inIdx, len(n.List))
	}
	for _, item := range n.List {
		a.myRenderExpr(item, scope, start)
	}
}

func (a *tokenAnnotator) myRenderCompoundExpr(node ast.ExprNode, scope *astScope, start int) {
	switch n := node.(type) {
	case *ast.ExistsSubqueryExpr:
		a.myRenderExpr(n.Sel, scope, start)
	case *ast.CompareSubqueryExpr:
		a.myRenderExpr(n.L, scope, start)
		a.myRenderExpr(n.R, scope, start)
	case *ast.BinaryOperationExpr:
		a.myRenderExpr(n.L, scope, start)
		a.myRenderExpr(n.R, scope, start)
	case *ast.UnaryOperationExpr:
		a.myRenderExpr(n.V, scope, start)
	case *ast.PatternLikeOrIlikeExpr:
		a.myRenderExpr(n.Expr, scope, start)
		a.myRenderExpr(n.Pattern, scope, start)
	case *ast.PatternRegexpExpr:
		a.myRenderExpr(n.Expr, scope, start)
		a.myRenderExpr(n.Pattern, scope, start)
	case *ast.MatchAgainst:
		for _, col := range n.ColumnNames {
			a.myPinColumnName(col, scope, start)
		}
		a.myRenderExpr(n.Against, scope, start)
	case *ast.BetweenExpr:
		a.myRenderExpr(n.Expr, scope, start)
		a.myRenderExpr(n.Left, scope, start)
		a.myRenderExpr(n.Right, scope, start)
	case *ast.IsNullExpr:
		a.myRenderExpr(n.Expr, scope, start)
	case *ast.IsTruthExpr:
		a.myRenderExpr(n.Expr, scope, start)
	case *ast.CaseExpr:
		a.myRenderCaseExpr(n, scope, start)
	case *ast.FuncCastExpr:
		a.myRenderCastExpr(n, scope, start)
	case *ast.ParenthesesExpr:
		a.myRenderExpr(n.Expr, scope, start)
	case *ast.RowExpr:
		for _, v := range n.Values {
			a.myRenderExpr(v, scope, start)
		}
	case *ast.ValuesExpr:
		a.myRenderExpr(n.Column, scope, start)
	case *ast.DefaultExpr:
		a.myPinColumnName(n.Name, scope, start)
	case *ast.SetCollationExpr:
		a.myRenderExpr(n.Expr, scope, start)
		if idx := a.findUnusedWordFrom(start, "collate"); idx >= 0 && n.Collate != "" && isControlledCollation(n.Collate) && idx+1 < len(a.toks) && a.toks[idx+1].IsWord(n.Collate) {
			a.pinKeepRawAt(idx + 1)
		}
	}
}

func (a *tokenAnnotator) myRenderCastExpr(n *ast.FuncCastExpr, scope *astScope, start int) {
	a.myRenderExpr(n.Expr, scope, start)
	castStart := max(start, 0)
	if idx, ok := a.tokIdxAtByte(n.OriginTextPosition()); ok {
		castStart = idx
	}
	if castStart < len(a.toks) && a.toks[castStart].IsWord("cast") && castStart+1 < len(a.toks) && a.toks[castStart+1].IsPunct("(") {
		a.pinCastAsInsideParens(castStart + 1)
		return
	}
	if n.FunctionType == ast.CastFunction {
		if idx := a.findUnusedWordFrom(castStart, "as"); idx >= 0 && idx+1 < len(a.toks) {
			a.pinControlledTypeAt(idx + 1)
		}
	}
}

func (a *tokenAnnotator) pinCastAsInsideParens(openIdx int) {
	closeIdx := matchingParen(a.toks, openIdx)
	for i := closeIdx - 1; i > openIdx; i-- {
		if a.toks[i].IsWord("as") && (a.usedWords == nil || !a.usedWords[i]) {
			if a.usedWords == nil {
				a.usedWords = map[int]bool{}
			}
			a.usedWords[i] = true
			a.pinControlledTypeAt(i + 1)
			return
		}
	}
}

func (a *tokenAnnotator) myRenderCaseExpr(n *ast.CaseExpr, scope *astScope, start int) {
	a.myRenderExpr(n.Value, scope, start)
	for _, w := range n.WhenClauses {
		a.myRenderExpr(w.Expr, scope, start)
		a.myRenderExpr(w.Result, scope, start)
	}
	a.myRenderExpr(n.ElseClause, scope, start)
}
