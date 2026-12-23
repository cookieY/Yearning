package fingerprint

import (
	"strings"

	"github.com/pingcap/tidb/pkg/parser/ast"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func (b *bpBuilder) myCreateTable(s *ast.CreateTableStmt) {
	if s == nil || s.Table == nil {
		b.invalidate("missing_create_table_target")
		return
	}
	target := b.myTableIdent(s.Table)
	cond := pgCondIfNotExists(s.IfNotExists)
	b.addTableRef(target, RelationDefine, false, cond)
	targetObj := b.tableValidityObj(target)
	b.addReq(targetObj, ValidityRequirementAbsent, cond)
	b.addEff(ValidityEffectCreate, targetObj, nil, cond)

	if s.Select != nil {
		b.invalidate("create_table_as_select")
		b.myResultSet(s.Select, newASTScope(nil))
		return
	}
	if s.ReferTable != nil {
		b.out.DefinitionsComplete = false
		b.addTableRef(b.myTableIdent(s.ReferTable), RelationReference, true, ValidityConditionNone)
	}

	declaredCols := map[string]bool{}
	tableScope := newASTScope(nil)
	tableScope.addSource(target, astIdent{})
	for _, col := range s.Cols {
		if col == nil || col.Name == nil || col.Name.Name.O == "" {
			continue
		}
		colID := b.qt.ident(col.Name.Name.O)
		b.addColumnRef(colID, target, RelationDefine, false)
		b.addEff(ValidityEffectCreate, b.childValidityObj(ValidityObjectColumn, colID, target), nil, cond)
		declaredCols[astScopeKey(colID)] = true
	}
	for _, col := range s.Cols {
		if col == nil || col.Name == nil || col.Name.Name.O == "" {
			continue
		}
		b.myCheckColumnOptions(col, target, declaredCols, tableScope, true)
	}
	for _, con := range s.Constraints {
		b.myCreateConstraint(con, target, declaredCols, tableScope, cond)
	}
	for _, opt := range s.Options {
		b.myCheckTableOption(opt)
	}
	if !b.out.MetadataComplete {
		b.out.DefinitionsComplete = false
	}
}

func (b *bpBuilder) myCheckColumnOptions(col *ast.ColumnDef, target astTableIdent, declaredCols map[string]bool, scope *astScope, inCreateTable bool) {
	colID := b.qt.ident(col.Name.Name.O)
	for _, opt := range col.Options {
		if opt == nil {
			continue
		}
		switch opt.Tp {
		case ast.ColumnOptionAutoRandom:
			b.out.Supported = false
			b.markMetadataIncomplete()
			b.invalidate("parser_fallback")
		case ast.ColumnOptionCollate:
			if opt.StrValue != "" && !isControlledCollation(opt.StrValue) {
				b.markMetadataIncomplete()
			}
		case ast.ColumnOptionReference:
			b.myForeignKeyRefer(opt.Refer, target, declaredCols)
		case ast.ColumnOptionGenerated, ast.ColumnOptionDefaultValue, ast.ColumnOptionCheck:
			if inCreateTable {
				prev := b.skipColumnReqs
				b.skipColumnReqs = true
				b.myExpr(opt.Expr, scope, RelationReference)
				b.skipColumnReqs = prev
			} else {
				prevCol, prevParent := b.skipColName, b.skipColParent
				b.skipColName, b.skipColParent = colID, target
				b.myExpr(opt.Expr, scope, RelationReference)
				b.skipColName, b.skipColParent = prevCol, prevParent
			}
		}
	}
}

func (b *bpBuilder) myCheckTableOption(opt *ast.TableOption) {
	if opt == nil {
		return
	}
	switch opt.Tp {
	case ast.TableOptionEngine:
		if opt.StrValue != "" && !isControlledStorageEngine(opt.StrValue) {
			b.markMetadataIncomplete()
		}
	case ast.TableOptionCharset:
		if opt.StrValue != "" && !isControlledCharset(opt.StrValue) {
			b.markMetadataIncomplete()
		}
	case ast.TableOptionCollate:
		if opt.StrValue != "" && !isControlledCollation(opt.StrValue) {
			b.markMetadataIncomplete()
		}
	case ast.TableOptionRowFormat:
		if opt.StrValue != "" && !isControlledRowFormat(opt.StrValue) {
			b.markMetadataIncomplete()
		}
	case ast.TableOptionShardRowID,
		ast.TableOptionPreSplitRegion,
		ast.TableOptionAutoRandomBase,
		ast.TableOptionPlacementPolicy:
		b.out.Supported = false
		b.markMetadataIncomplete()
		b.invalidate("parser_fallback")
	}
}

func (b *bpBuilder) myForeignKeyRefer(refer *ast.ReferenceDef, target astTableIdent, declaredCols map[string]bool) {
	if refer == nil || refer.Table == nil {
		return
	}
	refTable := b.myTableIdent(refer.Table)
	isSelf := refTable.sameAs(target)
	if !isSelf {
		b.addTableRef(refTable, RelationReference, true, ValidityConditionNone)
	}
	for _, k := range refer.IndexPartSpecifications {
		if k == nil || k.Column == nil {
			continue
		}
		colID := b.qt.ident(k.Column.Name.O)
		if isSelf {
			if declaredCols != nil && !declaredCols[astScopeKey(colID)] {
				b.invalidate("unresolved_create_table_self_reference")
			}
			continue
		}
		b.addColumnRef(colID, refTable, RelationReference, true)
	}
}

func (b *bpBuilder) myKeyParts(keys []*ast.IndexPartSpecification, table astTableIdent, scope *astScope, requirePresent bool) {
	for _, k := range keys {
		if k == nil {
			continue
		}
		if k.Expr != nil {
			b.markMetadataIncomplete()
			b.invalidate("unsupported_index_definition")
			b.myExpr(k.Expr, scope, RelationReference)
			continue
		}
		if k.Column != nil {
			b.addColumnRef(b.qt.ident(k.Column.Name.O), table, RelationReference, requirePresent)
		}
	}
}

func (b *bpBuilder) myCreateConstraint(con *ast.Constraint, target astTableIdent, declaredCols map[string]bool, scope *astScope, cond ValidityCondition) {
	if con == nil {
		return
	}
	switch con.Tp {
	case ast.ConstraintPrimaryKey:
		b.myKeyParts(con.Keys, target, scope, false)
	case ast.ConstraintUniq:
		if con.Name != "" {
			if b.myIsExplicitConstraintName(con.Name) {
				b.addObject(astObjectSpec{Kind: privacy.KindConstraint, Relation: RelationDefine, Name: b.qt.ident(con.Name), Parent: target})
			} else {
				idxID := b.qt.ident(con.Name)
				b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationDefine, Name: idxID, Parent: target})
				b.addEff(ValidityEffectCreate, b.childValidityObj(ValidityObjectIndex, idxID, target), nil, cond)
			}
		}
		b.myKeyParts(con.Keys, target, scope, false)
	case ast.ConstraintIndex, ast.ConstraintKey, ast.ConstraintUniqKey, ast.ConstraintUniqIndex, ast.ConstraintFulltext:
		if con.Name != "" {
			idxID := b.qt.ident(con.Name)
			b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationDefine, Name: idxID, Parent: target})
			b.addEff(ValidityEffectCreate, b.childValidityObj(ValidityObjectIndex, idxID, target), nil, cond)
		}
		b.myKeyParts(con.Keys, target, scope, false)
	case ast.ConstraintForeignKey:
		b.myForeignKeyRefer(con.Refer, target, declaredCols)
	case ast.ConstraintCheck:
		prev := b.skipColumnReqs
		b.skipColumnReqs = true
		b.myExpr(con.Expr, scope, RelationReference)
		b.skipColumnReqs = prev
	}
}

func (b *bpBuilder) myIsExplicitConstraintName(name string) bool {
	return hasExplicitConstraintName(b.qt.toks, name)
}

func hasExplicitConstraintName(toks []Token, name string) bool {
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].IsWord("constraint") && (toks[i+1].Kind == TokWord || toks[i+1].Kind == TokQuotedIdent) &&
			strings.EqualFold(toks[i+1].Text, name) {
			return true
		}
	}
	return false
}

func (b *bpBuilder) myCreateIndex(s *ast.CreateIndexStmt) {
	if s == nil || s.Table == nil || s.IndexName == "" {
		b.invalidate("missing_create_index_target")
		return
	}
	table := b.myTableIdent(s.Table)
	idxID := b.qt.ident(s.IndexName)
	cond := pgCondIfNotExists(s.IfNotExists)

	b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationDefine, Name: idxID, Parent: table})
	idxObj := b.childValidityObj(ValidityObjectIndex, idxID, table)
	b.addReq(idxObj, ValidityRequirementAbsent, cond)
	b.addEff(ValidityEffectCreate, idxObj, nil, cond)
	b.addTableRef(table, RelationReference, true, ValidityConditionNone)

	tableScope := newASTScope(nil)
	tableScope.addSource(table, astIdent{})
	for _, spec := range s.IndexPartSpecifications {
		if spec == nil {
			continue
		}
		if spec.Expr != nil {
			b.markMetadataIncomplete()
			b.invalidate("unsupported_index_definition")
			b.myExpr(spec.Expr, tableScope, RelationReference)
			continue
		}
		if spec.Column != nil {
			b.addColumnRef(b.qt.ident(spec.Column.Name.O), table, RelationReference, true)
		}
	}
}

func (b *bpBuilder) myAlterTable(s *ast.AlterTableStmt) {
	if s == nil || s.Table == nil {
		b.invalidate("missing_alter_target")
		return
	}
	table := b.myTableIdent(s.Table)
	b.addTableRef(table, RelationTarget, true, ValidityConditionNone)

	defer func() { b.clause = 0 }()
	tableScope := newASTScope(nil)
	tableScope.addSource(table, astIdent{})
	// Tag multi-clause ALTER TABLE subcommands with 1-based clause ordinals so
	// earlier DROP effects apply before later ADD checks on the same object.
	// Defer RENAME TO after all child clauses to match MySQL execution order.
	// Keep extracting later clauses after flagging a sequential conflict so
	// b.out.Objects stays complete for metadata/privacy preflight.
	reqAbsent := map[string]bool{}
	reqPresent := map[string]bool{}
	renameTableCount := 0
	multiClause := len(s.Specs) > 1
	for idx, spec := range s.Specs {
		if spec == nil {
			continue
		}
		if multiClause {
			if spec.Tp == ast.AlterTableRenameTable {
				renameTableCount++
				if renameTableCount > 1 {
					b.invalidateSequentialAlter()
				}
				b.clause = len(s.Specs) + 1
			} else {
				b.clause = idx + 1
			}
		}
		reqStart := len(b.out.Requirements)
		effStart := len(b.out.Effects)
		b.myAlterSpec(spec, table, tableScope)
		if idx > 0 && b.alterHasReverseDependency(reqAbsent, reqPresent, effStart) {
			b.invalidateSequentialAlter()
		}
		b.recordClausePreconditions(reqAbsent, reqPresent, reqStart, effStart)
	}
}

func (b *bpBuilder) myAlterSpec(spec *ast.AlterTableSpec, table astTableIdent, scope *astScope) {
	switch spec.Tp {
	case ast.AlterTableAddColumns, ast.AlterTableModifyColumn, ast.AlterTableChangeColumn, ast.AlterTableAlterColumn:
		b.myAlterColumnSpec(spec, table, scope)
	case ast.AlterTableDropColumn, ast.AlterTableRenameColumn, ast.AlterTableRenameTable, ast.AlterTableRenameIndex,
		ast.AlterTableDropIndex, ast.AlterTableDropForeignKey, ast.AlterTableDropCheck, ast.AlterTableDropPrimaryKey:
		b.myAlterDropOrRenameSpec(spec, table)
	case ast.AlterTableAddConstraint:
		b.myAlterAddConstraint(spec.Constraint, table, scope)
	case ast.AlterTableOption:
		for _, opt := range spec.Options {
			b.myCheckTableOption(opt)
		}
	case ast.AlterTableOrderByColumns:
		for _, item := range spec.OrderByList {
			if item != nil && item.Column != nil {
				b.myColumnName(item.Column, table, scope, RelationReference)
			}
		}
	case ast.AlterTableAlgorithm, ast.AlterTableLock, ast.AlterTableForce, ast.AlterTableEnableKeys, ast.AlterTableDisableKeys:
		// Table-level options retain only the target table presence requirement.
	case ast.AlterTableSetTiFlashReplica:
		b.markMetadataIncomplete()
	default:
		b.invalidate("unsupported_alter_action")
	}
}

func (b *bpBuilder) myAlterColumnSpec(spec *ast.AlterTableSpec, table astTableIdent, scope *astScope) {
	switch spec.Tp {
	case ast.AlterTableAddColumns:
		cond := pgCondIfNotExists(spec.IfNotExists)
		for _, col := range spec.NewColumns {
			if col == nil || col.Name == nil {
				continue
			}
			colID := b.qt.ident(col.Name.Name.O)
			b.addColumnRef(colID, table, RelationDefine, false)
			colObj := b.childValidityObj(ValidityObjectColumn, colID, table)
			b.addReq(colObj, ValidityRequirementAbsent, cond)
			b.addEff(ValidityEffectCreate, colObj, nil, cond)
			b.myCheckColumnOptions(col, table, nil, scope, false)
		}
		for _, con := range spec.NewConstraints {
			b.myAlterAddConstraint(con, table, scope)
		}
		b.myAddAlterRelativeColumn(spec.Position, table)
	case ast.AlterTableModifyColumn:
		if len(spec.NewColumns) == 0 || spec.NewColumns[0].Name == nil {
			b.invalidate("unsupported_modify_action")
			return
		}
		col := spec.NewColumns[0]
		b.addColumnRef(b.qt.ident(col.Name.Name.O), table, RelationTarget, true)
		b.myCheckColumnOptions(col, table, nil, scope, false)
		b.myAddAlterRelativeColumn(spec.Position, table)
	case ast.AlterTableChangeColumn:
		if spec.OldColumnName == nil || len(spec.NewColumns) == 0 || spec.NewColumns[0].Name == nil {
			b.invalidate("unsupported_change_action")
			return
		}
		col := spec.NewColumns[0]
		oldID := b.qt.ident(spec.OldColumnName.Name.O)
		newID := b.qt.ident(col.Name.Name.O)
		if strings.EqualFold(oldID.Name, newID.Name) && oldID.Quoted == newID.Quoted {
			b.addColumnRef(oldID, table, RelationTarget, true)
		} else {
			b.addColumnRef(oldID, table, RelationTarget, false)
			b.addColumnRef(newID, table, RelationDefine, false)
			b.addRename(table, b.childValidityObj(ValidityObjectColumn, oldID, table), b.childValidityObj(ValidityObjectColumn, newID, table))
		}
		b.myCheckColumnOptions(col, table, nil, scope, false)
		b.myAddAlterRelativeColumn(spec.Position, table)
	case ast.AlterTableAlterColumn:
		if len(spec.NewColumns) > 0 && spec.NewColumns[0].Name != nil {
			col := spec.NewColumns[0]
			b.addColumnRef(b.qt.ident(col.Name.Name.O), table, RelationTarget, true)
			b.myCheckColumnOptions(col, table, nil, scope, false)
		} else if spec.OldColumnName != nil {
			b.addColumnRef(b.qt.ident(spec.OldColumnName.Name.O), table, RelationTarget, true)
		} else {
			b.invalidate("unsupported_alter_column_action")
		}
	}
}

func (b *bpBuilder) myAddAlterRelativeColumn(pos *ast.ColumnPosition, table astTableIdent) {
	if pos != nil && pos.RelativeColumn != nil {
		b.addColumnRef(b.qt.ident(pos.RelativeColumn.Name.O), table, RelationReference, true)
	}
}

func (b *bpBuilder) myAlterDropOrRenameSpec(spec *ast.AlterTableSpec, table astTableIdent) {
	switch spec.Tp {
	case ast.AlterTableDropColumn:
		if spec.OldColumnName == nil {
			b.invalidate("unsupported_drop_action")
			return
		}
		colID := b.qt.ident(spec.OldColumnName.Name.O)
		cond := pgCondIfExists(spec.IfExists)
		b.addColumnRef(colID, table, RelationTarget, false)
		colObj := b.childValidityObj(ValidityObjectColumn, colID, table)
		b.addReq(colObj, ValidityRequirementPresent, cond)
		b.addEff(ValidityEffectDrop, colObj, nil, cond)
	case ast.AlterTableRenameColumn:
		if spec.OldColumnName == nil || spec.NewColumnName == nil {
			b.invalidate("incomplete_column_rename")
			return
		}
		oldID := b.qt.ident(spec.OldColumnName.Name.O)
		newID := b.qt.ident(spec.NewColumnName.Name.O)
		b.addColumnRef(oldID, table, RelationTarget, false)
		b.addColumnRef(newID, table, RelationDefine, false)
		b.addRename(table, b.childValidityObj(ValidityObjectColumn, oldID, table), b.childValidityObj(ValidityObjectColumn, newID, table))
	case ast.AlterTableRenameTable:
		if spec.NewTable == nil {
			b.invalidate("incomplete_table_rename")
			return
		}
		newTbl := b.myTableIdent(spec.NewTable)
		b.addTableRef(newTbl, RelationDefine, false, ValidityConditionNone)
		b.addRename(table, b.tableValidityObj(table), b.tableValidityObj(newTbl))
	case ast.AlterTableRenameIndex:
		if spec.FromKey.O == "" || spec.ToKey.O == "" {
			b.invalidate("incomplete_index_rename")
			return
		}
		oldID := b.qt.ident(spec.FromKey.O)
		newID := b.qt.ident(spec.ToKey.O)
		b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationTarget, Name: oldID, Parent: table})
		b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationDefine, Name: newID, Parent: table})
		b.addRename(table, b.childValidityObj(ValidityObjectIndex, oldID, table), b.childValidityObj(ValidityObjectIndex, newID, table))
	case ast.AlterTableDropIndex:
		if spec.Name == "" {
			b.invalidate("unsupported_drop_action")
			return
		}
		idxID := b.qt.ident(spec.Name)
		cond := pgCondIfExists(spec.IfExists)
		b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationTarget, Name: idxID, Parent: table})
		idxObj := b.childValidityObj(ValidityObjectIndex, idxID, table)
		b.addReq(idxObj, ValidityRequirementPresent, cond)
		b.addEff(ValidityEffectDrop, idxObj, nil, cond)
	case ast.AlterTableDropForeignKey, ast.AlterTableDropCheck:
		if spec.Name == "" {
			b.invalidate("unsupported_alter_constraint")
			return
		}
		conID := b.qt.ident(spec.Name)
		cond := pgCondIfExists(spec.IfExists)
		b.addObject(astObjectSpec{Kind: privacy.KindConstraint, Relation: RelationTarget, Name: conID, Parent: table})
		conObj := b.childValidityObj(ValidityObjectConstraint, conID, table)
		b.addReq(conObj, ValidityRequirementPresent, cond)
		b.addEff(ValidityEffectDrop, conObj, nil, cond)
	case ast.AlterTableDropPrimaryKey:
		b.invalidate("unsupported_alter_constraint")
	}
}

func (b *bpBuilder) myAlterAddConstraint(con *ast.Constraint, table astTableIdent, scope *astScope) {
	if con == nil {
		b.invalidate("unsupported_add_action")
		return
	}
	cond := pgCondIfNotExists(con.IfNotExists)
	switch con.Tp {
	case ast.ConstraintIndex, ast.ConstraintKey, ast.ConstraintUniq, ast.ConstraintUniqKey, ast.ConstraintUniqIndex, ast.ConstraintFulltext:
		if con.Name != "" {
			idxID := b.qt.ident(con.Name)
			b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationDefine, Name: idxID, Parent: table})
			idxObj := b.childValidityObj(ValidityObjectIndex, idxID, table)
			b.addReq(idxObj, ValidityRequirementAbsent, cond)
			b.addEff(ValidityEffectCreate, idxObj, nil, cond)
		}
		b.myKeyParts(con.Keys, table, scope, true)
	case ast.ConstraintPrimaryKey:
		b.myKeyParts(con.Keys, table, scope, true)
	case ast.ConstraintForeignKey:
		if con.Name != "" {
			conID := b.qt.ident(con.Name)
			b.addObject(astObjectSpec{Kind: privacy.KindConstraint, Relation: RelationDefine, Name: conID, Parent: table})
			conObj := b.childValidityObj(ValidityObjectConstraint, conID, table)
			b.addReq(conObj, ValidityRequirementAbsent, cond)
			b.addEff(ValidityEffectCreate, conObj, nil, cond)
		}
		for _, k := range con.Keys {
			if k != nil && k.Column != nil {
				b.addColumnRef(b.qt.ident(k.Column.Name.O), table, RelationReference, true)
			}
		}
		b.myForeignKeyRefer(con.Refer, table, nil)
	case ast.ConstraintCheck:
		if con.Name != "" {
			conID := b.qt.ident(con.Name)
			b.addObject(astObjectSpec{Kind: privacy.KindConstraint, Relation: RelationDefine, Name: conID, Parent: table})
			conObj := b.childValidityObj(ValidityObjectConstraint, conID, table)
			b.addReq(conObj, ValidityRequirementAbsent, cond)
			b.addEff(ValidityEffectCreate, conObj, nil, cond)
		}
		b.myExpr(con.Expr, scope, RelationReference)
	}
}

func (b *bpBuilder) myDropTable(s *ast.DropTableStmt) {
	if s == nil {
		b.invalidate("unsupported_drop_object")
		return
	}
	if s.IsView {
		b.out.Supported = false
		b.out.MetadataComplete = false
		b.invalidate("unsupported_drop_object")
		return
	}
	cond := pgCondIfExists(s.IfExists)
	for _, tn := range s.Tables {
		tbl := b.myTableIdent(tn)
		b.addTableRef(tbl, RelationTarget, false, cond)
		tObj := b.tableValidityObj(tbl)
		b.addReq(tObj, ValidityRequirementPresent, cond)
		b.addEff(ValidityEffectDrop, tObj, nil, cond)
	}
}

func (b *bpBuilder) myDropIndex(s *ast.DropIndexStmt) {
	if s == nil || s.IndexName == "" {
		b.invalidate("missing_drop_target")
		return
	}
	cond := pgCondIfExists(s.IfExists)
	var table astTableIdent
	if s.Table != nil {
		table = b.myTableIdent(s.Table)
		b.addTableRef(table, RelationReference, true, ValidityConditionNone)
	}
	idxID := b.qt.ident(s.IndexName)
	b.addObject(astObjectSpec{Kind: privacy.KindIndex, Relation: RelationTarget, Name: idxID, Parent: table})
	idxObj := b.childValidityObj(ValidityObjectIndex, idxID, table)
	b.addReq(idxObj, ValidityRequirementPresent, cond)
	b.addEff(ValidityEffectDrop, idxObj, nil, cond)
}

func (b *bpBuilder) myRenameTable(s *ast.RenameTableStmt) {
	if s == nil || len(s.TableToTables) == 0 {
		b.invalidate("incomplete_table_rename")
		return
	}
	for _, pair := range s.TableToTables {
		if pair == nil || pair.OldTable == nil || pair.NewTable == nil {
			b.invalidate("incomplete_table_rename")
			return
		}
		oldTbl := b.myTableIdent(pair.OldTable)
		newTbl := b.myTableIdent(pair.NewTable)
		b.addTableRef(oldTbl, RelationTarget, false, ValidityConditionNone)
		b.addTableRef(newTbl, RelationDefine, false, ValidityConditionNone)
		b.addRename(oldTbl, b.tableValidityObj(oldTbl), b.tableValidityObj(newTbl))
	}
}

func (b *bpBuilder) myTruncateTable(s *ast.TruncateTableStmt) {
	if s == nil || s.Table == nil {
		return
	}
	b.addTableRef(b.myTableIdent(s.Table), RelationTarget, true, ValidityConditionNone)
}
