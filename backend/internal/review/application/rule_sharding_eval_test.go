//go:build revieweval

package application

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/review/agent"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/knowledge"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func TestRuleShardingSemantic_Blind200BundleSanity(t *testing.T) {
	bundlePath := filepath.Join("..", "..", "..", "..", "paper", "eval_bundle_blind200_gen_a4ba21a8_d824ec9f.json")
	raw, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Skipf("bundle absent, skipping sanity check: %s", bundlePath)
	}
	var bundle struct {
		Flows map[string]struct {
			Policy struct {
				PromptTools []struct {
					ID         string `json:"id"`
					Name       string `json:"name"`
					Engine     string `json:"engine"`
					FindingKey string `json:"finding_key"`
					Definition struct {
						KnowledgeText string `json:"knowledge_text"`
						MaxSeverity   string `json:"max_severity"`
					} `json:"definition"`
				} `json:"prompt_tools"`
			} `json:"policy"`
		} `json:"flows"`
	}
	if err := json.Unmarshal(raw, &bundle); err != nil {
		t.Fatalf("unmarshal bundle: %v", err)
	}

	for _, flowName := range []string{"blind200-gen-my-exempt-ok", "blind200-gen-pg-exempt-ok"} {
		fl, ok := bundle.Flows[flowName]
		if !ok {
			t.Fatalf("missing flow %s", flowName)
		}
		targetEng := "mysql"
		if strings.Contains(flowName, "-pg-") {
			targetEng = "postgresql"
		}
		skills := make([]agent.SkillInjection, 0, len(fl.Policy.PromptTools))
		var detected []string
		for _, pt := range fl.Policy.PromptTools {
			sk := agent.SkillInjection{
				ToolID: pt.ID, Name: pt.Name, Engine: pt.Engine,
				FindingKey: pt.FindingKey, MaxSeverity: pt.Definition.MaxSeverity,
				KnowledgeText: pt.Definition.KnowledgeText,
			}
			if isExemptionOverrideSkill(sk) {
				if strings.HasPrefix(sk.FindingKey, "builtin.") {
					t.Fatalf("flow %s false positive exemption on builtin rule %s", flowName, sk.FindingKey)
				}
				if sk.MatchesEngine(targetEng) {
					detected = append(detected, sk.Name)
				}
			}
			if sk.MatchesEngine(targetEng) {
				skills = append(skills, sk)
			}
		}
		if len(detected) != 2 {
			t.Fatalf("flow %s engine=%s expected 2 operational-context override rules detected, got %d: %v", flowName, targetEng, len(detected), detected)
		}
		groups, bcast := planSemanticSkillShards(skills, skills, 25)
		if len(groups) < 2 || bcast != 2 {
			t.Fatalf("flow %s expected >=2 shards with bcast=2, got shards=%d bcast=%d", flowName, len(groups), bcast)
		}
	}
}

// TestRuleShardingSemantic_Blind200Full200E03d367Invariants locks P1-3 invariants
// across all 200 blind200_gen cases under context_window=32768, max_tokens=8192,
// skill_shard_size=25, exp_shard_size=20:
//   - <exp> shard planning is byte-identical across single-shard order preservation;
//   - multi-shard (sk>=2) skill plans preserve semantic bucket packing & broadcast counts;
//   - single-shard (sk==1) skill plans strictly preserve sortSkillsByDeterminism order (e03d367).
func TestRuleShardingSemantic_Blind200Full200E03d367Invariants(t *testing.T) {
	bundlePath := filepath.Join("..", "..", "..", "..", "paper", "eval_bundle_blind200_gen_a4ba21a8_d824ec9f.json")
	corpusPath := filepath.Join("..", "..", "..", "..", "paper", "blind200_gen", "blind200_gen_corpus.json")
	rawBundle, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Skipf("bundle absent, skipping blind200_gen 200-case invariant test: %s", bundlePath)
	}
	rawCorpus, err := os.ReadFile(corpusPath)
	if err != nil {
		t.Skipf("corpus absent, skipping blind200_gen 200-case invariant test: %s", corpusPath)
	}

	var bundle struct {
		Flows             map[string]*RecordedFlowMetadata    `json:"flows"`
		ProviderTemplates map[string]RecordedProviderTemplate `json:"provider_templates"`
	}
	if err := json.Unmarshal(rawBundle, &bundle); err != nil {
		t.Fatalf("unmarshal bundle: %v", err)
	}
	var corpusDoc struct {
		Cases []struct {
			CaseID   string `json:"case_id"`
			FlowName string `json:"flow_name"`
			SQL      string `json:"sql"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(rawCorpus, &corpusDoc); err != nil {
		t.Fatalf("unmarshal corpus: %v", err)
	}
	if len(corpusDoc.Cases) != 200 {
		t.Fatalf("expected 200 blind200_gen cases, got %d", len(corpusDoc.Cases))
	}

	crypter, err := newEphemeralCrypter()
	if err != nil {
		t.Fatal(err)
	}
	fpEngine, err := fingerprint.NewEngine(fingerprint.CryptoSigner{C: crypter}, fingerprint.Options{})
	if err != nil {
		t.Fatal(err)
	}

	sanTpl := bundle.ProviderTemplates["san"]
	ep := provider.Endpoint{
		ProviderID:          sanTpl.ProviderID,
		Name:                sanTpl.Name,
		ProviderKind:        sanTpl.ProviderKind,
		BaseURL:             "https://example.com/v1",
		ModelName:           sanTpl.ModelName,
		PrivacyContractHash: provider.PrivacyContractHashSAN,
		OutputSchemaHash:    provider.OutputSchemaHash,
		APIKey:              "test",
		Configuration:       sanTpl.Configuration,
	}
	shCfg := provider.RuleShardingConfig{
		Enabled:             true,
		ShardingStrategy:    provider.ShardingStrategySemantic,
		SkillShardSize:      25,
		ExpShardSize:        20,
		MaxShardConcurrency: 4,
	}

	singleSkillCases := 0
	multiSkillCases := 0
	for _, tc := range corpusDoc.Cases {
		fl := bundle.Flows[tc.FlowName]
		if fl == nil || fl.Policy == nil || len(fl.Stages) == 0 {
			t.Fatalf("case %s missing flow %s", tc.CaseID, tc.FlowName)
		}
		profile, perr := fingerprint.ParseProfile(fl.Profile)
		if perr != nil {
			t.Fatalf("case %s parse profile %q: %v", tc.CaseID, fl.Profile, perr)
		}
		mapper := privacy.NewRunMapper()
		analysis, aerr := analyzeRunStatementsStreaming(streamingAnalysisOptions{
			runID: "eval-" + tc.CaseID, rawSQL: []byte(tc.SQL), profile: profile,
			mapper: mapper, engine: fpEngine, validateSyntax: true, inlineLimit: 500,
		})
		if aerr != nil {
			t.Fatalf("case %s analyze SQL: %v", tc.CaseID, aerr)
		}
		groups := make([]provider.AnonymizedGroup, 0, len(analysis.groups))
		for i, ag := range analysis.groups {
			stats := make(map[string]any, len(ag.facts.m)+5)
			for k, v := range ag.facts.m {
				stats[k] = v
			}
			stats["algorithm_version"] = fingerprint.AlgorithmVersion
			stats["in_value_count_max"] = ag.inMax
			stats["values_row_count_max"] = ag.valMax
			stats["max_statement_bytes"] = ag.sizeMax
			stats["unbounded_mutation"] = ag.unbounded
			ranges := make([]provider.StatementOrdinalRange, len(ag.statementOrdinalRanges))
			for j, rg := range ag.statementOrdinalRanges {
				ranges[j] = provider.StatementOrdinalRange{Start: rg.Start, End: rg.End}
			}
			groups = append(groups, provider.AnonymizedGroup{
				GroupID:                     "g-" + string(rune('a'+i)),
				RepresentativeShape:         "kind=" + ag.repKind + " op=" + ag.repOperation + " where=true",
				RepresentativeAnonymizedSQL: ag.repSQL,
				MetadataContextComplete:     ag.metadataContextComplete,
				StatementCount:              int64(ag.count),
				StatementOrdinal:            ag.representativeOrdinal,
				StatementOrdinalRanges:      ranges,
				Statistics:                  stats,
			})
		}

		stageEng := fl.Stages[0].Engine
		stageMode := fl.Stages[0].CompatibilityMode
		engineSkills := make([]agent.SkillInjection, 0, len(fl.Policy.PromptTools))
		for _, pt := range fl.Policy.PromptTools {
			sk := agent.SkillInjection{
				ToolID: pt.ID, Name: pt.Name, Engine: pt.Engine,
				Parameters: pt.Parameters, KnowledgeText: pt.Definition.KnowledgeText,
				ConfigHash: pt.ConfigHash, FindingKey: pt.FindingKey,
				MaxSeverity: pt.Definition.MaxSeverity,
			}
			if sk.MatchesEngine(stageEng, stageMode) {
				engineSkills = append(engineSkills, sk)
			}
		}
		stageSkills := sortSkillsByDeterminism(filterStageSkills(engineSkills, groups))
		stageKnowledge := make([]*knowledge.Entry, 0, len(fl.Policy.KnowledgeEntries))
		for _, ke := range fl.Policy.KnowledgeEntries {
			stageKnowledge = append(stageKnowledge, &knowledge.Entry{
				ID: ke.ID, Name: ke.Name, FindingKey: ke.FindingKey,
				Definition: ke.Definition, ConfigHash: ke.ConfigHash,
			})
		}
		knowledge.SortByDeterminism(stageKnowledge)

		buildReq := func(_ context.Context, rawSk, _ []agent.SkillInjection, rawKb, _ []*knowledge.Entry) (provider.Request, error) {
			skIn := make([]promptprofile.RuleInput, 0, len(rawSk))
			for _, sk := range rawSk {
				skIn = append(skIn, promptprofile.RuleInput{FindingKey: sk.FindingKey, KnowledgeText: sk.KnowledgeText, Parameters: sk.Parameters})
			}
			kbIn := make([]promptprofile.RuleInput, 0, len(rawKb))
			for _, kb := range rawKb {
				kbIn = append(kbIn, promptprofile.RuleInput{FindingKey: kb.FindingKey, KnowledgeText: kb.Definition.KnowledgeText})
			}
			return provider.Request{
				RequestSchemaVersion:      1,
				ReviewRunID:               "00000000-0000-4000-8000-000000000001",
				EngineProfile:             fl.Profile,
				SystemPrompt:              promptprofile.BuildSANReviewSystemPrompt(promptprofile.ReviewSystemPromptInput{OutputLocale: "zh-CN", EngineProfile: fl.Profile, ServerVersion: "8.0.36", Skills: skIn, Knowledge: kbIn}),
				AnonymizedStatementGroups: groups,
			}, nil
		}

		batches, _, berr := planExclusiveRuleBatches(
			context.Background(), ep, true, shCfg,
			stageSkills, stageSkills, stageKnowledge, stageKnowledge, buildReq,
		)
		if berr != nil {
			t.Fatalf("case %s planExclusiveRuleBatches: %v", tc.CaseID, berr)
		}

		var skillBatches, expBatches []ruleBatch
		for _, b := range batches {
			if b.shardKind == ruleShardSkill {
				skillBatches = append(skillBatches, b)
			} else if b.shardKind == ruleShardExp {
				expBatches = append(expBatches, b)
			}
		}

		// Invariant 1: <exp> shard planning is strictly identical to independent FindingKey chunking.
		sortedExp, _ := sortKnowledgeByFindingKey(stageKnowledge, stageKnowledge)
		expRanges := balancedChunkRanges(len(sortedExp), shCfg.ExpShardSize)
		if len(expBatches) != len(expRanges) {
			t.Fatalf("case %s exp shard count=%d want=%d", tc.CaseID, len(expBatches), len(expRanges))
		}
		for ei, rg := range expRanges {
			wantExp := sortedExp[rg[0]:rg[1]]
			if len(expBatches[ei].rawKnowledge) != len(wantExp) {
				t.Fatalf("case %s exp shard %d len=%d want=%d", tc.CaseID, ei, len(expBatches[ei].rawKnowledge), len(wantExp))
			}
			for j := range wantExp {
				if expBatches[ei].rawKnowledge[j].FindingKey != wantExp[j].FindingKey {
					t.Fatalf("case %s exp shard %d idx %d drifted", tc.CaseID, ei, j)
				}
			}
		}

		// Invariant 2: single-shard (sk==1) strictly preserves original sortSkillsByDeterminism order (e03d367).
		if len(skillBatches) == 1 {
			singleSkillCases++
			if skillBatches[0].broadcastExemptionCount != 0 {
				t.Fatalf("case %s sk=1 expected broadcast=0, got %d", tc.CaseID, skillBatches[0].broadcastExemptionCount)
			}
			if len(skillBatches[0].rawSkills) != len(stageSkills) {
				t.Fatalf("case %s sk=1 skill len=%d want=%d", tc.CaseID, len(skillBatches[0].rawSkills), len(stageSkills))
			}
			for i := range stageSkills {
				if skillBatches[0].rawSkills[i].FindingKey != stageSkills[i].FindingKey {
					t.Fatalf("case %s sk=1 order mismatch at %d: got %s want %s", tc.CaseID, i, skillBatches[0].rawSkills[i].FindingKey, stageSkills[i].FindingKey)
				}
			}
		} else if len(skillBatches) >= 2 {
			multiSkillCases++
			// Multi-shard plan must match no-window semantic packing identically under generous 32K context_window.
			wantGroups, wantBcast := planSemanticSkillShards(stageSkills, stageSkills, shCfg.SkillShardSize)
			if len(skillBatches) != len(wantGroups) {
				t.Fatalf("case %s sk>=2 window split mismatch: got %d want %d", tc.CaseID, len(skillBatches), len(wantGroups))
			}
			for si := range wantGroups {
				if skillBatches[si].broadcastExemptionCount != wantBcast {
					t.Fatalf("case %s shard %d broadcast=%d want=%d", tc.CaseID, si, skillBatches[si].broadcastExemptionCount, wantBcast)
				}
				if len(skillBatches[si].rawSkills) != len(wantGroups[si].rawSkills) {
					t.Fatalf("case %s shard %d len=%d want=%d", tc.CaseID, si, len(skillBatches[si].rawSkills), len(wantGroups[si].rawSkills))
				}
				for j := range wantGroups[si].rawSkills {
					if skillBatches[si].rawSkills[j].FindingKey != wantGroups[si].rawSkills[j].FindingKey {
						t.Fatalf("case %s shard %d idx %d order mismatch", tc.CaseID, si, j)
					}
				}
			}
		}
	}
	if singleSkillCases == 0 || multiSkillCases == 0 {
		t.Fatalf("expected both sk==1 and sk>=2 cases in blind200_gen, got single=%d multi=%d", singleSkillCases, multiSkillCases)
	}
	t.Logf("blind200_gen 200-case P1-3 invariants verified: sk==1=%d, sk>=2=%d", singleSkillCases, multiSkillCases)
}
