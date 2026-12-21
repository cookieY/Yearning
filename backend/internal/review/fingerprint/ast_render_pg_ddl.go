package fingerprint

import (
	pgnode "github.com/pganalyze/pg_query_go/v6"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func (a *tokenAnnotator) pgRenderCreateTable(s *pgnode.CreateStmt) {
	if s == nil {
		return
	}
	cur := a.pgPinRangeVar(s.Relation, nil, 0)
	for _, inh := range s.InhRelations {
		if rv := inh.GetRangeVar(); rv != nil {
			a.pgPinRangeVar(rv, nil, cur)
		}
	}
	scope := newASTScope(nil)
	for _, elt := range s.TableElts {
		switch e := elt.Node.(type) {
		case *pgnode.Node_ColumnDef:
			if e.ColumnDef == nil {
				continue
			}
			colEnd := a.pinIdentAt(int(e.ColumnDef.Location), astIdent{Name: e.ColumnDef.Colname}, privacy.KindColumn, "")
			if colEnd >= 0 {
				cur = colEnd + 1
			}
			if e.ColumnDef.TypeName != nil {
				a.pgRenderTypeName(e.ColumnDef.TypeName, cur)
			}
			for _, rc := range e.ColumnDef.Constraints {
				a.pgRenderConstraint(rc.GetConstraint(), scope, cur)
			}
		case *pgnode.Node_Constraint:
			a.pgRenderConstraint(e.Constraint, scope, cur)
		case *pgnode.Node_TableLikeClause:
			if e.TableLikeClause != nil && e.TableLikeClause.Relation != nil {
				a.pgPinRangeVar(e.TableLikeClause.Relation, nil, cur)
			}
		}
	}
}

func (a *tokenAnnotator) pgRenderConstraint(con *pgnode.Constraint, scope *astScope, cur int) {
	if con == nil {
		return
	}
	if con.Conname != "" {
		if a.pinIdentAt(int(con.Location), astIdent{Name: con.Conname}, privacy.KindConstraint, "") < 0 {
			a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: con.Conname}, kind: privacy.KindConstraint}})
		}
	}
	if con.Pktable != nil {
		refEnd := a.pgPinRangeVar(con.Pktable, nil, cur)
		for _, pk := range con.PkAttrs {
			if s := pk.GetString_(); s != nil && s.Sval != "" {
				_, refEnd = a.pinChainFrom(refEnd, []annotatedPart{{id: astIdent{Name: s.Sval}, kind: privacy.KindColumn}})
			}
		}
	}
	for _, k := range con.Keys {
		if s := k.GetString_(); s != nil && s.Sval != "" {
			a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: s.Sval}, kind: privacy.KindColumn}})
		}
	}
	if con.AccessMethod != "" && isControlledIndexMethod(con.AccessMethod) {
		if idx := a.findWordAnywhere(cur, "using"); idx >= 0 && idx+1 < len(a.toks) && a.toks[idx+1].IsWord(con.AccessMethod) {
			a.pinKeepRawAt(idx + 1)
		}
	}
	a.pgRenderExpr(con.RawExpr, scope, cur)
}

func (a *tokenAnnotator) pgRenderCreateTableAs(s *pgnode.CreateTableAsStmt) {
	if s == nil {
		return
	}
	cur := 0
	if s.Into != nil && s.Into.Rel != nil {
		cur = a.pgPinRangeVar(s.Into.Rel, nil, 0)
	}
	if s.Query != nil {
		a.pgRenderQuery(s.Query, newASTScope(nil), cur)
	}
}

func (a *tokenAnnotator) pgRenderCreateView(s *pgnode.ViewStmt) {
	if s == nil {
		return
	}
	cur := a.pgPinRangeVar(s.View, nil, 0)
	for _, al := range s.Aliases {
		if st := al.GetString_(); st != nil && st.Sval != "" {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: st.Sval}, kind: privacy.KindColumn}})
		}
	}
	if s.Query != nil {
		a.pgRenderQuery(s.Query, newASTScope(nil), cur)
	}
}

func (a *tokenAnnotator) pgRenderCreateIndex(s *pgnode.IndexStmt) {
	if s == nil {
		return
	}
	if s.Concurrent {
		a.addFeature("concurrently")
	}
	cur := 0
	if s.Idxname != "" {
		_, cur = a.pinChainFrom(0, []annotatedPart{{id: astIdent{Name: s.Idxname}, kind: privacy.KindIndex}})
	}
	cur = a.pgPinRangeVar(s.Relation, nil, cur)
	if s.AccessMethod != "" && isControlledIndexMethod(s.AccessMethod) {
		if idx := a.findWordFrom(cur, "using"); idx >= 0 && idx+1 < len(a.toks) && a.toks[idx+1].IsWord(s.AccessMethod) {
			a.pinKeepRawAt(idx + 1)
		}
	}
	scope := newASTScope(nil)
	for _, raw := range s.IndexParams {
		if ie := raw.GetIndexElem(); ie != nil {
			if ie.Name != "" {
				_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: ie.Name}, kind: privacy.KindColumn}})
			}
			a.pgRenderExpr(ie.Expr, scope, cur)
		}
	}
	a.pgRenderExpr(s.WhereClause, scope, cur)
}

func (a *tokenAnnotator) pgRenderAlterTable(s *pgnode.AlterTableStmt, rewrittenPG18 bool) {
	if s == nil {
		return
	}
	cur := a.pgPinRangeVar(s.Relation, nil, 0)
	if rewrittenPG18 {
		for _, span := range topLevelCommaSpans(a.toks, cur, len(a.toks)) {
			a.pgPinPG18NotNullSpan(span[0], span[1])
		}
	}
	scope := newASTScope(nil)
	for _, raw := range s.Cmds {
		if cmd := raw.GetAlterTableCmd(); cmd != nil {
			a.pgRenderAlterCmd(cmd, scope, cur)
		}
	}
}

func (a *tokenAnnotator) pgPinPG18NotNullSpan(s, e int) {
	if s >= e || !a.toks[s].IsWord("add") {
		return
	}
	idx := s + 1
	if idx < e && a.toks[idx].IsWord("constraint") {
		idx++
		if idx < e && (a.toks[idx].Kind == TokWord || a.toks[idx].Kind == TokQuotedIdent) {
			actual := a.tokIdent(idx, a.toks[idx].Text)
			a.setRole(idx, idRole{kind: privacy.KindConstraint, name: actual.Name, quoted: actual.Quoted})
			idx++
		}
	}
	if idx+2 < e && a.toks[idx].IsWord("not") && a.toks[idx+1].IsWord("null") {
		colIdx := idx + 2
		if a.toks[colIdx].Kind == TokWord || a.toks[colIdx].Kind == TokQuotedIdent {
			actual := a.tokIdent(colIdx, a.toks[colIdx].Text)
			a.setRole(colIdx, idRole{kind: privacy.KindColumn, name: actual.Name, quoted: actual.Quoted})
		}
	}
}

func (a *tokenAnnotator) pgRenderAlterCmd(cmd *pgnode.AlterTableCmd, scope *astScope, cur int) {
	switch cmd.Subtype {
	case pgnode.AlterTableType_AT_AddColumn:
		if col := cmd.Def.GetColumnDef(); col != nil {
			colEnd := a.pinIdentAt(int(col.Location), astIdent{Name: col.Colname}, privacy.KindColumn, "")
			if colEnd < 0 && col.Colname != "" {
				_, colEnd = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: col.Colname}, kind: privacy.KindColumn}})
			}
			if col.TypeName != nil {
				a.pgRenderTypeName(col.TypeName, max(cur, colEnd))
			}
			for _, rc := range col.Constraints {
				a.pgRenderConstraint(rc.GetConstraint(), scope, cur)
			}
		}
	case pgnode.AlterTableType_AT_DropColumn,
		pgnode.AlterTableType_AT_SetNotNull,
		pgnode.AlterTableType_AT_DropNotNull,
		pgnode.AlterTableType_AT_DropIdentity,
		pgnode.AlterTableType_AT_AddIdentity,
		pgnode.AlterTableType_AT_ColumnDefault,
		pgnode.AlterTableType_AT_AlterColumnType:
		colCur := cur
		if cmd.Name != "" {
			if _, endIdx := a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: cmd.Name}, kind: privacy.KindColumn}}); endIdx > colCur {
				colCur = endIdx
			}
		}
		if col := cmd.Def.GetColumnDef(); col != nil {
			if col.TypeName != nil {
				typeFallback := colCur
				if typeIdx := a.findWordAnywhere(colCur, "type"); typeIdx >= 0 && typeIdx+1 < len(a.toks) {
					typeFallback = typeIdx + 1
				}
				a.pgRenderTypeName(col.TypeName, typeFallback)
			}
			a.pgRenderExpr(col.RawDefault, scope, colCur)
		}
		a.pgRenderExpr(cmd.Def, scope, colCur)
	case pgnode.AlterTableType_AT_AddConstraint:
		a.pgRenderConstraint(cmd.Def.GetConstraint(), scope, cur)
	case pgnode.AlterTableType_AT_DropConstraint, pgnode.AlterTableType_AT_ValidateConstraint:
		if cmd.Name != "" {
			a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: cmd.Name}, kind: privacy.KindConstraint}})
		}
	}
}

func (a *tokenAnnotator) pgRenderRename(s *pgnode.RenameStmt) {
	if s == nil {
		return
	}
	cur := 0
	if s.RenameType == pgnode.ObjectType_OBJECT_INDEX && s.Relation != nil {
		var parts []annotatedPart
		if s.Relation.Schemaname != "" {
			parts = append(parts, annotatedPart{id: astIdent{Name: s.Relation.Schemaname}, kind: privacy.KindSchema})
		}
		parts = append(parts, annotatedPart{id: astIdent{Name: s.Relation.Relname}, kind: privacy.KindIndex})
		_, cur = a.pinChainAt(int(s.Relation.Location), parts, cur)
		if s.Newname != "" {
			a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: s.Newname}, kind: privacy.KindIndex}})
		}
		return
	}
	cur = a.pgPinRangeVar(s.Relation, nil, cur)
	switch s.RenameType {
	case pgnode.ObjectType_OBJECT_COLUMN:
		if s.Subname != "" {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: s.Subname}, kind: privacy.KindColumn}})
		}
		if s.Newname != "" {
			a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: s.Newname}, kind: privacy.KindColumn}})
		}
	case pgnode.ObjectType_OBJECT_TABLE:
		if s.Newname != "" {
			a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: s.Newname}, kind: privacy.KindTable}})
		}
	case pgnode.ObjectType_OBJECT_TABCONSTRAINT:
		if s.Subname != "" {
			_, cur = a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: s.Subname}, kind: privacy.KindConstraint}})
		}
		if s.Newname != "" {
			a.pinChainFrom(cur, []annotatedPart{{id: astIdent{Name: s.Newname}, kind: privacy.KindConstraint}})
		}
	}
}

func (a *tokenAnnotator) pgRenderDrop(s *pgnode.DropStmt) {
	if s == nil {
		return
	}
	if s.Concurrent {
		a.addFeature("concurrently")
	}
	kind := privacy.KindTable
	if s.RemoveType == pgnode.ObjectType_OBJECT_INDEX {
		kind = privacy.KindIndex
	}
	cur := 0
	for _, obj := range s.Objects {
		list := obj.GetList()
		if list == nil {
			continue
		}
		names := pgNameList(list.Items)
		if len(names) == 0 {
			continue
		}
		var parts []annotatedPart
		for i, n := range names {
			pKind := kind
			if i < len(names)-1 {
				pKind = privacy.KindSchema
			}
			parts = append(parts, annotatedPart{id: astIdent{Name: n}, kind: pKind})
		}
		_, cur = a.pinChainFrom(cur, parts)
	}
}

func (a *tokenAnnotator) pgRenderTruncate(s *pgnode.TruncateStmt) {
	if s == nil {
		return
	}
	cur := 0
	for _, raw := range s.Relations {
		cur = a.pgPinRangeVar(raw.GetRangeVar(), nil, cur)
	}
}

func (a *tokenAnnotator) pgRenderComment(s *pgnode.CommentStmt) {
	if s == nil || s.Object == nil {
		return
	}
	list := s.Object.GetList()
	if list == nil {
		return
	}
	names := pgNameList(list.Items)
	if len(names) == 0 {
		return
	}
	var parts []annotatedPart
	for i, n := range names {
		pKind := privacy.KindTable
		if i == len(names)-1 && s.Objtype == pgnode.ObjectType_OBJECT_COLUMN {
			pKind = privacy.KindColumn
		} else if i < len(names)-1 && (s.Objtype != pgnode.ObjectType_OBJECT_COLUMN || i < len(names)-2) {
			pKind = privacy.KindSchema
		}
		parts = append(parts, annotatedPart{id: astIdent{Name: n}, kind: pKind})
	}
	a.pinChainFrom(0, parts)
}

func (a *tokenAnnotator) pgRenderTypeName(tn *pgnode.TypeName, fallback int) {
	if tn == nil {
		return
	}
	names := pgNameList(tn.Names)
	if len(names) == 0 {
		return
	}
	if isControlledPGType(names) {
		if idx, ok := a.tokIdxAtByte(int(tn.Location)); ok {
			a.pinControlledTypeAt(idx)
			return
		}
		if fallback >= 0 && fallback < len(a.toks) && isTypeWord(a.toks[fallback].Text) {
			a.pinControlledTypeAt(fallback)
		}
		return
	}
	a.pinChainGenericAt(int(tn.Location), names, fallback)
}

func pgNodeLocation(node *pgnode.Node) int {
	if node == nil {
		return -1
	}
	switch n := node.Node.(type) {
	case *pgnode.Node_AConst:
		return int(n.AConst.GetLocation())
	case *pgnode.Node_ColumnRef:
		return int(n.ColumnRef.GetLocation())
	case *pgnode.Node_FuncCall:
		return int(n.FuncCall.GetLocation())
	case *pgnode.Node_TypeCast:
		return pgNodeLocation(n.TypeCast.GetArg())
	case *pgnode.Node_ParamRef:
		return int(n.ParamRef.GetLocation())
	default:
		return -1
	}
}

func (a *tokenAnnotator) pgRenderExprSlice(nodes []*pgnode.Node, scope *astScope, start int) {
	for _, n := range nodes {
		a.pgRenderExpr(n, scope, start)
	}
}

func (a *tokenAnnotator) pgRenderExpr(node *pgnode.Node, scope *astScope, start int) {
	if node == nil || !a.enterDepth() {
		return
	}
	defer a.leaveDepth()
	switch n := node.Node.(type) {
	case *pgnode.Node_ColumnRef:
		a.pgRenderColumnRef(n.ColumnRef, scope, start)
	case *pgnode.Node_FuncCall:
		a.pgRenderFuncCall(n.FuncCall, scope, start)
	case *pgnode.Node_TypeCast:
		a.pgRenderTypeCast(n.TypeCast, scope, start)
	case *pgnode.Node_AExpr:
		a.pgRenderAExpr(n.AExpr, scope, start)
	case *pgnode.Node_ResTarget:
		a.pgRenderExpr(n.ResTarget.GetVal(), scope, start)
	case *pgnode.Node_BoolExpr:
		a.pgRenderExprSlice(n.BoolExpr.GetArgs(), scope, start)
	case *pgnode.Node_NullTest:
		a.pgRenderExpr(n.NullTest.GetArg(), scope, start)
	case *pgnode.Node_BooleanTest:
		a.pgRenderExpr(n.BooleanTest.GetArg(), scope, start)
	case *pgnode.Node_SubLink:
		a.pgRenderExpr(n.SubLink.GetTestexpr(), scope, start)
		a.pgRenderQuery(n.SubLink.GetSubselect(), scope, start)
	case *pgnode.Node_CaseExpr:
		a.pgRenderExpr(n.CaseExpr.GetArg(), scope, start)
		a.pgRenderExprSlice(n.CaseExpr.GetArgs(), scope, start)
		a.pgRenderExpr(n.CaseExpr.GetDefresult(), scope, start)
	case *pgnode.Node_CaseWhen:
		a.pgRenderExpr(n.CaseWhen.GetExpr(), scope, start)
		a.pgRenderExpr(n.CaseWhen.GetResult(), scope, start)
	case *pgnode.Node_CoalesceExpr:
		a.pgRenderExprSlice(n.CoalesceExpr.GetArgs(), scope, start)
	case *pgnode.Node_MinMaxExpr:
		a.pgRenderExprSlice(n.MinMaxExpr.GetArgs(), scope, start)
	case *pgnode.Node_AArrayExpr:
		a.pgRenderExprSlice(n.AArrayExpr.GetElements(), scope, start)
	case *pgnode.Node_RowExpr:
		a.pgRenderExprSlice(n.RowExpr.GetArgs(), scope, start)
	case *pgnode.Node_MultiAssignRef:
		a.pgRenderExpr(n.MultiAssignRef.GetSource(), scope, start)
	case *pgnode.Node_AIndirection:
		a.pgRenderExpr(n.AIndirection.GetArg(), scope, start)
		for _, ind := range n.AIndirection.GetIndirection() {
			if idx := ind.GetAIndices(); idx != nil {
				a.pgRenderExpr(idx.Lidx, scope, start)
				a.pgRenderExpr(idx.Uidx, scope, start)
			}
		}
	case *pgnode.Node_NamedArgExpr:
		a.pgRenderExpr(n.NamedArgExpr.GetArg(), scope, start)
	case *pgnode.Node_GroupingSet:
		a.pgRenderExprSlice(n.GroupingSet.GetContent(), scope, start)
	case *pgnode.Node_SortBy:
		a.pgRenderExpr(n.SortBy.GetNode(), scope, start)
	case *pgnode.Node_WindowDef:
		a.pgRenderExprSlice(n.WindowDef.GetPartitionClause(), scope, start)
		a.pgRenderExprSlice(n.WindowDef.GetOrderClause(), scope, start)
		a.pgRenderExpr(n.WindowDef.GetStartOffset(), scope, start)
		a.pgRenderExpr(n.WindowDef.GetEndOffset(), scope, start)
	case *pgnode.Node_CollateClause:
		a.pgRenderExpr(n.CollateClause.GetArg(), scope, start)
		names := pgNameList(n.CollateClause.GetCollname())
		if len(names) > 0 && isControlledCollation(names[len(names)-1]) {
			if idx := a.findUnusedWordFrom(start, "collate"); idx >= 0 && idx+1 < len(a.toks) && a.toks[idx+1].IsWord(names[len(names)-1]) {
				a.pinKeepRawAt(idx + 1)
			}
		}
	case *pgnode.Node_List:
		a.pgRenderExprSlice(n.List.GetItems(), scope, start)
	case *pgnode.Node_XmlExpr:
		a.pgRenderExprSlice(n.XmlExpr.GetArgs(), scope, start)
		a.pgRenderExprSlice(n.XmlExpr.GetNamedArgs(), scope, start)
	case *pgnode.Node_IndexElem:
		if n.IndexElem.Name != "" {
			a.pinChainFrom(start, []annotatedPart{{id: astIdent{Name: n.IndexElem.Name}, kind: privacy.KindColumn}})
		}
		a.pgRenderExpr(n.IndexElem.Expr, scope, start)
	}
}

func (a *tokenAnnotator) pgRenderTypeCast(tc *pgnode.TypeCast, scope *astScope, start int) {
	if tc == nil {
		return
	}
	a.pgRenderExpr(tc.Arg, scope, start)
	if tc.TypeName == nil {
		return
	}
	argLoc := pgNodeLocation(tc.Arg)
	tnLoc := int(tc.TypeName.Location)
	// Prefix typed literals (e.g. TIMESTAMPTZ '...') must never keepRaw the type word.
	if argLoc >= 0 && tnLoc >= 0 && tnLoc < argLoc {
		return
	}
	a.pgRenderTypeName(tc.TypeName, start)
}

func (a *tokenAnnotator) pgRenderAExpr(ae *pgnode.A_Expr, scope *astScope, start int) {
	if ae == nil {
		return
	}
	a.pgRenderExpr(ae.Lexpr, scope, start)
	if ae.Kind == pgnode.A_Expr_Kind_AEXPR_IN {
		if list := ae.Rexpr.GetList(); list != nil && len(list.Items) > 0 {
			searchFrom := max(start, 0)
			if lLoc := pgNodeLocation(ae.Lexpr); lLoc >= 0 {
				if lIdx, ok := a.tokIdxAtByte(lLoc); ok {
					searchFrom = lIdx
				}
			}
			inIdx := a.findInKeywordAfterExpr(searchFrom)
			if inIdx < 0 {
				inIdx = a.findUnusedWordFrom(searchFrom, "in")
			}
			if inIdx >= 0 && a.markSpecialInListAt(inIdx, len(list.Items)) {
				return
			}
		}
	}
	a.pgRenderExpr(ae.Rexpr, scope, start)
}

func (a *tokenAnnotator) pgRenderFuncCall(fc *pgnode.FuncCall, scope *astScope, start int) {
	if fc == nil {
		return
	}
	names := pgNameList(fc.Funcname)
	if len(names) > 0 && !isControlledPGFunc(names) {
		a.pinChainGenericAt(int(fc.Location), names, start)
	}
	a.pgRenderExprSlice(fc.Args, scope, start)
	a.pgRenderExprSlice(fc.AggOrder, scope, start)
	a.pgRenderExpr(fc.AggFilter, scope, start)
	if fc.Over != nil {
		a.pgRenderExprSlice(fc.Over.PartitionClause, scope, start)
		a.pgRenderExprSlice(fc.Over.OrderClause, scope, start)
		a.pgRenderExpr(fc.Over.StartOffset, scope, start)
		a.pgRenderExpr(fc.Over.EndOffset, scope, start)
	}
}

func (a *tokenAnnotator) pgRenderColumnRef(cr *pgnode.ColumnRef, scope *astScope, start int) {
	if cr == nil || len(cr.Fields) == 0 {
		return
	}
	var names []string
	hasStar := false
	for _, f := range cr.Fields {
		if f == nil {
			continue
		}
		if _, ok := f.Node.(*pgnode.Node_AStar); ok {
			hasStar = true
			break
		}
		if s := f.GetString_(); s != nil {
			names = append(names, s.Sval)
		}
	}
	if len(names) == 0 {
		return
	}
	var parts []annotatedPart
	if hasStar {
		if len(names) == 1 {
			kind := privacy.KindTable
			ns := ""
			if entry, ok := scope.lookupSource(astIdent{Name: names[0]}); ok {
				if entry.isAlias {
					kind = privacy.KindAlias
				} else if entry.table.isVirtual() {
					kind = privacy.KindCTE
					ns = "cte"
				}
			}
			parts = append(parts, annotatedPart{id: astIdent{Name: names[0]}, kind: kind, ns: ns})
		} else {
			parts = append(parts,
				annotatedPart{id: astIdent{Name: names[len(names)-2]}, kind: privacy.KindSchema},
				annotatedPart{id: astIdent{Name: names[len(names)-1]}, kind: privacy.KindTable},
			)
		}
		a.pinChainAt(int(cr.Location), parts, start)
		return
	}
	switch len(names) {
	case 1:
		parts = append(parts, annotatedPart{id: astIdent{Name: names[0]}, kind: privacy.KindColumn})
	case 2:
		qualKind := privacy.KindTable
		ns := ""
		if entry, ok := scope.lookupSource(astIdent{Name: names[0]}); ok {
			if entry.isAlias {
				qualKind = privacy.KindAlias
			} else if entry.table.isVirtual() {
				qualKind = privacy.KindCTE
				ns = "cte"
			}
		}
		parts = append(parts,
			annotatedPart{id: astIdent{Name: names[0]}, kind: qualKind, ns: ns},
			annotatedPart{id: astIdent{Name: names[1]}, kind: privacy.KindColumn},
		)
	default:
		parts = append(parts,
			annotatedPart{id: astIdent{Name: names[len(names)-3]}, kind: privacy.KindSchema},
			annotatedPart{id: astIdent{Name: names[len(names)-2]}, kind: privacy.KindTable},
			annotatedPart{id: astIdent{Name: names[len(names)-1]}, kind: privacy.KindColumn},
		)
	}
	a.pinChainAt(int(cr.Location), parts, start)
}
