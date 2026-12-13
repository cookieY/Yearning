package application

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func policyCatalogTestCatalog(t *testing.T, identifiers ...database.PolicyCatalogIdentifier) database.PolicyCatalog {
	t.Helper()
	schemas := map[string]bool{}
	for _, identifier := range identifiers {
		schemas[identifier.Schema] = true
	}
	for schema := range schemas {
		identifiers = append(identifiers, database.PolicyCatalogIdentifier{
			Kind: database.PolicyCatalogSchema, Schema: schema, Name: schema,
		})
	}
	return database.PolicyCatalog{Identifiers: identifiers, SchemaCount: len(schemas)}
}

func policyCompilerFixture(t *testing.T) (database.PolicyCatalog, *stageSchemaBinding) {
	return policyCatalogTestCatalog(t,
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "app", Name: "audit_table"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "app", Name: "unused_table"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "archive", Name: "audit_table"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "app", Name: "customers"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogView, Schema: "app", Name: "audit_view"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "app", Relation: "audit_table", Name: "actor"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "app", Relation: "customers", Name: "actor"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogIndex, Schema: "app", Relation: "audit_table", Name: "audit_actor_idx"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogConstraint, Schema: "app", Relation: "audit_table", Name: "audit_actor_fk"},
	), bindingOf("app", "archive")
}
func TestPolicyCompilerRejectsRawCatalogAndTargetDatabaseNamesInEveryHumanChannel(t *testing.T) {
	catalog, binding := policyCompilerFixture(t)
	for _, name := range []string{"private_prod", "PRIVATE_PROD", "private&#95;prod", "private&amp;#95;prod", "audit_table", "UNUSED_TABLE", "actor", "audit_actor_idx", "audit_actor_fk", "audit_view", "audit&#95;table", "audit&amp;#95;table"} {
		for _, channel := range []string{"skill_name", "skill_text", "parameter", "knowledge_name", "purpose", "knowledge_text"} {
			t.Run(name+"/"+channel, func(t *testing.T) {
				sk := agent.SkillInjection{ToolID: "trusted", Name: "bounded policy", KnowledgeText: "Require bounded queries.", FindingKey: "skill.trusted"}
				entry := &knowledge.Entry{ID: "trusted", Name: "bounded policy", Purpose: "bounded query", Definition: knowledge.Definition{KnowledgeText: "Require bounded queries."}}
				switch channel {
				case "skill_name":
					sk.Name = name
				case "skill_text":
					sk.KnowledgeText = name
				case "parameter":
					sk.KnowledgeText = "Inspect {{target}}"
					sk.Parameters = map[string]any{"target": name}
				case "knowledge_name":
					entry.Name = name
				case "purpose":
					entry.Purpose = name
				case "knowledge_text":
					entry.Definition.KnowledgeText = name
				}
				_, err := compilePolicy([]agent.SkillInjection{sk}, []*knowledge.Entry{entry}, privacy.NewRunMapper(), binding, catalog, "private_prod", newMetadataScope())
				if !errors.Is(err, ErrPolicyPrivacy) {
					t.Fatalf("raw name allowed: %v", err)
				}
				if strings.Contains(err.Error(), name) {
					t.Fatal("error leaked raw name")
				}
			})
		}
	}
}
func TestPolicyCompilerGraphIdentityReplayAndChannels(t *testing.T) {
	catalog, binding := policyCompilerFixture(t)
	sk := agent.SkillInjection{ToolID: "audit_table", FindingKey: "skill.audit_table", Name: `policy {{ref:table:["app","audit_table"]}}`, KnowledgeText: `Inspect {{ref:column:["app","audit_table","actor"]}} and {{ref:column:["app","customers","actor"]}}; compare {{ref:table:["archive","audit_table"]}} and {{ref:index:["app","audit_table","audit_actor_idx"]}}; repeat {{ref:table:["app","audit_table"]}}; {{limit}}.`, Parameters: map[string]any{"limit": float64(10)}, MaxSeverity: "critical"}
	entry := &knowledge.Entry{ID: "audit_table", FindingKey: "exp.audit_table", Name: `review {{ref:table:["app","audit_table"]}}`, Purpose: `protect {{ref:column:["app","audit_table","actor"]}}`, Definition: knowledge.Definition{KnowledgeText: "Require bounded queries.", MaxSeverity: "low"}}
	m := privacy.NewRunMapper()
	prior := newMetadataScope()
	got, err := compilePolicy([]agent.SkillInjection{sk}, []*knowledge.Entry{entry}, m, binding, catalog, "private_prod", prior)
	if err != nil {
		t.Fatal(err)
	}
	if len(prior.objects) != 0 || sk.Parameters == nil || entry.Name == got.knowledge[0].Name {
		t.Fatal("frozen source mutated")
	}
	var tables, columns []provider.AnonymizedObjectReference
	for _, o := range got.objects {
		if o.Kind == "table" {
			tables = append(tables, o)
		}
		if o.Kind == "column" {
			columns = append(columns, o)
		}
	}
	if len(tables) != 3 || len(columns) != 2 {
		t.Fatalf("graph counts %d/%d", len(tables), len(columns))
	}
	if columns[0].Token != columns[1].Token || columns[0].ParentToken == columns[1].ParentToken {
		t.Fatal("child identity lost its parent edge")
	}
	if tables[0].Token != tables[2].Token || tables[0].SchemaToken == tables[2].SchemaToken {
		t.Fatal("same basename lost schema edge")
	}
	req := agent.BuildRequest("run", agent.ContextInput{Skills: got.skills, Knowledge: got.knowledge, ObjectReferences: got.objects}, nil)
	if !strings.Contains(req.SystemPrompt, `id="audit_table"`) || !strings.Contains(req.SystemPrompt, "finding_key: skill.audit_table") || !strings.Contains(req.SystemPrompt, "finding_key: exp.audit_table") {
		t.Fatal("trusted metadata changed")
	}
	if strings.Contains(req.SystemPrompt, "unused_table") || strings.Contains(req.SystemPrompt, "{{") || strings.Contains(req.SystemPrompt, "policy_object_references") {
		t.Fatal("uncompiled values entered prompt")
	}
	if !strings.Contains(req.SystemPrompt, `name="review schema_1.table_1"`) {
		t.Fatal("knowledge names not compiled before rendering")
	}
	if len(m.Snapshot()) != 6 {
		t.Fatalf("undeclared object mapped: %d", len(m.Snapshot()))
	}
	restored := privacy.NewRunMapper()
	pairs, err := privacy.UnmarshalMapping(privacy.MarshalMapping(m.Snapshot()))
	if err != nil {
		t.Fatal(err)
	}
	if err = restored.Restore(pairs); err != nil {
		t.Fatal(err)
	}
	replay, err := compilePolicy([]agent.SkillInjection{sk}, []*knowledge.Entry{entry}, restored, binding, catalog, "private_prod", prior)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(got.objects)
	b, _ := json.Marshal(replay.objects)
	if string(a) != string(b) {
		t.Fatal("replay graph drift")
	}
	for _, p := range restored.Snapshot() {
		if !isPhysicalSQLScope(p.Scope) {
			t.Fatal("second identity namespace allocated")
		}
	}
}
func TestPolicyCompilerFailsClosed(t *testing.T) {
	catalog, binding := policyCompilerFixture(t)
	for _, text := range []string{`{{ref:schema:["app"]}}`, `{{ref:table:["app","missing"]}}`, `{{ref:table:["app"]}}`, `{{ref:view:["app","audit_view"]}}`, `{{ref:constraint:["app","audit_table","audit_actor_fk"]}}`, `{{ref:column:["app","audit_view","actor"]}}`, `{{missing}}`, `{{ref:function:["app","danger"]}}`, `{{ref:table:["app","audit_table"]}`, `{{ref:table:["app",7]}}`, `{{ref:table:["app","Audit_Table"]}}`} {
		_, err := compilePolicy([]agent.SkillInjection{{KnowledgeText: text}}, nil, privacy.NewRunMapper(), binding, catalog, "", newMetadataScope())
		if !errors.Is(err, ErrPolicyPrivacy) {
			t.Fatalf("unproven reference allowed: %s", text)
		}
	}
	for _, tc := range []struct {
		name string
		c    database.PolicyCatalog
		b    *stageSchemaBinding
		m    *privacy.RunMapper
	}{
		{"no mapper", catalog, binding, nil}, {"no binding", catalog, nil, privacy.NewRunMapper()},
		{"empty catalog", database.PolicyCatalog{}, binding, privacy.NewRunMapper()},
		{"count mismatch", database.PolicyCatalog{Identifiers: catalog.Identifiers, SchemaCount: 1}, binding, privacy.NewRunMapper()},
		{"duplicate", database.PolicyCatalog{Identifiers: append(append([]database.PolicyCatalogIdentifier{}, catalog.Identifiers...), catalog.Identifiers[0]), SchemaCount: 2}, binding, privacy.NewRunMapper()},
		{"unauthorized", catalog, bindingOf("private"), privacy.NewRunMapper()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compilePolicy([]agent.SkillInjection{{KnowledgeText: "bounded query"}}, nil, tc.m, tc.b, tc.c, "", newMetadataScope())
			if !errors.Is(err, ErrPolicyPrivacy) {
				t.Fatalf("invalid catalog accepted: %v", err)
			}
		})
	}
}
func TestPolicyCompilerCollisionAndAbsentSQLName(t *testing.T) {
	catalog, binding := policyCompilerFixture(t)
	catalog.Identifiers = append(catalog.Identifiers, database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "app", Name: "TABLE_1"})
	m := privacy.NewRunMapper()
	m.Token(privacy.KindTable, "absent_sql_table")
	for _, text := range []string{"bounded query", "absent_sql_table"} {
		_, err := compilePolicy([]agent.SkillInjection{{KnowledgeText: text}}, nil, m, binding, catalog, "", newMetadataScope())
		if !errors.Is(err, ErrPolicyPrivacy) {
			t.Fatal("collision/absent SQL name passed")
		}
	}

	databaseMapper := privacy.NewRunMapper()
	databaseToken, tokenErr := databaseMapper.Token(privacy.KindTable, "target_database")
	if tokenErr != nil {
		t.Fatal(tokenErr)
	}
	_, err := compilePolicy([]agent.SkillInjection{{KnowledgeText: "bounded query"}}, nil,
		databaseMapper, binding, catalog, databaseToken, newMetadataScope())
	if !errors.Is(err, ErrPolicyPrivacy) {
		t.Fatal("target database name collided with mapper token")
	}
}

func TestPolicyCompilerRejectsInvalidTargetDatabaseName(t *testing.T) {
	catalog, binding := policyCompilerFixture(t)
	for _, databaseName := range []string{"private\x00prod", "private\nprod"} {
		_, err := compilePolicy([]agent.SkillInjection{{KnowledgeText: "bounded query"}}, nil,
			privacy.NewRunMapper(), binding, catalog, databaseName, newMetadataScope())
		if !errors.Is(err, ErrPolicyPrivacy) {
			t.Fatalf("invalid target database name accepted: %q", databaseName)
		}
	}
}

func TestPolicyCompilerGenericColumnAllowlistExemptsTextCollisionOnly(t *testing.T) {
	// RCP-20261031-POLICY-TEXT-GENERIC-COLUMN-ALLOWLIST: zero-specificity generic column names are
	// exempted from catalog-word collision checks on skill/knowledge text; all other fence surfaces
	// (table names / schema names / database names / statement identifiers / token collisions) are never exempted.
	catalog := policyCatalogTestCatalog(t,
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "app", Name: "customers"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "app", Relation: "customers", Name: "id"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "app", Relation: "customers", Name: "NAME"},
	)
	binding := bindingOf("app")

	// Skill text containing allowlisted words (mixed case) -> passes: matches the real shape of built-in skill ddl-pk-named-id.
	pkSkill := agent.SkillInjection{ToolID: "builtin.ddl-pk-named-id", Name: "bounded policy",
		KnowledgeText: "Rule: primary key column must be named id (legacy DDLPrimaryKeyMust). Criterion: emit this finding when ddl_pk_named_id=false; do not emit when primary key column name cannot be resolved.",
		FindingKey:    "builtin.ddl-pk-named-id"}
	if _, err := compilePolicy([]agent.SkillInjection{pkSkill}, nil, privacy.NewRunMapper(), binding, catalog, "prod_target", newMetadataScope()); err != nil {
		t.Fatalf("generic column name rejected: %v", err)
	}
	// Knowledge entry text is likewise exempted.
	entry := &knowledge.Entry{ID: "trusted", Name: "bounded policy", Purpose: "bounded query",
		Definition: knowledge.Definition{KnowledgeText: "Tables must include created_at and updated_at columns."}}
	if _, err := compilePolicy(nil, []*knowledge.Entry{entry}, privacy.NewRunMapper(), binding, catalog, "prod_target", newMetadataScope()); err != nil {
		t.Fatalf("generic column name rejected in knowledge text: %v", err)
	}

	// Table names are not exempted: customers is still blocked.
	for _, name := range []string{"customers", "CUSTOMERS"} {
		sk := pkSkill
		sk.KnowledgeText = "Inspect " + name + " columns."
		if _, err := compilePolicy([]agent.SkillInjection{sk}, nil, privacy.NewRunMapper(), binding, catalog, "prod_target", newMetadataScope()); !errors.Is(err, ErrPolicyPrivacy) {
			t.Fatalf("table name exempted: %s", name)
		}
	}
	// Not exempted when the word form is occupied by a non-column identifier: a table named "name" exists -> "name" in text is still blocked.
	clashCatalog := policyCatalogTestCatalog(t,
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "app", Name: "customers"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "app", Name: "name"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "app", Relation: "customers", Name: "name"},
	)
	clashSkill := agent.SkillInjection{ToolID: "trusted", Name: "bounded policy",
		KnowledgeText: "Require bounded name queries.", FindingKey: "skill.trusted"}
	if _, err := compilePolicy([]agent.SkillInjection{clashSkill}, nil, privacy.NewRunMapper(), binding, clashCatalog, "prod_target", newMetadataScope()); !errors.Is(err, ErrPolicyPrivacy) {
		t.Fatal("word occupied by non-column identifier exempted")
	}
	// Database names are not exempted: database name hits an allowlist word -> that word in text is still blocked.
	dbNameCatalog := policyCatalogTestCatalog(t,
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "app", Name: "customers"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "app", Relation: "customers", Name: "id"},
	)
	if _, err := compilePolicy([]agent.SkillInjection{clashSkill}, nil, privacy.NewRunMapper(), binding, dbNameCatalog, "status", newMetadataScope()); err != nil {
		t.Fatalf("database name must not create exemption side effects: %v", err)
	}
	dbNameSkill := clashSkill
	dbNameSkill.KnowledgeText = "Check status flags."
	if _, err := compilePolicy([]agent.SkillInjection{dbNameSkill}, nil, privacy.NewRunMapper(), binding, dbNameCatalog, "status", newMetadataScope()); !errors.Is(err, ErrPolicyPrivacy) {
		t.Fatal("database name exempted via allowlist word")
	}
	// Statement identifiers are exempted under the frozen allowlist (owner ruling 2026-11-01 extension:
	// id/name columns in submitted SQL have the same zero specificity as same-named catalog columns —
	// otherwise create table t (id ...) would inevitably collide with ddl-pk-named-id skill text; stable
	// skill names like builtin.ddl-index-name-prefix also contain generic words). Statement identifiers
	// outside the allowlist remain inside the text fence.
	stmtMapper := privacy.NewRunMapper()
	stmtMapper.Token(privacy.KindTable, "label")
	stmtMapper.Token(privacy.KindTable, "accounts")
	labelSkill := clashSkill
	labelSkill.KnowledgeText = "Check label flags."
	if _, err := compilePolicy([]agent.SkillInjection{labelSkill}, nil, stmtMapper, binding, dbNameCatalog, "prod_target", newMetadataScope()); err != nil {
		t.Fatalf("generic statement identifier must stay exempt: %v", err)
	}
	specificSkill := clashSkill
	specificSkill.KnowledgeText = "Check accounts flags."
	if _, err := compilePolicy([]agent.SkillInjection{specificSkill}, nil, stmtMapper, binding, dbNameCatalog, "prod_target", newMetadataScope()); !errors.Is(err, ErrPolicyPrivacy) {
		t.Fatal("non-generic statement identifier exempted")
	}
}

func TestCanonicalBuiltinSkillsCompileWithMySQLPrimaryAndSQLKeywordCatalog(t *testing.T) {
	migrationPath := filepath.Join("..", "..", "..", "..", "db", "migrations", "000009_builtin_skill_package.up.sql")
	rawSQL, err := os.ReadFile(migrationPath)
	if err != nil {
		t.Fatalf("read 000009 migration: %v", err)
	}
	re := regexp.MustCompile(`values\s*\(\s*gen_random_uuid\(\),\s*'(builtin\.[a-z0-9-]+)',\s*'[a-z]+',\s*'([a-z]+)',\s*'(\{.*?\})'::jsonb,\s*'(\{.*?\})'::jsonb`)
	matches := re.FindAllStringSubmatch(string(rawSQL), -1)
	if len(matches) != 48 {
		t.Fatalf("expected 48 built-in skills in 000009 migration, got %d", len(matches))
	}

	type parsedSkillRow struct {
		name       string
		engine     string
		params     map[string]any
		def        PromptToolDefinition
		configHash string
	}
	rowsByName := make(map[string]parsedSkillRow, len(matches))
	orderedNames := make([]string, 0, len(matches))
	for _, m := range matches {
		name := m[1]
		engine := m[2]
		paramsRaw := strings.ReplaceAll(m[3], "''", "'")
		defRaw := strings.ReplaceAll(m[4], "''", "'")
		var params map[string]any
		if err := json.Unmarshal([]byte(paramsRaw), &params); err != nil {
			t.Fatalf("unmarshal parameters for %s: %v", name, err)
		}
		var def PromptToolDefinition
		if err := json.Unmarshal([]byte(defRaw), &def); err != nil {
			t.Fatalf("unmarshal definition for %s: %v", name, err)
		}
		rowsByName[name] = parsedSkillRow{name: name, engine: engine, params: params, def: def}
		orderedNames = append(orderedNames, name)
	}

	refPath := filepath.Join("..", "..", "..", "..", "db", "migrations", "000033_builtin_rules_dialect_refinement.up.sql")
	refSQL, err := os.ReadFile(refPath)
	if err != nil {
		t.Fatalf("read 000033 migration: %v", err)
	}
	reUpd := regexp.MustCompile(`update prompt_tools set engine='([^']+)',\s*parameters='(\{.*?\})'::jsonb,\s*definition='(\{.*?\})'::jsonb,\s*config_hash='([0-9a-f]{64})',\s*version=version\+1,\s*updated_at=now\(\)\s*where name='(builtin\.[a-z0-9-]+)' and is_builtin;`)
	updMatches := reUpd.FindAllStringSubmatch(string(refSQL), -1)
	if len(updMatches) != 48 {
		t.Fatalf("expected 48 built-in updates in 000033 migration, got %d", len(updMatches))
	}
	for _, m := range updMatches {
		engine := m[1]
		paramsRaw := strings.ReplaceAll(m[2], "''", "'")
		defRaw := strings.ReplaceAll(m[3], "''", "'")
		cfgHash := m[4]
		name := m[5]
		var params map[string]any
		if err := json.Unmarshal([]byte(paramsRaw), &params); err != nil {
			t.Fatalf("000033 unmarshal parameters for %s: %v", name, err)
		}
		var def PromptToolDefinition
		if err := json.Unmarshal([]byte(defRaw), &def); err != nil {
			t.Fatalf("000033 unmarshal definition for %s: %v", name, err)
		}
		if def.MaxSeverity != "critical" {
			t.Fatalf("000033 %s max_severity = %q, want critical", name, def.MaxSeverity)
		}
		gotHash, err := promptToolConfigHash(name, engine, params, def)
		if err != nil {
			t.Fatalf("promptToolConfigHash(%s): %v", name, err)
		}
		if gotHash != cfgHash {
			t.Fatalf("000033 %s config_hash = %s, want %s", name, cfgHash, gotHash)
		}
		if err := RunPromptToolEval(name, params, def); err != nil {
			t.Fatalf("RunPromptToolEval(%s): %v", name, err)
		}
		rowsByName[name] = parsedSkillRow{
			name: name, engine: engine, params: params, def: def, configHash: cfgHash,
		}
	}

	// Parse 000035 index-metadata built-in rules (2 new rules -> 50 total).
	mig35Path := filepath.Join("..", "..", "..", "..", "db", "migrations", "000035_builtin_index_rules.up.sql")
	mig35SQL, err := os.ReadFile(mig35Path)
	if err != nil {
		t.Fatalf("read 000035 migration: %v", err)
	}
	reIns35 := regexp.MustCompile(`values\s*\(\s*gen_random_uuid\(\),\s*'(builtin\.[a-z0-9-]+)',\s*'([^']+)',\s*'[a-z]+',\s*'([a-z]+)',\s*'(\{.*?\})'::jsonb,\s*'builtin\.[a-z0-9-]+',\s*'(\{.*?\})'::jsonb,\s*'([0-9a-f]{64})',\s*1,\s*true,\s*'(\{.*?\})'::jsonb`)
	ins35Matches := reIns35.FindAllStringSubmatch(string(mig35SQL), -1)
	if len(ins35Matches) != 2 {
		t.Fatalf("expected 2 built-in inserts in 000035 migration, got %d", len(ins35Matches))
	}
	mig35I18n := make(map[string]map[string]PromptToolLocaleCopy, 2)
	for _, m := range ins35Matches {
		name := m[1]
		desc := strings.ReplaceAll(m[2], "''", "'")
		engine := m[3]
		paramsRaw := strings.ReplaceAll(m[4], "''", "'")
		defRaw := strings.ReplaceAll(m[5], "''", "'")
		cfgHash := m[6]
		i18nRaw := strings.ReplaceAll(m[7], "''", "'")
		if desc == "" || utf8.RuneCountInString(desc) > MaxPromptToolDescriptionRunes {
			t.Fatalf("000035 invalid description for %s: %q", name, desc)
		}
		var params map[string]any
		if err := json.Unmarshal([]byte(paramsRaw), &params); err != nil {
			t.Fatalf("000035 unmarshal parameters for %s: %v", name, err)
		}
		var def PromptToolDefinition
		if err := json.Unmarshal([]byte(defRaw), &def); err != nil {
			t.Fatalf("000035 unmarshal definition for %s: %v", name, err)
		}
		if def.MaxSeverity != "critical" {
			t.Fatalf("000035 %s max_severity = %q, want critical", name, def.MaxSeverity)
		}
		gotHash, err := promptToolConfigHash(name, engine, params, def)
		if err != nil {
			t.Fatalf("promptToolConfigHash(%s): %v", name, err)
		}
		if gotHash != cfgHash {
			t.Fatalf("000035 %s config_hash = %s, want %s", name, cfgHash, gotHash)
		}
		if err := RunPromptToolEval(name, params, def); err != nil {
			t.Fatalf("000035 RunPromptToolEval(%s): %v", name, err)
		}
		var locMap map[string]PromptToolLocaleCopy
		if err := json.Unmarshal([]byte(i18nRaw), &locMap); err != nil {
			t.Fatalf("000035 unmarshal i18n for %s: %v", name, err)
		}
		mig35I18n[name] = locMap
		rowsByName[name] = parsedSkillRow{
			name: name, engine: engine, params: params, def: def, configHash: cfgHash,
		}
		orderedNames = append(orderedNames, name)
	}

	skills := make([]agent.SkillInjection, 0, len(orderedNames))
	for _, name := range orderedNames {
		row := rowsByName[name]
		if !isCanonicalBuiltinSkill(row.name, row.def.KnowledgeText) {
			t.Fatalf("canonical built-in skill hash mismatch for %s", row.name)
		}
		skills = append(skills, agent.SkillInjection{
			ToolID:        row.name,
			Name:          row.name,
			Engine:        row.engine,
			KnowledgeText: row.def.KnowledgeText,
			Parameters:    row.params,
			FindingKey:    row.name,
		})
	}

	catalog := policyCatalogTestCatalog(t,
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "devops", Name: "ignoresql"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "devops", Relation: "ignoresql", Name: "id"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "devops", Relation: "ignoresql", Name: "md5"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "devops", Relation: "ignoresql", Name: "desc"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "devops", Relation: "ignoresql", Name: "create_time"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogIndex, Schema: "devops", Relation: "ignoresql", Name: "PRIMARY"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogConstraint, Schema: "devops", Relation: "ignoresql", Name: "PRIMARY"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogTable, Schema: "devops", Name: "alarm_event"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogColumn, Schema: "devops", Relation: "alarm_event", Name: "id"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogIndex, Schema: "devops", Relation: "alarm_event", Name: "PRIMARY"},
		database.PolicyCatalogIdentifier{Kind: database.PolicyCatalogConstraint, Schema: "devops", Relation: "alarm_event", Name: "PRIMARY"},
	)
	binding := bindingOf("devops")
	mapper := privacy.NewRunMapper()
	_, _ = mapper.Token(privacy.KindSchema, "devops")
	_, _ = mapper.Token(privacy.KindTable, "ignoresql")
	_, _ = mapper.Token(privacy.KindColumn, "md5")
	_, _ = mapper.Token(privacy.KindColumn, "desc")
	_, _ = mapper.Token(privacy.KindColumn, "create_time")

	compiled, err := compilePolicy(skills, nil, mapper, binding, catalog, "devops", newMetadataScope())
	if err != nil {
		t.Fatalf("expected all 50 canonical built-in skills to compile with MySQL PRIMARY catalog, got: %v", err)
	}
	if len(compiled.skills) != 50 {
		t.Fatalf("expected 50 compiled skills, got %d", len(compiled.skills))
	}

	// Custom parameter values on a canonical built-in skill that leak a catalog table name must still be rejected.
	leakingSkill := skills[0]
	for _, sk := range skills {
		if sk.Name == "builtin.ddl-charset-allowlist" {
			leakingSkill = sk
			break
		}
	}
	leakingSkill.Parameters = map[string]any{
		"allowed_charsets": []any{"utf8mb4", "ignoresql"},
	}
	if _, err := compilePolicy([]agent.SkillInjection{leakingSkill}, nil, mapper, binding, catalog, "devops", newMetadataScope()); !errors.Is(err, ErrPolicyPrivacy) {
		t.Fatalf("expected ErrPolicyPrivacy when built-in skill parameter leaks catalog table name, got %v", err)
	}

	// Verify 000034 built-in i18n migration covers all 48 rules cleanly with bilingual canonical hashes.
	mig34Path := filepath.Join("..", "..", "..", "..", "db", "migrations", "000034_prompt_tool_i18n.up.sql")
	mig34SQL, err := os.ReadFile(mig34Path)
	if err != nil {
		t.Fatalf("read 000034 migration: %v", err)
	}
	reI18n := regexp.MustCompile(`update prompt_tools set i18n = '(\{.*?\})'::jsonb where name = '(builtin\.[a-z0-9-]+)' and is_builtin;`)
	i18nMatches := reI18n.FindAllStringSubmatch(string(mig34SQL), -1)
	if len(i18nMatches) != 48 {
		t.Fatalf("expected 48 built-in i18n updates in 000034 migration, got %d", len(i18nMatches))
	}
	enSkills := make([]agent.SkillInjection, 0, len(orderedNames))
	seenI18n := make(map[string]bool, 48)
	for _, m := range i18nMatches {
		rawJSON := strings.ReplaceAll(m[1], "''", "'")
		name := m[2]
		var locMap map[string]PromptToolLocaleCopy
		if err := json.Unmarshal([]byte(rawJSON), &locMap); err != nil {
			t.Fatalf("000034 unmarshal i18n for %s: %v", name, err)
		}
		enCopy := locMap["en-US"]
		zhCopy := locMap["zh-CN"]
		if enCopy.Description == "" || utf8.RuneCountInString(enCopy.Description) > MaxPromptToolDescriptionRunes {
			t.Fatalf("000034 invalid en-US description for %s: %q", name, enCopy.Description)
		}
		if enCopy.KnowledgeText == "" || enCopy.FindingTitle == "" || enCopy.FindingMessage == "" || enCopy.FindingSuggestion == "" {
			t.Fatalf("000034 incomplete en-US copy for %s: %+v", name, enCopy)
		}
		if zhCopy.FindingTitle == "" || zhCopy.FindingMessage == "" || zhCopy.FindingSuggestion == "" {
			t.Fatalf("000034 incomplete zh-CN finding copy for %s: %+v", name, zhCopy)
		}
		for _, findingStr := range []string{
			enCopy.FindingTitle, enCopy.FindingMessage, enCopy.FindingSuggestion,
			zhCopy.FindingTitle, zhCopy.FindingMessage, zhCopy.FindingSuggestion,
		} {
			if strings.Contains(findingStr, "builtin.") || strings.Contains(findingStr, "safe_explain") || strings.Contains(findingStr, "index_metadata") {
				t.Fatalf("000034 finding copy for %s leaks internal token: %q", name, findingStr)
			}
		}
		row := rowsByName[name]
		enDef := PromptToolDefinition{KnowledgeText: enCopy.KnowledgeText, MaxSeverity: "critical", Version: row.def.Version}
		if err := RunPromptToolEval(name, row.params, enDef); err != nil {
			t.Fatalf("000034 en-US RunPromptToolEval(%s): %v", name, err)
		}
		if !isCanonicalBuiltinSkill(name, enCopy.KnowledgeText) {
			t.Fatalf("000034 en-US canonical built-in skill hash mismatch for %s", name)
		}
		seenI18n[name] = true
		enSkills = append(enSkills, agent.SkillInjection{
			ToolID: name, Name: name, Engine: row.engine,
			KnowledgeText: enCopy.KnowledgeText, Parameters: row.params, FindingKey: name,
		})
	}
	if len(seenI18n) != 48 {
		t.Fatalf("expected 48 unique built-in rules in 000034, got %d", len(seenI18n))
	}
	for name, locMap := range mig35I18n {
		enCopy := locMap["en-US"]
		zhCopy := locMap["zh-CN"]
		if enCopy.Description == "" || utf8.RuneCountInString(enCopy.Description) > MaxPromptToolDescriptionRunes {
			t.Fatalf("000035 invalid en-US description for %s: %q", name, enCopy.Description)
		}
		if enCopy.KnowledgeText == "" || enCopy.FindingTitle == "" || enCopy.FindingMessage == "" || enCopy.FindingSuggestion == "" {
			t.Fatalf("000035 incomplete en-US copy for %s: %+v", name, enCopy)
		}
		if zhCopy.FindingTitle == "" || zhCopy.FindingMessage == "" || zhCopy.FindingSuggestion == "" {
			t.Fatalf("000035 incomplete zh-CN finding copy for %s: %+v", name, zhCopy)
		}
		for _, findingStr := range []string{
			enCopy.FindingTitle, enCopy.FindingMessage, enCopy.FindingSuggestion,
			zhCopy.FindingTitle, zhCopy.FindingMessage, zhCopy.FindingSuggestion,
		} {
			if strings.Contains(findingStr, "builtin.") || strings.Contains(findingStr, "safe_explain") || strings.Contains(findingStr, "index_metadata") {
				t.Fatalf("000035 finding copy for %s leaks internal token: %q", name, findingStr)
			}
		}
		row := rowsByName[name]
		enDef := PromptToolDefinition{KnowledgeText: enCopy.KnowledgeText, MaxSeverity: "critical", Version: row.def.Version}
		if err := RunPromptToolEval(name, row.params, enDef); err != nil {
			t.Fatalf("000035 en-US RunPromptToolEval(%s): %v", name, err)
		}
		if !isCanonicalBuiltinSkill(name, enCopy.KnowledgeText) {
			t.Fatalf("000035 en-US canonical built-in skill hash mismatch for %s", name)
		}
		enSkills = append(enSkills, agent.SkillInjection{
			ToolID: name, Name: name, Engine: row.engine,
			KnowledgeText: enCopy.KnowledgeText, Parameters: row.params, FindingKey: name,
		})
	}
	if compiledEN, err := compilePolicy(enSkills, nil, mapper, binding, catalog, "devops", newMetadataScope()); err != nil || len(compiledEN.skills) != 50 {
		t.Fatalf("expected all 50 canonical en-US built-in skills to compile, got len=%d err=%v", len(compiledEN.skills), err)
	}

	// Verify 000036 aligns builtin.ddl-column-nullable-check bilingual copy with primary key exemption.
	mig36Path := filepath.Join("..", "..", "..", "..", "db", "migrations", "000036_builtin_nullable_pk_exemption_copy.up.sql")
	mig36SQL, err := os.ReadFile(mig36Path)
	if err != nil {
		t.Fatalf("read 000036 migration: %v", err)
	}
	reUpd36 := regexp.MustCompile(`(?s)description\s*=\s*'([^']+)',\s*definition\s*=\s*'(\{.*?\})'::jsonb,\s*config_hash\s*=\s*'([0-9a-f]{64})',\s*i18n\s*=\s*'(\{.*?\})'::jsonb,.*where\s+name\s*=\s*'(builtin\.[a-z0-9-]+)'\s+and\s+is_builtin;`)
	upd36Matches := reUpd36.FindAllStringSubmatch(string(mig36SQL), -1)
	if len(upd36Matches) != 1 {
		t.Fatalf("expected 1 built-in update in 000036 migration, got %d", len(upd36Matches))
	}
	m36 := upd36Matches[0]
	desc36 := strings.ReplaceAll(m36[1], "''", "'")
	defRaw36 := strings.ReplaceAll(m36[2], "''", "'")
	cfgHash36 := m36[3]
	i18nRaw36 := strings.ReplaceAll(m36[4], "''", "'")
	name36 := m36[5]
	if name36 != "builtin.ddl-column-nullable-check" {
		t.Fatalf("000036 updated unexpected skill %q", name36)
	}
	if desc36 == "" || utf8.RuneCountInString(desc36) > MaxPromptToolDescriptionRunes {
		t.Fatalf("000036 invalid description for %s: %q", name36, desc36)
	}
	var def36 PromptToolDefinition
	if err := json.Unmarshal([]byte(defRaw36), &def36); err != nil {
		t.Fatalf("000036 unmarshal definition: %v", err)
	}
	if def36.MaxSeverity != "critical" {
		t.Fatalf("000036 max_severity = %q, want critical", def36.MaxSeverity)
	}
	if gotHash, err := promptToolConfigHash(name36, rowsByName[name36].engine, rowsByName[name36].params, def36); err != nil || gotHash != cfgHash36 {
		t.Fatalf("000036 config_hash = %s, want %s (err=%v)", cfgHash36, gotHash, err)
	}
	if err := RunPromptToolEval(name36, rowsByName[name36].params, def36); err != nil {
		t.Fatalf("000036 zh-CN RunPromptToolEval: %v", err)
	}
	if !isCanonicalBuiltinSkill(name36, def36.KnowledgeText) {
		t.Fatalf("000036 zh-CN canonical built-in skill hash mismatch")
	}
	if !strings.Contains(def36.KnowledgeText, "主键") {
		t.Fatalf("000036 zh-CN knowledge_text must state primary key exemption: %q", def36.KnowledgeText)
	}
	var locMap36 map[string]PromptToolLocaleCopy
	if err := json.Unmarshal([]byte(i18nRaw36), &locMap36); err != nil {
		t.Fatalf("000036 unmarshal i18n: %v", err)
	}
	en36 := locMap36["en-US"]
	zh36 := locMap36["zh-CN"]
	if en36.Description == "" || utf8.RuneCountInString(en36.Description) > MaxPromptToolDescriptionRunes {
		t.Fatalf("000036 invalid en-US description: %q", en36.Description)
	}
	if en36.KnowledgeText == "" || en36.FindingTitle == "" || en36.FindingMessage == "" || en36.FindingSuggestion == "" ||
		zh36.FindingTitle == "" || zh36.FindingMessage == "" || zh36.FindingSuggestion == "" {
		t.Fatalf("000036 incomplete bilingual copy: en=%+v zh=%+v", en36, zh36)
	}
	if !strings.Contains(strings.ToLower(en36.KnowledgeText), "primary key") || !strings.Contains(strings.ToLower(en36.KnowledgeText), "exempt") {
		t.Fatalf("000036 en-US knowledge_text must state primary key exemption: %q", en36.KnowledgeText)
	}
	enDef36 := PromptToolDefinition{KnowledgeText: en36.KnowledgeText, MaxSeverity: "critical", Version: def36.Version}
	if err := RunPromptToolEval(name36, rowsByName[name36].params, enDef36); err != nil {
		t.Fatalf("000036 en-US RunPromptToolEval: %v", err)
	}
	if !isCanonicalBuiltinSkill(name36, en36.KnowledgeText) {
		t.Fatalf("000036 en-US canonical built-in skill hash mismatch")
	}
	for i := range skills {
		if skills[i].Name == name36 {
			skills[i].KnowledgeText = def36.KnowledgeText
		}
	}
	for i := range enSkills {
		if enSkills[i].Name == name36 {
			enSkills[i].KnowledgeText = en36.KnowledgeText
		}
	}
	if compiledZH36, err := compilePolicy(skills, nil, mapper, binding, catalog, "devops", newMetadataScope()); err != nil || len(compiledZH36.skills) != 50 {
		t.Fatalf("expected 000036 zh-CN 50 built-in skills to compile, got len=%d err=%v", len(compiledZH36.skills), err)
	}
	if compiledEN36, err := compilePolicy(enSkills, nil, mapper, binding, catalog, "devops", newMetadataScope()); err != nil || len(compiledEN36.skills) != 50 {
		t.Fatalf("expected 000036 en-US 50 built-in skills to compile, got len=%d err=%v", len(compiledEN36.skills), err)
	}
}

func TestGenericPolicyColumnNamesMatchesContract(t *testing.T) {
	contractPath := filepath.Join("..", "..", "..", "..", "api", "contracts", "ai-review-runtime-contract.json")
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatalf("read runtime contract: %v", err)
	}
	var contract struct {
		PolicyTextPrivacy struct {
			GenericColumnNameAllowlist struct {
				Words []string `json:"words"`
			} `json:"generic_column_name_allowlist"`
		} `json:"policy_text_privacy"`
	}
	if err := json.Unmarshal(raw, &contract); err != nil {
		t.Fatalf("unmarshal runtime contract: %v", err)
	}
	expected := make(map[string]struct{}, len(contract.PolicyTextPrivacy.GenericColumnNameAllowlist.Words))
	for _, word := range contract.PolicyTextPrivacy.GenericColumnNameAllowlist.Words {
		expected[strings.ToLower(word)] = struct{}{}
	}
	if len(expected) == 0 {
		t.Fatal("contract generic_column_name_allowlist.words must not be empty")
	}
	if len(expected) != len(genericPolicyColumnNames) {
		t.Fatalf("genericPolicyColumnNames count=%d differs from contract words=%d", len(genericPolicyColumnNames), len(expected))
	}
	for word := range expected {
		if _, ok := genericPolicyColumnNames[word]; !ok {
			t.Fatalf("contract generic column word %q missing from Go mirror", word)
		}
	}
	for word := range genericPolicyColumnNames {
		if _, ok := expected[word]; !ok {
			t.Fatalf("Go mirror word %q missing from contract allowlist", word)
		}
	}
}
