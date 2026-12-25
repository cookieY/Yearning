//go:build revieweval

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/platform/addrguard"
	"github.com/cookieY/YearningX/backend/internal/review/application"
	"github.com/cookieY/YearningX/backend/internal/review/evalharness"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
)

type evalRunRecord struct {
	RunID                      string                               `json:"run_id,omitempty"`
	CaseID                     string                               `json:"case_id"`
	FlowName                   string                               `json:"flow_name"`
	Round                      int                                  `json:"round"`
	State                      string                               `json:"state"`
	ErrCode                    int32                                `json:"err_code"`
	FailureReason              string                               `json:"failure_reason"`
	GatePassed                 bool                                 `json:"gate_passed"`
	GateReasonCodes            []string                             `json:"gate_reason_codes"`
	HighestSeverity            string                               `json:"highest_severity"`
	StatementCount             int64                                `json:"statement_count"`
	Findings                   []application.FindingView            `json:"findings"`
	ToolCalls                  []application.StandaloneEvalToolCall `json:"tool_calls"`
	Evidence                   []application.StandaloneEvalEvidence `json:"evidence"`
	Usage                      application.StandaloneEvalUsage      `json:"usage"`
	Summary                    string                               `json:"summary"`
	LatencyMS                  int64                                `json:"latency_ms"`
	StrippedBuiltinCount       int                                  `json:"stripped_builtin_count,omitempty"`
	AISkipReason               string                               `json:"ai_skip_reason,omitempty"`
	RepetitionLoopAborted      bool                                 `json:"repetition_loop_aborted,omitempty"`
	RepetitionLoopFallbackUsed bool                                 `json:"repetition_loop_fallback_used,omitempty"`
	ShardingTelemetry          *application.RuleShardingTelemetry   `json:"sharding_telemetry,omitempty"`
	HarnessMiss                bool                                 `json:"harness_miss"`
	HarnessMissKeys            []string                             `json:"harness_miss_keys"`
	WireTurns                  []evalharness.WireTurnTrace          `json:"wire_turns,omitempty"`
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	bundlePath := fs.String("bundle", "", "Path to revieweval-bundle-v1 JSON")
	corpusPath := fs.String("corpus", "paper/blind200_gen/blind200_gen_corpus.json", "Path to corpus JSON")
	suite := fs.String("suite", "", "Optional suite label recorded in run_meta.json")
	targetDBFlag := fs.String("target-database", "", "Fallback target_database for cases that omit it")
	outputLocaleFlag := fs.String("output-locale", "", "Fallback output_locale for cases that omit it")
	baseURL := fs.String("base-url", "http://127.0.0.1:8000/v1", "OpenAI-compatible base URL")
	modelName := fs.String("model", "", "Model name (overrides provider template model)")
	providerTpl := fs.String("provider-template", "san", "Provider template key in bundle (only san is parity-verified)")
	liveDB := fs.Bool("live-db", false, "Connect directly to live target MySQL/PG DBs (still zero PG18)")
	workdir := fs.String("workdir", "/tmp/yearning-f12-integration", "f12_stack workdir (for --live-db credential auto-discovery)")
	mysqlUser := fs.String("mysql-user", "", "Override MySQL target user in --live-db mode (password via REVIEWEVAL_MYSQL_PASS)")
	pgUser := fs.String("pg-user", "", "Override PostgreSQL target user in --live-db mode (password via REVIEWEVAL_PG_PASS)")
	rounds := fs.Int("rounds", 1, "Number of evaluation rounds")
	concurrency := fs.Int("concurrency", 4, "Concurrent cases per round")
	timeoutSec := fs.Int("timeout", 300, "Per-case timeout seconds")
	perModelTimeout := fs.Int("per-model-timeout", 0, "Optional override for PerModelTimeout seconds (0 = production default)")
	outDir := fs.String("out-dir", "", "Output directory (writes raw_results.jsonl and run_meta.json)")
	resume := fs.Bool("resume", false, "Resume skipping completed (round, case_id) entries in raw_results.jsonl")
	traceWire := fs.Bool("trace-wire", false, "Record Turn 1..N normalized request/response traces")
	captureBodies := fs.Bool("capture-bodies", false, "Include normalized request JSON and raw response body in wire_turns")
	allowEmptyBinding := fs.Bool("allow-empty-binding", false, "Allow empty stage schema binding (for negative/out-of-scope suites)")
	allowLoopback := fs.Bool("allow-loopback-datasource", true, "Allow loopback datasource targets in --live-db mode")
	enableRuleSharding := fs.Bool("enable-rule-sharding", false, "Enable exclusive rule sharding and independent non-blocking <exp> track")
	shardingStrategy := fs.String("sharding-strategy", "", "Override sharding_strategy (legacy_uuid|semantic; empty keeps template/default)")
	skillShardSize := fs.Int("skill-shard-size", 0, "Override skill_shard_size (20..40; 0 keeps template/default)")
	expShardSize := fs.Int("exp-shard-size", 0, "Override exp_shard_size (10..30; 0 keeps template/default)")
	maxShardConcurrency := fs.Int("max-shard-concurrency", 0, "Override max_shard_concurrency (1..4; 0 keeps template/default)")
	shardingMinTotalRules := fs.Int("sharding-min-total-rules", 0, "Override sharding_min_total_rules (0..60; 0 keeps legacy trigger)")
	stripDeterministicBuiltins := fs.Bool("strip-deterministic-builtin-rules", false, "Strip AST-complete deterministic builtin.* rules from LLM <rules> (independent of sharding)")
	only := fs.String("only", "", "Comma-separated case IDs to run")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *bundlePath == "" {
		return fmt.Errorf("--bundle is required")
	}
	if *outDir == "" {
		*outDir = filepath.Join("paper", "runs", "revieweval_"+time.Now().UTC().Format("20060102T150405Z"))
	}
	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return err
	}

	bundle, err := evalharness.LoadBundle(*bundlePath)
	if err != nil {
		return err
	}
	cases, _, err := loadCorpusCases(*corpusPath)
	if err != nil {
		return err
	}
	for i := range cases {
		if cases[i].TargetDatabase == "" && *targetDBFlag != "" {
			cases[i].TargetDatabase = *targetDBFlag
		}
		if cases[i].Locale == "" && *outputLocaleFlag != "" {
			cases[i].Locale = *outputLocaleFlag
		}
	}
	if filterList := splitCSV(*only); len(filterList) > 0 {
		allow := map[string]bool{}
		for _, id := range filterList {
			allow[id] = true
		}
		filtered := make([]evalharness.CorpusCase, 0, len(allow))
		for _, c := range cases {
			if allow[c.CaseID] {
				filtered = append(filtered, c)
			}
		}
		cases = filtered
	}
	if len(cases) == 0 {
		return fmt.Errorf("no matching cases selected")
	}

	// Build provider endpoint directly from recorded template (zero config drift).
	tpl, ok := bundle.ProviderTemplates[*providerTpl]
	if !ok {
		return fmt.Errorf("provider template %q not found in bundle", *providerTpl)
	}
	cfgMap, effSharding, err := buildEvalProviderConfig(
		tpl.Configuration,
		*enableRuleSharding,
		*shardingStrategy,
		*skillShardSize,
		*expShardSize,
		*maxShardConcurrency,
		*shardingMinTotalRules,
		*stripDeterministicBuiltins,
	)
	if err != nil {
		return err
	}
	effProfile := *providerTpl
	if v, ok := cfgMap["system_prompt_profile"].(string); ok && v != "" {
		effProfile = v
	}
	if effProfile != "san" {
		return fmt.Errorf("provider profile %q is not yet parity-verified in revieweval; only \"san\" is supported", effProfile)
	}
	mName := *modelName
	if mName == "" {
		mName = tpl.ModelName
	}
	key := strings.TrimSpace(os.Getenv("REVIEWEVAL_API_KEY"))
	if key == "" {
		key = "EMPTY"
	}
	ep := provider.Endpoint{
		ProviderID:          tpl.ProviderID,
		Name:                tpl.Name,
		ProviderKind:        tpl.ProviderKind,
		BaseURL:             strings.TrimRight(*baseURL, "/"),
		ModelName:           mName,
		SelectionPriority:   tpl.SelectionPriority,
		PrivacyContractHash: provider.PrivacyContractHashForProfile(effProfile),
		OutputSchemaHash:    provider.OutputSchemaHash,
		APIKey:              key,
		Configuration:       cfgMap,
	}

	// Use the SSRF-guarded production HTTP client; opt in to loopback only when --base-url targets 127.0.0.1/localhost/::1.
	if parsed, perr := url.Parse(*baseURL); perr == nil {
		h := strings.ToLower(parsed.Hostname())
		if h == "127.0.0.1" || h == "localhost" || h == "::1" {
			_ = os.Setenv(addrguard.LoopbackBypassEnv, "1")
		}
	}
	baseClient := provider.NewHTTPClient()
	wireClient := &provider.HTTPClient{
		Inner: &http.Client{
			Timeout:       baseClient.Inner.Timeout,
			CheckRedirect: baseClient.Inner.CheckRedirect,
			Transport:     &evalharness.WireTapTransport{Base: baseClient.Inner.Transport},
		},
	}

	var evalCfg application.StandaloneEvalConfig
	var liveConns map[string]*evalharness.LiveDatasourceConn
	if *liveDB {
		if *allowLoopback {
			addrguard.SetAllowLoopbackDatasource(true)
		}
		envMap := loadStackEnvFile(filepath.Join(*workdir, "work", "stack.env"))
		myUser := firstNonEmpty(*mysqlUser, envOr(envMap, "F12_MYSQL_USER", "yr"))
		myPass := firstNonEmpty(os.Getenv("REVIEWEVAL_MYSQL_PASS"), envOr(envMap, "F12_MYSQL_PASSWORD", readTrimmedFile(filepath.Join(*workdir, "work", "mysql-password.txt"))))
		pUser := firstNonEmpty(*pgUser, envOr(envMap, "F12_TARGET_USER", "yr"))
		pPass := firstNonEmpty(os.Getenv("REVIEWEVAL_PG_PASS"), envOr(envMap, "F12_TARGET_PASSWORD", readTrimmedFile(filepath.Join(*workdir, "work", "target-password.txt"))))
		liveConns = map[string]*evalharness.LiveDatasourceConn{}
		defer func() {
			for _, c := range liveConns {
				c.Close()
			}
		}()
		for _, fm := range bundle.Flows {
			for _, st := range fm.Stages {
				if _, exists := liveConns[st.DatasourceID]; exists {
					continue
				}
				cred := database.Credential{Username: myUser, Password: myPass}
				if st.CompatibilityMode == "postgresql" {
					cred = database.Credential{Username: pUser, Password: pPass}
				}
				info := application.DatasourceTargetInfo{
					ID: st.DatasourceID, Engine: st.Engine, CompatibilityMode: st.CompatibilityMode,
					Host: st.Host, Port: st.Port, DatabaseName: st.DatabaseName,
					IdentityFP: st.IdentityFP, Enabled: st.Enabled,
				}
				conn, cerr := evalharness.OpenLiveDatasource(context.Background(), info, cred, nil)
				if cerr != nil {
					return fmt.Errorf("open live datasource %s: %w", st.DatasourceID, cerr)
				}
				recDS := bundle.Datasources[st.DatasourceID]
				if recDS == nil || recDS.CurrentUser == "" {
					conn.Close()
					return fmt.Errorf("datasource %s missing recorded current_user in bundle (cannot verify --live-db role parity)", st.DatasourceID)
				}
				gotUser, uerr := evalharness.QueryCurrentUser(context.Background(), conn)
				if uerr != nil {
					conn.Close()
					return fmt.Errorf("verify current_user for datasource %s: %w", st.DatasourceID, uerr)
				}
				if gotUser != recDS.CurrentUser {
					conn.Close()
					return fmt.Errorf("datasource %s current_user mismatch: live=%q bundle=%q", st.DatasourceID, gotUser, recDS.CurrentUser)
				}
				liveConns[st.DatasourceID] = conn
			}
		}
		evalCfg = application.StandaloneEvalConfig{
			Flows:     bundle.Flows,
			Endpoints: []provider.Endpoint{ep},
			Dial: func(e provider.Endpoint) (provider.Client, error) {
				return provider.NewOpenAIAdapter(e, wireClient)
			},
			FactSourceFor: func(_ context.Context, dsID string, target application.FrozenDatasourceTarget, runID string) (tool.FactSource, func(), error) {
				c := liveConns[dsID]
				if c == nil {
					return nil, nil, application.ErrFactSourceUnavailable
				}
				return application.NewLiveFactSourceFromPool(c.Adapter, c.Pool, target, runID), func() {}, nil
			},
			DatasourceIdentityProbe: func(_ context.Context, dsID string, _ application.DatasourceTargetInfo) (database.ServerIdentity, error) {
				c := liveConns[dsID]
				if c == nil {
					return database.ServerIdentity{}, application.ErrFactSourceUnavailable
				}
				return c.Identity, nil
			},
			PostgresPathProbe:             evalharness.LivePGPathProbe(liveConns),
			PostgresRelationBatchResolver: evalharness.LivePGRelationBatchResolver(liveConns),
			PostgresCallableResolver:      evalharness.LivePGCallableResolver(liveConns),
			AllowEmptyBinding:             *allowEmptyBinding,
		}
	} else {
		evalCfg = application.StandaloneEvalConfig{
			Flows:     bundle.Flows,
			Endpoints: []provider.Endpoint{ep},
			Dial: func(e provider.Endpoint) (provider.Client, error) {
				return provider.NewOpenAIAdapter(e, wireClient)
			},
			FactSourceFor: func(ctx context.Context, dsID string, target application.FrozenDatasourceTarget, runID string) (tool.FactSource, func(), error) {
				return evalharness.NewReplayFactSource(bundle, dsID, target, runID, nil), func() {}, nil
			},
			DatasourceIdentityProbe:       evalharness.IdentityProbeFromBundle(bundle),
			PostgresPathProbe:             evalharness.PGPathProbeFromBundle(bundle),
			PostgresRelationBatchResolver: evalharness.PGRelationBatchResolverFromBundle(bundle),
			PostgresCallableResolver:      evalharness.PGCallableResolverFromBundle(bundle),
			AllowEmptyBinding:             *allowEmptyBinding,
		}
	}

	if *perModelTimeout > 0 {
		evalCfg.RuntimeBudget = &application.RuntimeBudgetConfig{
			PerModelTimeout: *perModelTimeout,
			MaxDurationSec:  max(*timeoutSec, *perModelTimeout*3),
		}
	}

	runner, err := application.NewStandaloneEvalRunner(evalCfg)
	if err != nil {
		return err
	}

	rawPath := filepath.Join(*outDir, "raw_results.jsonl")
	done := map[string]bool{}
	if *resume {
		done = loadCompletedKeys(rawPath)
	}
	flags := os.O_CREATE | os.O_WRONLY
	if *resume {
		flags |= os.O_APPEND
	} else {
		flags |= os.O_TRUNC
	}
	outFile, err := os.OpenFile(rawPath, flags, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = outFile.Close() }()

	var writeMu sync.Mutex
	totalMisses := 0
	totalExecuted := 0

	for round := 1; round <= *rounds; round++ {
		pending := make([]evalharness.CorpusCase, 0, len(cases))
		for _, c := range cases {
			if done[fmt.Sprintf("%d:%s", round, c.CaseID)] {
				continue
			}
			pending = append(pending, c)
		}
		if len(pending) == 0 {
			continue
		}

		sem := make(chan struct{}, max(*concurrency, 1))
		var wg sync.WaitGroup
		for _, c := range pending {
			wg.Add(1)
			go func(cc evalharness.CorpusCase) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(*timeoutSec)*time.Second)
				defer cancel()

				missTracker := evalharness.NewMissTracker()
				ctx = evalharness.WithMissTracker(ctx, missTracker)

				var wc *evalharness.WireCaseContext
				if len(cc.OperationalContext) > 0 || *traceWire || *captureBodies {
					wc = &evalharness.WireCaseContext{
						CaseID:             cc.CaseID,
						OperationalContext: cc.OperationalContext,
						CaptureBodies:      *captureBodies,
					}
					ctx = evalharness.WithWireCaseContext(ctx, wc)
				}

				res, rerr := runner.RunCase(ctx, application.StandaloneEvalCaseInput{
					FlowKey:        cc.FlowName,
					SQL:            []byte(cc.SQL),
					TargetDatabase: cc.TargetDatabase,
					OutputLocale:   cc.Locale,
				})
				rec := evalRunRecord{
					CaseID:   cc.CaseID,
					FlowName: cc.FlowName,
					Round:    round,
				}
				if rerr != nil {
					rec.State = "harness_error"
					rec.FailureReason = rerr.Error()
				} else {
					rec.RunID = res.RunID
					rec.State = res.State
					rec.ErrCode = res.ErrCode
					rec.FailureReason = res.FailureReason
					rec.GatePassed = res.GatePassed
					rec.GateReasonCodes = res.GateReasonCodes
					rec.HighestSeverity = res.HighestSeverity
					rec.StatementCount = res.StatementCount
					rec.Findings = res.Findings
					rec.ToolCalls = res.ToolCalls
					rec.Evidence = res.Evidence
					rec.Usage = res.Usage
					rec.Summary = res.Summary
					rec.LatencyMS = res.LatencyMS
					rec.StrippedBuiltinCount = res.StrippedBuiltinCount
					rec.AISkipReason = res.AISkipReason
					rec.RepetitionLoopAborted = res.RepetitionLoopAborted
					rec.RepetitionLoopFallbackUsed = res.RepetitionLoopFallbackUsed
					rec.ShardingTelemetry = res.ShardingTelemetry
				}
				missKeys := missTracker.Keys()
				if len(missKeys) > 0 {
					rec.HarnessMiss = true
					rec.HarnessMissKeys = missKeys
				}
				if wc != nil && (*traceWire || *captureBodies) {
					rec.WireTurns = wc.Traces()
				}
				line, _ := json.Marshal(rec)
				writeMu.Lock()
				_, _ = outFile.Write(append(line, '\n'))
				totalExecuted++
				if rec.HarnessMiss {
					totalMisses++
				}
				writeMu.Unlock()
			}(c)
		}
		wg.Wait()
	}

	suiteLabel := strings.TrimSpace(*suite)
	if suiteLabel == "" {
		suiteLabel = inferSuiteName(*corpusPath)
	}
	meta := map[string]any{
		"suite":                             suiteLabel,
		"bundle_path":                       *bundlePath,
		"bundle_version":                    bundle.BundleVersion,
		"bundle_git_sha":                    bundle.GitSHA,
		"bundle_git_dirty":                  bundle.GitDirty,
		"policy_digest":                     bundle.PolicyDigest,
		"mode":                              map[bool]string{true: "live-db", false: "replay"}[*liveDB],
		"provider_template":                 *providerTpl,
		"prompt_profile":                    effProfile,
		"model":                             mName,
		"base_url":                          *baseURL,
		"enable_rule_sharding":              effSharding.Enabled,
		"sharding_strategy":                 effSharding.ShardingStrategy,
		"skill_shard_size":                  effSharding.SkillShardSize,
		"exp_shard_size":                    effSharding.ExpShardSize,
		"max_shard_concurrency":             effSharding.MaxShardConcurrency,
		"sharding_min_total_rules":          effSharding.MinTotalRules,
		"strip_deterministic_builtin_rules": provider.StripDeterministicBuiltinRulesEnabled(cfgMap),
		"rounds":                            *rounds,
		"cases_selected":                    len(cases),
		"cases_executed":                    totalExecuted,
		"harness_miss_count":                totalMisses,
		"valid":                             totalMisses == 0,
		"finished_at":                       time.Now().UTC().Format(time.RFC3339),
	}
	metaRaw, _ := json.MarshalIndent(meta, "", "  ")
	_ = os.WriteFile(filepath.Join(*outDir, "run_meta.json"), append(metaRaw, '\n'), 0o644)
	fmt.Printf("revieweval run done: executed=%d harness_miss=%d valid=%v out=%s\n", totalExecuted, totalMisses, totalMisses == 0, *outDir)
	return nil
}

func buildEvalProviderConfig(
	tplCfg map[string]any,
	enableSharding bool,
	strategy string,
	skillSize, expSize, maxConc, minTotalRules int,
	stripDeterministicBuiltins bool,
) (map[string]any, provider.RuleShardingConfig, error) {
	cfgMap := make(map[string]any, len(tplCfg)+7)
	for k, v := range tplCfg {
		cfgMap[k] = v
	}
	if enableSharding {
		cfgMap[provider.ConfigKeyEnableRuleSharding] = true
	}
	if s := strings.TrimSpace(strategy); s != "" {
		cfgMap[provider.ConfigKeyShardingStrategy] = s
	}
	if skillSize < 0 {
		return nil, provider.RuleShardingConfig{}, fmt.Errorf("--skill-shard-size must be >= 0, got %d", skillSize)
	}
	if expSize < 0 {
		return nil, provider.RuleShardingConfig{}, fmt.Errorf("--exp-shard-size must be >= 0, got %d", expSize)
	}
	if maxConc < 0 {
		return nil, provider.RuleShardingConfig{}, fmt.Errorf("--max-shard-concurrency must be >= 0, got %d", maxConc)
	}
	if minTotalRules < 0 {
		return nil, provider.RuleShardingConfig{}, fmt.Errorf("--sharding-min-total-rules must be >= 0, got %d", minTotalRules)
	}
	if skillSize > 0 {
		cfgMap[provider.ConfigKeySkillShardSize] = float64(skillSize)
	}
	if expSize > 0 {
		cfgMap[provider.ConfigKeyExpShardSize] = float64(expSize)
	}
	if maxConc > 0 {
		cfgMap[provider.ConfigKeyMaxShardConcurrency] = float64(maxConc)
	}
	if minTotalRules > 0 {
		cfgMap[provider.ConfigKeyShardingMinTotalRules] = float64(minTotalRules)
	}
	if stripDeterministicBuiltins {
		cfgMap[provider.ConfigKeyStripDeterministicBuiltinRules] = true
	}
	// Validate user-facing configuration keys while preserving bundle's system-managed structured_output_mode.
	validateCfg := make(map[string]any, len(cfgMap))
	for k, v := range cfgMap {
		if k != provider.ConfigKeyOutputMode {
			validateCfg[k] = v
		}
	}
	if err := application.ValidateProviderConfiguration(validateCfg); err != nil {
		return nil, provider.RuleShardingConfig{}, fmt.Errorf("invalid provider configuration: %w", err)
	}
	eff := provider.ResolveRuleShardingConfig(cfgMap)
	if !eff.Enabled && (strings.TrimSpace(strategy) != "" || skillSize > 0 || expSize > 0 || maxConc > 0 || minTotalRules > 0) {
		return nil, provider.RuleShardingConfig{}, fmt.Errorf("sharding sub-flags (--sharding-strategy/--skill-shard-size/--exp-shard-size/--max-shard-concurrency/--sharding-min-total-rules) require --enable-rule-sharding or enable_rule_sharding=true in template")
	}
	return cfgMap, eff, nil
}

func loadCompletedKeys(path string) map[string]bool {
	out := map[string]bool{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		var rec struct {
			CaseID string `json:"case_id"`
			Round  int    `json:"round"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.CaseID != "" {
			out[fmt.Sprintf("%d:%s", rec.Round, rec.CaseID)] = true
		}
	}
	return out
}

func readTrimmedFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
