package fingerprint

import (
	pgnode "github.com/pganalyze/pg_query_go/v6"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func pgCondIfNotExists(v bool) ValidityCondition {
	if v {
		return ValidityConditionIfNotExists
	}
	return ValidityConditionNone
}

func pgCondIfExists(v bool) ValidityCondition {
	if v {
		return ValidityConditionIfExists
	}
	return ValidityConditionNone
}

func (b *bpBuilder) pgCreateTable(s *pgnode.CreateStmt) {
	if s == nil || s.Relation == nil {
		b.invalidate("missing_create_table_target")
		return
	}
	target := b.pgTableFromRangeVar(s.Relation)
	cond := pgCondIfNotExists(s.IfNotExists)
	b.addTableRef(target, RelationDefine, false, cond)
	targetObj := b.tableValidityObj(target)
	b.addReq(targetObj, ValidityRequirementAbsent, cond)
	b.addEff(ValidityEffectCreate, targetObj, nil, cond)

	if len(s.InhRelations) > 0 || s.OfTypename != nil {
		b.out.DefinitionsComplete = false
	}
	for _, inh := range s.InhRelations {
		if rv := inh.GetRangeVar(); rv != nil {
			parent := b.pgTableFromRangeVar(rv)
			b.addTableRef(parent, RelationReference, true, ValidityConditionNone)
		}
	}

	declaredCols := map[string]bool{}
	for _, elt := range s.TableElts {
		if col := elt.GetColumnDef(); col != nil && col.Colname != "" {
			colID := b.qt.identAt(int(col.Location), col.Colname)
			b.addColumnRef(colID, target, RelationDefine, false)
			b.addEff(ValidityEffectCreate, b.childValidityObj(ValidityObjectColumn, colID, target), nil, cond)
			declaredCols[astScopeKey(colID)] = true
			b.pgCheckTypeName(col.TypeName)
		}
	}

	tableScope := newASTScope(nil)
	tableScope.addSource(target, astIdent{})
	for _, elt := range s.TableElts {
		switch e := elt.Node.(type) {
		case *pgnode.Node_ColumnDef:
			if e.ColumnDef == nil {
				continue
			}
			for _, rawCon := range e.ColumnDef.Constraints {
				b.pgCreateConstraint(rawCon.GetConstraint(), target, declaredCols, tableScope)
			}
		case *pgnode.Node_Constraint:
			b.pgCreateConstraint(e.Constraint, target, declaredCols, tableScope)
		case *pgnode.Node_TableLikeClause:
			b.out.DefinitionsComplete = false
			if e.TableLikeClause != nil && e.TableLikeClause.Relation != nil {
				likeTbl := b.pgTableFromRangeVar(e.TableLikeClause.Relation)
				b.addTableRef(likeTbl, RelationReference, true, ValidityConditionNone)
			}
		}
	}
	if !b.out.MetadataComplete {
		b.out.DefinitionsComplete = false
	}
}

func (b *bpBuilder) pgCreateConstraint(con *pgnode.Constraint, target astTableIdent, declaredCols map[string]bool, scope *astScope) {
	if con == nil {
		return
	}
	if con.Contype == pgnode.ConstrType_CONSTR_FOREIGN && con.Pktable != nil {
		refTable := b.pgTableFromRangeVar(con.Pktable)
		isSelf := refTable.sameAs(target)
		if !isSelf {
			b.addTableRef(refTable, RelationReference, true, ValidityConditionNone)
		}
		for _, pk := range con.PkAttrs {
			if s := pk.GetString_(); s != nil && s.Sval != "" {
				colID := b.qt.ident(s.Sval)
				if isSelf {
					if !declaredCols[astScopeKey(colID)] {
						b.invalidate("unresolved_create_table_self_reference")
					}
					continue
				}
				b.addColumnRef(colID, refTable, RelationReference, true)
			}
		}
		return
	}
	if con.Contype == pgnode.ConstrType_CONSTR_PRIMARY || con.Contype == pgnode.ConstrType_CONSTR_UNIQUE {
		for _, k := range con.Keys {
			if s := k.GetString_(); s != nil && s.Sval != "" {
				b.addColumnRef(b.qt.ident(s.Sval), target, RelationReference, false)
			}
		}
		return
	}
	if con.RawExpr != nil {
		prev := b.skipColumnReqs
		b.skipColumnReqs = true
		b.pgExpr(con.RawExpr, scope, RelationReference)
		b.skipColumnReqs = prev
	}
}

func (b *bpBuilder) pgCreateTableAs(s *pgnode.CreateTableAsStmt) {
	if s != nil && s.Into != nil && s.Into.Rel != nil {
		target := b.pgTableFromRangeVar(s.Into.Rel)
		b.addTableRef(target, RelationDefine, false, pgCondIfNotExists(s.IfNotExists))
	}
	if s != nil && s.Query != nil {
		b.pgQueryNode(s.Query, newASTScope(nil))
	}
	b.invalidate("create_table_as_select")
}

func (b *bpBuilder) pgCreateView(s *pgnode.ViewStmt) {
	b.out.MetadataComplete = false
	if s != nil && s.View != nil {
		target := b.pgTableFromRangeVar(s.View)
		b.addTableRef(target, RelationDefine, false, ValidityConditionNone)
		b.addEff(ValidityEffectCreate, b.tableValidityObj(target), nil, ValidityConditionNone)
		for _, a := range s.Aliases {
			if str := a.GetString_(); str != nil && str.Sval != "" {
				b.addColumnRef(b.qt.ident(str.Sval), target, RelationDefine, false)
			}
		}
	}
	if s != nil && s.Query != nil {
		b.pgQueryNode(s.Query, newASTScope(nil))
	}
	b.invalidate("unsupported_view")
}

func (b *bpBuilder) pgCreateIndex(s *pgnode.IndexStmt) {
	if s == nil || s.Relation == nil {
		b.invalidate("missing_create_index_target")
		return
	}
	table := b.pgTableFromRangeVar(s.Relation)
	cond := pgCondIfNotExists(s.IfNotExists)
	if s.AccessMethod != "" && !isControlledIndexMethod(s.AccessMethod) {
		b.markMetadataIncomplete()
	}
	b.addTableRef(table, RelationReference, true, ValidityConditionNone)
	if s.Idxname != "" {
		idxID := b.qt.ident(s.Idxname)
		b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationDefine, Name: idxID, Parent: table})
		idxObj := b.childValidityObj(ValidityObjectIndex, idxID, table)
		b.addReq(idxObj, ValidityRequirementAbsent, cond)
		b.addEff(ValidityEffectCreate, idxObj, nil, cond)
	}

	tableScope := newASTScope(nil)
	tableScope.addSource(table, astIdent{})
	for _, raw := range s.IndexParams {
		ie := raw.GetIndexElem()
		if ie == nil {
			continue
		}
		if ie.Expr != nil || len(ie.Opclass) > 0 {
			b.markMetadataIncomplete()
			b.invalidate("unsupported_index_definition")
			b.pgExpr(ie.Expr, tableScope, RelationReference)
			continue
		}
		if ie.Name != "" {
			b.addColumnRef(b.qt.ident(ie.Name), table, RelationReference, true)
		}
	}
	for _, raw := range s.IndexIncludingParams {
		if ie := raw.GetIndexElem(); ie != nil && ie.Name != "" {
			b.addColumnRef(b.qt.ident(ie.Name), table, RelationReference, true)
		}
	}
	if s.WhereClause != nil {
		b.pgExpr(s.WhereClause, tableScope, RelationFilter)
	}
	if s.Idxname == "" {
		b.invalidate("missing_create_index_target")
	}
}

func (b *bpBuilder) pgAlterTable(s *pgnode.AlterTableStmt) {
	if s == nil || s.Objtype != pgnode.ObjectType_OBJECT_TABLE {
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_alter_object")
		return
	}
	if s.Relation == nil {
		b.invalidate("missing_alter_target")
		return
	}
	table := b.pgTableFromRangeVar(s.Relation)
	tableCond := pgCondIfExists(s.MissingOk)
	b.addTableRef(table, RelationTarget, true, tableCond)

	defer func() { b.clause = 0 }()
	tableScope := newASTScope(nil)
	tableScope.addSource(table, astIdent{})
	// Tag multi-clause ALTER TABLE subcommands with 1-based clause ordinals;
	// see myAlterTable. Keep extracting remaining clauses after flagging a
	// sequential conflict so b.out.Objects stays complete.
	reqAbsent := map[string]bool{}
	reqPresent := map[string]bool{}
	multiClause := len(s.Cmds) > 1
	for idx, rawCmd := range s.Cmds {
		cmd := rawCmd.GetAlterTableCmd()
		if cmd == nil {
			continue
		}
		if multiClause {
			b.clause = idx + 1
		}
		reqStart := len(b.out.Requirements)
		effStart := len(b.out.Effects)
		b.pgAlterCmd(cmd, table, tableScope)
		if idx > 0 && b.alterHasReverseDependency(reqAbsent, reqPresent, effStart) {
			b.invalidateSequentialAlter()
		}
		b.recordClausePreconditions(reqAbsent, reqPresent, reqStart, effStart)
	}
}

func (b *bpBuilder) pgAlterCmd(cmd *pgnode.AlterTableCmd, table astTableIdent, scope *astScope) {
	switch cmd.Subtype {
	case pgnode.AlterTableType_AT_AddColumn:
		col := cmd.Def.GetColumnDef()
		if col == nil || col.Colname == "" {
			b.invalidate("unsupported_add_action")
			return
		}
		colID := b.qt.identAt(int(col.Location), col.Colname)
		cond := pgCondIfNotExists(cmd.MissingOk)
		b.addColumnRef(colID, table, RelationDefine, false)
		colObj := b.childValidityObj(ValidityObjectColumn, colID, table)
		b.addReq(colObj, ValidityRequirementAbsent, cond)
		b.addEff(ValidityEffectCreate, colObj, nil, cond)
		b.pgCheckTypeName(col.TypeName)
		prevSkipCol, prevSkipParent := b.skipColName, b.skipColParent
		b.skipColName, b.skipColParent = colID, table
		for _, rawCon := range col.Constraints {
			b.pgAlterConstraint(rawCon.GetConstraint(), table, scope, false)
		}
		b.skipColName, b.skipColParent = prevSkipCol, prevSkipParent
	case pgnode.AlterTableType_AT_DropColumn:
		if cmd.Name == "" {
			b.invalidate("unsupported_drop_action")
			return
		}
		colID := b.qt.ident(cmd.Name)
		cond := pgCondIfExists(cmd.MissingOk)
		b.addColumnRef(colID, table, RelationTarget, false)
		colObj := b.childValidityObj(ValidityObjectColumn, colID, table)
		b.addReq(colObj, ValidityRequirementPresent, cond)
		b.addEff(ValidityEffectDrop, colObj, nil, cond)
	case pgnode.AlterTableType_AT_AlterColumnType:
		if cmd.Name != "" {
			b.addColumnRef(b.qt.ident(cmd.Name), table, RelationTarget, true)
		}
		if col := cmd.Def.GetColumnDef(); col != nil {
			b.pgCheckTypeName(col.TypeName)
			if col.RawDefault != nil {
				b.pgExpr(col.RawDefault, scope, RelationReference)
			}
		}
	case pgnode.AlterTableType_AT_ColumnDefault:
		if cmd.Name != "" {
			b.addColumnRef(b.qt.ident(cmd.Name), table, RelationTarget, true)
		} else {
			b.invalidate("unsupported_alter_column_action")
		}
		if cmd.Def != nil {
			b.pgExpr(cmd.Def, scope, RelationReference)
		}
	case pgnode.AlterTableType_AT_DropNotNull,
		pgnode.AlterTableType_AT_SetNotNull,
		pgnode.AlterTableType_AT_SetStatistics,
		pgnode.AlterTableType_AT_SetOptions,
		pgnode.AlterTableType_AT_ResetOptions,
		pgnode.AlterTableType_AT_SetStorage,
		pgnode.AlterTableType_AT_SetCompression,
		pgnode.AlterTableType_AT_AddIdentity,
		pgnode.AlterTableType_AT_SetIdentity,
		pgnode.AlterTableType_AT_DropIdentity,
		pgnode.AlterTableType_AT_DropExpression:
		if cmd.Name != "" {
			b.addColumnRef(b.qt.ident(cmd.Name), table, RelationTarget, true)
		} else {
			b.invalidate("unsupported_alter_column_action")
		}
	case pgnode.AlterTableType_AT_AddConstraint:
		b.pgAlterConstraint(cmd.Def.GetConstraint(), table, scope, true)
	case pgnode.AlterTableType_AT_DropConstraint:
		if cmd.Name == "" {
			b.invalidate("unsupported_alter_constraint")
			return
		}
		conID := b.qt.ident(cmd.Name)
		cond := pgCondIfExists(cmd.MissingOk)
		b.addObject(astObjectSpec{Kind: privacy.KindConstraint, Relation: RelationTarget, Name: conID, Parent: table})
		conObj := b.childValidityObj(ValidityObjectConstraint, conID, table)
		b.addReq(conObj, ValidityRequirementPresent, cond)
		b.addEff(ValidityEffectDrop, conObj, nil, cond)
	case pgnode.AlterTableType_AT_ValidateConstraint:
		if cmd.Name != "" {
			conID := b.qt.ident(cmd.Name)
			b.addObject(astObjectSpec{Kind: privacy.KindConstraint, Relation: RelationReference, Name: conID, Parent: table})
			b.addReq(b.childValidityObj(ValidityObjectConstraint, conID, table), ValidityRequirementPresent, ValidityConditionNone)
		}
	case pgnode.AlterTableType_AT_AttachPartition, pgnode.AlterTableType_AT_DetachPartition:
		if pc := cmd.Def.GetPartitionCmd(); pc != nil && pc.Name != nil {
			b.addTableRef(b.pgTableFromRangeVar(pc.Name), RelationReference, true, ValidityConditionNone)
		}
	case pgnode.AlterTableType_AT_EnableTrig,
		pgnode.AlterTableType_AT_DisableTrig,
		pgnode.AlterTableType_AT_EnableAlwaysTrig,
		pgnode.AlterTableType_AT_EnableReplicaTrig,
		pgnode.AlterTableType_AT_ClusterOn,
		pgnode.AlterTableType_AT_DropCluster,
		pgnode.AlterTableType_AT_SetLogged,
		pgnode.AlterTableType_AT_SetUnLogged,
		pgnode.AlterTableType_AT_SetTableSpace,
		pgnode.AlterTableType_AT_ReplicaIdentity,
		pgnode.AlterTableType_AT_ChangeOwner,
		pgnode.AlterTableType_AT_SetRelOptions,
		pgnode.AlterTableType_AT_ResetRelOptions:
		// Table-level option/state action retains only the target table presence requirement.
	default:
		b.invalidate("unsupported_alter_action")
	}
}

func (b *bpBuilder) pgAlterConstraint(con *pgnode.Constraint, table astTableIdent, scope *astScope, emitCreate bool) {
	if con == nil {
		return
	}
	if emitCreate && con.Conname != "" {
		conID := b.qt.ident(con.Conname)
		b.addObject(astObjectSpec{Kind: privacy.KindConstraint, Relation: RelationDefine, Name: conID, Parent: table})
		conObj := b.childValidityObj(ValidityObjectConstraint, conID, table)
		b.addReq(conObj, ValidityRequirementAbsent, ValidityConditionNone)
		b.addEff(ValidityEffectCreate, conObj, nil, ValidityConditionNone)
	}
	for _, k := range con.Keys {
		if s := k.GetString_(); s != nil && s.Sval != "" {
			b.addColumnRef(b.qt.ident(s.Sval), table, RelationReference, true)
		}
	}
	for _, fk := range con.FkAttrs {
		if s := fk.GetString_(); s != nil && s.Sval != "" {
			b.addColumnRef(b.qt.ident(s.Sval), table, RelationReference, true)
		}
	}
	if con.Pktable != nil {
		refTable := b.pgTableFromRangeVar(con.Pktable)
		b.addTableRef(refTable, RelationReference, true, ValidityConditionNone)
		for _, pk := range con.PkAttrs {
			if s := pk.GetString_(); s != nil && s.Sval != "" {
				b.addColumnRef(b.qt.ident(s.Sval), refTable, RelationReference, true)
			}
		}
	}
	if con.AccessMethod != "" && !isControlledIndexMethod(con.AccessMethod) {
		b.markMetadataIncomplete()
	}
	b.pgAlterExclusionElems(con.Exclusions, table, scope)
	if con.RawExpr != nil {
		b.pgExpr(con.RawExpr, scope, RelationReference)
	}
	if con.WhereClause != nil {
		b.pgExpr(con.WhereClause, scope, RelationFilter)
	}
}

func (b *bpBuilder) pgAlterExclusionElems(exclusions []*pgnode.Node, table astTableIdent, scope *astScope) {
	for _, excl := range exclusions {
		list := excl.GetList()
		if list == nil || len(list.Items) == 0 {
			continue
		}
		ie := list.Items[0].GetIndexElem()
		if ie == nil {
			continue
		}
		if ie.Expr != nil {
			b.markMetadataIncomplete()
			b.pgExpr(ie.Expr, scope, RelationReference)
		} else if ie.Name != "" {
			b.addColumnRef(b.qt.ident(ie.Name), table, RelationReference, true)
		}
	}
}

func (b *bpBuilder) pgRename(s *pgnode.RenameStmt) {
	if s == nil {
		b.invalidate("unsupported_alter_object")
		return
	}
	switch s.RenameType {
	case pgnode.ObjectType_OBJECT_TABLE:
		if s.Relation == nil || s.Newname == "" {
			b.invalidate("incomplete_table_rename")
			return
		}
		oldTbl := b.pgTableFromRangeVar(s.Relation)
		newTbl := astTableIdent{Schema: oldTbl.Schema, Name: b.qt.ident(s.Newname)}
		b.addTableRef(oldTbl, RelationTarget, false, ValidityConditionNone)
		b.addTableRef(newTbl, RelationDefine, false, ValidityConditionNone)
		b.addRename(oldTbl, b.tableValidityObj(oldTbl), b.tableValidityObj(newTbl))
	case pgnode.ObjectType_OBJECT_COLUMN:
		if s.Relation == nil || s.Subname == "" || s.Newname == "" {
			b.invalidate("incomplete_column_rename")
			return
		}
		tbl := b.pgTableFromRangeVar(s.Relation)
		oldCol := b.qt.ident(s.Subname)
		newCol := b.qt.ident(s.Newname)
		b.addTableRef(tbl, RelationTarget, true, ValidityConditionNone)
		b.addColumnRef(oldCol, tbl, RelationTarget, false)
		b.addColumnRef(newCol, tbl, RelationDefine, false)
		b.addRename(tbl, b.childValidityObj(ValidityObjectColumn, oldCol, tbl), b.childValidityObj(ValidityObjectColumn, newCol, tbl))
	case pgnode.ObjectType_OBJECT_INDEX:
		var schema, oldIdxID astIdent
		if s.Relation != nil && s.Relation.Relname != "" {
			oldTbl := b.pgTableFromRangeVar(s.Relation)
			schema, oldIdxID = oldTbl.Schema, oldTbl.Name
		} else if names := pgObjectNameList(s.Object); len(names) > 0 {
			oldIdxID = b.qt.ident(names[len(names)-1])
			if len(names) >= 2 {
				schema = b.qt.ident(names[len(names)-2])
			}
		}
		if oldIdxID.Name == "" || s.Newname == "" {
			b.invalidate("incomplete_index_rename")
			return
		}
		newIdxID := b.qt.ident(s.Newname)
		if schema.Name != "" {
			b.addObject(astObjectSpec{Kind: privacy.KindSchema, Relation: RelationReference, Name: schema, Schema: schema})
		}
		b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationTarget, Name: oldIdxID, Schema: schema})
		b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationDefine, Name: newIdxID, Schema: schema})
		oldIdx := astValidityObjSpec{Kind: ValidityObjectIndex, Name: oldIdxID, Schema: schema}
		newIdx := astValidityObjSpec{Kind: ValidityObjectIndex, Name: newIdxID, Schema: schema}
		b.addRename(astTableIdent{Schema: schema}, oldIdx, newIdx)
	default:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_alter_object")
	}
}

func pgObjectNameList(node *pgnode.Node) []string {
	if node == nil {
		return nil
	}
	if list := node.GetList(); list != nil {
		return pgNameList(list.Items)
	}
	if s := node.GetString_(); s != nil {
		return []string{s.Sval}
	}
	return nil
}

func (b *bpBuilder) pgDrop(s *pgnode.DropStmt) {
	if s == nil {
		b.invalidate("unsupported_drop_object")
		return
	}
	cond := pgCondIfExists(s.MissingOk)
	switch s.RemoveType {
	case pgnode.ObjectType_OBJECT_TABLE:
		for _, objNode := range s.Objects {
			names := pgObjectNameList(objNode)
			if len(names) == 0 {
				continue
			}
			var tbl astTableIdent
			if len(names) >= 2 {
				tbl = astTableIdent{Schema: b.qt.ident(names[len(names)-2]), Name: b.qt.ident(names[len(names)-1])}
			} else {
				tbl = astTableIdent{Name: b.qt.ident(names[0])}
			}
			b.addTableRef(tbl, RelationTarget, false, cond)
			tObj := b.tableValidityObj(tbl)
			b.addReq(tObj, ValidityRequirementPresent, cond)
			b.addEff(ValidityEffectDrop, tObj, nil, cond)
		}
	case pgnode.ObjectType_OBJECT_INDEX:
		for _, objNode := range s.Objects {
			names := pgObjectNameList(objNode)
			if len(names) == 0 {
				continue
			}
			var schema astIdent
			idxName := names[len(names)-1]
			if len(names) >= 2 {
				schema = b.qt.ident(names[len(names)-2])
				b.addObject(astObjectSpec{Kind: privacy.KindSchema, Relation: RelationReference, Name: schema, Schema: schema})
			}
			idxID := b.qt.ident(idxName)
			b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationTarget, Name: idxID, Schema: schema})
			idxObj := astValidityObjSpec{Kind: ValidityObjectIndex, Name: idxID, Schema: schema}
			b.addReq(idxObj, ValidityRequirementPresent, cond)
			b.addEff(ValidityEffectDrop, idxObj, nil, cond)
		}
	default:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_drop_object")
	}
}

func (b *bpBuilder) pgTruncate(s *pgnode.TruncateStmt) {
	if s == nil {
		return
	}
	for _, raw := range s.Relations {
		if rv := raw.GetRangeVar(); rv != nil {
			b.addTableRef(b.pgTableFromRangeVar(rv), RelationTarget, true, ValidityConditionNone)
		}
	}
}

func (b *bpBuilder) pgComment(s *pgnode.CommentStmt) {
	if s == nil {
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_operation")
		return
	}
	names := pgObjectNameList(s.Object)
	switch s.Objtype {
	case pgnode.ObjectType_OBJECT_TABLE:
		if len(names) == 0 {
			b.invalidate("unsupported_operation")
			return
		}
		b.out.Operation = ValidityOperationComment
		var tbl astTableIdent
		if len(names) >= 2 {
			tbl = astTableIdent{Schema: b.qt.ident(names[len(names)-2]), Name: b.qt.ident(names[len(names)-1])}
		} else {
			tbl = astTableIdent{Name: b.qt.ident(names[0])}
		}
		b.addTableRef(tbl, RelationReference, true, ValidityConditionNone)
	case pgnode.ObjectType_OBJECT_COLUMN:
		if len(names) < 2 {
			b.invalidate("unsupported_operation")
			return
		}
		b.out.Operation = ValidityOperationComment
		var tbl astTableIdent
		colID := b.qt.ident(names[len(names)-1])
		if len(names) >= 3 {
			tbl = astTableIdent{Schema: b.qt.ident(names[len(names)-3]), Name: b.qt.ident(names[len(names)-2])}
		} else {
			tbl = astTableIdent{Name: b.qt.ident(names[0])}
		}
		b.addTableRef(tbl, RelationReference, true, ValidityConditionNone)
		b.addColumnRef(colID, tbl, RelationReference, true)
	default:
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_operation")
	}
}
