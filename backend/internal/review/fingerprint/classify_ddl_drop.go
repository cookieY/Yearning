// classify_ddl_drop.go holds DROP statement classification helpers.
package fingerprint

import "github.com/cookieY/YearningX/backend/internal/review/privacy"

// parseDropBody parses DROP TABLE/INDEX/VIEW/DATABASE|SCHEMA [IF EXISTS] names.
func (w *walker) parseDropBody() {
	kind, ok := w.parseDropKind()
	if !ok {
		w.fail()
		return
	}
	w.pos++
	w.skipIfExists()
	for {
		if !w.parseDropTarget(kind) {
			w.fail()
			return
		}
		if w.atPunct(",") {
			w.pos++
			continue
		}
		break
	}
	w.skipIf("cascade", "restrict")
}

func (w *walker) parseDropKind() (privacy.IdentifierKind, bool) {
	switch {
	case w.atWord("table"):
		return privacy.KindTable, true
	case w.atWord("index"):
		return privacy.KindIndex, true
	case w.atWord("view"):
		w.markMetadataIncomplete()
		return privacy.KindTable, true
	case w.atWord("database", "schema"):
		return privacy.KindSchema, true
	case w.atWord("sequence"):
		w.markMetadataIncomplete()
		return privacy.KindSchema, true
	case w.atWord("constraint"):
		return privacy.KindConstraint, true
	default:
		return "", false
	}
}

func (w *walker) parseDropTarget(kind privacy.IdentifierKind) bool {
	if !w.isIdentLike() {
		return false
	}
	first, _ := identifierPartAt(w.toks, w.pos)
	firstPos := w.pos
	w.pos++
	if w.atPunct(".") { // Qualified name
		return w.parseQualifiedDropTarget(kind, first, firstPos)
	}
	// The cursor already points past the name. Mark its actual token,
	// otherwise unqualified DROP targets disappear from the object graph.
	w.markRoleAt(firstPos, kind, first.name)
	w.res.roles[firstPos].relation = RelationTarget
	if w.toks[firstPos].Kind == TokWord {
		w.res.roles[firstPos].canonicalWord = true
	} else {
		w.res.roles[firstPos].canonicalKind = privacy.KindGeneric
	}
	// v1 accidentally assigned the target's canonical role to the next
	// token (comma/CASCADE). Retain that hash input only; it is not a
	// model-visible object or identifier role.
	if w.pos < len(w.res.roles) {
		w.res.roles[w.pos] = idRole{canonicalKind: kind, canonicalName: first.name}
	}
	if kind == privacy.KindTable {
		w.res.roles[firstPos].table = tableIdentity{name: first.name, quoted: first.quoted}
	}
	if kind == privacy.KindSchema {
		w.res.roles[firstPos].relation = RelationTarget
	}
	if kind == privacy.KindIndex || kind == privacy.KindConstraint {
		w.res.roles[firstPos].parent = tableIdentity{}
	}
	return true
}

func (w *walker) parseQualifiedDropTarget(kind privacy.IdentifierKind, first identifierPart, firstPos int) bool {
	w.pos++
	if !w.isIdentLike() {
		return false
	}
	switch kind {
	case privacy.KindTable:
		// DROP TABLE schema.table: schema is a locating reference, and the second name is the drop target.
		schema := identifierIdentity{name: first.name, quoted: first.quoted}
		w.res.roles[firstPos] = idRole{
			kind: privacy.KindSchema, name: schema.name,
			relation: RelationReference, quoted: schema.quoted,
			canonicalKind: privacy.KindTable, canonicalName: schema.name,
		}
		table, _ := identifierPartAt(w.toks, w.pos)
		tableIdentity := tableIdentity{
			name: table.name, quoted: table.quoted, schema: schema,
		}
		w.markRoleWithRelation(privacy.KindTable, tableIdentity.name, RelationTarget)
		w.res.roles[w.pos].table = tableIdentity
	case privacy.KindIndex:
		// Standalone DROP INDEX schema.idx (PostgreSQL): schema locates the index without a parent table.
		schema := identifierIdentity{name: first.name, quoted: first.quoted}
		w.res.roles[firstPos] = idRole{
			kind: privacy.KindSchema, name: schema.name,
			relation: RelationReference, quoted: schema.quoted,
			canonicalKind: privacy.KindIndex, canonicalName: schema.name,
		}
		idx, _ := identifierPartAt(w.toks, w.pos)
		w.markRoleWithRelation(privacy.KindIndex, idx.name, RelationTarget)
		w.res.roles[w.pos].parent = tableIdentity{schema: schema}
		w.res.roles[w.pos].parentResolved = true
	default:
		w.markRoleWithRelation(kind, first.name, RelationTarget)
		w.markRoleWithRelation(kind, mustName(*w.cur()), RelationTarget)
	}
	w.pos++
	return true
}

// parseCommentBody parses PostgreSQL COMMENT ON TABLE|COLUMN target IS 'text'|NULL.
// Unsupported object kinds (FUNCTION, VIEW, INDEX, TYPE, etc.) fail closed to compatible_lexer.
func (w *walker) parseCommentBody() {
	if !w.atWord("on") {
		w.fail()
		return
	}
	w.pos++
	switch {
	case w.atWord("table"):
		w.pos++
		w.setRelations(RelationReference, RelationReference)
		if !w.parseTableRef(false) {
			w.fail()
			return
		}
	case w.atWord("column"):
		w.pos++
		if !w.isIdentLike() {
			w.fail()
			return
		}
		first, _ := identifierPartAt(w.toks, w.pos)
		parts := []identifierPart{first}
		w.pos++
		for w.atPunct(".") {
			w.pos++
			if !w.isIdentLike() {
				w.fail()
				return
			}
			part, _ := identifierPartAt(w.toks, w.pos)
			parts = append(parts, part)
			w.pos++
		}
		switch len(parts) {
		case 2:
			table := tableIdentity{name: parts[0].name, quoted: parts[0].quoted}
			w.res.roles[parts[0].pos] = idRole{
				kind: privacy.KindTable, name: table.name,
				relation: RelationReference, quoted: table.quoted, table: table,
				canonicalKind: privacy.KindTable, canonicalName: table.name,
			}
			w.res.roles[parts[1].pos] = idRole{
				kind: privacy.KindColumn, name: parts[1].name,
				relation: RelationReference, quoted: parts[1].quoted, parent: table, parentResolved: true,
				canonicalKind: privacy.KindColumn, canonicalName: parts[1].name,
			}
		case 3:
			schema := identifierIdentity{name: parts[0].name, quoted: parts[0].quoted}
			table := tableIdentity{name: parts[1].name, quoted: parts[1].quoted, schema: schema}
			w.res.roles[parts[0].pos] = idRole{
				kind: privacy.KindSchema, name: schema.name,
				relation: RelationReference, quoted: schema.quoted,
				canonicalKind: privacy.KindSchema, canonicalName: schema.name,
			}
			w.res.roles[parts[1].pos] = idRole{
				kind: privacy.KindTable, name: table.name,
				relation: RelationReference, quoted: table.quoted, table: table,
				canonicalKind: privacy.KindTable, canonicalName: table.name,
			}
			w.res.roles[parts[2].pos] = idRole{
				kind: privacy.KindColumn, name: parts[2].name,
				relation: RelationReference, quoted: parts[2].quoted, parent: table, parentResolved: true,
				canonicalKind: privacy.KindColumn, canonicalName: parts[2].name,
			}
		default:
			w.fail()
			return
		}
	default:
		w.fail()
		return
	}
	if !w.atWord("is") {
		w.fail()
		return
	}
	w.pos++
	cur := w.cur()
	switch {
	case cur != nil && (cur.Kind == TokString || cur.Kind == TokDollarString):
		w.pos++
	case w.atWord("null"):
		w.pos++
	default:
		w.fail()
		return
	}
	if !w.eof() {
		w.fail()
	}
}

func (w *walker) parseAlterAddConstraint() bool {
	w.pos++
	name := ""
	if w.isIdentLike() {
		name = mustName(*w.cur())
		w.markRoleWithRelation(privacy.KindConstraint, name, RelationDefine)
		w.pos++
	}
	switch {
	case w.atWord("primary"):
		w.pos++
		if !w.atWord("key") {
			return false
		}
		w.pos++
		return w.parseIndexTail(name)
	case w.atWord("foreign"):
		w.pos++
		if !w.atWord("key") {
			return false
		}
		w.pos++
		if !w.parseIndexTail(name) {
			return false
		}
		return w.parseReferencesClause()
	case w.atWord("unique"):
		w.pos++
		w.skipIf("key", "index")
		return w.parseIndexTail(name)
	case w.atWord("check"):
		w.pos++
		return w.parseParenExpr()
	default:
		return false
	}
}
