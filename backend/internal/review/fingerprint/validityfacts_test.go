package fingerprint

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/privacy"
)

func analyzeValidity(t *testing.T, sql string) (Result, StatementValidity) {
	t.Helper()
	res := analyzeObjects(t, sql, privacy.NewRunMapper())
	return res, res.Validity
}

func analyzeValidityWithEngine(t *testing.T, engine, sql string) (Result, StatementValidity) {
	t.Helper()
	mode := engine
	switch engine {
	case "tidb", "oceanbase":
		mode = "mysql"
	case "polardb":
		mode = "postgresql"
	}
	res, err := testEngine(t).Analyze(
		Profile{Engine: engine, Mode: mode},
		[]byte(sql),
		privacy.NewRunMapper(),
	)
	if err != nil {
		t.Fatalf("analyze %q with %s: %v", sql, engine, err)
	}
	return res, res.Validity
}

func extractValidityFromParser(t *testing.T, sql string) StatementValidity {
	t.Helper()
	res, err := testEngine(t).Analyze(
		Profile{Engine: "postgresql", Mode: "postgresql"},
		[]byte(sql),
		privacy.NewRunMapper(),
	)
	if err != nil {
		t.Fatalf("extract validity for %q: %v", sql, err)
	}
	return res.Validity
}

func objectByKindRelation(t *testing.T, res Result, kind string, relation Relation) ObjectReference {
	t.Helper()
	object, ok := findObject(res, kind, relation)
	if !ok {
		t.Fatalf("missing %s/%s object: %+v", kind, relation, res.Objects)
	}
	return object
}

func validityObject(ref ObjectReference) ValidityObject {
	return ValidityObject{
		Kind:        ValidityObjectKind(ref.Kind),
		Token:       ref.Token,
		SchemaToken: ref.SchemaToken,
		ParentToken: ref.ParentToken,
	}
}

func hasRequirement(facts StatementValidity, object ValidityObject, state ValidityRequirementState) bool {
	for _, requirement := range facts.Requirements {
		if requirement.Object == object && requirement.State == state {
			return true
		}
	}
	return false
}

func hasEffect(facts StatementValidity, action ValidityEffectAction, object ValidityObject) bool {
	for _, effect := range facts.Effects {
		if effect.Action == action && effect.Object == object {
			return true
		}
	}
	return false
}

func TestValidityCreateAndDropConditions(t *testing.T) {
	tests := []struct {
		name            string
		sql             string
		operation       ValidityOperation
		required        ValidityRequirementState
		condition       ValidityCondition
		action          ValidityEffectAction
		effectCondition ValidityCondition
		tableRelation   Relation
	}{
		{
			name:            "unconditional create",
			sql:             "CREATE TABLE app.orders (id int)",
			operation:       ValidityOperationCreate,
			required:        ValidityRequirementAbsent,
			condition:       ValidityConditionNone,
			action:          ValidityEffectCreate,
			effectCondition: ValidityConditionNone,
			tableRelation:   RelationDefine,
		},
		{
			name:            "conditional create",
			sql:             "CREATE TABLE IF NOT EXISTS app.orders (id int)",
			operation:       ValidityOperationCreate,
			required:        ValidityRequirementAbsent,
			condition:       ValidityConditionIfNotExists,
			action:          ValidityEffectCreate,
			effectCondition: ValidityConditionIfNotExists,
			tableRelation:   RelationDefine,
		},
		{
			name:            "unconditional drop",
			sql:             "DROP TABLE app.orders",
			operation:       ValidityOperationDrop,
			required:        ValidityRequirementPresent,
			condition:       ValidityConditionNone,
			action:          ValidityEffectDrop,
			effectCondition: ValidityConditionNone,
			tableRelation:   RelationTarget,
		},
		{
			name:            "conditional drop",
			sql:             "DROP TABLE IF EXISTS app.orders",
			operation:       ValidityOperationDrop,
			required:        ValidityRequirementPresent,
			condition:       ValidityConditionIfExists,
			action:          ValidityEffectDrop,
			effectCondition: ValidityConditionIfExists,
			tableRelation:   RelationTarget,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, facts := analyzeValidity(t, tt.sql)
			if !facts.Complete {
				t.Fatalf("validity must be complete for %q: %+v", tt.sql, facts)
			}
			if facts.Operation != tt.operation {
				t.Fatalf("operation = %q, want %q", facts.Operation, tt.operation)
			}
			table := objectByKindRelation(t, res, "table", tt.tableRelation)
			wantObject := validityObject(table)
			if !hasRequirement(facts, wantObject, tt.required) {
				t.Fatalf("missing %q requirement for %+v: %+v", tt.required, wantObject, facts.Requirements)
			}
			for _, requirement := range facts.Requirements {
				if requirement.Object == wantObject && requirement.State == tt.required &&
					requirement.Condition != tt.condition {
					t.Fatalf("requirement condition = %q, want %q", requirement.Condition, tt.condition)
				}
			}
			if !hasEffect(facts, tt.action, wantObject) {
				t.Fatalf("missing %q effect for %+v: %+v", tt.action, wantObject, facts.Effects)
			}
			for _, effect := range facts.Effects {
				if effect.Action == tt.action && effect.Object == wantObject &&
					effect.Condition != tt.effectCondition {
					t.Fatalf("effect condition = %q, want %q", effect.Condition, tt.effectCondition)
				}
			}
		})
	}
}

func TestValidityCreateCapturesColumnDefinitions(t *testing.T) {
	res, facts := analyzeValidity(t, "CREATE TABLE app.orders (id int, amount decimal(10,2))")
	table := objectByKindRelation(t, res, "table", RelationDefine)
	if !facts.DefinitionsComplete {
		t.Fatalf("normal CREATE TABLE definitions must be complete: %+v", facts)
	}
	columns := 0
	for _, object := range res.Objects {
		if object.Kind == "column" && object.Relation == RelationDefine {
			columns++
			if !hasEffect(facts, ValidityEffectCreate, validityObject(object)) {
				t.Fatalf("missing create-column effect for %+v: %+v", object, facts.Effects)
			}
		}
	}
	if columns != 2 {
		t.Fatalf("column definitions = %d, want 2", columns)
	}
	if !hasEffect(facts, ValidityEffectCreate, validityObject(table)) {
		t.Fatalf("missing create-table effect: %+v", facts.Effects)
	}
}

func TestValidityCreateTableConstraintsDoNotRequireDeclaredColumns(t *testing.T) {
	tests := []struct {
		name   string
		engine string
		sql    string
	}{
		{
			name:   "primary key",
			engine: "postgresql",
			sql:    "CREATE TABLE app.orders (id int, PRIMARY KEY (id))",
		},
		{
			name:   "unnamed unique",
			engine: "postgresql",
			sql:    "CREATE TABLE app.orders (id int, UNIQUE (id))",
		},
		{
			name:   "named unique",
			engine: "postgresql",
			sql:    "CREATE TABLE app.orders (id int, CONSTRAINT uq_orders UNIQUE (id))",
		},
		{
			name:   "mysql index",
			engine: "mysql",
			sql:    "CREATE TABLE app.orders (id int, INDEX idx_id (id))",
		},
		{
			name:   "check expression",
			engine: "postgresql",
			sql:    "CREATE TABLE app.orders (id int, CHECK (id > 0))",
		},
		{
			name:   "foreign key local column",
			engine: "postgresql",
			sql:    "CREATE TABLE app.orders (incoming_id int, FOREIGN KEY (incoming_id) REFERENCES app.incoming(id))",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, facts := analyzeValidityWithEngine(t, tt.engine, tt.sql)
			if !facts.Complete {
				t.Fatalf("CREATE TABLE constraint facts = %+v, want complete", facts)
			}
			definedColumns := map[ValidityObject]bool{}
			for _, effect := range facts.Effects {
				if effect.Action == ValidityEffectCreate &&
					effect.Object.Kind == ValidityObjectColumn {
					definedColumns[effect.Object] = true
				}
			}
			if len(definedColumns) == 0 {
				t.Fatalf("missing declared column effects: %+v", facts.Effects)
			}
			for _, requirement := range facts.Requirements {
				if requirement.State == ValidityRequirementPresent &&
					definedColumns[requirement.Object] {
					t.Fatalf(
						"constraint reference was treated as a pre-existing declared column: %+v",
						requirement,
					)
				}
			}
		})
	}
}

func TestValidityCreateTableSelfForeignKeyUsesDeclaredColumn(t *testing.T) {
	_, facts := analyzeValidityWithEngine(
		t,
		"postgresql",
		"CREATE TABLE app.orders ("+
			"id int PRIMARY KEY, "+
			"parent_id int, "+
			"FOREIGN KEY (parent_id) REFERENCES app.orders(id)"+
			")",
	)
	if !facts.Complete {
		t.Fatalf("self-FK validity facts = %+v, want complete", facts)
	}

	definedColumns := map[ValidityObject]bool{}
	for _, effect := range facts.Effects {
		if effect.Action == ValidityEffectCreate &&
			effect.Object.Kind == ValidityObjectColumn {
			definedColumns[effect.Object] = true
		}
	}
	if len(definedColumns) != 2 {
		t.Fatalf("declared columns = %d, want 2: %+v", len(definedColumns), facts.Effects)
	}
	for _, requirement := range facts.Requirements {
		if requirement.State == ValidityRequirementPresent &&
			definedColumns[requirement.Object] {
			t.Fatalf(
				"self-FK referenced a same-statement column as pre-existing: %+v",
				requirement,
			)
		}
	}
}

func TestValidityCreateTableUnresolvedSelfForeignKeyIsUnknown(t *testing.T) {
	_, facts := analyzeValidityWithEngine(
		t,
		"postgresql",
		"CREATE TABLE app.orders ("+
			"parent_id int, "+
			"FOREIGN KEY (parent_id) REFERENCES app.orders(missing_id)"+
			")",
	)
	if facts.Complete || facts.Unsupported != "unresolved_create_table_self_reference" {
		t.Fatalf(
			"unresolved self-FK validity = %+v, want fail-closed unknown",
			facts,
		)
	}
}

func TestValidityCreateTableSameNameOtherSchemaStaysExternal(t *testing.T) {
	_, facts := analyzeValidityWithEngine(
		t,
		"postgresql",
		"CREATE TABLE app.orders ("+
			"id int PRIMARY KEY, "+
			"audit_id int, "+
			"FOREIGN KEY (audit_id) REFERENCES audit.orders(id)"+
			")",
	)
	if !facts.Complete {
		t.Fatalf("cross-schema FK validity facts = %+v, want complete", facts)
	}

	var externalTables, externalColumns int
	for _, requirement := range facts.Requirements {
		if requirement.State != ValidityRequirementPresent {
			continue
		}
		switch requirement.Object.Kind {
		case ValidityObjectTable:
			externalTables++
		case ValidityObjectColumn:
			externalColumns++
		}
	}
	if externalTables != 1 || externalColumns != 1 {
		t.Fatalf(
			"cross-schema FK requirements = %+v, want one external table and column",
			facts.Requirements,
		)
	}
}

func TestValidityExpressionIndexesAreNotTrustedAsColumns(t *testing.T) {
	tests := []struct {
		name         string
		engine       string
		sql          string
		wantComplete bool
	}{
		{
			name:   "function expression",
			engine: "postgresql",
			sql:    "CREATE INDEX users_lower_email_idx ON app.users (lower(email))",
		},
		{
			name:   "cast expression",
			engine: "postgresql",
			sql:    "CREATE INDEX users_email_text_idx ON app.users ((email)::text)",
		},
		{
			name:   "operator class",
			engine: "postgresql",
			sql:    "CREATE INDEX users_email_pattern_idx ON app.users (email text_pattern_ops)",
		},
		{
			name:   "multiple expressions",
			engine: "postgresql",
			sql:    "CREATE INDEX users_lower_created_idx ON app.users (lower(email), created_at)",
		},
		{
			name:         "include columns",
			engine:       "postgresql",
			sql:          "CREATE INDEX users_email_idx ON app.users (email) INCLUDE (created_at)",
			wantComplete: true,
		},
		{
			name:         "partial index",
			engine:       "postgresql",
			sql:          "CREATE INDEX active_users_email_idx ON app.users (email) WHERE active",
			wantComplete: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, facts := analyzeValidityWithEngine(t, tt.engine, tt.sql)
			if facts.Complete != tt.wantComplete {
				t.Fatalf("expression index facts = %+v, want complete=%v", facts, tt.wantComplete)
			}
			if !facts.Complete && facts.Unsupported == "" {
				t.Fatalf("incomplete expression index lacks a controlled reason: %+v", facts)
			}
		})
	}
}

func TestValidityDMLRequiresPhysicalTablesPresent(t *testing.T) {
	tests := []struct {
		name      string
		sql       string
		operation ValidityOperation
	}{
		{name: "select", sql: "SELECT id FROM app.orders", operation: ValidityOperationSelect},
		{name: "insert", sql: "INSERT INTO app.orders (id) VALUES (1)", operation: ValidityOperationInsert},
		{name: "update", sql: "UPDATE app.orders SET id = 2", operation: ValidityOperationUpdate},
		{name: "delete", sql: "DELETE FROM app.orders", operation: ValidityOperationDelete},
		{name: "truncate", sql: "TRUNCATE TABLE app.orders", operation: ValidityOperationTruncate},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, facts := analyzeValidity(t, tt.sql)
			if !facts.Complete {
				t.Fatalf("validity must be complete for %q: %+v", tt.sql, facts)
			}
			if facts.Operation != tt.operation {
				t.Fatalf("operation = %q, want %q", facts.Operation, tt.operation)
			}
			found := false
			for _, requirement := range facts.Requirements {
				if requirement.Object.Kind != ValidityObjectTable ||
					requirement.State != ValidityRequirementPresent {
					continue
				}
				for _, object := range res.Objects {
					if object.Kind == "table" && validityObject(object) == requirement.Object {
						found = true
					}
				}
			}
			if !found {
				t.Fatalf("missing present table requirement: %+v objects=%+v", facts.Requirements, res.Objects)
			}
		})
	}
}

func TestValidityUnsupportedMergeIsParserFallback(t *testing.T) {
	res, facts := analyzeValidity(
		t,
		"MERGE INTO app.orders o USING app.incoming i ON o.id = i.id WHEN MATCHED THEN UNKNOWN_ACTION",
	)
	if res.Quality != QualityLexer {
		t.Fatalf("unsupported MERGE quality = %q, want lexer fallback", res.Quality)
	}
	if facts.Complete || facts.Unsupported != "parser_fallback" {
		t.Fatalf("unsupported MERGE validity = %+v, want an explicit parser fallback", facts)
	}

	okRes, okFacts := analyzeValidity(
		t,
		"MERGE INTO app.orders o USING app.incoming i ON o.id = i.id WHEN MATCHED THEN UPDATE SET id = i.id",
	)
	if okRes.Quality != QualityExact || !okFacts.Complete {
		t.Fatalf("implicit-alias MERGE quality=%q validity=%+v, want exact/complete", okRes.Quality, okFacts)
	}
}

func TestValidityMultiActionAlterIsConservativelyIncomplete(t *testing.T) {
	tests := []struct {
		name   string
		engine string
		sql    string
	}{
		{
			name:   "add then drop same column",
			engine: "mysql",
			sql:    "ALTER TABLE app.orders ADD COLUMN quantity int, DROP COLUMN quantity",
		},
		{
			name:   "rename then change",
			engine: "postgresql",
			sql:    "ALTER TABLE app.orders RENAME COLUMN old_name TO new_name, CHANGE new_name newer_name int",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, facts := analyzeValidityWithEngine(t, tt.engine, tt.sql)
			if facts.Complete || facts.Unsupported == "" {
				t.Fatalf("multi-action ALTER validity = %+v, want conservative unknown", facts)
			}
		})
	}
}

func TestValidityMultiActionAlterUsesClauseOrder(t *testing.T) {
	t.Run("mysql drop index then add same unique index", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "mysql",
			"ALTER TABLE `demo_table` DROP INDEX `uk_demo`, ADD UNIQUE INDEX `uk_demo` (`col_a`, `col_b`, `col_c`, `col_d`, `col_e`)")
		if !facts.Complete || facts.Unsupported != "" {
			t.Fatalf("drop then add same index validity = %+v, want complete", facts)
		}
		var dropReq, addReq *ValidityRequirement
		for i := range facts.Requirements {
			r := &facts.Requirements[i]
			if r.Object.Kind != ValidityObjectIndex {
				continue
			}
			if r.Clause == 1 && r.State == ValidityRequirementPresent {
				dropReq = r
			}
			if r.Clause == 2 && r.State == ValidityRequirementAbsent {
				addReq = r
			}
		}
		if dropReq == nil || addReq == nil {
			t.Fatalf("missing clause-ordered index requirements: %+v", facts.Requirements)
		}
		if dropReq.Object != addReq.Object {
			t.Fatalf("drop/add index objects differ: drop=%+v add=%+v", dropReq.Object, addReq.Object)
		}
		var dropEff, addEff *ValidityEffect
		for i := range facts.Effects {
			e := &facts.Effects[i]
			if e.Object != dropReq.Object {
				continue
			}
			if e.Clause == 1 && e.Action == ValidityEffectDrop {
				dropEff = e
			}
			if e.Clause == 2 && e.Action == ValidityEffectCreate {
				addEff = e
			}
		}
		if dropEff == nil || addEff == nil {
			t.Fatalf("missing clause-ordered index effects: %+v", facts.Effects)
		}
	})

	t.Run("mysql add then drop same index stays conservatively incomplete", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "mysql",
			"ALTER TABLE `demo_table` ADD UNIQUE INDEX `uk_demo` (`col_a`), DROP INDEX `uk_demo`")
		if facts.Complete || facts.Unsupported != "unsupported_sequential_alter_actions" {
			t.Fatalf("add then drop same index = %+v, want incomplete unsupported_sequential_alter_actions", facts)
		}
	})

	t.Run("mysql rename table is deferred after child clauses", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "mysql",
			"ALTER TABLE `demo_table` RENAME TO `demo_v2`, ADD COLUMN `extra` int")
		if !facts.Complete || facts.Unsupported != "" {
			t.Fatalf("rename then add column = %+v, want complete", facts)
		}
		var addEff, renameEff *ValidityEffect
		for i := range facts.Effects {
			e := &facts.Effects[i]
			if e.Action == ValidityEffectCreate && e.Object.Kind == ValidityObjectColumn {
				addEff = e
			}
			if e.Action == ValidityEffectRename && e.Object.Kind == ValidityObjectTable {
				renameEff = e
			}
		}
		if addEff == nil || renameEff == nil {
			t.Fatalf("missing add/rename effects: %+v", facts.Effects)
		}
		if addEff.Clause != 2 || renameEff.Clause != 3 {
			t.Fatalf("unexpected clauses: add=%d rename=%d, want add=2 rename=3", addEff.Clause, renameEff.Clause)
		}
	})

	t.Run("mysql multiple rename table clauses stay incomplete", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "mysql",
			"ALTER TABLE `demo_table` RENAME TO `demo_v2`, RENAME TO `demo_v3`")
		if facts.Complete || facts.Unsupported != "unsupported_sequential_alter_actions" {
			t.Fatalf("double rename table = %+v, want incomplete unsupported_sequential_alter_actions", facts)
		}
	})

	t.Run("postgresql drop constraint then add same constraint", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "postgresql",
			"ALTER TABLE app.orders DROP CONSTRAINT fk_orders, ADD CONSTRAINT fk_orders FOREIGN KEY (id) REFERENCES app.incoming(id)")
		if !facts.Complete || facts.Unsupported != "" {
			t.Fatalf("pg drop then add constraint = %+v, want complete", facts)
		}
		var dropReq, addReq *ValidityRequirement
		for i := range facts.Requirements {
			r := &facts.Requirements[i]
			if r.Object.Kind != ValidityObjectConstraint {
				continue
			}
			if r.Clause == 1 && r.State == ValidityRequirementPresent {
				dropReq = r
			}
			if r.Clause == 2 && r.State == ValidityRequirementAbsent {
				addReq = r
			}
		}
		if dropReq == nil || addReq == nil || dropReq.Object != addReq.Object {
			t.Fatalf("missing clause-ordered pg constraint requirements: %+v", facts.Requirements)
		}
		var dropEff, addEff *ValidityEffect
		for i := range facts.Effects {
			e := &facts.Effects[i]
			if e.Object != dropReq.Object {
				continue
			}
			if e.Clause == 1 && e.Action == ValidityEffectDrop {
				dropEff = e
			}
			if e.Clause == 2 && e.Action == ValidityEffectCreate {
				addEff = e
			}
		}
		if dropEff == nil || addEff == nil {
			t.Fatalf("missing clause-ordered pg constraint effects: %+v", facts.Effects)
		}
	})

	t.Run("reverse pass-order dependencies stay unsupported_sequential_alter_actions", func(t *testing.T) {
		cases := []struct {
			name   string
			engine string
			sql    string
		}{
			{
				name:   "mysql add then rename same column",
				engine: "mysql",
				sql:    "ALTER TABLE `demo_table` ADD COLUMN `a` int, RENAME COLUMN `a` TO `b`",
			},
			{
				name:   "mysql rename then drop target column",
				engine: "mysql",
				sql:    "ALTER TABLE `demo_table` RENAME COLUMN `b` TO `a`, DROP COLUMN `a`",
			},
			{
				name:   "mysql swap rename columns",
				engine: "mysql",
				sql:    "ALTER TABLE `demo_table` RENAME COLUMN `a` TO `b`, RENAME COLUMN `b` TO `a`",
			},
			{
				name:   "mysql add index before add column",
				engine: "mysql",
				sql:    "ALTER TABLE `demo_table` ADD INDEX `idx_c` (`c`), ADD COLUMN `c` int",
			},
			{
				name:   "pg add constraint before add column",
				engine: "postgresql",
				sql:    "ALTER TABLE app.orders ADD CONSTRAINT uq_c UNIQUE (c), ADD COLUMN c int",
			},
			{
				name:   "pg validate constraint before add constraint",
				engine: "postgresql",
				sql:    "ALTER TABLE app.orders VALIDATE CONSTRAINT fk_orders, ADD CONSTRAINT fk_orders FOREIGN KEY (id) REFERENCES app.incoming(id) NOT VALID",
			},
			{
				name:   "mysql earlier unmodeled clause does not mask sequential conflict",
				engine: "mysql",
				sql:    "ALTER TABLE `demo_table` DROP PRIMARY KEY, ADD UNIQUE INDEX `uk_demo` (`col_a`), DROP INDEX `uk_demo`",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, facts := analyzeValidityWithEngine(t, tc.engine, tc.sql)
				if facts.Complete || facts.Unsupported != "unsupported_sequential_alter_actions" {
					t.Fatalf("%s = %+v, want incomplete unsupported_sequential_alter_actions", tc.name, facts)
				}
			})
		}
	})

	t.Run("mysql sequential conflict still extracts later clause objects", func(t *testing.T) {
		mapper := privacy.NewRunMapper()
		res, err := testEngine(t).Analyze(
			Profile{Engine: "mysql", Mode: "mysql"},
			[]byte("ALTER TABLE `demo_table` RENAME TO `demo_v2`, RENAME TO `demo_v3`, ADD COLUMN `extra` int"),
			mapper,
		)
		if err != nil {
			t.Fatalf("Analyze: %v", err)
		}
		if res.Validity.Complete || res.Validity.Unsupported != "unsupported_sequential_alter_actions" {
			t.Fatalf("double rename + add = %+v, want incomplete unsupported_sequential_alter_actions", res.Validity)
		}
		foundV3, foundExtra := false, false
		for _, obj := range res.Objects {
			_, orig, ok := mapper.Original(obj.Token)
			if !ok {
				continue
			}
			if obj.Kind == "table" && orig == "demo_v3" {
				foundV3 = true
			}
			if obj.Kind == "column" && orig == "extra" {
				foundExtra = true
			}
		}
		if !foundV3 || !foundExtra {
			t.Fatalf("missing later-clause objects: foundV3=%v foundExtra=%v objects=%+v", foundV3, foundExtra, res.Objects)
		}
	})

	t.Run("mysql forward rename-then-add and add-column-then-index stay complete", func(t *testing.T) {
		for _, sql := range []string{
			"ALTER TABLE `demo_table` RENAME COLUMN `a` TO `b`, ADD COLUMN `a` int",
			"ALTER TABLE `demo_table` ADD COLUMN `c` int, ADD INDEX `idx_c` (`c`)",
		} {
			_, facts := analyzeValidityWithEngine(t, "mysql", sql)
			if !facts.Complete || facts.Unsupported != "" {
				t.Fatalf("%s = %+v, want complete", sql, facts)
			}
		}
	})
}

func TestValidityAlterConstraintsModelConstraintObjects(t *testing.T) {
	t.Run("add named fk constraint", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "postgresql",
			"ALTER TABLE app.orders ADD CONSTRAINT fk_orders FOREIGN KEY (id) REFERENCES app.incoming(id)")
		if !facts.Complete || facts.Unsupported != "" {
			t.Fatalf("ADD CONSTRAINT validity = %+v, want complete", facts)
		}
		var sawConstraintReq, sawRefTable, sawEffect bool
		for _, req := range facts.Requirements {
			if req.Object.Kind == ValidityObjectConstraint && req.State == ValidityRequirementAbsent {
				sawConstraintReq = true
			}
			if req.Object.Kind == ValidityObjectTable && req.State == ValidityRequirementPresent {
				sawRefTable = true
			}
		}
		for _, eff := range facts.Effects {
			if eff.Action == ValidityEffectCreate && eff.Object.Kind == ValidityObjectConstraint {
				sawEffect = true
			}
		}
		if !sawConstraintReq || !sawRefTable || !sawEffect {
			t.Fatalf("missing constraint/table reqs or effect: %+v", facts)
		}
	})
	t.Run("drop named constraint if exists", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "postgresql",
			"ALTER TABLE app.orders DROP CONSTRAINT IF EXISTS fk_orders")
		if !facts.Complete || facts.Unsupported != "" {
			t.Fatalf("DROP CONSTRAINT IF EXISTS validity = %+v, want complete", facts)
		}
		var sawConstraintReq, sawEffect bool
		for _, req := range facts.Requirements {
			if req.Object.Kind == ValidityObjectConstraint && req.State == ValidityRequirementPresent && req.Condition == ValidityConditionIfExists {
				sawConstraintReq = true
			}
		}
		for _, eff := range facts.Effects {
			if eff.Action == ValidityEffectDrop && eff.Object.Kind == ValidityObjectConstraint && eff.Condition == ValidityConditionIfExists {
				sawEffect = true
			}
		}
		if !sawConstraintReq || !sawEffect {
			t.Fatalf("missing constraint drop req or effect: %+v", facts)
		}
	})
	t.Run("drop primary key stays unmodeled syntax skip", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "mysql", "ALTER TABLE app.orders DROP PRIMARY KEY")
		if facts.Complete || facts.Unsupported != "unsupported_alter_constraint" || !facts.IsUnmodeledSyntax() {
			t.Fatalf("DROP PRIMARY KEY validity = %+v, want unmodeled syntax skip", facts)
		}
		if len(facts.Requirements) != 1 || facts.Requirements[0].Object.Kind != ValidityObjectTable {
			t.Fatalf("DROP PRIMARY KEY must retain table presence requirement: %+v", facts.Requirements)
		}
	})
}

func TestValidityIndependentMultiActionAlterChangeOptionsAndPartition(t *testing.T) {
	t.Run("independent multi-action alter", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "mysql",
			"ALTER TABLE app.orders ADD COLUMN note1 VARCHAR(32) NOT NULL, ADD COLUMN note2 VARCHAR(32) NOT NULL, COMMENT='v2'")
		if !facts.Complete || facts.Unsupported != "" || len(facts.Effects) != 2 {
			t.Fatalf("independent multi-action ALTER validity = %+v", facts)
		}
	})
	t.Run("mysql change column rename and same-name modify", func(t *testing.T) {
		_, renameFacts := analyzeValidityWithEngine(t, "mysql",
			"ALTER TABLE app.orders CHANGE COLUMN extra extra_v2 VARCHAR(64) NOT NULL")
		if !renameFacts.Complete || len(renameFacts.Effects) != 1 || renameFacts.Effects[0].Action != ValidityEffectRename {
			t.Fatalf("CHANGE COLUMN rename validity = %+v", renameFacts)
		}
		_, sameFacts := analyzeValidityWithEngine(t, "mysql",
			"ALTER TABLE app.orders CHANGE COLUMN extra extra BIGINT NOT NULL")
		if !sameFacts.Complete || len(sameFacts.Effects) != 0 || len(sameFacts.Requirements) != 2 {
			t.Fatalf("CHANGE COLUMN same-name validity = %+v", sameFacts)
		}
	})
	t.Run("alter table options keep complete", func(t *testing.T) {
		_, facts := analyzeValidityWithEngine(t, "mysql",
			"ALTER TABLE app.orders ENGINE=InnoDB, AUTO_INCREMENT=10, COMMENT='ok'")
		if !facts.Complete || facts.Unsupported != "" {
			t.Fatalf("table option ALTER validity = %+v", facts)
		}
	})
	t.Run("create table partition by keeps complete", func(t *testing.T) {
		res, facts := analyzeValidityWithEngine(t, "postgresql",
			"CREATE TABLE app.t_part (id BIGINT NOT NULL PRIMARY KEY, code VARCHAR(32) NOT NULL DEFAULT '') PARTITION BY RANGE (id)")
		if !res.MetadataContextComplete || !facts.Complete || !facts.DefinitionsComplete {
			t.Fatalf("PARTITION BY complete=%v/%v defComplete=%v res=%+v",
				res.MetadataContextComplete, facts.Complete, facts.DefinitionsComplete, facts)
		}
	})
	t.Run("pg standalone drop index carries schema token", func(t *testing.T) {
		res, facts := analyzeValidityWithEngine(t, "postgresql", "DROP INDEX app.idx_orders_status")
		if !facts.Complete || len(facts.Requirements) != 1 {
			t.Fatalf("standalone DROP INDEX validity = %+v", facts)
		}
		reqObj := facts.Requirements[0].Object
		if reqObj.Kind != ValidityObjectIndex || reqObj.SchemaToken == "" || reqObj.ParentToken != "" {
			t.Fatalf("standalone DROP INDEX req object = %+v", reqObj)
		}
		foundIdxSchema := false
		for _, obj := range res.Objects {
			if obj.Kind == "index" && obj.SchemaToken != "" {
				foundIdxSchema = true
			}
		}
		if !foundIdxSchema {
			t.Fatalf("standalone DROP INDEX objects = %+v, want index with SchemaToken", res.Objects)
		}
	})
}

func TestValidityEngineSpecificConditionalDDL(t *testing.T) {
	tests := []struct {
		name       string
		engine     string
		sql        string
		complete   bool
		condition  ValidityCondition
		wantReason string
	}{
		{
			name:       "mysql add column conditional",
			engine:     "mysql",
			sql:        "ALTER TABLE app.orders ADD COLUMN IF NOT EXISTS quantity int",
			wantReason: "engine_unsupported_conditional_ddl",
		},
		{
			name:       "mysql drop column conditional",
			engine:     "mysql",
			sql:        "ALTER TABLE app.orders DROP COLUMN IF EXISTS quantity",
			wantReason: "engine_unsupported_conditional_ddl",
		},
		{
			name:       "mysql create index conditional",
			engine:     "mysql",
			sql:        "CREATE INDEX IF NOT EXISTS idx_quantity ON app.orders (quantity)",
			wantReason: "engine_unsupported_conditional_ddl",
		},
		{
			name:       "mysql drop index conditional",
			engine:     "mysql",
			sql:        "DROP INDEX IF EXISTS idx_quantity ON app.orders",
			wantReason: "engine_unsupported_conditional_ddl",
		},
		{
			name:      "mysql drop table conditional",
			engine:    "mysql",
			sql:       "DROP TABLE IF EXISTS app.orders",
			complete:  true,
			condition: ValidityConditionIfExists,
		},
		{
			name:      "postgres add column conditional",
			engine:    "postgresql",
			sql:       "ALTER TABLE app.orders ADD COLUMN IF NOT EXISTS quantity int",
			complete:  true,
			condition: ValidityConditionIfNotExists,
		},
		{
			name:      "postgres drop column conditional",
			engine:    "postgresql",
			sql:       "ALTER TABLE app.orders DROP COLUMN IF EXISTS quantity",
			complete:  true,
			condition: ValidityConditionIfExists,
		},
		{
			name:      "postgres create index conditional",
			engine:    "postgresql",
			sql:       "CREATE INDEX IF NOT EXISTS idx_quantity ON app.orders (quantity)",
			complete:  true,
			condition: ValidityConditionIfNotExists,
		},
		{
			name:      "postgres drop index conditional",
			engine:    "postgresql",
			sql:       "DROP INDEX IF EXISTS idx_quantity",
			complete:  true,
			condition: ValidityConditionIfExists,
		},
		{
			name:      "postgres drop table conditional",
			engine:    "postgresql",
			sql:       "DROP TABLE IF EXISTS app.orders",
			complete:  true,
			condition: ValidityConditionIfExists,
		},
		{
			name:       "vendor version undetermined",
			engine:     "tidb",
			sql:        "ALTER TABLE app.orders ADD COLUMN IF NOT EXISTS quantity int",
			wantReason: "engine_unsupported_conditional_ddl",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, facts := analyzeValidityWithEngine(t, tt.engine, tt.sql)
			if facts.Complete != tt.complete {
				t.Fatalf("validity = %+v, complete want %v", facts, tt.complete)
			}
			if !tt.complete {
				if facts.Unsupported != tt.wantReason {
					t.Fatalf("unsupported reason = %q, want %q", facts.Unsupported, tt.wantReason)
				}
				return
			}
			found := false
			for _, requirement := range facts.Requirements {
				if requirement.Condition == tt.condition {
					found = true
				}
			}
			if !found {
				t.Fatalf("conditional requirement %q missing: %+v", tt.condition, facts.Requirements)
			}
		})
	}
}

func TestValidityRenameUsesPairedEffects(t *testing.T) {
	tests := []struct {
		name   string
		engine string
		sql    string
		kind   ValidityObjectKind
	}{
		{
			name:   "table",
			engine: "postgresql",
			sql:    "ALTER TABLE app.orders RENAME TO archived_orders",
			kind:   ValidityObjectTable,
		},
		{
			name:   "column",
			engine: "postgresql",
			sql:    "ALTER TABLE app.orders RENAME COLUMN old_name TO new_name",
			kind:   ValidityObjectColumn,
		},
		{
			name:   "index",
			engine: "postgresql",
			sql:    "ALTER INDEX app.old_idx RENAME TO new_idx",
			kind:   ValidityObjectIndex,
		},
		{
			name:   "mysql_table",
			engine: "mysql",
			sql:    "ALTER TABLE app.orders RENAME TO app.archived_orders",
			kind:   ValidityObjectTable,
		},
		{
			name:   "mysql_index",
			engine: "mysql",
			sql:    "ALTER TABLE app.orders RENAME INDEX old_idx TO new_idx",
			kind:   ValidityObjectIndex,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, facts := analyzeValidityWithEngine(t, tt.engine, tt.sql)
			if !facts.Complete {
				t.Fatalf("rename validity must be complete: %+v", facts)
			}
			var rename *ValidityEffect
			for i := range facts.Effects {
				if facts.Effects[i].Action == ValidityEffectRename {
					rename = &facts.Effects[i]
					break
				}
			}
			if rename == nil || rename.Replacement == nil {
				t.Fatalf("missing paired rename effect: %+v", facts.Effects)
			}
			if rename.Object.Kind != tt.kind || rename.Replacement.Kind != tt.kind {
				t.Fatalf("rename kinds = %q/%q, want %q", rename.Object.Kind, rename.Replacement.Kind, tt.kind)
			}
			if rename.Object.Token == rename.Replacement.Token {
				t.Fatalf("rename old/new tokens must differ: %+v", rename)
			}
			if !hasRequirement(facts, rename.Object, ValidityRequirementPresent) ||
				!hasRequirement(facts, *rename.Replacement, ValidityRequirementAbsent) {
				t.Fatalf("rename prerequisites missing: %+v", facts.Requirements)
			}
		})
	}
}

func TestValidityCTEIsNotAPhysicalTableRequirement(t *testing.T) {
	res, facts := analyzeValidity(t, "WITH recent AS (SELECT id FROM app.orders) SELECT id FROM recent")
	if !facts.Complete {
		t.Fatalf("CTE validity must be complete: %+v", facts)
	}
	var physicalOrders ObjectReference
	for _, object := range res.Objects {
		if object.Kind == "table" && object.Relation != RelationDefine {
			physicalOrders = object
			break
		}
	}
	if physicalOrders.Token == "" {
		t.Fatalf("physical table missing from object graph: %+v", res.Objects)
	}
	if !hasRequirement(facts, validityObject(physicalOrders), ValidityRequirementPresent) {
		t.Fatalf("physical CTE input missing requirement: %+v", facts.Requirements)
	}
	for _, requirement := range facts.Requirements {
		if requirement.Object.Kind == ValidityObjectTable && requirement.Object.Token == "cte_1" {
			t.Fatalf("CTE leaked into physical requirements: %+v", facts.Requirements)
		}
	}
}

func TestValidityUnsupportedSyntaxIsExplicitlyIncomplete(t *testing.T) {
	tests := []string{
		"EXPLAIN ANALYZE DELETE FROM app.orders",
		"GRANT SELECT ON app.orders TO app_reader",
	}
	for _, sql := range tests {
		t.Run(sql, func(t *testing.T) {
			res := analyzeObjects(t, sql, privacy.NewRunMapper())
			if res.Validity.Complete {
				t.Fatalf("unsupported/incomplete syntax must not claim complete validity: %+v", res.Validity)
			}
			if res.Validity.Unsupported == "" {
				t.Fatalf("incomplete validity must carry a controlled reason: %+v", res.Validity)
			}
		})
	}
}

func TestValidityBareViewStaysIncompleteAsUnsupportedView(t *testing.T) {
	facts := extractValidityFromParser(t, "CREATE VIEW app.v AS SELECT id FROM app.orders")
	if facts.Complete || facts.Unsupported != "unsupported_view" {
		t.Fatalf("view validity = %+v, want unsupported_view", facts)
	}
}

func TestValidityFactsContainOnlyAnonymousIdentifiers(t *testing.T) {
	_, facts := analyzeValidity(t, "DROP TABLE private_schema.private_orders")
	raw, err := json.Marshal(facts)
	if err != nil {
		t.Fatalf("marshal validity facts: %v", err)
	}
	for _, secret := range []string{"private_schema", "private_orders"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("validity facts leak %q: %s", secret, raw)
		}
	}
}

func TestValidityForeignKeyReferencesBindParentToReferencedTable(t *testing.T) {
	mapper := privacy.NewRunMapper()
	sql := "CREATE TABLE order_detail_archive (uid VARCHAR(64), acct_id INT, PRIMARY KEY (uid), FOREIGN KEY (acct_id) REFERENCES accounts(id))"
	res := analyzeObjects(t, sql, mapper)
	accountsTok, err := mapper.Token(privacy.KindTable, "accounts")
	if err != nil {
		t.Fatalf("mapper token accounts: %v", err)
	}
	idTok, err := mapper.Token(privacy.KindColumn, "id")
	if err != nil {
		t.Fatalf("mapper token id: %v", err)
	}
	found := false
	for _, req := range res.Validity.Requirements {
		if req.Object.Kind == ValidityObjectColumn && req.Object.Token == idTok {
			if req.Object.ParentToken != accountsTok {
				t.Fatalf("referenced column id ParentToken = %q, want %q (accounts)", req.Object.ParentToken, accountsTok)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("expected ValidityRequirement for referenced column id (%s), got %+v", idTok, res.Validity.Requirements)
	}
}

func TestCommentOnParsingAndValidity(t *testing.T) {
	e := testEngine(t)
	pgProfile := Profile{Engine: "postgresql", Mode: "postgresql"}

	t.Run("table_and_column_comments_complete", func(t *testing.T) {
		mapper := privacy.NewRunMapper()
		sqls := []struct {
			sql      string
			wantCols int
		}{
			{"COMMENT ON TABLE demo.t_pg IS 'orders table'", 0},
			{"COMMENT ON TABLE t_pg IS NULL", 0},
			{"COMMENT ON COLUMN t_pg.id IS 'primary key'", 1},
			{"COMMENT ON COLUMN demo.t_pg.name IS 'display name'", 1},
		}
		for _, tc := range sqls {
			res, err := e.Analyze(pgProfile, []byte(tc.sql), mapper)
			if err != nil {
				t.Fatalf("Analyze(%q): %v", tc.sql, err)
			}
			if res.Quality != QualityExact {
				t.Fatalf("Analyze(%q) quality = %q, want %q", tc.sql, res.Quality, QualityExact)
			}
			if res.StatementKind != "comment" {
				t.Fatalf("Analyze(%q) kind = %q, want comment", tc.sql, res.StatementKind)
			}
			if !res.MetadataContextComplete {
				t.Fatalf("Analyze(%q) MetadataContextComplete = false, want true", tc.sql)
			}
			if !res.Validity.Complete || res.Validity.Operation != ValidityOperationComment {
				t.Fatalf("Analyze(%q) validity = %+v", tc.sql, res.Validity)
			}
			if len(res.Validity.Effects) != 0 {
				t.Fatalf("Analyze(%q) expected zero effects, got %+v", tc.sql, res.Validity.Effects)
			}
			tableReqs, colReqs := 0, 0
			for _, req := range res.Validity.Requirements {
				if req.State != ValidityRequirementPresent {
					t.Fatalf("Analyze(%q) unexpected requirement state %+v", tc.sql, req)
				}
				switch req.Object.Kind {
				case ValidityObjectTable:
					tableReqs++
				case ValidityObjectColumn:
					colReqs++
					if req.Object.ParentToken == "" {
						t.Fatalf("Analyze(%q) column requirement missing ParentToken: %+v", tc.sql, req)
					}
				}
			}
			if tableReqs != 1 || colReqs != tc.wantCols {
				t.Fatalf("Analyze(%q) reqs table=%d col=%d, want 1/%d", tc.sql, tableReqs, colReqs, tc.wantCols)
			}
		}
	})

	t.Run("unsupported_comment_on_fails_closed", func(t *testing.T) {
		res, err := e.Analyze(pgProfile, []byte("COMMENT ON FUNCTION demo.fn() IS 'nope'"), privacy.NewRunMapper())
		if err != nil {
			t.Fatalf("Analyze unexpected err: %v", err)
		}
		if res.Quality == QualityExact || res.Validity.Complete {
			t.Fatalf("unsupported COMMENT ON FUNCTION must fail closed, got quality=%q validity=%+v", res.Quality, res.Validity)
		}
	})
}

func TestValidityPostgresOnConflictExcludedPseudoTable(t *testing.T) {
	e := testEngine(t)
	pgProfile := Profile{Engine: "postgresql", Mode: "postgresql"}
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{
			name: "uppercase_EXCLUDED",
			sql:  "INSERT INTO demo.items (id, label) VALUES (105, 'upsert_ok') ON CONFLICT (id) DO UPDATE SET label = EXCLUDED.label;",
		},
		{
			name: "lowercase_excluded",
			sql:  "INSERT INTO demo.items (id, label) VALUES (105, 'upsert_ok') ON CONFLICT (id) DO UPDATE SET label = excluded.label;",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mapper := privacy.NewRunMapper()
			res, err := e.Analyze(pgProfile, []byte(tc.sql), mapper)
			if err != nil {
				t.Fatalf("Analyze(%q): %v", tc.sql, err)
			}
			if res.Quality != QualityExact || !res.Validity.Complete {
				t.Fatalf("unexpected quality/validity: quality=%q validity=%+v", res.Quality, res.Validity)
			}
			for _, obj := range res.Objects {
				_, orig, _ := mapper.Original(obj.Token)
				if strings.EqualFold(orig, "excluded") && obj.Kind != string(privacy.KindAlias) {
					t.Fatalf("EXCLUDED pseudo-table must resolve as alias, got obj=%+v orig=%q", obj, orig)
				}
			}
			for _, req := range res.Validity.Requirements {
				_, orig, _ := mapper.Original(req.Object.Token)
				if req.Object.Kind == ValidityObjectTable && strings.EqualFold(orig, "excluded") {
					t.Fatalf("EXCLUDED pseudo-table leaked into table requirement: req=%+v", req)
				}
				if req.Object.Kind == ValidityObjectColumn {
					_, parentOrig, _ := mapper.Original(req.Object.ParentToken)
					if parentOrig != "items" {
						t.Fatalf("column %q parent = %q, want items", orig, parentOrig)
					}
				}
			}
		})
	}
}
