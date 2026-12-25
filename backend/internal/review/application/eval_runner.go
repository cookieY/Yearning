//go:build revieweval

// eval_runner.go provides the standalone, database-free evaluation runner and read-only
// recording helpers used by backend/cmd/revieweval.
// Production Services (cmd/yearning serve) never calls these helpers.
package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"gorm.io/gorm"

	"github.com/cookieY/YearningX/backend/internal/crypto"
	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/display"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/persistence"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
)

// NewLiveFactSourceFromPool returns the production factSource bound to an already-opened PurposeReview pool.
func NewLiveFactSourceFromPool(adapter database.Adapter, pool *database.PurposePool, target FrozenDatasourceTarget, runID string) tool.FactSource {
	return &factSource{adapter: adapter, pool: pool, target: target, runID: runID}
}

// NewFrozenDatasourceTarget validates and constructs a FrozenDatasourceTarget from target info and probed identity.
func NewFrozenDatasourceTarget(info DatasourceTargetInfo, id database.ServerIdentity) (FrozenDatasourceTarget, error) {
	if !info.Enabled || info.IdentityFP == nil || *info.IdentityFP == "" {
		return FrozenDatasourceTarget{}, ErrFactSourceUnavailable
	}
	dbName := ""
	if info.DatabaseName != nil {
		dbName = *info.DatabaseName
	}
	if info.CompatibilityMode == "postgresql" && dbName == "" {
		dbName = id.DatabaseName
	}
	target := FrozenDatasourceTarget{
		SchemaVersion:        stageDatasourceTargetVersion,
		DatasourceID:         info.ID,
		Engine:               info.Engine,
		CompatibilityMode:    info.CompatibilityMode,
		Host:                 info.Host,
		Port:                 info.Port,
		DatabaseName:         dbName,
		ConfiguredIdentityFP: *info.IdentityFP,
		EngineFamily:         id.EngineFamily,
		ServerVersion:        id.ServerVersion,
		InstanceMarker:       id.InstanceMarker,
		LowerCaseTableNames:  id.LowerCaseTableNames,
		SystemIdentifier:     id.SystemIdentifier,
		DatabaseOID:          id.DatabaseOID,
		ConfiguredEndpointID: id.ConfiguredEndpointID,
	}
	if err := target.validate(); err != nil {
		return FrozenDatasourceTarget{}, err
	}
	return target, nil
}

// OpenDatasourceCredentials resolves the read-only review/query credential and TLS material from metadata DB.
func OpenDatasourceCredentials(ctx context.Context, svc *Services, datasourceID string) (database.Credential, *database.TLSMaterial, error) {
	if svc == nil || svc.DB == nil || svc.Crypter == nil {
		return database.Credential{}, nil, errors.New("eval: metadata db unavailable")
	}
	cred, err := openCredential(ctx, svc.DB, svc.Crypter, datasourceID)
	if err != nil {
		return database.Credential{}, nil, err
	}
	mat, err := openTLS(ctx, svc.DB, svc.Crypter, datasourceID)
	if err != nil {
		return database.Credential{}, nil, err
	}
	return cred, mat, nil
}

// OpenDatasourceExecutionCredentials resolves the execution credential (for PG search_path probing)
// and TLS material from metadata DB, matching postgres_search_path_runtime.go.
func OpenDatasourceExecutionCredentials(ctx context.Context, svc *Services, datasourceID string) (database.Credential, *database.TLSMaterial, error) {
	if svc == nil || svc.DB == nil || svc.Crypter == nil {
		return database.Credential{}, nil, errors.New("eval: metadata db unavailable")
	}
	cred, err := openCredentialForPurpose(ctx, svc.DB, svc.Crypter, datasourceID, "execution")
	if err != nil {
		return database.Credential{}, nil, err
	}
	mat, err := openTLS(ctx, svc.DB, svc.Crypter, datasourceID)
	if err != nil {
		return database.Credential{}, nil, err
	}
	return cred, mat, nil
}

// ResolveRepresentativeSQLFromContext resolves a fingerprint group's representative SQL
// using the exact resolver bound into ctx during ephemeral stage execution.
func ResolveRepresentativeSQLFromContext(ctx context.Context, runID, groupID string) (string, bool, error) {
	fn := representativeSQLResolverFromContext(ctx)
	if fn == nil {
		return "", false, nil
	}
	return fn(runID, groupID)
}

// PostgresExtraSchemasFromContext returns any explicit PG schemas passed to resolvePostgresRelationBaselines.
func PostgresExtraSchemasFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	v, _ := ctx.Value(postgresExtraSchemasKey{}).([]string)
	if len(v) == 0 {
		return nil
	}
	return append([]string(nil), v...)
}

// AbsentTableMetadataFact delegates directly to the production absent-table metadata constructor.
func AbsentTableMetadataFact(schema, table string) map[string]any {
	return absentTableMetadataFact(schema, table)
}

// AbsentTableStatisticsFact delegates directly to the production absent-table statistics constructor.
func AbsentTableStatisticsFact(schema, table string) map[string]any {
	return absentTableStatisticsFact(schema, table)
}

// AbsentIndexMetadataFact delegates directly to the production absent-table index constructor.
func AbsentIndexMetadataFact(schema, table string) map[string]any {
	return absentIndexMetadataFact(schema, table)
}

// RecordedStage is the serializable stage metadata snapshot for a single flow stage.
type RecordedStage struct {
	ID                string  `json:"id"`
	Position          int     `json:"position"`
	DatasourceID      string  `json:"datasource_id"`
	Engine            string  `json:"engine"`
	CompatibilityMode string  `json:"compatibility_mode"`
	Host              string  `json:"host"`
	Port              int     `json:"port"`
	DatabaseName      *string `json:"database_name,omitempty"`
	IdentityFP        *string `json:"identity_fingerprint,omitempty"`
	Enabled           bool    `json:"enabled"`
}

// RecordedFlowMetadata captures the complete immutable policy snapshot and stage rows for a flow.
type RecordedFlowMetadata struct {
	FlowID              string              `json:"flow_id"`
	FlowName            string              `json:"flow_name"`
	FlowType            string              `json:"flow_type"`
	FlowStatus          string              `json:"flow_status"`
	RuleSetID           *string             `json:"rule_set_id,omitempty"`
	FlowVersion         int64               `json:"flow_version"`
	Policy              *FrozenReviewPolicy `json:"policy"`
	PolicyCanonicalHash string              `json:"policy_canonical_hash"`
	FlowHash            string              `json:"flow_hash"`
	RuleHash            string              `json:"rule_hash"`
	ToolHash            string              `json:"tool_hash"`
	Profile             string              `json:"profile"`
	Stages              []RecordedStage     `json:"stages"`
}

// RecordedProviderTemplate captures a secret-free AI Provider endpoint configuration.
type RecordedProviderTemplate struct {
	ProviderID        string         `json:"provider_id"`
	Name              string         `json:"name"`
	ProviderKind      string         `json:"provider_kind"`
	ModelName         string         `json:"model_name"`
	SelectionPriority int            `json:"selection_priority"`
	Configuration     map[string]any `json:"configuration,omitempty"`
}

// RecordFlowMetadata reads a flow's complete FrozenReviewPolicy, hashes, profile, and stage rows
// from PostgreSQL metadata DB without mutating any state.
func RecordFlowMetadata(ctx context.Context, svc *Services, flowIDOrName string) (*RecordedFlowMetadata, error) {
	if svc == nil || svc.DB == nil {
		return nil, errors.New("eval: metadata db unavailable")
	}
	var flow struct {
		ID        string
		Name      string
		FlowType  string
		Status    string
		RuleSetID *string
		Version   int64
	}
	err := svc.DB.WithContext(ctx).Raw(`
		select id::text as id, name, flow_type, status, rule_set_id::text as rule_set_id, version
		from flows where id::text = ? or name = ? limit 1`, flowIDOrName, flowIDOrName).Scan(&flow).Error
	if err != nil {
		return nil, err
	}
	if flow.ID == "" {
		return nil, fmt.Errorf("eval: flow %q not found", flowIDOrName)
	}
	fr := flowRow{
		ID: flow.ID, FlowType: flow.FlowType, Status: flow.Status,
		RuleSetID: flow.RuleSetID, Version: flow.Version,
	}
	policy, flowHash, ruleHash, toolHash, err := svc.freezeReviewPolicy(ctx, svc.DB, flow.ID, fr)
	if err != nil {
		return nil, err
	}
	canonHash, _, err := canonicalReviewPolicyIdentity(*policy)
	if err != nil {
		return nil, err
	}
	profile, err := svc.flowProfile(ctx, svc.DB, flow.ID)
	if err != nil {
		return nil, err
	}
	stages, err := svc.loadFlowStages(ctx, svc.DB, flow.ID)
	if err != nil {
		return nil, err
	}
	recStages := make([]RecordedStage, 0, len(stages))
	for _, st := range stages {
		recStages = append(recStages, RecordedStage{
			ID: st.ID, Position: st.Position, DatasourceID: st.DatasourceID,
			Engine: st.Engine, CompatibilityMode: st.CompatibilityMode,
			Host: st.Host, Port: st.Port, DatabaseName: st.DatabaseName,
			IdentityFP: st.IdentityFP, Enabled: st.Enabled,
		})
	}
	return &RecordedFlowMetadata{
		FlowID: flow.ID, FlowName: flow.Name, FlowType: flow.FlowType, FlowStatus: flow.Status,
		RuleSetID: flow.RuleSetID, FlowVersion: flow.Version,
		Policy: policy, PolicyCanonicalHash: canonHash,
		FlowHash: flowHash, RuleHash: ruleHash, ToolHash: toolHash,
		Profile: profile.String(), Stages: recStages,
	}, nil
}

// RecordProviderTemplates reads AI Provider configurations from PostgreSQL metadata DB with all API keys stripped.
func RecordProviderTemplates(ctx context.Context, svc *Services) ([]RecordedProviderTemplate, error) {
	if svc == nil || svc.DB == nil {
		return nil, errors.New("eval: metadata db unavailable")
	}
	var rows []struct {
		ID                string
		Name              string
		ProviderKind      string
		ModelName         string
		SelectionPriority int
		Configuration     []byte
	}
	err := svc.DB.WithContext(ctx).Raw(`
		select id::text as id, name, provider_kind, model_name, selection_priority, configuration::text as configuration
		from ai_providers order by selection_priority, name`).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]RecordedProviderTemplate, 0, len(rows))
	for _, r := range rows {
		out = append(out, RecordedProviderTemplate{
			ProviderID: r.ID, Name: r.Name, ProviderKind: r.ProviderKind,
			ModelName: r.ModelName, SelectionPriority: r.SelectionPriority,
			Configuration: decodeConfiguration(r.Configuration),
		})
	}
	return out, nil
}

// StandaloneEvalConfig wires a zero-metadata-DB evaluation runner over the production ephemeral engine.
type StandaloneEvalConfig struct {
	Flows                         map[string]*RecordedFlowMetadata
	Endpoints                     []provider.Endpoint
	Dial                          func(provider.Endpoint) (provider.Client, error)
	FactSourceFor                 func(ctx context.Context, datasourceID string, target FrozenDatasourceTarget, runID string) (tool.FactSource, func(), error)
	DatasourceIdentityProbe       func(ctx context.Context, dsID string, row DatasourceTargetInfo) (database.ServerIdentity, error)
	PostgresPathProbe             PostgresPathProbe
	PostgresRelationResolver      PostgresRelationResolver
	PostgresRelationBatchResolver PostgresRelationBatchResolver
	PostgresCallableResolver      PostgresCallableResolver
	RuntimeBudget                 *RuntimeBudgetConfig
	OutputLocale                  string
	// AllowEmptyBinding permits cases intentionally expected to fail scope binding (e.g., sql_schema_out_of_scope).
	AllowEmptyBinding bool
}

// DatasourceTargetInfo exposes datasource identity fields to external probe callbacks.
type DatasourceTargetInfo struct {
	ID                string
	Engine            string
	CompatibilityMode string
	Host              string
	Port              int
	DatabaseName      *string
	IdentityFP        *string
	Enabled           bool
}

// StandaloneEvalCaseInput describes one case executed by StandaloneEvalRunner.
type StandaloneEvalCaseInput struct {
	FlowKey        string
	SQL            []byte
	TargetDatabase string
	OutputLocale   string
}

// StandaloneEvalUsage records in-memory token and latency metrics without PostgreSQL ledger writes.
type StandaloneEvalUsage struct {
	ProviderName string `json:"provider_name"`
	ModelName    string `json:"model_name"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	Calls        int    `json:"calls"`
	Turns        int    `json:"turns"`
}

// StandaloneEvalToolCall records normalized tool-call metadata for parity diffing.
type StandaloneEvalToolCall struct {
	ToolName  string `json:"tool_name"`
	Success   bool   `json:"success"`
	ErrorCode *int   `json:"error_code,omitempty"`
}

// StandaloneEvalEvidence exposes decrypted normalized fact evidence for parity comparison.
type StandaloneEvalEvidence struct {
	FactID     string `json:"fact_id"`
	SourceRef  string `json:"source_ref"`
	FactSHA256 string `json:"fact_sha256"`
	FactJSON   string `json:"fact_json,omitempty"`
}

// StandaloneEvalResult holds the complete in-memory result of one evaluation case.
type StandaloneEvalResult struct {
	RunID                      string                   `json:"run_id"`
	State                      string                   `json:"state"`
	ErrCode                    int32                    `json:"err_code"`
	FailureReason              string                   `json:"failure_reason"`
	GatePassed                 bool                     `json:"gate_passed"`
	GateReasonCodes            []string                 `json:"gate_reason_codes"`
	HighestSeverity            string                   `json:"highest_severity"`
	StatementCount             int64                    `json:"statement_count"`
	FingerprintGroupCount      int64                    `json:"fingerprint_group_count"`
	Findings                   []FindingView            `json:"findings"`
	ToolCalls                  []StandaloneEvalToolCall `json:"tool_calls"`
	Evidence                   []StandaloneEvalEvidence `json:"evidence"`
	Usage                      StandaloneEvalUsage      `json:"usage"`
	Summary                    string                   `json:"summary"`
	LatencyMS                  int64                    `json:"latency_ms"`
	StrippedBuiltinCount       int                      `json:"stripped_builtin_count,omitempty"`
	AISkipReason               string                   `json:"ai_skip_reason,omitempty"`
	RepetitionLoopAborted      bool                     `json:"repetition_loop_aborted,omitempty"`
	RepetitionLoopFallbackUsed bool                     `json:"repetition_loop_fallback_used,omitempty"`
	ShardingTelemetry          *RuleShardingTelemetry   `json:"sharding_telemetry,omitempty"`
}

// StandaloneEvalRunner executes reviews strictly in memory using the production AgentRunner.
type StandaloneEvalRunner struct {
	cfg    StandaloneEvalConfig
	svc    *Services
	runner *AgentRunner
	ledger *memoryBudgetLedger
	flows  map[string]*RecordedFlowMetadata
}

// NewStandaloneEvalRunner constructs a StandaloneEvalRunner with an ephemeral in-memory Crypter
// and strictly nil DB and Recorder pointers.
func NewStandaloneEvalRunner(cfg StandaloneEvalConfig) (*StandaloneEvalRunner, error) {
	if len(cfg.Flows) == 0 {
		return nil, errors.New("eval: at least one flow metadata entry is required")
	}
	if cfg.FactSourceFor == nil {
		return nil, errors.New("eval: FactSourceFor is required")
	}
	if cfg.DatasourceIdentityProbe == nil {
		return nil, errors.New("eval: DatasourceIdentityProbe is required")
	}
	crypter, err := newEphemeralCrypter()
	if err != nil {
		return nil, err
	}
	engine, err := fingerprint.NewEngine(fingerprint.CryptoSigner{C: crypter}, fingerprint.Options{})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]*RecordedFlowMetadata, len(cfg.Flows))
	for _, fm := range cfg.Flows {
		if fm == nil || fm.Policy == nil {
			return nil, errors.New("eval: nil flow metadata or policy")
		}
		byID[fm.FlowID] = fm
	}
	ledger := newMemoryBudgetLedger()
	svc := &Services{
		DB:                            nil,
		Crypter:                       crypter,
		Recorder:                      nil,
		Engine:                        engine,
		Ephemeral:                     NewEphemeralStore(30 * time.Minute),
		stageMeta:                     memoryStageMetadataStore{flows: byID},
		providerStore:                 memoryProviderChainStore{endpoints: cfg.Endpoints},
		budgetLedger:                  ledger,
		PostgresPathProbe:             cfg.PostgresPathProbe,
		PostgresRelationResolver:      cfg.PostgresRelationResolver,
		PostgresRelationBatchResolver: cfg.PostgresRelationBatchResolver,
		PostgresCallableResolver:      cfg.PostgresCallableResolver,
	}
	svc.DatasourceIdentityProbe = func(ctx context.Context, _ *gorm.DB, _ *crypto.Crypter, row datasourceTargetRow) (database.ServerIdentity, error) {
		return cfg.DatasourceIdentityProbe(ctx, row.ID, DatasourceTargetInfo{
			ID: row.ID, Engine: row.Engine, CompatibilityMode: row.CompatibilityMode,
			Host: row.Host, Port: row.Port, DatabaseName: row.DatabaseName,
			IdentityFP: row.IdentityFP, Enabled: row.Enabled,
		})
	}
	dial := cfg.Dial
	if dial == nil {
		dial = func(ep provider.Endpoint) (provider.Client, error) {
			return provider.NewOpenAIAdapter(ep, nil)
		}
	}
	runner := NewAgentRunner(svc, AgentDeps{
		Dial:          dial,
		FactSourceFor: cfg.FactSourceFor,
		RuntimeBudget: cfg.RuntimeBudget,
	})
	return &StandaloneEvalRunner{
		cfg: cfg, svc: svc, runner: runner, ledger: ledger, flows: cfg.Flows,
	}, nil
}

// RunCase runs a single SQL review case synchronously through the production ephemeral engine.
func (e *StandaloneEvalRunner) RunCase(ctx context.Context, in StandaloneEvalCaseInput) (*StandaloneEvalResult, error) {
	start := time.Now()
	fm, ok := e.flows[in.FlowKey]
	if !ok {
		return nil, fmt.Errorf("eval: unknown flow %q", in.FlowKey)
	}
	targetDB := in.TargetDatabase
	if targetDB != "" {
		if err := ValidateTargetDatabase(targetDB); err != nil {
			return &StandaloneEvalResult{
				State: "rejected", ErrCode: failureCodeOf(err), FailureReason: failureNameOf(err),
				LatencyMS: time.Since(start).Milliseconds(),
			}, nil
		}
	}
	profile, err := fingerprint.ParseProfile(fm.Profile)
	if err != nil {
		return nil, fmt.Errorf("eval: invalid flow profile %q: %w", fm.Profile, err)
	}
	locale := in.OutputLocale
	if locale == "" {
		locale = e.cfg.OutputLocale
	}
	er, err := e.svc.newEphemeralRun(
		"revieweval",
		EphemeralStartInput{
			FlowID:         fm.FlowID,
			SQL:            in.SQL,
			TargetDatabase: targetDB,
			OutputLocale:   locale,
		},
		targetDB,
		fm.Policy,
		fm.FlowHash,
		fm.RuleHash,
		fm.ToolHash,
		fm.FlowVersion,
		fm.FlowVersion,
		profile,
	)
	if err != nil {
		return &StandaloneEvalResult{
			State: "rejected", ErrCode: failureCodeOf(err), FailureReason: failureNameOf(err),
			LatencyMS: time.Since(start).Milliseconds(),
		}, nil
	}
	wireRunID := deterministicUUIDv4("revieweval-run-v1", in.FlowKey, string(in.SQL), targetDB, ResolveOutputLocale(locale))
	e.runner.ExecuteEphemeralRun(context.WithValue(ctx, wireRunIDContextKey{}, wireRunID), er)
	res, err := e.buildResult(er, time.Since(start))
	if err != nil {
		return nil, err
	}
	if !e.cfg.AllowEmptyBinding && res.FailureReason != "sql_schema_out_of_scope" && res.State != "failed" {
		if berr := e.AssertBindingsNonEmpty(ctx, er); berr != nil {
			return nil, berr
		}
	}
	return res, nil
}

// GroupingPreview runs ephemeralGrouping only to discover exact representative SQL and PG bindings for recording.
func (e *StandaloneEvalRunner) GroupingPreview(ctx context.Context, in StandaloneEvalCaseInput) ([]string, map[string]string, error) {
	fm, ok := e.flows[in.FlowKey]
	if !ok {
		return nil, nil, fmt.Errorf("eval: unknown flow %q", in.FlowKey)
	}
	profile, err := fingerprint.ParseProfile(fm.Profile)
	if err != nil {
		return nil, nil, err
	}
	er, err := e.svc.newEphemeralRun(
		"revieweval",
		EphemeralStartInput{FlowID: fm.FlowID, SQL: in.SQL, TargetDatabase: in.TargetDatabase, OutputLocale: in.OutputLocale},
		in.TargetDatabase, fm.Policy, fm.FlowHash, fm.RuleHash, fm.ToolHash, fm.FlowVersion, fm.FlowVersion, profile,
	)
	if err != nil {
		return nil, nil, err
	}
	if err := e.runner.ephemeralGrouping(ctx, er); err != nil {
		return nil, nil, err
	}
	er.mu.RLock()
	defer er.mu.RUnlock()
	dsIDs := make([]string, 0, len(er.Snapshots))
	for _, sn := range er.Snapshots {
		dsIDs = append(dsIDs, sn.DatasourceID)
	}
	repSQL := make(map[string]string, len(er.repSQLByGroup))
	for gid, sqlText := range er.repSQLByGroup {
		repSQL[gid] = sqlText
	}
	return dsIDs, repSQL, nil
}

// AssertBindingsNonEmpty exposes the schema-binding sanity check used during parity verification.
func (e *StandaloneEvalRunner) AssertBindingsNonEmpty(ctx context.Context, er *EphemeralRun) error {
	er.mu.RLock()
	run := er.Run
	snaps := append([]persistence.StageReviewSnapshotModel(nil), er.Snapshots...)
	er.mu.RUnlock()
	bindings := e.runner.frozenStageSchemasForFlow(
		ctx, nil, er.FlowID, &run, snaps,
		func(dsID string) []provider.AnonymizedGroup { return ephemeralStageGroups(er, dsID) },
		er.Mapper, er.TargetDatabase,
	)
	for _, sn := range snaps {
		b := bindings[sn.StagePosition]
		if b == nil || (!b.defensible && len(b.schemas) == 0 && b.postgres == nil) {
			return fmt.Errorf("eval: empty stage schema binding at stage %d (flow=%s)", sn.StagePosition, er.FlowID)
		}
	}
	return nil
}

func (e *StandaloneEvalRunner) buildResult(er *EphemeralRun, elapsed time.Duration) (*StandaloneEvalResult, error) {
	er.mu.RLock()
	run := er.Run
	state := er.state
	errCode := er.ErrCode
	failure := er.Failure
	snapshots := append([]persistence.StageReviewSnapshotModel(nil), er.Snapshots...)
	findings := append([]ephemeralFinding(nil), er.Findings...)
	facts := append([]ephemeralFact(nil), er.Facts...)
	toolCalls := append([]persistence.ReviewToolCallModel(nil), er.ToolCalls...)
	er.mu.RUnlock()

	usage := e.ledger.take(er.ID)
	var usageView *RunUsageView
	if usage.Calls > 0 || usage.InputTokens > 0 || usage.OutputTokens > 0 {
		usageView = &RunUsageView{
			ProviderName: usage.ProviderName, ModelName: usage.ModelName,
			InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens,
			Currency: "USD",
		}
	}
	findingCounts := make(map[string]int64, len(snapshots))
	for i := range findings {
		findingCounts[findings[i].SnapID]++
	}
	evidenceCounts := make(map[string]int64, len(snapshots))
	for i := range facts {
		evidenceCounts[facts[i].SnapID]++
	}
	view, err := assembleRunView(e.svc.Crypter, er.ID, er.DraftID, string(state), &run, snapshots, findingCounts, evidenceCounts, usageView)
	if err != nil {
		return nil, err
	}
	renderer, err := display.NewRendererFromPairs(er.Mapper.Snapshot())
	if err != nil {
		return nil, err
	}
	summary := ""
	highest := string(domain.SeverityNone)
	for _, st := range view.StageResults {
		if domain.SeverityRank(domain.Severity(st.HighestSeverity)) > domain.SeverityRank(domain.Severity(highest)) {
			highest = st.HighestSeverity
		}
		if st.Summary != nil {
			txt, _ := renderer.RestorePointerLimit(st.Summary, 4000)
			if txt != nil {
				summary = *txt
			}
		}
	}
	snapPos := make(map[string]int, len(snapshots))
	for _, sn := range snapshots {
		snapPos[sn.ID] = int(sn.StagePosition)
	}
	findingViews := make([]FindingView, 0, len(findings))
	for _, f := range findings {
		gid := f.GroupID
		var gidPtr *string
		if gid != "" {
			gidPtr = &gid
		}
		var sug *string
		if f.Suggestion != "" {
			rawSug := f.Suggestion
			sug, _ = renderer.RestorePointer(&rawSug)
		}
		title, _ := renderer.RestoreText(f.Title)
		msg, _ := renderer.RestoreText(f.Message)
		findingViews = append(findingViews, FindingView{
			ID:                 f.ID,
			StagePosition:      snapPos[f.SnapID],
			FingerprintGroupID: gidPtr,
			Category:           f.Category,
			Severity:           f.Severity,
			Title:              title,
			Message:            msg,
			Suggestion:         sug,
			EvidenceIDs:        append([]string{}, f.Evidence...),
		})
	}
	sort.Slice(findingViews, func(i, j int) bool {
		if findingViews[i].StagePosition != findingViews[j].StagePosition {
			return findingViews[i].StagePosition < findingViews[j].StagePosition
		}
		if findingViews[i].Severity != findingViews[j].Severity {
			return findingViews[i].Severity < findingViews[j].Severity
		}
		if findingViews[i].Category != findingViews[j].Category {
			return findingViews[i].Category < findingViews[j].Category
		}
		return findingViews[i].Title < findingViews[j].Title
	})
	tcViews := make([]StandaloneEvalToolCall, 0, len(toolCalls))
	for _, tc := range toolCalls {
		tcViews = append(tcViews, StandaloneEvalToolCall{
			ToolName: tc.ToolName, Success: tc.Success, ErrorCode: tc.ErrorCode,
		})
	}
	evViews := make([]StandaloneEvalEvidence, 0, len(facts))
	for _, fact := range facts {
		plain, oerr := openPayload(e.svc.Crypter, "evidence_facts", fact.ID, "normalized_fact_ciphertext", fact.FactEnv)
		if oerr != nil {
			return nil, oerr
		}
		sum := sha256.Sum256(plain)
		evViews = append(evViews, StandaloneEvalEvidence{
			FactID: fact.ID, SourceRef: fact.SourceRef,
			FactSHA256: hex.EncodeToString(sum[:]), FactJSON: string(plain),
		})
	}
	reasonCodes := make([]string, len(view.Gate.ReasonCodes))
	copy(reasonCodes, view.Gate.ReasonCodes)
	var shardingTel *RuleShardingTelemetry
	strippedBuiltinCount := 0
	aiSkipReason := ""
	repetitionLoopAborted := false
	repetitionLoopFallbackUsed := false
	for _, sn := range snapshots {
		env, ok := er.ContextEnvelopes[sn.ID]
		if !ok {
			env = crypto.Envelope{
				Ciphertext: sn.NormalizedContextCiphertext,
				Nonce:      sn.NormalizedContextNonce,
				KeyID:      sn.NormalizedContextKeyID,
				Algorithm:  sn.NormalizedContextAlgorithm,
			}
		}
		if ctxMap, cerr := openStageReviewContext(e.svc.Crypter, er.ID, sn.StagePosition, env); cerr == nil {
			if n, ok := intFromStageContextValue(ctxMap["stripped_builtin_count"]); ok {
				strippedBuiltinCount += n
			}
			if s, ok := ctxMap["ai_skip_reason"].(string); ok && s != "" && aiSkipReason == "" {
				aiSkipReason = s
			}
			if b, ok := ctxMap["repetition_loop_aborted"].(bool); ok && b {
				repetitionLoopAborted = true
			}
			if b, ok := ctxMap["repetition_loop_fallback_used"].(bool); ok && b {
				repetitionLoopFallbackUsed = true
			}
			if rawTel, exists := ctxMap["rule_sharding"]; exists && rawTel != nil {
				if b, merr := json.Marshal(rawTel); merr == nil {
					var parsed RuleShardingTelemetry
					if uerr := json.Unmarshal(b, &parsed); uerr == nil {
						shardingTel = &parsed
					}
				}
			}
		}
	}
	return &StandaloneEvalResult{
		RunID: er.ID, State: string(state), ErrCode: errCode, FailureReason: failure,
		GatePassed: view.Gate.Passed, GateReasonCodes: reasonCodes, HighestSeverity: highest,
		StatementCount: view.StatementCount, FingerprintGroupCount: view.FingerprintGroupCount,
		Findings: findingViews, ToolCalls: tcViews, Evidence: evViews, Usage: usage, Summary: summary,
		LatencyMS: elapsed.Milliseconds(), StrippedBuiltinCount: strippedBuiltinCount,
		AISkipReason: aiSkipReason, RepetitionLoopAborted: repetitionLoopAborted,
		RepetitionLoopFallbackUsed: repetitionLoopFallbackUsed, ShardingTelemetry: shardingTel,
	}, nil
}

func intFromStageContextValue(raw any) (int, bool) {
	switch v := raw.(type) {
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	default:
		return 0, false
	}
}
