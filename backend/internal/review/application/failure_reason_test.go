package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/crypto"
	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/platform/addrguard"
	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type stubCatalogFactSource struct {
	tool.FactSource
	catalog database.PolicyCatalog
	err     error
}

func (s *stubCatalogFactSource) PolicyCatalog(context.Context, []string) (database.PolicyCatalog, error) {
	if s.err != nil {
		return database.PolicyCatalog{}, s.err
	}
	return s.catalog, nil
}

func TestCompileStagePolicyWithCatalogClassifiesFailureReasonsWithoutLeak(t *testing.T) {
	mapper := privacy.NewRunMapper()
	validSkills := []agent.SkillInjection{{
		ToolID:        "custom.rule",
		Name:          "custom.rule",
		KnowledgeText: "Keep transactions bounded.",
		FindingKey:    "custom.rule",
	}}
	snap := &persistence.StageReviewSnapshotModel{
		ID:            "snap-1",
		DatasourceID:  "ds-1",
		StagePosition: 1,
	}
	target := frozenDatasourceTarget{
		DatasourceID: "ds-1",
		DatabaseName: "secret_db",
	}

	okCatalog := database.PolicyCatalog{
		SchemaCount: 1,
		Identifiers: []database.PolicyCatalogIdentifier{
			{Kind: database.PolicyCatalogSchema, Schema: "secret_db", Name: "secret_db"},
			{Kind: database.PolicyCatalogTable, Schema: "secret_db", Name: "secret_orders"},
		},
	}

	cases := []struct {
		name       string
		binding    *stageSchemaBinding
		skills     []agent.SkillInjection
		sourceFn   func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error)
		wantReason string
	}{
		{
			name:       "datasource database required",
			binding:    &stageSchemaBinding{defensible: false, unavailableReason: "datasource_database_required"},
			skills:     validSkills,
			wantReason: "datasource_database_required",
		},
		{
			name:       "postgres search path unavailable",
			binding:    &stageSchemaBinding{defensible: false, unavailableReason: "postgres_search_path_unavailable"},
			skills:     validSkills,
			wantReason: "postgres_search_path_unavailable",
		},
		{
			name:    "review credential missing",
			binding: bindingOf("secret_db"),
			skills:  validSkills,
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return nil, nil, fmt.Errorf("%w: %w", ErrFactSourceUnavailable, ErrReviewCredentialMissing)
			},
			wantReason: "review_credential_missing",
		},
		{
			name:    "datasource identity changed",
			binding: bindingOf("secret_db"),
			skills:  validSkills,
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return nil, nil, ErrFactSourceIdentityChanged
			},
			wantReason: "datasource_identity_changed",
		},
		{
			name:    "datasource unreachable",
			binding: bindingOf("secret_db"),
			skills:  validSkills,
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return nil, nil, errors.New("dial tcp 10.0.0.5:3306: i/o timeout")
			},
			wantReason: "datasource_unreachable",
		},
		{
			name:    "catalog permission denied",
			binding: bindingOf("secret_db"),
			skills:  validSkills,
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return &stubCatalogFactSource{err: database.ErrMetadataVisibilityUnproven}, nil, nil
			},
			wantReason: "catalog_permission_denied",
		},
		{
			name:    "catalog schema missing",
			binding: bindingOf("secret_db"),
			skills:  validSkills,
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return &stubCatalogFactSource{err: database.ErrPolicyCatalogSchemaUnavailable}, nil, nil
			},
			wantReason: "catalog_schema_missing",
		},
		{
			name:    "catalog too large",
			binding: bindingOf("secret_db"),
			skills:  validSkills,
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return &stubCatalogFactSource{err: database.ErrPolicyCatalogTooLarge}, nil, nil
			},
			wantReason: "catalog_too_large",
		},
		{
			name:    "catalog read failed",
			binding: bindingOf("secret_db"),
			skills:  validSkills,
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return &stubCatalogFactSource{err: database.ErrPolicyCatalogUnavailable}, nil, nil
			},
			wantReason: "catalog_read_failed",
		},
		{
			name:    "catalog validation failed",
			binding: bindingOf("secret_db"),
			skills:  validSkills,
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return &stubCatalogFactSource{catalog: database.PolicyCatalog{SchemaCount: 2}}, nil, nil
			},
			wantReason: "catalog_validation_failed",
		},
		{
			name:    "policy privacy conflict",
			binding: bindingOf("secret_db"),
			skills: []agent.SkillInjection{{
				ToolID:        "custom.leak",
				Name:          "custom.leak",
				KnowledgeText: "Always verify secret_orders before altering rows.",
				FindingKey:    "custom.leak",
			}},
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return &stubCatalogFactSource{catalog: okCatalog}, nil, nil
			},
			wantReason: "policy_privacy_conflict",
		},
		{
			name:    "policy parameter invalid",
			binding: bindingOf("secret_db"),
			skills: []agent.SkillInjection{{
				ToolID:        "custom.badparam",
				Name:          "custom.badparam",
				KnowledgeText: "Limit rows to {{missing_param}}.",
				FindingKey:    "custom.badparam",
			}},
			sourceFn: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return &stubCatalogFactSource{catalog: okCatalog}, nil, nil
			},
			wantReason: "policy_parameter_invalid",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sourceFn := tc.sourceFn
			if sourceFn == nil {
				sourceFn = func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
					return &stubCatalogFactSource{catalog: okCatalog}, nil, nil
				}
			}
			runner := &AgentRunner{deps: AgentDeps{FactSourceFor: sourceFn}}
			_, _, err := runner.compileStagePolicyWithCatalog(
				context.Background(), snap, target, "run-1", tc.skills, nil, mapper, tc.binding, newMetadataScope(),
			)
			if !errors.Is(err, ErrPolicyPrivacy) {
				t.Fatalf("expected errors.Is(err, ErrPolicyPrivacy), got %v", err)
			}
			if gotCode := failureCodeOf(err); gotCode != domain.CodeReviewCoverageIncomp {
				t.Fatalf("failureCodeOf(err) = %d, want %d", gotCode, domain.CodeReviewCoverageIncomp)
			}
			if gotReason := failureNameOf(err); gotReason != tc.wantReason {
				t.Fatalf("failureNameOf(err) = %q, want %q", gotReason, tc.wantReason)
			}
			cov := coverageFailureOf(err)
			if cov.Code != domain.CodeReviewCoverageIncomp || cov.Name != tc.wantReason {
				t.Fatalf("coverageFailureOf(err) = %+v, want Code=2007 Name=%q", cov, tc.wantReason)
			}
			errText := err.Error()
			for _, secret := range []string{"secret_db", "secret_orders", "10.0.0.5"} {
				if strings.Contains(errText, secret) {
					t.Fatalf("error string leaked sensitive identifier %q: %s", secret, errText)
				}
			}
		})
	}
}

func TestResolvePostgresAndMySQLStageBindings(t *testing.T) {
	crypter := newSealTestCrypter(t)
	for _, tc := range []struct {
		name string
		cryp *crypto.Crypter
		snap *persistence.StageReviewSnapshotModel
	}{
		{name: "postgres missing snapshot", snap: nil},
		{name: "postgres nil crypter", snap: &persistence.StageReviewSnapshotModel{StagePosition: 1}},
		{name: "postgres invalid envelope", cryp: crypter, snap: &persistence.StageReviewSnapshotModel{StagePosition: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := resolvePostgresStageBinding(tc.cryp, "run-1", frozenFlowStageRow{
				Position: 1, CompatibilityMode: "postgresql",
			}, tc.snap)
			if binding == nil || binding.defensible || binding.postgres != nil || binding.unavailableReason != "postgres_search_path_unavailable" {
				t.Fatalf("unexpected binding: %+v", binding)
			}
		})
	}

	for _, tc := range []struct {
		name    string
		db      *string
		wantOK  bool
		wantErr string
	}{
		{name: "mysql nil database", db: nil, wantErr: "datasource_database_required"},
		{name: "mysql empty database", db: ptrString(""), wantErr: "datasource_database_required"},
		{name: "mysql invalid identifier", db: ptrString("bad db!"), wantErr: "datasource_database_required"},
		{name: "mysql valid database", db: ptrString("app_db"), wantOK: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binding := resolveMySQLStageBinding(frozenFlowStageRow{
				Position: 1, CompatibilityMode: "mysql", DatabaseName: tc.db,
			}, "", nil, nil)
			if tc.wantOK {
				if !binding.defensible || !binding.schemas["app_db"] {
					t.Fatalf("expected defensible binding for app_db, got %+v", binding)
				}
				return
			}
			if binding.defensible || binding.unavailableReason != tc.wantErr {
				t.Fatalf("got %+v, want unavailableReason=%q", binding, tc.wantErr)
			}
		})
	}
}

func TestStageEvidenceStoreFinalSnapshotPropagatesIncompleteReason(t *testing.T) {
	store := &stageEvidenceStore{
		evidenceIncomplete: true,
		incompleteReason:   "review_credential_missing",
	}
	_, _, _, incomplete, reason := store.finalSnapshot()
	if !incomplete || reason != "review_credential_missing" {
		t.Fatalf("got incomplete=%v reason=%q, want true/review_credential_missing", incomplete, reason)
	}
}

func TestResolvePostgresStageBinding_PartialSafePathAuthorizesPolicyCatalogOnly(t *testing.T) {
	crypter := newSealTestCrypter(t)
	ctxVal, err := withFrozenPostgresBinding(map[string]any{}, frozenPostgresPathBinding{
		Version: postgresObjectResolutionVersion,
		Path: FrozenPostgresSearchPath{
			Version:        postgresSearchPathSnapshotVersion,
			CurrentUser:    "yr",
			Configured:     "public",
			Explicit:       []string{"public"},
			Effective:      []string{"pg_catalog", "public"},
			CreationSchema: "public",
		},
		Complete:         false,
		CallablesChecked: true,
		CallablesSafe:    true,
		ExplicitSchemas:  []string{"demo"},
		Baseline:         map[string]frozenPostgresBaselineRelation{},
		Relations:        map[string]frozenPostgresObjectBinding{},
	})
	if err != nil {
		t.Fatalf("withFrozenPostgresBinding: %v", err)
	}
	env, err := sealStageReviewContext(crypter, "run-view", 1, ctxVal)
	if err != nil {
		t.Fatalf("sealStageReviewContext: %v", err)
	}
	binding := resolvePostgresStageBinding(crypter, "run-view", frozenFlowStageRow{
		Position: 1, CompatibilityMode: "postgresql",
	}, &persistence.StageReviewSnapshotModel{
		StagePosition:               1,
		NormalizedContextCiphertext: env.Ciphertext,
		NormalizedContextNonce:      env.Nonce,
		NormalizedContextKeyID:      env.KeyID,
		NormalizedContextAlgorithm:  env.Algorithm,
	})
	if binding.defensible || binding.postgres != nil {
		t.Fatalf("partial binding must remain non-defensible for validity/execution: %+v", binding)
	}
	schemas, err := policyCatalogAuthorizedSchemas(binding)
	if err != nil {
		t.Fatalf("policyCatalogAuthorizedSchemas: %v", err)
	}
	if fmt.Sprint(schemas) != "[demo public]" {
		t.Fatalf("authorized schemas = %v, want [demo public]", schemas)
	}

	// Out-of-scope or unsafe callables must still fail closed.
	unsafeCtx, err := withFrozenPostgresBinding(map[string]any{
		stagePostgresSearchPathStatusKey: "sql_schema_out_of_scope",
	}, frozenPostgresPathBinding{
		Version: postgresObjectResolutionVersion,
		Path: FrozenPostgresSearchPath{
			Version:        postgresSearchPathSnapshotVersion,
			CurrentUser:    "yr",
			Configured:     "public",
			Explicit:       []string{"public"},
			Effective:      []string{"pg_catalog", "public"},
			CreationSchema: "public",
		},
		Complete:         false,
		CallablesChecked: true,
		CallablesSafe:    true,
		Baseline:         map[string]frozenPostgresBaselineRelation{},
		Relations:        map[string]frozenPostgresObjectBinding{},
	})
	if err != nil {
		t.Fatalf("withFrozenPostgresBinding(unsafe): %v", err)
	}
	unsafeEnv, err := sealStageReviewContext(crypter, "run-unsafe", 1, unsafeCtx)
	if err != nil {
		t.Fatalf("sealStageReviewContext(unsafe): %v", err)
	}
	unsafeBinding := resolvePostgresStageBinding(crypter, "run-unsafe", frozenFlowStageRow{
		Position: 1, CompatibilityMode: "postgresql",
	}, &persistence.StageReviewSnapshotModel{
		StagePosition:               1,
		NormalizedContextCiphertext: unsafeEnv.Ciphertext,
		NormalizedContextNonce:      unsafeEnv.Nonce,
		NormalizedContextKeyID:      unsafeEnv.KeyID,
		NormalizedContextAlgorithm:  unsafeEnv.Algorithm,
	})
	if _, err := policyCatalogAuthorizedSchemas(unsafeBinding); !errors.Is(err, ErrPolicyPrivacy) {
		t.Fatalf("expected ErrPolicyPrivacy for out-of-scope binding, got %v", err)
	}
}

func ptrString(s string) *string { return &s }

func TestStageOutcomeConvergenceSoftToolRejectVsBlockingFinding(t *testing.T) {
	t.Run("rejected model tool call without blocking finding stays partial", func(t *testing.T) {
		out := &stageOutcome{
			outcome:            "complete",
			evidenceIncomplete: true,
			incompleteReason:   "tool_execution_failed",
		}
		finalizeStageOutcomeConvergence(out)
		if out.outcome != "partial" || !out.evidenceIncomplete || out.incompleteReason != "tool_execution_failed" {
			t.Fatalf("got %+v, want partial/evidenceIncomplete/tool_execution_failed", out)
		}
	})

	t.Run("rejected model tool call with critical blocking rule resolves to blocked complete", func(t *testing.T) {
		out := &stageOutcome{
			outcome:            "complete",
			evidenceIncomplete: true,
			incompleteReason:   "tool_execution_failed",
			findings: []mappedFinding{
				{cause: "policy_finding", groupID: "g1", severity: domain.SeverityCritical},
			},
		}
		finalizeStageOutcomeConvergence(out)
		if out.outcome != "complete" || out.evidenceIncomplete || out.incompleteReason != "" {
			t.Fatalf("got %+v, want complete with cleared incomplete markers", out)
		}
	})

	t.Run("hard evidence incomplete stays partial even with blocking finding", func(t *testing.T) {
		out := &stageOutcome{
			outcome:                "complete",
			evidenceIncomplete:     true,
			hardEvidenceIncomplete: true,
			incompleteReason:       "review_credential_missing",
			findings: []mappedFinding{
				{cause: "policy_finding", groupID: "g1", severity: domain.SeverityCritical},
			},
		}
		finalizeStageOutcomeConvergence(out)
		if out.outcome != "partial" || !out.evidenceIncomplete || out.incompleteReason != "review_credential_missing" {
			t.Fatalf("got %+v, want partial with hard incomplete reason preserved", out)
		}
	})

	t.Run("proven invalid execution overrides subsequent tool hard failure to complete block", func(t *testing.T) {
		out := &stageOutcome{
			outcome:                "partial",
			evidenceIncomplete:     true,
			toolExecHardIncomplete: true,
			incompleteReason:       "tool_execution_failed",
			provenInvalidExecution: true,
			findings: []mappedFinding{
				{cause: "proven_invalid_execution", groupID: "g1", severity: domain.SeverityCritical},
			},
		}
		finalizeStageOutcomeConvergence(out)
		if out.outcome != "complete" || out.evidenceIncomplete || out.hardEvidenceIncomplete || out.toolExecHardIncomplete || out.incompleteReason != "" {
			t.Fatalf("got %+v, want complete with cleared incomplete markers", out)
		}
	})

	t.Run("proven invalid execution does not override non-tool coverage_incomplete hard gap", func(t *testing.T) {
		out := &stageOutcome{
			outcome:                "complete",
			evidenceIncomplete:     true,
			hardEvidenceIncomplete: true,
			incompleteReason:       "coverage_incomplete",
			provenInvalidExecution: true,
			findings: []mappedFinding{
				{cause: "proven_invalid_execution", groupID: "g1", severity: domain.SeverityCritical},
			},
		}
		finalizeStageOutcomeConvergence(out)
		if out.outcome != "partial" || !out.evidenceIncomplete || !out.hardEvidenceIncomplete || out.incompleteReason != "coverage_incomplete" {
			t.Fatalf("got %+v, want partial hold with coverage_incomplete preserved", out)
		}
	})

	t.Run("existing table tool execution failure stays partial hold even with policy finding", func(t *testing.T) {
		out := &stageOutcome{
			outcome:                "complete",
			evidenceIncomplete:     true,
			toolExecHardIncomplete: true,
			incompleteReason:       "tool_execution_failed",
			findings: []mappedFinding{
				{cause: "policy_finding", groupID: "g1", severity: domain.SeverityCritical},
			},
		}
		finalizeStageOutcomeConvergence(out)
		if out.outcome != "partial" || !out.evidenceIncomplete || !out.toolExecHardIncomplete || out.incompleteReason != "tool_execution_failed" {
			t.Fatalf("got %+v, want partial hold with tool_execution_failed preserved", out)
		}
	})

	t.Run("existing table incomplete index metadata stays partial hold even with policy finding", func(t *testing.T) {
		out := &stageOutcome{
			outcome:                "complete",
			evidenceIncomplete:     true,
			hardEvidenceIncomplete: true,
			incompleteReason:       "coverage_incomplete",
			findings: []mappedFinding{
				{cause: "policy_finding", groupID: "g1", severity: domain.SeverityCritical},
			},
		}
		finalizeStageOutcomeConvergence(out)
		if out.outcome != "partial" || !out.evidenceIncomplete || !out.hardEvidenceIncomplete || out.incompleteReason != "coverage_incomplete" {
			t.Fatalf("got %+v, want partial hold with coverage_incomplete preserved", out)
		}
	})
}

func TestValidateToolCallScopeHardVsSoftReject(t *testing.T) {
	mapper := privacy.NewRunMapper()
	shopTok, err := mapper.Token(privacy.KindSchema, "shop")
	if err != nil {
		t.Fatal(err)
	}
	otherTok, err := mapper.Token(privacy.KindSchema, "other")
	if err != nil {
		t.Fatal(err)
	}
	binding := bindingOf("shop")
	scope := newMetadataScope()
	scope.schemas[shopTok] = true
	scope.groups["g-ddl"] = true
	scope.ddlGroups["g-ddl"] = true
	reg := tool.NewRegistry()

	outOfScope := validateToolCallScope(binding, mapper, scope, reg, tool.NameSafeExplain, map[string]any{
		"schema": otherTok, "group_id": "g-ddl",
	}, true)
	if outOfScope.valid || !outOfScope.hardReject {
		t.Fatalf("out-of-scope call = %+v, want valid=false hardReject=true", outOfScope)
	}

	ddlSoft := validateToolCallScope(binding, mapper, scope, reg, tool.NameSafeExplain, map[string]any{
		"schema": shopTok, "group_id": "g-ddl",
	}, true)
	if ddlSoft.valid || ddlSoft.hardReject {
		t.Fatalf("ddl safe_explain = %+v, want valid=false hardReject=false", ddlSoft)
	}

	missingArgSoft := validateToolCallScope(binding, mapper, scope, reg, tool.NameSchemaMetadata, map[string]any{
		"schema": shopTok,
	}, true)
	if missingArgSoft.valid || missingArgSoft.hardReject {
		t.Fatalf("missing required arg on allowed schema = %+v, want valid=false hardReject=false", missingArgSoft)
	}

	nonTableSoft := validateToolCallScope(binding, mapper, scope, reg, tool.NameSchemaMetadata, map[string]any{
		"schema": shopTok,
	}, false)
	if nonTableSoft.valid || nonTableSoft.hardReject {
		t.Fatalf("schema-only non-table tool call on allowed schema = %+v, want valid=false hardReject=false", nonTableSoft)
	}

	nonTableIdxSoft := validateToolCallScope(binding, mapper, scope, reg, tool.NameIndexMetadata, map[string]any{
		"schema": shopTok,
	}, false)
	if nonTableIdxSoft.valid || nonTableIdxSoft.hardReject {
		t.Fatalf("schema-only index_metadata call on allowed schema = %+v, want valid=false hardReject=false", nonTableIdxSoft)
	}

	nonTableOutOfScope := validateToolCallScope(binding, mapper, scope, reg, tool.NameSchemaMetadata, map[string]any{
		"schema": otherTok,
	}, false)
	if nonTableOutOfScope.valid || !nonTableOutOfScope.hardReject {
		t.Fatalf("schema-only tool call on out-of-scope schema = %+v, want valid=false hardReject=true", nonTableOutOfScope)
	}

	tableScope := newMetadataScope()
	tableScope.schemas[shopTok] = true
	tableScope.objects[shopTok] = map[string]bool{"tbl_1": true}
	tableScopeReject := validateToolCallScope(binding, mapper, tableScope, reg, tool.NameSchemaMetadata, map[string]any{
		"schema": shopTok,
	}, false)
	if tableScopeReject.valid || !tableScopeReject.hardReject {
		t.Fatalf("unknown table on table-bearing scope = %+v, want valid=false hardReject=true", tableScopeReject)
	}
}

func TestStageEvidenceStoreSANNonTableToolSoftReject(t *testing.T) {
	mapper := privacy.NewRunMapper()
	shopTok, err := mapper.Token(privacy.KindSchema, "shop")
	if err != nil {
		t.Fatal(err)
	}
	scope := newMetadataScope()
	scope.schemas[shopTok] = true
	binding := bindingOf("shop")
	runner := &AgentRunner{registry: tool.NewRegistry()}
	snap := &persistence.StageReviewSnapshotModel{ID: "snap-san-nontable", DatasourceID: "ds-1", StagePosition: 1}
	target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql", DatabaseName: "shop"}
	store := newStageEvidenceStore(runner, "run-san-nontable", snap, target, binding, mapper, scope, agent.DefaultRuntimeBudget())

	_, _, inc, execErr := store.executeToolRequests(context.Background(), []provider.ToolRequest{{
		ToolCallID: "33333333-3333-4333-8333-333333333333",
		ToolName:   tool.NameSchemaMetadata,
		Arguments:  map[string]any{"schema": "shop", "table": "nonexistent_tbl"},
	}}, true)
	if execErr != nil {
		t.Fatalf("unexpected error executing SAN non-table tool request: %v", execErr)
	}
	if !inc || !store.evidenceIncomplete || store.hardEvidenceIncomplete {
		t.Fatalf("SAN in-scope unmapped-table request must soft-reject without hardEvidenceIncomplete: inc=%v soft=%v hard=%v",
			inc, store.evidenceIncomplete, store.hardEvidenceIncomplete)
	}

	_, _, incNoTable, execNoTableErr := store.executeToolRequests(context.Background(), []provider.ToolRequest{{
		ToolCallID: "33333333-3333-4333-8333-333333333334",
		ToolName:   tool.NameSchemaMetadata,
		Arguments:  map[string]any{"schema": "shop"},
	}}, true)
	if execNoTableErr != nil {
		t.Fatalf("unexpected error executing schema-only SAN request: %v", execNoTableErr)
	}
	if !incNoTable || !store.evidenceIncomplete || store.hardEvidenceIncomplete {
		t.Fatalf("SAN schema-only request must soft-reject without hardEvidenceIncomplete: inc=%v soft=%v hard=%v",
			incNoTable, store.evidenceIncomplete, store.hardEvidenceIncomplete)
	}

	_, _, incOut, execOutErr := store.executeToolRequests(context.Background(), []provider.ToolRequest{{
		ToolCallID: "44444444-4444-4444-8444-444444444444",
		ToolName:   tool.NameSchemaMetadata,
		Arguments:  map[string]any{"schema": "other_db"},
	}}, true)
	if execOutErr != nil {
		t.Fatalf("unexpected error executing out-of-scope SAN request: %v", execOutErr)
	}
	if !incOut || !store.hardEvidenceIncomplete {
		t.Fatalf("out-of-scope SAN request must set hardEvidenceIncomplete=true: inc=%v hard=%v",
			incOut, store.hardEvidenceIncomplete)
	}
}

type convergenceScenarioFactSource struct {
	tableFact     map[string]any
	indexFact     map[string]any
	explainErr    error
	explainCalled *atomic.Int64
}

func (s *convergenceScenarioFactSource) DatasourceIdentity(context.Context) (map[string]any, error) {
	return map[string]any{"engine": "mysql", "server_version": "8.0.36", "instance_marker": "mysql:8.0.36"}, nil
}

func (s *convergenceScenarioFactSource) SchemaMetadata(context.Context, string) (map[string]any, error) {
	return map[string]any{"tables": []string{}, "metadata_complete": true, "truncated": false}, nil
}

func (s *convergenceScenarioFactSource) TableMetadata(context.Context, string, string) (map[string]any, error) {
	return s.tableFact, nil
}

func (s *convergenceScenarioFactSource) TableStatistics(_ context.Context, schema, table string) (map[string]any, error) {
	if s.tableFact["existence"] == "absent" {
		return absentTableStatisticsFact(schema, table), nil
	}
	return map[string]any{
		"schema": schema, "table": table, "existence": "present",
		"metadata_complete": true, "truncated": false, "estimate": true, "estimated_rows": int64(10),
	}, nil
}

func (s *convergenceScenarioFactSource) IndexMetadata(_ context.Context, schema, table string) (map[string]any, error) {
	if s.indexFact != nil {
		return s.indexFact, nil
	}
	if s.tableFact["existence"] == "absent" {
		return absentIndexMetadataFact(schema, table), nil
	}
	return map[string]any{
		"schema": schema, "table": table, "existence": "present",
		"index_count": 0, "indexes": []map[string]any{}, "metadata_complete": true, "truncated": false,
	}, nil
}

func (s *convergenceScenarioFactSource) SafeExplain(context.Context, string, string) (map[string]any, error) {
	if s.explainCalled != nil {
		s.explainCalled.Add(1)
	}
	if s.explainErr != nil {
		return nil, s.explainErr
	}
	return map[string]any{"access_method": "ALL", "estimated_rows": int64(1), "estimate": true}, nil
}

func TestReviewStageCoreProvenInvalidExecutionVsIncompleteIndexHold(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	runScenario := func(
		t *testing.T,
		sqlText string,
		tableName string,
		source *convergenceScenarioFactSource,
		turn1ToolsFn func(schemaTok, tableTok, groupID string) []map[string]any,
	) (string, *stageOutcome, int64) {
		t.Helper()
		runID := uuid.NewString()
		mapper := privacy.NewRunMapper()
		scTok, err := mapper.Token(privacy.KindSchema, "shop")
		if err != nil {
			t.Fatal(err)
		}
		tbTok, err := mapper.ScopedToken(privacy.KindTable, "shop", tableName)
		if err != nil {
			t.Fatal(err)
		}
		binding := &stageSchemaBinding{
			defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true,
		}
		groups := analyzeGroupsForGuardTest(t, "mysql", sqlText)
		if len(groups) != 1 {
			t.Fatalf("expected 1 group, got %d", len(groups))
		}
		groups[0].MetadataContextComplete = true
		groups[0].Objects = []provider.AnonymizedObjectReference{{
			Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok,
		}}

		var modelCalls atomic.Int64
		dialFn := func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
				call := modelCalls.Add(1)
				if call == 1 {
					raw, err := json.Marshal(map[string]any{
						"schema_version": 1,
						"review_run_id":  req.ReviewRunID,
						"outcome":        "complete",
						"summary":        "Inspecting object metadata.",
						"findings":       []any{},
						"tool_requests":  turn1ToolsFn(scTok, tbTok, groups[0].GroupID),
					})
					return raw, 200, err
				}
				raw, err := json.Marshal(map[string]any{
					"schema_version": 1,
					"review_run_id":  req.ReviewRunID,
					"outcome":        "complete",
					"summary":        "Review completed.",
					"findings":       []any{},
					"tool_requests":  []any{},
				})
				return raw, 200, err
			}), nil
		}

		svc := &Services{DB: db, Crypter: crypter}
		runner := NewAgentRunner(svc, AgentDeps{
			Dial: dialFn,
			FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
				return source, func() {}, nil
			},
			RuntimeBudget: &RuntimeBudgetConfig{
				MaxModelTurns: 4, MaxModelCalls: 4, MaxToolCalls: 8, MaxDurationSec: 30, PerModelTimeout: 10, PerToolTimeout: 5,
			},
		})
		chain, err := provider.NewChain([]provider.Endpoint{{
			ProviderID: "p-default", Name: "default", ProviderKind: "openai_compatible", BaseURL: "http://127.0.0.1:8000/v1",
			ModelName: "deepseek-flash", PrivacyContractHash: provider.PrivacyContractHashDefault, OutputSchemaHash: provider.OutputSchemaHash, APIKey: "sk",
			Configuration: map[string]any{"system_prompt_profile": promptprofile.ProfileDefault},
		}}, dialFn)
		if err != nil {
			t.Fatalf("NewChain failed: %v", err)
		}
		snap := newTestFrozenStageSnapshot(t, crypter, runID)
		run := &persistence.ReviewRunModel{ID: runID}
		inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}
		ctx := withRepresentativeSQLResolver(context.Background(), func(_, _ string) (string, bool, error) {
			return sqlText, true, nil
		})
		validityFn := func(_ context.Context, _ *gorm.DB, _ *persistence.ReviewRunModel, _ *stageSchemaBinding, _ *privacy.RunMapper, _, locale string, refs []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
			for _, ref := range refs {
				if ref.FactKind == tool.NameSchemaMetadata {
					if ex, _ := ref.Fact["existence"].(string); ex == "absent" {
						return ValidityResult{Status: ValidityInvalid}, []mappedFinding{{
							cause:    "proven_invalid_execution",
							groupID:  groups[0].GroupID,
							category: "correctness",
							severity: domain.SeverityCritical,
							title:    "Missing target object",
							message:  "Target table does not exist.",
							suggest:  "Create the missing table or fix the SQL.",
							evidence: []string{ref.EvidenceID},
						}}, map[string]any{"status": ValidityInvalid}, nil
					}
					if ex, _ := ref.Fact["existence"].(string); ex == "present" {
						return ValidityResult{Status: ValidityValid}, nil, map[string]any{"status": ValidityValid}, nil
					}
				}
			}
			return ValidityResult{Status: ValidityUnknown}, nil, map[string]any{"status": ValidityUnknown}, nil
		}

		var captured *stageOutcome
		outcome, rerr := runner.reviewStageCore(ctx, db, run, snap, chain, inj, BudgetSettings{Currency: "USD"}, mapper,
			map[int32]*stageSchemaBinding{1: binding}, "en-US",
			validityFn,
			func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
			func(_ context.Context, out *stageOutcome) error {
				captured = out
				return nil
			})
		if rerr != nil {
			t.Fatalf("reviewStageCore failed: %v", rerr)
		}
		return outcome, captured, modelCalls.Load()
	}

	t.Run("missing table short-circuits subsequent safe_explain and converges to complete block", func(t *testing.T) {
		var explainCalls atomic.Int64
		src := &convergenceScenarioFactSource{
			tableFact:     absentTableMetadataFact("shop", "b1_ghost"),
			explainErr:    errors.New("Table 'shop.b1_ghost' doesn't exist"),
			explainCalled: &explainCalls,
		}
		outcome, out, calls := runScenario(
			t,
			"UPDATE shop.b1_ghost SET status = 'ok' WHERE id = 1;",
			"b1_ghost",
			src,
			func(scTok, tbTok, gid string) []map[string]any {
				return []map[string]any{
					{
						"tool_call_id": "11111111-1111-4111-8111-111111111111",
						"tool_name":    tool.NameSchemaMetadata,
						"arguments":    map[string]any{"schema": scTok, "table": tbTok},
					},
					{
						"tool_call_id": "22222222-2222-4222-8222-222222222222",
						"tool_name":    tool.NameSafeExplain,
						"arguments":    map[string]any{"schema": scTok, "group_id": gid},
					},
				}
			},
		)
		if explainCalls.Load() != 0 {
			t.Fatalf("expected safe_explain to be short-circuited after proven absent table, got %d calls", explainCalls.Load())
		}
		if calls != 1 {
			t.Fatalf("expected model loop to stop after proven invalid execution (1 call), got %d", calls)
		}
		if outcome != "complete" || out == nil || out.outcome != "complete" || out.evidenceIncomplete || out.hardEvidenceIncomplete || out.toolExecHardIncomplete || out.incompleteReason != "" {
			t.Fatalf("expected complete block without incomplete flags, got outcome=%q out=%+v", outcome, out)
		}
		if len(out.findings) != 1 || out.findings[0].cause != "proven_invalid_execution" || out.findings[0].severity != domain.SeverityCritical {
			t.Fatalf("expected critical proven_invalid_execution finding, got %+v", out.findings)
		}
		if out.acceptedSummary != preconditionBlockedSummary("en-US") {
			t.Fatalf("acceptedSummary = %q, want preconditionBlockedSummary", out.acceptedSummary)
		}
	})

	t.Run("missing table preserves complete block even when failing safe_explain ran first", func(t *testing.T) {
		var explainCalls atomic.Int64
		src := &convergenceScenarioFactSource{
			tableFact:     absentTableMetadataFact("shop", "b1_ghost"),
			explainErr:    errors.New("Table 'shop.b1_ghost' doesn't exist"),
			explainCalled: &explainCalls,
		}
		outcome, out, calls := runScenario(
			t,
			"UPDATE shop.b1_ghost SET status = 'ok' WHERE id = 1;",
			"b1_ghost",
			src,
			func(scTok, tbTok, gid string) []map[string]any {
				return []map[string]any{
					{
						"tool_call_id": "33333333-3333-4333-8333-333333333333",
						"tool_name":    tool.NameSafeExplain,
						"arguments":    map[string]any{"schema": scTok, "group_id": gid},
					},
					{
						"tool_call_id": "44444444-4444-4444-8444-444444444444",
						"tool_name":    tool.NameSchemaMetadata,
						"arguments":    map[string]any{"schema": scTok, "table": tbTok},
					},
				}
			},
		)
		if explainCalls.Load() != 1 {
			t.Fatalf("expected failing safe_explain to execute once before schema_metadata, got %d", explainCalls.Load())
		}
		if calls != 1 {
			t.Fatalf("expected model loop to stop after proven invalid execution (1 call), got %d", calls)
		}
		if outcome != "complete" || out == nil || out.outcome != "complete" || out.evidenceIncomplete || out.hardEvidenceIncomplete || out.toolExecHardIncomplete || out.incompleteReason != "" {
			t.Fatalf("expected complete block overriding prior tool failure, got outcome=%q out=%+v", outcome, out)
		}
		if len(out.findings) != 1 || out.findings[0].cause != "proven_invalid_execution" || out.findings[0].severity != domain.SeverityCritical {
			t.Fatalf("expected critical proven_invalid_execution finding, got %+v", out.findings)
		}
	})

	t.Run("existing table with incomplete index metadata stays partial hold", func(t *testing.T) {
		src := &convergenceScenarioFactSource{
			tableFact: map[string]any{
				"schema": "shop", "table": "b1_pidx", "existence": "present",
				"metadata_complete": true, "truncated": false, "columns": []any{},
			},
			indexFact: map[string]any{
				"schema": "shop", "table": "b1_pidx", "existence": "present",
				"index_count": 1, "indexes": []map[string]any{}, "metadata_complete": false, "truncated": true,
			},
		}
		outcome, out, calls := runScenario(
			t,
			"ALTER TABLE shop.b1_pidx ADD COLUMN extra INT NOT NULL DEFAULT 0;",
			"b1_pidx",
			src,
			func(scTok, tbTok, _ string) []map[string]any {
				return []map[string]any{
					{
						"tool_call_id": "55555555-5555-4555-8555-555555555555",
						"tool_name":    tool.NameSchemaMetadata,
						"arguments":    map[string]any{"schema": scTok, "table": tbTok},
					},
					{
						"tool_call_id": "66666666-6666-4666-8666-666666666666",
						"tool_name":    tool.NameIndexMetadata,
						"arguments":    map[string]any{"schema": scTok, "table": tbTok},
					},
				}
			},
		)
		if calls != 2 {
			t.Fatalf("expected 2 model calls for valid existing table, got %d", calls)
		}
		if outcome != "partial" || out == nil || out.outcome != "partial" || !out.evidenceIncomplete || !out.hardEvidenceIncomplete || out.incompleteReason != "coverage_incomplete" {
			t.Fatalf("expected fail-closed partial hold for incomplete index metadata, got outcome=%q out=%+v", outcome, out)
		}
	})
}
