package application

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/cookieY/YearningX/backend/internal/platform/addrguard"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
)

func retryIsolationEndpoint(isSAN bool) provider.Endpoint {
	if isSAN {
		return provider.Endpoint{
			ProviderID:          "p-san",
			Name:                "san",
			ProviderKind:        "openai_compatible",
			BaseURL:             "http://127.0.0.1:8000/v1",
			ModelName:           "san-4b",
			PrivacyContractHash: provider.PrivacyContractHashSAN,
			OutputSchemaHash:    provider.OutputSchemaHash,
			APIKey:              "sk",
			Configuration: map[string]any{
				"system_prompt_profile": promptprofile.ProfileSAN,
				"context_window":        float64(32768),
			},
		}
	}
	return provider.Endpoint{
		ProviderID:          "p-default",
		Name:                "default",
		ProviderKind:        "openai_compatible",
		BaseURL:             "http://127.0.0.1:8000/v1",
		ModelName:           "gpt-4o-mini",
		PrivacyContractHash: provider.PrivacyContractHashDefault,
		OutputSchemaHash:    provider.OutputSchemaHash,
		APIKey:              "sk",
	}
}

func assertRetryPromptIsolation(t *testing.T, isSAN bool, prompts []string, wantKinds []modelTurnRetryKind) {
	t.Helper()
	if len(prompts) != len(wantKinds) {
		t.Fatalf("captured prompts = %d, want %d", len(prompts), len(wantKinds))
	}
	localeMarkers := []string{"previous response did not meet", "flag: retry_locale"}
	schemaMarkers := []string{"violated the required output schema", "flag: retry_schema", "retry_schema"}
	wantLocaleMarker := "previous response did not meet"
	wantSchemaMarker := "violated the required output schema"
	if isSAN {
		wantLocaleMarker = "flag: retry_locale"
		wantSchemaMarker = "flag: retry_schema"
	}

	containsAny := func(s string, needles []string) bool {
		for _, n := range needles {
			if strings.Contains(s, n) {
				return true
			}
		}
		return false
	}

	for i, kind := range wantKinds {
		p := prompts[i]
		turn := i + 1
		switch kind {
		case modelTurnNoRetry:
			if containsAny(p, localeMarkers) || containsAny(p, schemaMarkers) {
				t.Fatalf("turn %d expected no retry hints, got prompt:\n%s", turn, p)
			}
		case modelTurnRetryLocale:
			if !strings.Contains(p, wantLocaleMarker) {
				t.Fatalf("turn %d expected locale retry marker %q, got prompt:\n%s", turn, wantLocaleMarker, p)
			}
			if containsAny(p, schemaMarkers) {
				t.Fatalf("turn %d leaked schema retry marker alongside locale retry:\n%s", turn, p)
			}
		case modelTurnRetrySchema:
			if !strings.Contains(p, wantSchemaMarker) {
				t.Fatalf("turn %d expected schema retry marker %q, got prompt:\n%s", turn, wantSchemaMarker, p)
			}
			if containsAny(p, localeMarkers) {
				t.Fatalf("turn %d leaked locale retry marker alongside schema retry:\n%s", turn, p)
			}
		}
	}
}

func retryTestPayload(runID, summary, toolName string, isSAN bool, scTok, tbTok string) ([]byte, error) {
	toolReqs := []map[string]any{}
	if toolName != "" {
		schemaArg, tableArg := scTok, tbTok
		if isSAN {
			schemaArg, tableArg = "shop", "orders"
		}
		toolReqs = append(toolReqs, map[string]any{
			"tool_call_id": uuid.NewString(),
			"tool_name":    toolName,
			"arguments": map[string]any{
				"schema": schemaArg,
				"table":  tableArg,
			},
		})
	}
	return json.Marshal(map[string]any{
		"schema_version": 1,
		"review_run_id":  runID,
		"outcome":        "complete",
		"summary":        summary,
		"findings":       []any{},
		"tool_requests":  toolReqs,
	})
}

func TestRetryPromptIsolationAcrossSingleAndWorkItemPaths(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	crypter := newTestCrypterForBatchUnit(t)
	db := newNoopGormDB(t)

	const wrongLocaleSummary = "\u5ba1\u6838\u5b8c\u6210\uff0c\u4f46\u8bed\u8a00\u4e0d\u7b26\u5408\u8981\u6c42\u3002"
	const validEnglishSummary = "Review completed cleanly with no blocking issues."

	for _, isSAN := range []bool{false, true} {
		profileName := "default"
		if isSAN {
			profileName = "san"
		}

		for _, pathName := range []string{"single_batch", "work_item"} {
			t.Run(profileName+"/"+pathName+"/persistent_wrong_locale_fails_closed_4_calls_no_schema_hint", func(t *testing.T) {
				runID := uuid.NewString()
				snap := newTestFrozenStageSnapshot(t, crypter, runID)
				var opens atomic.Int64
				facts := &shardingFactSource{openCount: &opens}
				mapper := privacy.NewRunMapper()
				scTok, _ := mapper.Token(privacy.KindSchema, "shop")
				tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")

				var mu sync.Mutex
				var prompts []string
				dialFn := func(ep provider.Endpoint) (provider.Client, error) {
					return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
						mu.Lock()
						prompts = append(prompts, req.SystemPrompt)
						mu.Unlock()
						// Request safe_explain on the rejected wrong-locale response to verify 0 model tool calls execute.
						body, err := retryTestPayload(req.ReviewRunID, wrongLocaleSummary, "safe_explain", isSAN, scTok, tbTok)
						if err != nil {
							return nil, 500, err
						}
						return body, 200, nil
					}), nil
				}

				runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
					Dial: dialFn,
					FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
						opens.Add(1)
						return facts, func() {}, nil
					},
					RuntimeBudget: &RuntimeBudgetConfig{
						MaxModelTurns: 6, MaxModelCalls: 6, MaxToolCalls: 4, MaxDurationSec: 30, PerModelTimeout: 10, PerToolTimeout: 5,
					},
				})
				chain, err := provider.NewChain([]provider.Endpoint{retryIsolationEndpoint(isSAN)}, dialFn)
				if err != nil {
					t.Fatalf("NewChain failed: %v", err)
				}
				groups := []provider.AnonymizedGroup{{
					GroupID: uuid.NewString(), RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE " + tbTok + " SET col_1 = ? WHERE col_2 = ?;",
					MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: 1,
					StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
					Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
				}}
				binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
				ctx := withRepresentativeSQLResolver(context.Background(), func(_, _ string) (string, bool, error) {
					return "UPDATE shop.orders SET amount = 1 WHERE id = 1;", true, nil
				})

				var runErr error
				var baseMeta, baseIdx, baseStats, baseExplain int64
				if pathName == "single_batch" {
					inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}
					_, runErr = runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
						BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
						func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
							return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
						},
						func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
						func(context.Context, *stageOutcome) error { return nil })
					if isSAN {
						// SAN single-batch prehydrates one table and its eligible safe_explain before entering the model loop.
						baseMeta, baseIdx, baseStats, baseExplain = 1, 1, 1, 1
					}
				} else {
					scope := newMetadataScope()
					scope.schemas[scTok] = true
					scope.objects[scTok] = map[string]bool{tbTok: true}
					target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql", ServerVersion: "8.0.36"}
					rb := runner.runtimeBudgetOf()
					store := newStageEvidenceStore(runner, runID, snap, target, binding, mapper, scope, rb)
					if err := store.prehydrate(ctx, time.Time{}); err != nil {
						t.Fatalf("prehydrate failed: %v", err)
					}
					baseMeta = facts.tableMetaCalls.Load()
					baseIdx = facts.indexCalls.Load()
					baseStats = facts.statsCalls.Load()
					var seq atomic.Int64
					res := runner.executeSingleWorkItem(ctx, stageBatchExecInput{
						db: db, run: &persistence.ReviewRunModel{ID: runID}, snap: snap, chain: chain, target: target,
						groups: groups, objectScope: scope, runMapper: mapper, binding: binding, outputLocale: "en-US",
						rb: rb, deadline: time.Now().Add(20 * time.Second), store: store,
					}, stageWorkItem{}, &seq)
					runErr = res.err
				}

				var derr *domain.Error
				if !errors.As(runErr, &derr) || derr.Code != 2009 || derr.Name != "REVIEW_SCHEMA_INVALID" {
					t.Fatalf("expected 2009 REVIEW_SCHEMA_INVALID, got %v", runErr)
				}
				if facts.explainCalls.Load() != baseExplain ||
					facts.tableMetaCalls.Load() != baseMeta ||
					facts.indexCalls.Load() != baseIdx ||
					facts.statsCalls.Load() != baseStats {
					t.Fatalf("rejected locale response executed a model tool: meta=%d/%d idx=%d/%d stats=%d/%d explain=%d/%d",
						facts.tableMetaCalls.Load(), baseMeta, facts.indexCalls.Load(), baseIdx,
						facts.statsCalls.Load(), baseStats, facts.explainCalls.Load(), baseExplain)
				}
				mu.Lock()
				gotPrompts := append([]string(nil), prompts...)
				mu.Unlock()
				assertRetryPromptIsolation(t, isSAN, gotPrompts, []modelTurnRetryKind{
					modelTurnNoRetry,
					modelTurnRetryLocale,
					modelTurnRetryLocale,
					modelTurnRetryLocale,
				})
			})

			for _, tc := range []struct {
				name      string
				responses []string // "schema", "locale", "ok"
				wantHints []modelTurnRetryKind
			}{
				{
					name:      "schema_then_locale_then_ok",
					responses: []string{"schema", "locale", "ok"},
					wantHints: []modelTurnRetryKind{modelTurnNoRetry, modelTurnRetrySchema, modelTurnRetryLocale},
				},
				{
					name:      "locale_then_schema_then_ok",
					responses: []string{"locale", "schema", "ok"},
					wantHints: []modelTurnRetryKind{modelTurnNoRetry, modelTurnRetryLocale, modelTurnRetrySchema},
				},
			} {
				t.Run(profileName+"/"+pathName+"/"+tc.name, func(t *testing.T) {
					runID := uuid.NewString()
					snap := newTestFrozenStageSnapshot(t, crypter, runID)
					var opens atomic.Int64
					facts := &shardingFactSource{openCount: &opens}
					mapper := privacy.NewRunMapper()
					scTok, _ := mapper.Token(privacy.KindSchema, "shop")
					tbTok, _ := mapper.ScopedToken(privacy.KindTable, "shop", "orders")

					var mu sync.Mutex
					var prompts []string
					turn := 0
					dialFn := func(ep provider.Endpoint) (provider.Client, error) {
						return provider.NewLocalFakeAdapter(ep, func(req provider.Request) ([]byte, int, error) {
							mu.Lock()
							idx := turn
							turn++
							prompts = append(prompts, req.SystemPrompt)
							mu.Unlock()
							kind := "ok"
							if idx < len(tc.responses) {
								kind = tc.responses[idx]
							}
							switch kind {
							case "schema":
								return []byte(`{"invalid_schema":true}`), 200, nil
							case "locale":
								body, err := retryTestPayload(req.ReviewRunID, wrongLocaleSummary, "", isSAN, scTok, tbTok)
								if err != nil {
									return nil, 500, err
								}
								return body, 200, nil
							default:
								toolName := ""
								if len(req.NormalizedEvidence) == 0 {
									// Default single-batch does not prehydrate; collect schema_metadata so the stage completes cleanly.
									toolName = "schema_metadata"
								}
								body, err := retryTestPayload(req.ReviewRunID, validEnglishSummary, toolName, isSAN, scTok, tbTok)
								if err != nil {
									return nil, 500, err
								}
								return body, 200, nil
							}
						}), nil
					}

					runner := NewAgentRunner(&Services{DB: db, Crypter: crypter}, AgentDeps{
						Dial: dialFn,
						FactSourceFor: func(context.Context, string, FrozenDatasourceTarget, string) (tool.FactSource, func(), error) {
							opens.Add(1)
							return facts, func() {}, nil
						},
						RuntimeBudget: &RuntimeBudgetConfig{
							MaxModelTurns: 6, MaxModelCalls: 6, MaxToolCalls: 4, MaxDurationSec: 30, PerModelTimeout: 10, PerToolTimeout: 5,
						},
					})
					chain, err := provider.NewChain([]provider.Endpoint{retryIsolationEndpoint(isSAN)}, dialFn)
					if err != nil {
						t.Fatalf("NewChain failed: %v", err)
					}
					groups := []provider.AnonymizedGroup{{
						GroupID: uuid.NewString(), RepresentativeShape: "UPDATE", RepresentativeAnonymizedSQL: "UPDATE " + tbTok + " SET col_1 = ? WHERE col_2 = ?;",
						MetadataContextComplete: true, StatementCount: 1, StatementOrdinal: 1,
						StatementOrdinalRanges: []provider.StatementOrdinalRange{{Start: 1, End: 1}},
						Objects:                []provider.AnonymizedObjectReference{{Token: tbTok, Kind: "table", Relation: "target", SchemaToken: scTok}},
					}}
					binding := &stageSchemaBinding{defensible: true, schemas: map[string]bool{"shop": true}, defaultSchemaName: "shop", defaultSchemaSet: true}
					ctx := withRepresentativeSQLResolver(context.Background(), func(_, _ string) (string, bool, error) {
						return "UPDATE shop.orders SET amount = 1 WHERE id = 1;", true, nil
					})

					wantHints := append([]modelTurnRetryKind(nil), tc.wantHints...)
					if pathName == "single_batch" {
						if !isSAN {
							// Default single-batch issues one schema_metadata tool turn followed by the final clean turn.
							wantHints = append(wantHints, modelTurnNoRetry)
						}
						inj := &injections{knowledgeScopeComplete: map[string]bool{snap.ID: true}}
						outcome, runErr := runner.reviewStageCore(ctx, db, &persistence.ReviewRunModel{ID: runID}, snap, chain, inj,
							BudgetSettings{Currency: "USD"}, mapper, map[int32]*stageSchemaBinding{1: binding}, "en-US",
							func(context.Context, *gorm.DB, *persistence.ReviewRunModel, *stageSchemaBinding, *privacy.RunMapper, string, string, []provider.NormalizedEvidenceRef) (ValidityResult, []mappedFinding, map[string]any, error) {
								return ValidityResult{Status: ValidityValid}, nil, map[string]any{}, nil
							},
							func(string) ([]provider.AnonymizedGroup, error) { return groups, nil },
							func(context.Context, *stageOutcome) error { return nil })
						if runErr != nil || outcome != "complete" {
							t.Fatalf("expected complete outcome, got outcome=%q err=%v", outcome, runErr)
						}
					} else {
						scope := newMetadataScope()
						scope.schemas[scTok] = true
						scope.objects[scTok] = map[string]bool{tbTok: true}
						target := frozenDatasourceTarget{DatasourceID: "ds-1", Engine: "mysql", CompatibilityMode: "mysql", ServerVersion: "8.0.36"}
						rb := runner.runtimeBudgetOf()
						store := newStageEvidenceStore(runner, runID, snap, target, binding, mapper, scope, rb)
						if err := store.prehydrate(ctx, time.Time{}); err != nil {
							t.Fatalf("prehydrate failed: %v", err)
						}
						var seq atomic.Int64
						res := runner.executeSingleWorkItem(ctx, stageBatchExecInput{
							db: db, run: &persistence.ReviewRunModel{ID: runID}, snap: snap, chain: chain, target: target,
							groups: groups, objectScope: scope, runMapper: mapper, binding: binding, outputLocale: "en-US",
							rb: rb, deadline: time.Now().Add(20 * time.Second), store: store,
						}, stageWorkItem{}, &seq)
						if res.err != nil || res.outcome != "complete" {
							t.Fatalf("expected complete work item outcome, got outcome=%q err=%v", res.outcome, res.err)
						}
					}

					mu.Lock()
					gotPrompts := append([]string(nil), prompts...)
					mu.Unlock()
					assertRetryPromptIsolation(t, isSAN, gotPrompts, wantHints)
				})
			}
		}
	}
}
