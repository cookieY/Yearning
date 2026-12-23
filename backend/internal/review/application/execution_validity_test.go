package application

import (
	"context"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
)

func TestExecutionValidityFindingLocalizedAndEvidenceBound(t *testing.T) {
	for _, locale := range []string{"zh-CN", "en-US"} {
		v := PreconditionViolation{Ordinal: 3, Object: fingerprint.ValidityObject{Kind: fingerprint.ValidityObjectTable, Token: "table_7"}, Required: fingerprint.ValidityRequirementPresent, Observed: ValidityFactAbsent, EvidenceIDs: []string{"fact-1"}}
		finding := executionValidityFinding(v, "group-2", locale)
		if finding.severity != domain.SeverityCritical || finding.groupID != "group-2" || finding.category != "correctness" || len(finding.evidence) != 1 || finding.evidence[0] != "fact-1" {
			t.Fatalf("incorrect Critical proof binding: %+v", finding)
		}
		if !strings.Contains(finding.message, "table_7") || !strings.Contains(finding.message, "3") {
			t.Fatalf("missing anonymous location: %+v", finding)
		}
		// Owner ruling 2026-10-30: the title must state the concrete defect
		// (object + observed state + statement that cannot execute), not the
		// abstract "prerequisite not met" label.
		if locale == "zh-CN" {
			if !strings.Contains(finding.title, "\u5bf9\u8c61 table_7 \u4e0d\u5b58\u5728") || !strings.Contains(finding.title, "\u7b2c 3 \u6761\u8bed\u53e5\u65e0\u6cd5\u6267\u884c") {
				t.Fatalf("Chinese title not concrete: %s", finding.title)
			}
			if !strings.Contains(finding.message, "\u4e0d\u5b58\u5728") || strings.Contains(finding.message, "absent") {
				t.Fatalf("Chinese prose not localized: %s", finding.message)
			}
		} else if !strings.Contains(finding.title, "Object table_7 does not exist") || !strings.Contains(finding.title, "statement 3 cannot execute") {
			t.Fatalf("English title not concrete: %+v", finding)
		} else if !strings.Contains(finding.message, "absent") {
			t.Fatalf("English prose not localized: %+v", finding)
		}
		finding.evidence[0] = "changed"
		if v.EvidenceIDs[0] != "fact-1" {
			t.Fatal("finding mutated input proof")
		}
	}
}

func TestEvaluateValidityProgram_PGUpdateBoolCurrentTimestampAndTimestamptz(t *testing.T) {
	t.Parallel()
	engine, err := fingerprint.NewEngine(perfTestSigner{key: []byte("0123456789abcdef0123456789abcdef")}, fingerprint.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mapper := privacy.NewRunMapper()
	pgProfile := fingerprint.Profile{Engine: "postgresql", Mode: "postgresql"}
	sql := `UPDATE app.orders SET record_enabled = false, updated_at = CURRENT_TIMESTAMP, created_at = TIMESTAMPTZ '2026-01-01 00:00:00+00' WHERE id = 1`
	res, err := engine.Analyze(pgProfile, []byte(sql), mapper)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if res.Quality != fingerprint.QualityExact || !res.Validity.Complete {
		t.Fatalf("unexpected quality=%q validity=%+v", res.Quality, res.Validity)
	}
	schemaTok, err := mapper.Token(privacy.KindSchema, "app")
	if err != nil {
		t.Fatal(err)
	}
	tableTok, err := mapper.Token(privacy.KindTable, "orders")
	if err != nil {
		t.Fatal(err)
	}
	colTokens := make([]any, 0, 4)
	for _, col := range []string{"id", "record_enabled", "updated_at", "created_at"} {
		tok, err := mapper.Token(privacy.KindColumn, col)
		if err != nil {
			t.Fatal(err)
		}
		colTokens = append(colTokens, map[string]any{"column_name": tok})
	}
	binding := &stageSchemaBinding{
		defensible: true,
		schemas:    map[string]bool{"app": true},
		postgres: &frozenPostgresPathBinding{
			Version:       postgresObjectResolutionVersion,
			Path:          testPostgresPath(),
			Complete:      true,
			CallablesSafe: true,
			UniformRelations: map[string]frozenPostgresObjectBinding{
				tableTok: {TableName: "orders", Schema: "app", Kind: "table", OID: 1001, Present: true, Explicit: true, Supported: true},
			},
		},
	}
	refs := []provider.NormalizedEvidenceRef{
		{
			EvidenceID: "ev-orders",
			FactKind:   tool.NameSchemaMetadata,
			Fact: map[string]any{
				"schema":              schemaTok,
				"table":               tableTok,
				"existence":           "present",
				"metadata_complete":   true,
				"fact_schema_version": tool.FactSchemaVersion,
				"columns":             colTokens,
			},
		},
	}
	result, findings, _, err := evaluateValidityProgram(
		context.Background(),
		ValidityProgram{
			Complete:   true,
			Statements: []StatementValidityAtOrdinal{{Ordinal: 1, Facts: res.Validity}},
		},
		map[int32]string{1: "g1"},
		binding,
		mapper,
		"postgresql",
		"en-US",
		refs,
	)
	if err != nil {
		t.Fatalf("evaluateValidityProgram: %v", err)
	}
	if result.Status != ValidityValid || len(findings) != 0 {
		t.Fatalf("got status=%q findings=%+v, want valid with 0 findings", result.Status, findings)
	}
}

func TestEvaluateValidityMySQLAlterDropThenAddSameIndex(t *testing.T) {
	t.Parallel()
	engine, err := fingerprint.NewEngine(perfTestSigner{key: []byte("0123456789abcdef0123456789abcdef")}, fingerprint.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mapper := privacy.NewRunMapper()
	sql := "ALTER TABLE `demo_table` DROP INDEX `uk_demo`, ADD UNIQUE INDEX `uk_demo` (`col_a`, `col_b`, `col_c`, `col_d`, `col_e`)"
	res, err := engine.Analyze(fingerprint.Profile{Engine: "mysql", Mode: "mysql"}, []byte(sql), mapper)
	if err != nil {
		t.Fatalf("Analyze: %v", err)
	}
	if res.Quality != fingerprint.QualityExact || !res.Validity.Complete {
		t.Fatalf("unexpected quality=%q validity=%+v", res.Quality, res.Validity)
	}
	facts := ValidityFactIndex{}
	markPresent := func(object fingerprint.ValidityObject) {
		if object.Token == "" {
			return
		}
		facts[object] = ValidityObjectFact{State: ValidityFactPresent, Complete: true, EvidenceIDs: []string{"ev-" + object.Token}}
	}
	for _, requirement := range res.Validity.Requirements {
		markPresent(requirement.Object)
	}
	for _, effect := range res.Validity.Effects {
		markPresent(effect.Object)
		if effect.Replacement != nil {
			markPresent(*effect.Replacement)
		}
	}
	result, err := NewPreconditionEvaluator().Evaluate(context.Background(), ValidityInput{
		Engine:  "mysql",
		Program: ValidityProgram{Complete: true, Statements: []StatementValidityAtOrdinal{{Ordinal: 1, Facts: res.Validity}}},
		Facts:   facts,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if result.Status != ValidityValid || len(result.Violations) != 0 {
		t.Fatalf("drop then add same unique index = %+v, want valid", result)
	}
}
