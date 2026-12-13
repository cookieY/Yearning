//go:build integration

package application

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
)

func TestPolicySnapshotAndPostgresSearchPath_CoverageBoost(t *testing.T) {
	// 1. canonicalReviewPolicy validation error branches (policy_snapshot.go)
	validHash := strings.Repeat("a", 64)
	validFlow := flowSnapshot{
		FlowID:      "flow-1",
		FlowVersion: 1,
		Stages:      []flowStageSummary{{Position: 1, DatasourceID: "ds-1"}},
	}
	badCases := []FrozenReviewPolicy{
		{}, // wrong SchemaVersion
		{SchemaVersion: reviewPolicySnapshotSchemaVersion},                  // missing FlowID
		{SchemaVersion: reviewPolicySnapshotSchemaVersion, Flow: validFlow}, // missing RuleSet.ConfigHash
		{
			SchemaVersion: reviewPolicySnapshotSchemaVersion,
			Flow:          flowSnapshot{FlowID: "flow-1", FlowVersion: 1, Stages: []flowStageSummary{{Position: 0, DatasourceID: ""}}},
			RuleSet:       FrozenReviewRuleSet{ConfigHash: validHash},
		},
		{
			SchemaVersion: reviewPolicySnapshotSchemaVersion,
			Flow:          validFlow,
			RuleSet:       FrozenReviewRuleSet{ID: "", ConfigHash: validHash, MemberIDs: []string{"YR001"}},
		},
		{
			SchemaVersion: reviewPolicySnapshotSchemaVersion,
			Flow:          validFlow,
			RuleSet:       FrozenReviewRuleSet{ID: "rs-1", ConfigHash: validHash},
			PromptTools:   []FrozenPromptTool{{ID: ""}},
		},
		{
			SchemaVersion:    reviewPolicySnapshotSchemaVersion,
			Flow:             validFlow,
			RuleSet:          FrozenReviewRuleSet{ID: "rs-1", ConfigHash: validHash},
			KnowledgeEntries: []FrozenKnowledgeEntry{{ID: ""}},
		},
		{
			SchemaVersion: reviewPolicySnapshotSchemaVersion,
			Flow:          validFlow,
			RuleSet:       FrozenReviewRuleSet{ID: "rs-1", ConfigHash: validHash},
			KnowledgeEntries: []FrozenKnowledgeEntry{
				{
					ID:           "k-1",
					Name:         "k-name",
					ConfigHash:   validHash,
					ScopeType:    knowledge.ScopeGlobal,
					DatasourceID: "ds-not-allowed-on-global",
					Definition:   knowledge.Definition{KnowledgeText: "Must use index.", MaxSeverity: "high", Version: 1},
				},
			},
		},
		{
			SchemaVersion: reviewPolicySnapshotSchemaVersion,
			Flow:          validFlow,
			RuleSet:       FrozenReviewRuleSet{ID: "rs-1", ConfigHash: validHash},
			KnowledgeEntries: []FrozenKnowledgeEntry{
				{
					ID:           "k-1",
					Name:         "k-name",
					ConfigHash:   validHash,
					ScopeType:    knowledge.ScopeDatasource,
					DatasourceID: "",
					Definition:   knowledge.Definition{KnowledgeText: "Must use index.", MaxSeverity: "high", Version: 1},
				},
			},
		},
		{
			SchemaVersion: reviewPolicySnapshotSchemaVersion,
			Flow:          validFlow,
			RuleSet:       FrozenReviewRuleSet{ID: "rs-1", ConfigHash: validHash},
			KnowledgeEntries: []FrozenKnowledgeEntry{
				{
					ID:           "k-1",
					Name:         "k-name",
					ConfigHash:   validHash,
					ScopeType:    knowledge.ScopeTable,
					DatasourceID: "ds-1",
					DatabaseName: "db-1",
					TableName:    "",
					Definition:   knowledge.Definition{KnowledgeText: "Must use index.", MaxSeverity: "high", Version: 1},
				},
			},
		},
		{
			SchemaVersion: reviewPolicySnapshotSchemaVersion,
			Flow:          validFlow,
			RuleSet:       FrozenReviewRuleSet{ID: "rs-1", ConfigHash: validHash},
			KnowledgeEntries: []FrozenKnowledgeEntry{
				{
					ID:         "k-1",
					Name:       "k-name",
					ConfigHash: validHash,
					ScopeType:  "invalid_scope",
					Definition: knowledge.Definition{KnowledgeText: "Must use index.", MaxSeverity: "high", Version: 1},
				},
			},
		},
		{
			SchemaVersion: reviewPolicySnapshotSchemaVersion,
			Flow:          validFlow,
			RuleSet:       FrozenReviewRuleSet{ID: "rs-1", ConfigHash: validHash, MemberIDs: []string{"YR001", "YR001"}},
		},
	}
	for i, tc := range badCases {
		if _, err := canonicalReviewPolicy(tc); err == nil {
			t.Fatalf("case %d: expected canonicalReviewPolicy error for %+v", i, tc)
		}
	}

	// deepCopyMap with nested slices and maps
	srcMap := map[string]any{
		"nested": map[string]any{"k": "v"},
		"slice": []any{
			map[string]any{"inner": "val"},
			[]any{"a", "b"},
			42,
		},
	}
	cloned := deepCopyMap(srcMap)
	if cloned == nil || len(cloned) != 2 {
		t.Fatalf("unexpected deepCopyMap result: %+v", cloned)
	}

	// 2. datasource_target.go validation and match helpers
	goodTarget := frozenDatasourceTarget{
		SchemaVersion:        stageDatasourceTargetVersion,
		DatasourceID:         "ds-1",
		Engine:               "postgresql",
		CompatibilityMode:    "postgresql",
		Host:                 "127.0.0.1",
		Port:                 5432,
		DatabaseName:         "app",
		ConfiguredIdentityFP: "fp-1",
		EngineFamily:         "postgresql",
		ServerVersion:        "16.2",
		InstanceMarker:       "sys-1",
		SystemIdentifier:     "sys-1",
		DatabaseOID:          16384,
		ConfiguredEndpointID: "127.0.0.1:5432",
	}
	if err := goodTarget.validate(); err != nil {
		t.Fatalf("expected valid target, got %v", err)
	}
	for _, bad := range []frozenDatasourceTarget{
		{},
		{
			SchemaVersion: stageDatasourceTargetVersion, DatasourceID: "ds-1", Engine: "postgresql",
			CompatibilityMode: "mysql", EngineFamily: "postgresql", Host: "h", Port: 5432,
			ConfiguredIdentityFP: "fp", ServerVersion: "16", InstanceMarker: "m", ConfiguredEndpointID: "h:5432",
		},
		{
			SchemaVersion: stageDatasourceTargetVersion, DatasourceID: "ds-1", Engine: "postgresql",
			CompatibilityMode: "postgresql", EngineFamily: "postgresql", Host: "h", Port: 5432,
			ConfiguredIdentityFP: "fp", ServerVersion: "16", InstanceMarker: "m", ConfiguredEndpointID: "wrong-endpoint",
		},
		{
			SchemaVersion: stageDatasourceTargetVersion, DatasourceID: "ds-1", Engine: "postgresql",
			CompatibilityMode: "postgresql", EngineFamily: "postgresql", Host: "h", Port: 5432,
			ConfiguredIdentityFP: "fp", ServerVersion: "16", InstanceMarker: "m", ConfiguredEndpointID: "h:5432",
			DatabaseName: "", DatabaseOID: 0,
		},
		{
			SchemaVersion: stageDatasourceTargetVersion, DatasourceID: "ds-1", Engine: "mysql",
			CompatibilityMode: "mysql", EngineFamily: "mysql", Host: "h", Port: 3306,
			ConfiguredIdentityFP: "fp", ServerVersion: "8.0", InstanceMarker: "m", ConfiguredEndpointID: "h:3306",
			LowerCaseTableNames: "invalid",
		},
	} {
		if err := bad.validate(); err == nil {
			t.Fatalf("expected validate error for %+v", bad)
		}
	}
	dbName := "app"
	idFP := "fp-1"
	goodRow := datasourceTargetRow{
		ID:                "ds-1",
		Engine:            "postgresql",
		CompatibilityMode: "postgresql",
		Host:              "127.0.0.1",
		Port:              5432,
		DatabaseName:      &dbName,
		IdentityFP:        &idFP,
		Enabled:           true,
	}
	if !goodTarget.matchesConfig(goodRow) {
		t.Fatalf("expected matchesConfig true")
	}
	badRow := goodRow
	badRow.Port = 5433
	if goodTarget.matchesConfig(badRow) {
		t.Fatalf("expected matchesConfig false when Port differs")
	}
	goodIdentity := database.ServerIdentity{
		EngineFamily:         "postgresql",
		ServerVersion:        "16.2",
		InstanceMarker:       "sys-1",
		SystemIdentifier:     "sys-1",
		DatabaseOID:          16384,
		DatabaseName:         "app",
		ConfiguredEndpointID: "127.0.0.1:5432",
	}
	if !goodTarget.matchesIdentity(goodIdentity) {
		t.Fatalf("expected matchesIdentity true")
	}
	badIdentity := goodIdentity
	badIdentity.DatabaseOID = 99999
	if goodTarget.matchesIdentity(badIdentity) {
		t.Fatalf("expected matchesIdentity false when DatabaseOID differs")
	}

	// 3. postgres_search_path.go pure helpers
	validPath := FrozenPostgresSearchPath{
		Version:        postgresSearchPathSnapshotVersion,
		CurrentUser:    "yr",
		Configured:     "public",
		Explicit:       []string{"public"},
		Effective:      []string{"pg_catalog", "public"},
		CreationSchema: "public",
	}
	if err := validPath.Validate(); err != nil {
		t.Fatalf("expected validPath.Validate() nil, got %v", err)
	}
	if !postgresCallablesSafe(validPath, nil, true) {
		t.Fatalf("expected empty checked callables on validPath to be safe")
	}
	if postgresCallablesSafe(FrozenPostgresSearchPath{}, nil, true) {
		t.Fatalf("expected invalid path to be unsafe")
	}
	catalogOnlyPath := FrozenPostgresSearchPath{
		Version:        postgresSearchPathSnapshotVersion,
		CurrentUser:    "yr",
		Configured:     "pg_catalog",
		Explicit:       []string{"pg_catalog"},
		Effective:      []string{"pg_temp_3", "pg_catalog"},
		CreationSchema: "pg_catalog",
	}
	if !postgresPathCatalogOnly(catalogOnlyPath) {
		t.Fatalf("expected catalogOnlyPath to be catalog only")
	}
	if postgresPathCatalogOnly(validPath) {
		t.Fatalf("expected path containing public not to be catalog only")
	}

	// statementTableTargetSchema
	stmtFacts := fingerprint.StatementValidity{
		Operation: "SELECT",
		Complete:  true,
		Requirements: []fingerprint.ValidityRequirement{
			{
				Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: "SCH_1", Token: "TBL_1"},
				State:  fingerprint.ValidityRequirementPresent,
			},
		},
	}
	schName, explicit, complete := statementTableTargetSchema(stmtFacts, "TBL_1", func(token string) (string, bool) {
		if token == "SCH_1" {
			return "public", true
		}
		return "", false
	})
	if !complete || !explicit || schName != "public" {
		t.Fatalf("expected statementTableTargetSchema ('public', true, true), got (%q, %v, %v)", schName, explicit, complete)
	}

	if !equalPostgresPresence(map[string]string{"public": "table"}, map[string]string{"public": "table"}) {
		t.Fatalf("expected equalPostgresPresence true")
	}
	if equalPostgresPresence(map[string]string{"public": "table"}, map[string]string{"public": "view"}) {
		t.Fatalf("expected equalPostgresPresence false")
	}
	if !equalPostgresOIDs(map[string]uint32{"public": 2200}, map[string]uint32{"public": 2200}) {
		t.Fatalf("expected equalPostgresOIDs true")
	}
	if equalPostgresOIDs(map[string]uint32{"public": 2200}, map[string]uint32{"public": 2201}) {
		t.Fatalf("expected equalPostgresOIDs false")
	}

	// withFrozenPostgresBinding and DecodeFrozenPostgresReviewContext
	validBinding := frozenPostgresPathBinding{
		Version:          postgresObjectResolutionVersion,
		Path:             validPath,
		Complete:         true,
		CallablesSafe:    true,
		CallablesChecked: true,
		Baseline: map[string]frozenPostgresBaselineRelation{
			"orders": {
				PresentBySchema: map[string]string{"public": "table"},
				OIDBySchema:     map[string]uint32{"public": 16384},
			},
		},
		Relations: map[string]frozenPostgresObjectBinding{
			"1:TBL_1": {
				TableName: "orders",
				Schema:    "public",
				Kind:      "table",
				OID:       16384,
				Present:   true,
				Explicit:  false,
				Supported: true,
			},
		},
	}
	ctxMap, err := withFrozenPostgresBinding(map[string]any{"existing": "val"}, validBinding)
	if err != nil {
		t.Fatalf("expected withFrozenPostgresBinding success, got %v", err)
	}
	rawCtx, _ := json.Marshal(ctxMap)
	decodedRC, ok := DecodeFrozenPostgresReviewContext(rawCtx)
	if !ok || !decodedRC.Path.Equal(validPath) {
		t.Fatalf("expected DecodeFrozenPostgresReviewContext success, got ok=%v rc=%+v", ok, decodedRC)
	}
	if _, ok := DecodeFrozenPostgresReviewContext([]byte(`{}`)); ok {
		t.Fatalf("expected empty JSON DecodeFrozenPostgresReviewContext to return false")
	}
}

func TestDeepEdgeBranchesPhase2_CoverageBoost(t *testing.T) {
	b := newB7Fixture(t)
	ctx := context.Background()

	// 1. PreconditionEvaluator, executionValidityFinding, evaluateValidityProgram & bindValidityProgram
	tblA := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: "schema_1", Token: "table_1"}
	tblB := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: "schema_1", Token: "table_2"}
	colA := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectColumn, SchemaToken: "schema_1", ParentToken: "table_1", Token: "column_1"}
	colB := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectColumn, SchemaToken: "schema_1", ParentToken: "table_1", Token: "column_2"}

	// 1a. PreconditionEvaluator deep branches:
	// - empty fact.State -> ValidityFactUnknown
	// - IF NOT EXISTS create on already-present table + child column -> noOpCreateParents
	// - create table with DefinitionsComplete=false + child column -> unknownCreateParents
	// - create table with DefinitionsComplete=true + subsequent check for absent column -> line 432
	// - rename table created in same run -> s.tableDefinitions transfer
	// - rename column -> oldObject.Kind != ValidityObjectTable
	eval := NewPreconditionEvaluator()
	resA, err := eval.Evaluate(ctx, ValidityInput{
		Engine: "mysql",
		Program: ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Operation:           "CREATE_TABLE",
						Complete:            true,
						DefinitionsComplete: true,
						Effects: []fingerprint.ValidityEffect{
							{Object: tblA, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionIfNotExists},
							{Object: colA, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
				{
					Ordinal: 2,
					Facts: fingerprint.StatementValidity{
						Operation:           "CREATE_TABLE",
						Complete:            true,
						DefinitionsComplete: false,
						Effects: []fingerprint.ValidityEffect{
							{Object: tblB, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
							{Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectColumn, SchemaToken: "schema_1", ParentToken: "table_2", Token: "column_1"}, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
				{
					Ordinal: 3,
					Facts: fingerprint.StatementValidity{
						Operation: "ALTER_TABLE",
						Complete:  true,
						Effects: []fingerprint.ValidityEffect{
							{Object: colA, Action: fingerprint.ValidityEffectRename, Replacement: &colB, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
				{
					Ordinal: 4,
					Facts: fingerprint.StatementValidity{
						Operation: "ALTER_TABLE",
						Complete:  true,
						Effects: []fingerprint.ValidityEffect{
							{Object: tblB, Action: fingerprint.ValidityEffectRename, Replacement: &fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: "schema_1", Token: "table_3"}, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
			},
		},
		Facts: ValidityFactIndex{
			tblA: {State: ValidityFactPresent, Complete: true, EvidenceIDs: []string{"ev-1"}},
			tblB: {State: "", Complete: true},
		},
	})
	if err != nil || resA.Status != ValidityValid {
		t.Fatalf("expected valid result for resA, got %+v err=%v", resA, err)
	}

	// 1b. PreconditionEvaluator uncertain Drop & uncertain Rename & nil Replacement & tableDefinitions complete column absent
	tblUnc := fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: "schema_1", Token: "table_9"}
	if resDrop, err := eval.Evaluate(ctx, ValidityInput{
		Engine: "mysql",
		Program: ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Operation: "DROP_TABLE",
						Complete:  true,
						Requirements: []fingerprint.ValidityRequirement{
							{Object: tblUnc, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionIfExists},
						},
						Effects: []fingerprint.ValidityEffect{
							{Object: tblUnc, Action: fingerprint.ValidityEffectDrop, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
			},
		},
		Facts: ValidityFactIndex{},
	}); err != nil || resDrop.Status == "" {
		t.Fatalf("unexpected resDrop: %+v err=%v", resDrop, err)
	}
	if resRen, err := eval.Evaluate(ctx, ValidityInput{
		Engine: "mysql",
		Program: ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Operation: "DROP_TABLE",
						Complete:  true,
						Requirements: []fingerprint.ValidityRequirement{
							{Object: tblUnc, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionIfExists},
						},
						Effects: []fingerprint.ValidityEffect{
							{Object: tblUnc, Action: fingerprint.ValidityEffectRename, Replacement: &tblB, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
			},
		},
		Facts: ValidityFactIndex{},
	}); err != nil || resRen.Status == "" {
		t.Fatalf("unexpected resRen: %+v err=%v", resRen, err)
	}
	if resNilRep, err := eval.Evaluate(ctx, ValidityInput{
		Engine: "mysql",
		Program: ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Operation: "ALTER_TABLE",
						Complete:  true,
						Effects: []fingerprint.ValidityEffect{
							{Object: tblA, Action: fingerprint.ValidityEffectRename, Replacement: nil, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
			},
		},
		Facts: ValidityFactIndex{},
	}); err != nil || resNilRep.Status == "" {
		t.Fatalf("unexpected resNilRep: %+v err=%v", resNilRep, err)
	}
	// Create table with DefinitionsComplete=true, then require a column that was not created
	if resDefCol, err := eval.Evaluate(ctx, ValidityInput{
		Engine: "mysql",
		Program: ValidityProgram{
			Complete: true,
			Statements: []StatementValidityAtOrdinal{
				{
					Ordinal: 1,
					Facts: fingerprint.StatementValidity{
						Operation:           "CREATE_TABLE",
						Complete:            true,
						DefinitionsComplete: true,
						Effects: []fingerprint.ValidityEffect{
							{Object: tblA, Action: fingerprint.ValidityEffectCreate, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
				{
					Ordinal: 2,
					Facts: fingerprint.StatementValidity{
						Operation: "ALTER_TABLE",
						Complete:  true,
						Requirements: []fingerprint.ValidityRequirement{
							{Object: colB, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionNone},
						},
					},
				},
			},
		},
		Facts: ValidityFactIndex{},
	}); err != nil || resDefCol.Status != ValidityInvalid {
		t.Fatalf("expected ValidityInvalid for missing created column, got %+v err=%v", resDefCol, err)
	}

	// 1c. executionValidityFinding & evaluateValidityProgram & bindValidityProgram
	for _, loc := range []string{"en-US", "zh-CN"} {
		for _, obs := range []PreconditionViolation{
			{Ordinal: 1, Object: tblA, Required: fingerprint.ValidityRequirementPresent, Observed: ValidityFactAbsent},
			{Ordinal: 2, Object: tblA, Required: fingerprint.ValidityRequirementPresent, Observed: ValidityFactUnknown},
			{Ordinal: 3, Object: tblA, Required: fingerprint.ValidityRequirementAbsent, Observed: ValidityFactPresent},
		} {
			if f := executionValidityFinding(obs, "g1", loc); f.title == "" || f.message == "" {
				t.Fatalf("executionValidityFinding(%s) returned empty finding: %+v", loc, f)
			}
		}
	}
	vMapper := privacy.NewRunMapper()
	sTok, _ := vMapper.Token(privacy.KindSchema, "app")
	tTok1, _ := vMapper.Token(privacy.KindTable, "orders")
	tTok2, _ := vMapper.Token(privacy.KindTable, "orders_v2")
	cTok1, _ := vMapper.Token(privacy.KindColumn, "amount")
	cTok2, _ := vMapper.Token(privacy.KindColumn, "total_amount")
	vBinding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"app": true}}
	vProg := ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			{
				Ordinal: 1,
				Facts: fingerprint.StatementValidity{
					Operation: "ALTER_TABLE",
					Complete:  true,
					Requirements: []fingerprint.ValidityRequirement{
						{Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: sTok, Token: tTok1}, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionNone},
					},
					Effects: []fingerprint.ValidityEffect{
						{
							Object:      fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, Token: tTok1},
							Action:      fingerprint.ValidityEffectRename,
							Replacement: &fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, Token: tTok2},
						},
						{
							Object:      fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectColumn, ParentToken: tTok1, Token: cTok1},
							Action:      fingerprint.ValidityEffectRename,
							Replacement: &fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectColumn, ParentToken: tTok1, Token: cTok2},
						},
					},
				},
			},
		},
	}
	if objs := statementTableObjects(vProg.Statements[0].Facts); len(objs) == 0 {
		t.Fatal("expected non-empty statementTableObjects")
	}
	if _, ok := bindValidityProgram(vProg, vBinding, vMapper); !ok {
		t.Fatal("expected bindValidityProgram to succeed")
	}
	// evaluateValidityProgram with missing group mapping for violation ordinal -> ErrCoverageIncomplete
	_, _, _, verr := evaluateValidityProgram(ctx, ValidityProgram{
		Complete: true,
		Statements: []StatementValidityAtOrdinal{
			{
				Ordinal: 1,
				Facts: fingerprint.StatementValidity{
					Operation: "DROP_TABLE",
					Complete:  true,
					Requirements: []fingerprint.ValidityRequirement{
						{Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, SchemaToken: sTok, Token: tTok1}, State: fingerprint.ValidityRequirementPresent, Condition: fingerprint.ValidityConditionNone},
					},
				},
			},
		},
	}, map[int32]string{}, vBinding, vMapper, "mysql", "en-US", []provider.NormalizedEvidenceRef{
		{
			EvidenceID: "ev-absent",
			FactKind:   tool.NameTableStatistics,
			Fact: map[string]any{
				"schema":              sTok,
				"table":               tTok1,
				"existence":           "absent",
				"metadata_complete":   true,
				"fact_schema_version": tool.FactSchemaVersion,
				"row_estimate":        int64(0),
				"estimate":            true,
			},
		},
	})
	if !errors.Is(verr, domain.ErrCoverageIncomplete) {
		t.Fatalf("expected ErrCoverageIncomplete when group mapping missing, got %v", verr)
	}
	if _, ok := validityColumnTokens(nil); ok {
		t.Fatal("expected validityColumnTokens(nil) false")
	}
	if _, ok := validityColumnTokens("not-a-slice"); ok {
		t.Fatal("expected validityColumnTokens(string) false")
	}
	if _, ok := validityColumnTokens([]any{map[string]any{"column_name": ""}}); ok {
		t.Fatal("expected validityColumnTokens(empty name) false")
	}
	if _, ok := validityColumnTokens([]any{map[string]any{"column_name": "column_1", "sql_reference_tokens": "bad"}}); ok {
		t.Fatal("expected validityColumnTokens(bad refs) false")
	}
	if _, ok := validityIndexTokens(nil); ok {
		t.Fatal("expected validityIndexTokens(nil) false")
	}
	if _, ok := validityIndexTokens("not-a-slice"); ok {
		t.Fatal("expected validityIndexTokens(string) false")
	}
	if _, ok := validityIndexTokens([]any{map[string]any{"index_name": ""}}); ok {
		t.Fatal("expected validityIndexTokens(empty name) false")
	}

	// 2. stagedCoverageIncomplete unit branches
	if !stagedCoverageIncomplete([]persistence.StageReviewSnapshotModel{{State: string(domain.StageStatePartial)}}) {
		t.Fatal("expected stagedCoverageIncomplete=true for partial state")
	}
	if !stagedCoverageIncomplete([]persistence.StageReviewSnapshotModel{{
		State:           string(domain.StageStatePassed),
		GateReasonCodes: persistence.EncodeTextArray([]string{"evidence_incomplete"}),
	}}) {
		t.Fatal("expected stagedCoverageIncomplete=true for evidence_incomplete reason")
	}

	// 3. RuleSets & PromptTools CRUD + pagination + built-in governance branches
	if _, err := b.svc.CreateRuleSet(ctx, b.userID, "", true, json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("expected error for empty rule set name")
	}
	if _, err := b.svc.CreateRuleSet(ctx, b.userID, "rs-bad-json", true, json.RawMessage(`{"x":1}`), nil); err == nil {
		t.Fatal("expected error for non-empty rules object")
	}
	if _, err := b.svc.CreateRuleSet(ctx, b.userID, "rs-dup-tool", true, json.RawMessage(`{}`), []string{b.toolID, b.toolID}); err == nil {
		t.Fatal("expected error for duplicate tool IDs")
	}
	if _, err := b.svc.CreateRuleSet(ctx, b.userID, "rs-missing-tool", true, json.RawMessage(`{}`), []string{"99999999-9999-4999-8999-999999999999"}); err == nil {
		t.Fatal("expected error for non-existent prompt tool in CreateRuleSet")
	}
	rsNew, err := b.svc.CreateRuleSet(ctx, b.userID, "rs-cov-1", true, json.RawMessage(`{}`), []string{b.toolID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.svc.CreateRuleSet(ctx, b.userID, "rs-cov-1", true, json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("expected duplicate name error in CreateRuleSet")
	}
	if gotRS, err := b.svc.GetRuleSet(ctx, rsNew.ID); err != nil || gotRS.ID != rsNew.ID {
		t.Fatalf("expected GetRuleSet to succeed, got %+v err=%v", gotRS, err)
	}
	if page1, nextCur, err := b.svc.ListRuleSets(ctx, 1, "", ""); err != nil || len(page1) != 1 || nextCur == nil {
		t.Fatalf("expected ListRuleSets page1 with next cursor, got len=%d next=%v err=%v", len(page1), nextCur, err)
	} else {
		if page2, _, err := b.svc.ListRuleSets(ctx, 10, *nextCur, ""); err != nil || len(page2) == 0 {
			t.Fatalf("expected ListRuleSets page2 from cursor, got len=%d err=%v", len(page2), err)
		}
	}
	if err := b.svc.DeleteRuleSet(ctx, rsNew.ID, rsNew.Version+99); !errors.Is(err, ErrConcurrent) {
		t.Fatalf("expected ErrConcurrent for stale version in DeleteRuleSet, got %v", err)
	}
	if err := b.svc.DeleteRuleSet(ctx, rsNew.ID, rsNew.Version); err != nil {
		t.Fatalf("expected DeleteRuleSet to succeed, got %v", err)
	}

	// ListPromptTools pagination & built-in PromptTool governance
	_, err = b.svc.CreatePromptToolForEngine(ctx, b.userID, "pt-page-2", "draft", "all", nil, PromptToolDefinition{
		KnowledgeText: "Ensure DELETE has WHERE.", MaxSeverity: "high", Version: 1,
	}, "desc")
	if err != nil {
		t.Fatal(err)
	}
	if ptPage1, ptNext, err := b.svc.ListPromptTools(ctx, 1, "", ""); err != nil || len(ptPage1) != 1 || ptNext == nil {
		t.Fatalf("expected ListPromptTools page1 with next cursor, got len=%d next=%v err=%v", len(ptPage1), ptNext, err)
	} else {
		_, _, _ = b.svc.ListPromptTools(ctx, 10, *ptNext, "")
	}
	// Mark b.toolID temporarily as is_builtin=true with a parameter to exercise built-in governance branches
	if err := b.db.Exec(`UPDATE prompt_tools SET is_builtin = true, parameters = '{"max_rows": 1000}'::jsonb WHERE id = ?`, b.toolID).Error; err != nil {
		t.Fatal(err)
	}
	builtinView, err := b.svc.GetPromptTool(ctx, b.toolID)
	if err != nil {
		t.Fatal(err)
	}
	// Built-in delete rejected
	if err := b.svc.DeletePromptTool(ctx, b.toolID, builtinView.Version); err == nil {
		t.Fatal("expected error deleting built-in prompt tool")
	}
	// Built-in definition surface change rejected
	mutDef := builtinView.Definition
	mutDef.KnowledgeText += " Modified."
	if _, err := b.svc.ReplacePromptToolForEngine(ctx, b.toolID, builtinView.Version, builtinView.Name, builtinView.State, builtinView.Engine, builtinView.Parameters, mutDef, "ignored"); err == nil {
		t.Fatal("expected error mutating built-in prompt tool definition")
	}
	// Built-in parameter key set mismatch rejected
	if _, err := b.svc.ReplacePromptToolForEngine(ctx, b.toolID, builtinView.Version, builtinView.Name, builtinView.State, builtinView.Engine, map[string]any{}, builtinView.Definition, "ignored"); err == nil {
		t.Fatal("expected error changing built-in prompt tool parameter count")
	}
	// Built-in parameter type mismatch rejected
	if _, err := b.svc.ReplacePromptToolForEngine(ctx, b.toolID, builtinView.Version, builtinView.Name, builtinView.State, builtinView.Engine, map[string]any{"max_rows": "not-a-number"}, builtinView.Definition, "ignored"); err == nil {
		t.Fatal("expected error changing built-in prompt tool parameter type")
	}
	// Valid built-in parameter value tune & description ignored
	if updatedBuiltin, err := b.svc.ReplacePromptToolForEngine(ctx, b.toolID, builtinView.Version, builtinView.Name, builtinView.State, builtinView.Engine, map[string]any{"max_rows": float64(2000)}, builtinView.Definition, "new-desc-ignored"); err != nil {
		t.Fatalf("expected valid built-in parameter tune to succeed, got %v", err)
	} else if updatedBuiltin.Description != builtinView.Description {
		t.Fatalf("expected built-in description to remain unchanged")
	}
	_ = b.db.Exec(`UPDATE prompt_tools SET is_builtin = false, parameters = '{}'::jsonb WHERE id = ?`, b.toolID)

	// 4. Pricing & ProviderStore branches
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := b.svc.CreateRateVersion(ctx, b.userID, CreateRateVersionInput{ProviderID: "", Currency: "USD"}); err == nil {
		t.Fatal("expected error for empty ProviderID")
	}
	if _, err := b.svc.CreateRateVersion(ctx, b.userID, CreateRateVersionInput{ProviderID: b.providerID, Currency: "USD"}); err == nil {
		t.Fatal("expected error for zero EffectiveFrom")
	}
	untilBefore := now.Add(-time.Hour)
	if _, err := b.svc.CreateRateVersion(ctx, b.userID, CreateRateVersionInput{
		ProviderID: b.providerID, Currency: "USD", EffectiveFrom: now, EffectiveUntil: &untilBefore, Timezone: "UTC",
	}); err == nil {
		t.Fatal("expected error when EffectiveUntil <= EffectiveFrom")
	}
	if _, err := b.svc.CreateRateVersion(ctx, b.userID, CreateRateVersionInput{
		ProviderID: b.providerID, Currency: "USD", EffectiveFrom: now, Timezone: "Invalid/Zone",
	}); err == nil {
		t.Fatal("expected error for invalid Timezone")
	}
	validWin := []RateWindowInput{{StartMinute: 0, EndMinute: 1440, InputPriceMicro: 1000000, OutputPriceMicro: 2000000}}
	if _, err := b.svc.CreateRateVersion(ctx, b.userID, CreateRateVersionInput{
		ProviderID: "99999999-9999-4999-8999-999999999999", Currency: "USD", EffectiveFrom: now, Timezone: "UTC", Windows: validWin,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-existent provider in CreateRateVersion, got %v", err)
	}
	// Create bounded rate version [now-2h, now+2h], then overlapping [now-1h, now+3h]
	from1, until1 := now.Add(-2*time.Hour), now.Add(2*time.Hour)
	if _, err := b.svc.CreateRateVersion(ctx, b.userID, CreateRateVersionInput{
		ProviderID: b.providerID, Currency: "USD", EffectiveFrom: from1, EffectiveUntil: &until1, Timezone: "UTC", Windows: validWin,
	}); err != nil {
		t.Fatal(err)
	}
	fromOverlap, untilOverlap := now.Add(-1*time.Hour), now.Add(3*time.Hour)
	if _, err := b.svc.CreateRateVersion(ctx, b.userID, CreateRateVersionInput{
		ProviderID: b.providerID, Currency: "USD", EffectiveFrom: fromOverlap, EffectiveUntil: &untilOverlap, Timezone: "UTC", Windows: validWin,
	}); err == nil {
		t.Fatal("expected error for overlapping bounded rate version")
	}
	// Enable budget enforcement in CNY while b.providerID has an effective rate in USD -> CheckProviderEnableRateCurrency fails!
	if err := b.db.Exec(`
		INSERT INTO system_settings (namespace, schema_version, settings, version, updated_by_user_id, created_at, updated_at)
		VALUES ('ai_budget', 1, '{"enforced": true, "currency": "CNY", "daily_budget_minor": 10000}'::jsonb, 1, ?, now(), now())
		ON CONFLICT (namespace) DO UPDATE SET settings = EXCLUDED.settings`, b.userID).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.svc.CheckProviderEnableRateCurrency(ctx, b.db, b.providerID); err == nil {
		t.Fatal("expected CheckProviderEnableRateCurrency to fail when provider rate is USD and budget is CNY")
	}
	// Creating a new rate version in USD while budget is enforced in CNY also fails in checkRateCurrencyConsistency
	fromFuture := now.Add(5 * time.Hour)
	if _, err := b.svc.CreateRateVersion(ctx, b.userID, CreateRateVersionInput{
		ProviderID: b.providerID, Currency: "USD", EffectiveFrom: fromFuture, Timezone: "UTC", Windows: validWin,
	}); err == nil {
		t.Fatal("expected CreateRateVersion to fail when currency mismatches enforced budget currency")
	}
	// Also test parseNumericMicro & minorToMicro helpers directly
	if _, err := parseNumericMicro(""); err == nil {
		t.Fatal("expected parseNumericMicro('') error")
	}
	if v, err := parseNumericMicro(".5"); err != nil || v != 500_000 {
		t.Fatalf("parseNumericMicro('.5') = (%d, %v), want 500000", v, err)
	}
	if v, err := parseNumericMicro("1.12345678"); err != nil || v != 1_123_456 {
		t.Fatalf("expected parseNumericMicro >6 decimal truncation to 1123456, got (%d, %v)", v, err)
	}
	if minorToMicro(0) != 0 {
		t.Fatal("expected minorToMicro(0) == 0")
	}
	_ = b.db.Exec(`UPDATE system_settings SET settings = '{"enforced": false, "currency": "USD"}'::jsonb WHERE namespace = 'ai_budget'`)

	// ProviderStore branches: Create a disabled second provider, paginate ListAIProviders, test TestAIProviderConnection & ReplaceAIProvider
	prov2, err := b.svc.CreateAIProvider(ctx, b.userID, CreateAIProviderInput{
		Name: "p2-disabled", ProviderKind: "openai_compatible",
		BaseURL: "https://api.example.com/v1", ModelName: "gpt-4o-mini",
		Enabled: false, SelectionPriority: 50, APIKey: "sk-test-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	if pPage1, pNext, err := b.svc.ListAIProviders(ctx, 1, "", ""); err != nil || len(pPage1) != 1 || pNext == nil {
		t.Fatalf("expected ListAIProviders page1 with next cursor, got len=%d next=%v err=%v", len(pPage1), pNext, err)
	} else {
		_, _, _ = b.svc.ListAIProviders(ctx, 10, *pNext, "p2")
	}
	if _, err := b.svc.GetAIProvider(ctx, "99999999-9999-4999-8999-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from GetAIProvider, got %v", err)
	}
	if err := b.svc.TestAIProviderConnection(ctx, "99999999-9999-4999-8999-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from TestAIProviderConnection, got %v", err)
	}
	origProbeDial := probeDial
	probeDial = func(ep provider.Endpoint) (provider.Client, error) {
		return nil, errors.New("dial failed")
	}
	if err := b.svc.TestAIProviderConnection(ctx, prov2.ID); err == nil {
		t.Fatal("expected error when probeDial fails in TestAIProviderConnection")
	}
	probeDial = func(ep provider.Endpoint) (provider.Client, error) {
		return &fakeProbeClient{healthErr: errors.New("upstream 503")}, nil
	}
	if err := b.svc.TestAIProviderConnection(ctx, prov2.ID); err == nil {
		t.Fatal("expected error when Health fails in TestAIProviderConnection")
	}
	probeDial = func(ep provider.Endpoint) (provider.Client, error) {
		return &fakeProbeClient{healthErr: nil}, nil
	}
	if err := b.svc.TestAIProviderConnection(ctx, prov2.ID); err != nil {
		t.Fatalf("expected TestAIProviderConnection to succeed with healthy fakeProbeClient, got %v", err)
	}
	probeDial = origProbeDial

	// ReplaceAIProvider error branches
	if _, err := b.svc.ReplaceAIProvider(ctx, prov2.ID, ReplaceAIProviderInput{
		ExpectVersion: prov2.Version, Name: prov2.Name, ProviderKind: prov2.ProviderKind,
		BaseURL: prov2.BaseURL, ModelName: prov2.ModelName, SelectionPriority: 50,
		Configuration: map[string]any{"unknown_key": 1},
	}); err == nil {
		t.Fatal("expected error for invalid Configuration in ReplaceAIProvider")
	}
	if _, err := b.svc.ReplaceAIProvider(ctx, "99999999-9999-4999-8999-999999999999", ReplaceAIProviderInput{
		ExpectVersion: 1, Name: "x", ProviderKind: "openai_compatible",
		BaseURL: "https://api.example.com/v1", ModelName: "m", SelectionPriority: 50,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound in ReplaceAIProvider, got %v", err)
	}
	if _, err := b.svc.ReplaceAIProvider(ctx, prov2.ID, ReplaceAIProviderInput{
		ExpectVersion: prov2.Version + 99, Name: prov2.Name, ProviderKind: prov2.ProviderKind,
		BaseURL: prov2.BaseURL, ModelName: prov2.ModelName, SelectionPriority: 50,
	}); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict in ReplaceAIProvider, got %v", err)
	}
	if _, err := b.svc.ReplaceAIProvider(ctx, prov2.ID, ReplaceAIProviderInput{
		ExpectVersion: prov2.Version, Name: prov2.Name, ProviderKind: prov2.ProviderKind,
		BaseURL: "http://insecure.example.com/v1", ModelName: prov2.ModelName, SelectionPriority: 50,
	}); err == nil {
		t.Fatal("expected error for insecure BaseURL in ReplaceAIProvider")
	}
	if err := b.svc.DeleteAIProvider(ctx, prov2.ID, prov2.Version+99); !errors.Is(err, ErrConcurrent) {
		t.Fatalf("expected ErrConcurrent for stale version in DeleteAIProvider, got %v", err)
	}
	if err := b.svc.DeleteAIProvider(ctx, prov2.ID, prov2.Version); err != nil {
		t.Fatalf("expected DeleteAIProvider to succeed, got %v", err)
	}

	// 5. StartEphemeralRun deep branches (DraftID checks, rollback HMAC check, EphemeralRead pagination & Evidence)
	otherUserID := newID()
	// Grant b.flowID to otherUserID via permission_group_members so flowGranted succeeds and draft ownership check is reached
	if err := b.db.Exec(`
		INSERT INTO permission_group_members (permission_group_id, user_id)
		SELECT permission_group_id, ? FROM permission_group_flow_grants WHERE flow_id = ? LIMIT 1`,
		otherUserID, b.flowID).Error; err != nil {
		t.Fatal(err)
	}
	otherActor := Actor{UserID: otherUserID, Username: "other2"}

	agentRunner := NewAgentRunner(b.svc, b.fakeDial(func(req provider.Request) ([]byte, int, error) {
		return []byte(`{"schema_version":1,"review_run_id":"` + req.ReviewRunID + `","outcome":"complete","summary":"ok","findings":[],"tool_requests":[]}`), 200, nil
	}))
	dEph := b.createDraftWithSQL(t, "UPDATE orders SET amount = 1 WHERE id = 1;\n")
	// Wrong owner (with flow granted)
	if _, err := b.svc.StartEphemeralRun(ctx, otherActor, agentRunner, EphemeralStartInput{
		FlowID: b.flowID, DraftID: dEph.ID, SQL: []byte("UPDATE orders SET amount = 1 WHERE id = 1;\n"),
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong draft owner in StartEphemeralRun, got %v", err)
	}
	// Non-existent DraftID
	if _, err := b.svc.StartEphemeralRun(ctx, b.owner, agentRunner, EphemeralStartInput{
		FlowID: b.flowID, DraftID: "99999999-9999-4999-8999-999999999999", SQL: []byte("SELECT 1;"),
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-existent DraftID in StartEphemeralRun, got %v", err)
	}
	// Draft with drifted FlowVersionSeen (while still in 'draft' state)
	if err := b.db.Exec(`UPDATE change_drafts SET flow_version_seen = 99999 WHERE id = ?`, dEph.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := b.svc.StartEphemeralRun(ctx, b.owner, agentRunner, EphemeralStartInput{
		FlowID: b.flowID, DraftID: dEph.ID, SQL: []byte("UPDATE orders SET amount = 1 WHERE id = 1;\n"),
	}); !errors.Is(err, domain.ErrReviewOutdated) {
		t.Fatalf("expected ErrReviewOutdated when flow_version_seen drifted in StartEphemeralRun, got %v", err)
	}
	// Restore flow_version_seen and mark dEph as submitted so StartEphemeralRun rejects non-draft state
	var curFlowVer int64
	if err := b.db.Raw(`SELECT version FROM flows WHERE id = ?`, b.flowID).Scan(&curFlowVer).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.db.Exec(`UPDATE change_drafts SET flow_version_seen = ?, state = 'submitted' WHERE id = ?`, curFlowVer, dEph.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := b.svc.StartEphemeralRun(ctx, b.owner, agentRunner, EphemeralStartInput{
		FlowID: b.flowID, DraftID: dEph.ID, SQL: []byte("UPDATE orders SET amount = 1 WHERE id = 1;\n"),
	}); !errors.Is(err, domain.ErrIllegalTransition) {
		t.Fatalf("expected ErrIllegalTransition when draft state != draft in StartEphemeralRun, got %v", err)
	}

	// Ephemeral read & evidence surface
	if _, err := b.svc.GetEphemeralRunOwned(ctx, b.owner, "99999999-9999-4999-8999-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from GetEphemeralRunOwned, got %v", err)
	}
	if _, _, err := b.svc.ListEphemeralRunFindings(ctx, b.owner, "99999999-9999-4999-8999-999999999999", 10, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from ListEphemeralRunFindings, got %v", err)
	}
	if _, err := b.svc.ListEphemeralFindingEvidence(ctx, b.owner, "99999999-9999-4999-8999-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound from ListEphemeralFindingEvidence, got %v", err)
	}

	// Rollback draft HMAC check in StartEphemeralRun
	dRb := b.createDraftWithSQL(t, "UPDATE orders SET amount = 1 WHERE id = 1;\n")
	_ = b.db.Exec(`UPDATE change_drafts SET ticket_type = 'rollback' WHERE id = ?`, dRb.ID)
	// Mismatched SQL on rollback draft -> 1001 VALIDATION_FAILED
	if _, err := b.svc.StartEphemeralRun(ctx, b.owner, agentRunner, EphemeralStartInput{
		FlowID: b.flowID, DraftID: dRb.ID, SQL: []byte("UPDATE orders SET amount = 999 WHERE id = 1;\n"),
	}); err == nil {
		t.Fatal("expected error when rollback draft SQL is modified in StartEphemeralRun")
	}

	// RunRead & Evidence pagination + error branches
	_, run2ID := runEphemeralAndWait(t, b, agentRunner, "UPDATE orders SET amount = 2 WHERE id = 1;\n", true)
	if _, err := b.svc.GetRunOwned(ctx, otherActor, run2ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner in GetRunOwned, got %v", err)
	}
	if _, _, err := b.svc.ListRunFindings(ctx, otherActor, run2ID, 10, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner in ListRunFindings, got %v", err)
	}
	if _, _, err := b.svc.ListRunFindings(ctx, b.owner, run2ID, 0, "invalid-cursor"); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for invalid cursor in ListRunFindings, got %v", err)
	}

	// Seed 2 findings + 1 evidence fact + 1 raw payload on run2ID's stage snapshot to exercise pagination & reveal/copy branches
	var snap2ID, grp2ID string
	_ = b.db.Raw(`SELECT id::text FROM stage_review_snapshots WHERE review_run_id = ? LIMIT 1`, run2ID).Scan(&snap2ID)
	_ = b.db.Raw(`SELECT id::text FROM sql_fingerprint_groups WHERE review_run_id = ? LIMIT 1`, run2ID).Scan(&grp2ID)
	fID1, fID2, factID := newID(), newID(), newID()
	factBytes := []byte(`{"schema":"schema_1","table":"table_1"}`)
	fEnv, fMac, err := sealPayload(b.svc.Crypter, "evidence_facts", factID, "normalized_fact_ciphertext", factBytes)
	if err != nil {
		t.Fatal(err)
	}
	rEnv, rMac, err := sealRawEvidence(b.svc.Crypter, factID, factBytes)
	if err != nil {
		t.Fatal(err)
	}
	_ = b.db.Exec(`INSERT INTO evidence_facts (id, stage_review_id, source_kind, source_ref, normalized_fact_ciphertext, normalized_fact_nonce, normalized_fact_key_id, normalized_fact_algorithm, fact_hash, created_at) VALUES (?, ?, 'database_tool', 'tool/1', ?, ?, ?, 'aes-256-gcm', ?, now())`,
		factID, snap2ID, fEnv.Ciphertext, fEnv.Nonce, fEnv.KeyID, fMac)
	_ = b.db.Exec(`INSERT INTO evidence_raw_payloads (id, evidence_fact_id, raw_payload_ciphertext, raw_payload_nonce, raw_payload_key_id, raw_payload_algorithm, payload_hash, created_at, expires_at) VALUES (?, ?, ?, ?, ?, 'aes-256-gcm', ?, now(), now() + interval '7 days')`,
		newID(), factID, rEnv.Ciphertext, rEnv.Nonce, rEnv.KeyID, rMac)
	_ = b.db.Exec(`INSERT INTO review_findings (id, stage_review_id, fingerprint_group_id, category, severity, title, message, created_at) VALUES (?, ?, ?, 'dml_safety', 'medium', 't1', 'm1', now() - interval '2 seconds')`,
		fID1, snap2ID, grp2ID)
	_ = b.db.Exec(`INSERT INTO review_findings (id, stage_review_id, fingerprint_group_id, category, severity, title, message, created_at) VALUES (?, ?, ?, 'dml_safety', 'high', 't2', 'm2', now() - interval '1 second')`,
		fID2, snap2ID, grp2ID)
	_ = b.db.Exec(`INSERT INTO review_finding_evidence (finding_id, evidence_fact_id) VALUES (?, ?)`, fID1, factID)

	if fPage1, fNext, err := b.svc.ListRunFindings(ctx, b.owner, run2ID, 1, ""); err != nil || len(fPage1) != 1 || fNext == nil {
		t.Fatalf("expected ListRunFindings page1 with next cursor, got len=%d next=%v err=%v", len(fPage1), fNext, err)
	} else {
		_, _, _ = b.svc.ListRunFindings(ctx, b.owner, run2ID, 10, *fNext)
	}
	if _, err := b.svc.ListFindingEvidence(ctx, otherActor, fID1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner in ListFindingEvidence, got %v", err)
	}
	if evList, err := b.svc.ListFindingEvidence(ctx, b.owner, fID1); err != nil || len(evList) != 1 {
		t.Fatalf("expected 1 evidence item from ListFindingEvidence, got len=%d err=%v", len(evList), err)
	}
	if _, err := b.svc.RevealRawEvidence(ctx, otherActor, RequestMeta{}, factID, "audit"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner in RevealRawEvidence, got %v", err)
	}
	if err := b.svc.RecordEvidenceCopy(ctx, otherActor, RequestMeta{}, factID, "rev-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner in RecordEvidenceCopy, got %v", err)
	}
	if err := b.svc.RecordEvidenceCopy(ctx, b.owner, RequestMeta{}, factID, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for empty revealID in RecordEvidenceCopy, got %v", err)
	}
	if err := b.svc.RecordEvidenceCopy(ctx, b.owner, RequestMeta{}, factID, "nonexistent-reveal"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for nonexistent revealID in RecordEvidenceCopy, got %v", err)
	}
	// Corrupt payload_hash on evidence_raw_payloads -> CodeReviewSchemaInvalid
	_ = b.db.Exec(`UPDATE evidence_raw_payloads SET payload_hash = ? WHERE evidence_fact_id = ?`, strings.Repeat("0", 64), factID)
	if _, err := b.svc.RevealRawEvidence(ctx, b.owner, RequestMeta{}, factID, "audit"); err == nil {
		t.Fatal("expected error when payload_hash mismatches in RevealRawEvidence")
	}

	if _, err := b.svc.ListFindingEvidence(ctx, b.owner, "99999999-9999-4999-8999-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-existent finding in ListFindingEvidence, got %v", err)
	}
	if _, err := b.svc.RevealRawEvidence(ctx, b.owner, RequestMeta{}, "99999999-9999-4999-8999-999999999999", "audit"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-existent evidence in RevealRawEvidence, got %v", err)
	}
	if err := b.svc.RecordEvidenceCopy(ctx, b.owner, RequestMeta{}, "99999999-9999-4999-8999-999999999999", "rev-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-existent evidence in RecordEvidenceCopy, got %v", err)
	}

	// 7. Pure unit helpers across schema_binding.go, factprivacy.go, metadata_completeness.go, knowledge_scope.go, ephemeral.go, postgres_search_path_runtime.go
	if buildTokenLegend(nil, nil, nil) != nil {
		t.Fatal("expected nil legend for nil mapper")
	}
	mapper := privacy.NewRunMapper()
	schPubTok, _ := mapper.Token(privacy.KindSchema, "public")
	schSecretTok, _ := mapper.Token(privacy.KindSchema, "secret_db")
	tblOrdTok, _ := mapper.Token(privacy.KindTable, "orders")
	mysqlBind := &stageSchemaBinding{
		defensible: true,
		schemas:    map[string]bool{"public": true},
	}
	legend := buildTokenLegend(mapper, mysqlBind, []string{"orders", "orders", ""})
	if len(legend) != 2 {
		t.Fatalf("expected 2 entries in token legend, got %d", len(legend))
	}
	if (&stageSchemaBinding{}).defaultSchema() != "" || mysqlBind.defaultSchema() != "public" {
		t.Fatal("unexpected defaultSchema result")
	}
	if _, ok := (&stageSchemaBinding{}).physicalSchema("public"); ok {
		t.Fatal("expected physicalSchema false on non-defensible binding")
	}
	if _, ok := (&stageSchemaBinding{}).explicitPhysicalSchema("public"); ok {
		t.Fatal("expected explicitPhysicalSchema false on non-defensible binding")
	}
	pgBind := &stageSchemaBinding{
		defensible: true,
		schemas:    map[string]bool{"public": true},
		postgres: &frozenPostgresPathBinding{
			Version:          postgresObjectResolutionVersion,
			Complete:         true,
			CallablesSafe:    true,
			CallablesChecked: true,
			Path: FrozenPostgresSearchPath{
				Version:        postgresSearchPathSnapshotVersion,
				CurrentUser:    "yr",
				Configured:     "public",
				Explicit:       []string{"public"},
				Effective:      []string{"pg_catalog", "public"},
				CreationSchema: "public",
			},
		},
	}
	if pgBind.allowsPostgresLookupSchema("pg_catalog") || pgBind.allowsPostgresLookupSchema("pg_temp_1") || !pgBind.allowsPostgresLookupSchema("public") || pgBind.allowsPostgresLookupSchema("other") {
		t.Fatal("unexpected allowsPostgresLookupSchema results")
	}
	if stageBindingAllowsTool(nil, map[string]any{"schema": "public"}) {
		t.Fatal("expected stageBindingAllowsTool false for nil binding")
	}
	if _, ok := resolveStageBindingToolArgs(mysqlBind, map[string]any{"schema": "secret_db"}); ok {
		t.Fatal("expected resolveStageBindingToolArgs false for disallowed schema")
	}
	if _, ok := resolveStageBindingToolArgs(mysqlBind, map[string]any{"schema": "public", "table": "bad;table"}); ok {
		t.Fatal("expected resolveStageBindingToolArgs false for invalid table identifier")
	}
	if bindSchemaFactSource(nil, mysqlBind) != nil {
		t.Fatal("expected nil fact source when input source is nil")
	}
	boundInvalidPG := &schemaBoundFactSource{
		FactSource: nil,
		binding:    &stageSchemaBinding{defensible: true, postgres: &frozenPostgresPathBinding{}},
	}
	if _, err := boundInvalidPG.SafeExplain(ctx, "public", "g1"); err == nil {
		t.Fatal("expected error from SafeExplain with invalid postgres path")
	}
	if _, err := boundInvalidPG.TableMetadata(ctx, "public", "orders"); err == nil {
		t.Fatal("expected error from TableMetadata when underlying source does not implement TableMetadataSource")
	}

	// factprivacy.go branches
	if err := projectToolFactSchema(nil, nil, nil, nil); !errors.Is(err, ErrFactTokenize) {
		t.Fatalf("expected ErrFactTokenize, got %v", err)
	}
	if err := projectToolFactSchema(map[string]any{}, map[string]any{"schema": 123}, mapper, mysqlBind); !errors.Is(err, ErrFactTokenize) {
		t.Fatalf("expected ErrFactTokenize for non-string schema arg, got %v", err)
	}
	if err := projectToolFactSchema(map[string]any{}, map[string]any{"schema": "unknown_tok"}, mapper, mysqlBind); !errors.Is(err, ErrFactTokenize) {
		t.Fatalf("expected ErrFactTokenize for unknown token, got %v", err)
	}
	if err := projectToolFactSchema(map[string]any{}, map[string]any{"schema": tblOrdTok}, mapper, mysqlBind); !errors.Is(err, ErrFactTokenize) {
		t.Fatalf("expected ErrFactTokenize for non-schema token, got %v", err)
	}
	if err := projectToolFactSchema(map[string]any{}, map[string]any{"schema": schSecretTok}, mapper, mysqlBind); !errors.Is(err, ErrFactTokenize) {
		t.Fatalf("expected ErrFactTokenize for disallowed schema token, got %v", err)
	}
	if err := projectToolFactSchema(map[string]any{"schema": "wrong_phys"}, map[string]any{"schema": schPubTok}, mapper, mysqlBind); !errors.Is(err, ErrFactTokenize) {
		t.Fatalf("expected ErrFactTokenize for mismatched fact schema, got %v", err)
	}
	if err := projectToolFactSchema(map[string]any{}, map[string]any{"schema": schPubTok}, mapper, mysqlBind); err != nil {
		t.Fatalf("expected nil when fact has no schema key, got %v", err)
	}
	factWithMisc := map[string]any{
		"schema":  "public",
		"table":   "orders",
		"tables":  []any{123, "", "orders"},
		"columns": []any{"not-a-map", map[string]any{"column_name": ""}, map[string]any{"column_name": "amount"}},
		"indexes": []any{"not-a-map", map[string]any{"index_name": "", "columns": []any{"amount"}}},
	}
	if err := tokenizeToolFactWithBindings(factWithMisc, mapper, map[string]any{"schema": schPubTok, "table": tblOrdTok}); err != nil {
		t.Fatalf("expected tokenizeToolFactWithBindings to succeed, got %v", err)
	}

	// metadata_completeness.go branches
	if stageExplicitPhysicalSchemaToken(nil, nil, "") || stageExplicitPhysicalSchemaToken(mysqlBind, mapper, "unknown") || !stageExplicitPhysicalSchemaToken(mysqlBind, mapper, schPubTok) {
		t.Fatal("unexpected stageExplicitPhysicalSchemaToken result")
	}
	if metadataCollectionPresent(nil) || !metadataCollectionPresent([]map[string]any{}) || metadataCollectionPresent(123) {
		t.Fatal("unexpected metadataCollectionPresent result")
	}
	if knownToolIdentifiers(map[string]any{"schema": 123}, mapper) || knownToolIdentifiers(map[string]any{"schema": tblOrdTok}, mapper) || !knownToolIdentifiers(map[string]any{"schema": schPubTok}, mapper) {
		t.Fatal("unexpected knownToolIdentifiers result")
	}
	if !factMatchesRequestedScope("other_tool", nil, nil) || factMatchesRequestedScope("schema_metadata", map[string]any{"schema": "s1"}, map[string]any{"schema": "s2"}) {
		t.Fatal("unexpected factMatchesRequestedScope result")
	}
	mScope := newMetadataScope()
	mScope.groups["g1"] = true
	mScope.schemas[schPubTok] = true
	if mScope.allows(map[string]any{"group_id": "g2"}) || !mScope.allows(map[string]any{"group_id": "g1", "schema": schPubTok}) || !mScope.allows(map[string]any{"group_id": "g1"}) || !mScope.allows(map[string]any{"schema": schPubTok}) || !mScope.allows(map[string]any{}) {
		t.Fatal("unexpected metadataScope.allows result")
	}
	_, _, pgCompEmpty := bindPostgresGroupMetadata(nil, pgBind, mapper)
	if pgCompEmpty {
		t.Fatal("expected bindPostgresGroupMetadata false on empty groups")
	}
	_, _, pgCompKinds := bindPostgresGroupMetadata([]provider.AnonymizedGroup{
		{
			GroupID:                     "g-kinds",
			RepresentativeAnonymizedSQL: "SELECT 1",
			MetadataContextComplete:     true,
			Objects: []provider.AnonymizedObjectReference{
				{Kind: "schema", Token: schPubTok},
				{Kind: "index", Token: "idx_1"},
				{Kind: "constraint", Token: "con_1"},
				{Kind: "table", Token: tblOrdTok},
			},
		},
		{
			GroupID:                     "g-no-obj",
			RepresentativeAnonymizedSQL: "SELECT 1",
			MetadataContextComplete:     true,
		},
	}, pgBind, mapper)
	if pgCompKinds {
		t.Fatal("expected bindPostgresGroupMetadata incomplete when schema/index/constraint objects present")
	}

	// knowledge_scope.go branches
	if _, ok, _ := resolveKnowledgeScope("ds-1", nil, nil, nil); ok {
		t.Fatal("expected resolveKnowledgeScope false for nil binding")
	}
	_, _, _ = resolveKnowledgeScope("ds-1", []provider.AnonymizedGroup{
		{
			GroupID:                     "g1",
			RepresentativeAnonymizedSQL: "SELECT 1",
			MetadataContextComplete:     true,
			Objects: []provider.AnonymizedObjectReference{
				{Kind: "schema", Token: "unknown_tok"},
				{Kind: "schema", Token: schSecretTok},
				{Kind: "schema", Token: schPubTok},
				{Kind: "table", Token: "unknown_tbl"},
				{Kind: "table", Token: tblOrdTok, SchemaToken: schSecretTok},
				{Kind: "table", Token: tblOrdTok, SchemaToken: schPubTok},
				{Kind: "table", Token: tblOrdTok},
			},
		},
	}, mysqlBind, mapper)
	_, _, _ = resolveKnowledgeScope("ds-1", []provider.AnonymizedGroup{
		{
			GroupID:                     "g-empty-obj",
			RepresentativeAnonymizedSQL: "SELECT 1",
			MetadataContextComplete:     true,
		},
	}, mysqlBind, mapper)
	_, _, _ = resolveKnowledgeScope("ds-1", []provider.AnonymizedGroup{
		{
			GroupID:                     "g-pg",
			RepresentativeAnonymizedSQL: "SELECT 1",
			MetadataContextComplete:     true,
			Objects: []provider.AnonymizedObjectReference{
				{Kind: "schema", Token: "unknown_tok"},
				{Kind: "schema", Token: schPubTok},
				{Kind: "table", Token: "unknown_tbl"},
				{Kind: "table", Token: tblOrdTok},
			},
		},
	}, pgBind, mapper)
	var touchedSchemas []knowledge.TouchedSchema
	appendTouchedSchema(&touchedSchemas, knowledge.TouchedSchema{Name: "public", CaseSensitive: false})
	appendTouchedSchema(&touchedSchemas, knowledge.TouchedSchema{Name: "public", CaseSensitive: false})
	if len(touchedSchemas) != 1 {
		t.Fatalf("expected duplicate case-insensitive schema to be deduplicated, got %d", len(touchedSchemas))
	}

	// ephemeral.go store branches
	ephStore := NewEphemeralStore(0)
	if ephStore.TTL() != 30*time.Minute {
		t.Fatalf("expected default 30m TTL, got %v", ephStore.TTL())
	}
	if ephStore.Get("missing", "u1") != nil || ephStore.Take("missing", "u1") != nil {
		t.Fatal("expected nil from Get/Take on missing run")
	}
	expiredRun := &EphemeralRun{
		ID:          "exp-1",
		OwnerUserID: "u1",
		state:       domain.RunStateFailed,
		expiresAt:   time.Now().Add(-time.Minute),
	}
	ephStore.put(expiredRun)
	ephStore.mu.Lock()
	ephStore.idem["old-idem"] = ephemeralIdemEntry{RunID: "exp-1", CreatedAt: time.Now().Add(-time.Hour)}
	ephStore.mu.Unlock()
	if ephStore.Get("exp-1", "u2") != nil || ephStore.Get("exp-1", "u1") != nil {
		t.Fatal("expected nil from Get on wrong owner or expired run")
	}
	if ephStore.Take("exp-1", "u2") != nil || ephStore.Take("exp-1", "u1") != nil {
		t.Fatal("expected nil from Take on wrong owner or expired run")
	}
	ephStore.sweepNow(time.Now())

	// postgres_search_path_runtime.go edge branches
	if baseMap, err := b.svc.resolvePostgresRelationBaselines(ctx, frozenDatasourceTarget{}, FrozenPostgresSearchPath{}, nil); err != nil || len(baseMap) != 0 {
		t.Fatalf("expected empty baseline map for nil relations, got %v, %v", baseMap, err)
	}
	if callRes, err := b.svc.resolvePostgresCallables(ctx, frozenDatasourceTarget{}, FrozenPostgresSearchPath{}, nil); err != nil || callRes != nil {
		t.Fatalf("expected nil callables for empty requests, got %v, %v", callRes, err)
	}
	if _, err := b.svc.freezePostgresStageBinding(ctx, frozenDatasourceTarget{CompatibilityMode: "mysql"}, nil, nil); !errors.Is(err, ErrFactSourceUnavailable) {
		t.Fatalf("expected ErrFactSourceUnavailable for non-postgres target, got %v", err)
	}
	if b.svc.probeIdentityMatchesTarget(ctx, datasourceTargetRow{}, frozenDatasourceTarget{}, nil) {
		t.Fatal("expected probeIdentityMatchesTarget false when seam identity does not match empty target")
	}

	// service.go and postgres_search_path.go additional validation branches
	if _, err := NewServices(nil, nil, nil, nil); err == nil {
		t.Fatal("expected error from NewServices with nil dependencies")
	}
	b.svc.SetEphemeralStore(b.svc.Ephemeral)
	vPath := pgBind.postgres.Path
	if validFrozenPostgresCallables(frozenPostgresPathBinding{CallablesSafe: true, CallablesChecked: false}) ||
		validFrozenPostgresCallables(frozenPostgresPathBinding{CallablesChecked: false, Callables: map[string]frozenPostgresCallable{"fn:f": {}}}) ||
		validFrozenPostgresCallables(frozenPostgresPathBinding{CallablesChecked: true, CallablesRequested: []string{"a"}}) ||
		validFrozenPostgresCallables(frozenPostgresPathBinding{CallablesChecked: true, CallablesRequested: []string{"a", "a"}, Callables: map[string]frozenPostgresCallable{"a": {}, "b": {}}}) ||
		validFrozenPostgresCallables(frozenPostgresPathBinding{Path: vPath, CallablesChecked: true, CallablesRequested: []string{"bad"}, Callables: map[string]frozenPostgresCallable{"bad": {Kind: "invalid", Name: "f"}}}) ||
		validFrozenPostgresCallables(frozenPostgresPathBinding{Path: vPath, CallablesChecked: true, CallablesRequested: []string{"function:f"}, Callables: map[string]frozenPostgresCallable{"function:f": {Kind: "function", Name: "f", Winners: []frozenPostgresCallableWinner{{Schema: "bad;id"}}}}}) ||
		validFrozenPostgresCallables(frozenPostgresPathBinding{Path: vPath, CallablesChecked: true, CallablesRequested: []string{"function:f"}, Callables: map[string]frozenPostgresCallable{"function:f": {Kind: "function", Name: "f", Winners: []frozenPostgresCallableWinner{{Schema: "pg_catalog", PgCatalog: true, Signature: "f()", ResultType: "int4", OID: 1}, {Schema: "pg_catalog", PgCatalog: true, Signature: "f()", ResultType: "int4", OID: 2}}}}}) {
		t.Fatal("expected validFrozenPostgresCallables false on invalid callable snapshots")
	}
	if validPostgresBaseline(vPath, frozenPostgresBaselineRelation{PresentBySchema: map[string]string{"unknown": "table"}}) ||
		validPostgresBaseline(vPath, frozenPostgresBaselineRelation{PresentBySchema: map[string]string{"public": "table"}, OIDBySchema: map[string]uint32{}}) ||
		validPostgresBaseline(vPath, frozenPostgresBaselineRelation{PresentBySchema: map[string]string{"public": "table"}, OIDBySchema: map[string]uint32{"other": 1}}) {
		t.Fatal("expected validPostgresBaseline false on invalid baseline")
	}
	if _, err := withFrozenPostgresBinding(nil, frozenPostgresPathBinding{}); err == nil {
		t.Fatal("expected error from withFrozenPostgresBinding on empty binding")
	}
	if _, err := withFrozenPostgresBinding(nil, frozenPostgresPathBinding{Version: postgresObjectResolutionVersion, Path: vPath, CallablesSafe: true, CallablesChecked: false}); err == nil {
		t.Fatal("expected error from withFrozenPostgresBinding on invalid callables")
	}
	if _, ok := DecodeFrozenPostgresReviewContext([]byte("not-json")); ok {
		t.Fatal("expected DecodeFrozenPostgresReviewContext false on invalid JSON")
	}
}
