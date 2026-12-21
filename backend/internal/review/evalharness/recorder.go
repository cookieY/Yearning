//go:build revieweval

// recorder.go captures the complete offline revieweval-bundle-v1 snapshot against live PG18 + target DBs,
// and exposes shared live target adapter builders reused by `revieweval run --live-db`.
package evalharness

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/application"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
)

// CorpusCase is the minimal suite-agnostic case shape needed for recording and grouping preview.
type CorpusCase struct {
	CaseID             string         `json:"case_id"`
	FlowName           string         `json:"flow_name"`
	Engine             string         `json:"engine"`
	Locale             string         `json:"locale,omitempty"`
	SQL                string         `json:"sql"`
	TargetDatabase     string         `json:"target_database,omitempty"`
	OperationalContext map[string]any `json:"operational_context,omitempty"`
}

// LiveDatasourceConn describes a direct target database connection for live-db replay or census queries.
type LiveDatasourceConn struct {
	Info      application.DatasourceTargetInfo
	Cred      database.Credential
	ExecCred  *database.Credential
	TLSMat    *database.TLSMaterial
	Adapter   database.Adapter
	Pool      *database.PurposePool
	Identity  database.ServerIdentity
	Target    application.FrozenDatasourceTarget
	DirectDSN string
}

// Close releases target pools and adapter resources.
func (c *LiveDatasourceConn) Close() {
	if c == nil {
		return
	}
	if c.Pool != nil {
		_ = c.Pool.Close()
	}
	if c.Adapter != nil {
		_ = c.Adapter.Close()
	}
}

// OpenLiveDatasource connects to a target MySQL or PostgreSQL datasource using the production adapter
// and PurposeReview pool (matching factsource.go).
func OpenLiveDatasource(
	ctx context.Context,
	info application.DatasourceTargetInfo,
	cred database.Credential,
	mat *database.TLSMaterial,
) (*LiveDatasourceConn, error) {
	ep := database.Endpoint{
		Host:             info.Host,
		Port:             info.Port,
		DatabaseName:     "",
		CompatibilityMod: info.CompatibilityMode,
	}
	if info.DatabaseName != nil {
		ep.DatabaseName = *info.DatabaseName
	}
	var adapter database.Adapter
	switch info.CompatibilityMode {
	case "mysql":
		adapter = database.NewMySQLAdapter(ep, database.AdapterOptions{})
	case "postgresql":
		adapter = database.NewPostgreSQLAdapter(ep, database.AdapterOptions{})
	default:
		return nil, fmt.Errorf("evalharness: unsupported compatibility_mode %q", info.CompatibilityMode)
	}
	id, err := adapter.ReadServerIdentity(ctx, cred, mat)
	if err != nil {
		_ = adapter.Close()
		return nil, err
	}
	target, err := application.NewFrozenDatasourceTarget(info, *id)
	if err != nil {
		_ = adapter.Close()
		return nil, err
	}
	pool, err := adapter.OpenPurposePool(ctx, database.PurposeReview, cred, mat)
	if err != nil {
		_ = adapter.Close()
		return nil, err
	}
	return &LiveDatasourceConn{
		Info: info, Cred: cred, TLSMat: mat, Adapter: adapter, Pool: pool,
		Identity: *id, Target: target,
		DirectDSN: buildDirectSQLDSN(info, cred, ep.DatabaseName, mat),
	}, nil
}

func buildDirectSQLDSN(info application.DatasourceTargetInfo, cred database.Credential, dbName string, mat *database.TLSMaterial) string {
	if info.CompatibilityMode == "postgresql" {
		sslMode := "disable"
		if mat != nil && len(mat.CAPEM) > 0 {
			sslMode = "verify-ca"
		}
		u := url.URL{
			Scheme: "postgres",
			User:   url.UserPassword(cred.Username, cred.Password),
			Host:   fmt.Sprintf("%s:%d", info.Host, info.Port),
			Path:   "/" + dbName,
		}
		q := u.Query()
		q.Set("sslmode", sslMode)
		u.RawQuery = q.Encode()
		return u.String()
	}
	cfg := mysqldriver.NewConfig()
	cfg.User = cred.Username
	cfg.Passwd = cred.Password
	cfg.Net = "tcp"
	cfg.Addr = fmt.Sprintf("%s:%d", info.Host, info.Port)
	cfg.DBName = dbName
	cfg.ParseTime = true
	cfg.Params = map[string]string{"timeout": "5s", "readTimeout": "10s"}
	if mat != nil && len(mat.CAPEM) > 0 {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM(mat.CAPEM) {
			name := "revieweval-" + info.ID
			_ = mysqldriver.RegisterTLSConfig(name, &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12})
			cfg.TLSConfig = name
		}
	}
	return cfg.FormatDSN()
}

// RecordOptions controls offline bundle recording.
type RecordOptions struct {
	Svc       *application.Services
	FlowNames []string
	Cases     []CorpusCase
	Analyze   bool
	ExtraTbls map[string][]string // schema -> extra literal tables to probe
	RepoRoot  string
}

type recordingFactSource struct {
	dsID   string
	live   tool.FactSource
	bundle *Bundle
}

func (r *recordingFactSource) recordMap(key string, fn func() (map[string]any, error)) (map[string]any, error) {
	val, err := fn()
	if err != nil {
		kind, msg := classifyError(err)
		r.bundle.Facts[key] = &RecordedFact{OK: false, ErrKind: kind, ErrMsg: msg}
		return nil, err
	}
	raw, merr := json.Marshal(val)
	if merr != nil {
		return nil, merr
	}
	rf := &RecordedFact{OK: true, Payload: raw}
	// Self-check JSON round-trip shape (L1) so malformed or un-decodable facts fail at record time.
	if _, derr := decodeMapFact(rf); derr != nil {
		return nil, fmt.Errorf("evalharness: record round-trip check failed for %s: %w", key, derr)
	}
	r.bundle.Facts[key] = rf
	return val, nil
}

func (r *recordingFactSource) recordPolicyCatalog(schemas []string) error {
	src, ok := r.live.(interface {
		PolicyCatalog(context.Context, []string) (database.PolicyCatalog, error)
	})
	if !ok {
		return application.ErrFactSourceUnavailable
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	key := KeyPolicyCatalog(r.dsID, schemas)
	cat, err := src.PolicyCatalog(ctx, schemas)
	if err != nil {
		kind, msg := classifyError(err)
		r.bundle.Facts[key] = &RecordedFact{OK: false, ErrKind: kind, ErrMsg: msg}
		return err
	}
	raw, merr := json.Marshal(cat)
	if merr != nil {
		return merr
	}
	r.bundle.Facts[key] = &RecordedFact{OK: true, Payload: raw}
	return nil
}

// RecordBundle captures full policies, sanitized provider templates, unbounded catalog census,
// current_user(), all 8 fact capabilities, PG search_path/relations/callables, and representative EXPLAIN plans.
func RecordBundle(ctx context.Context, opts RecordOptions) (*Bundle, error) {
	if opts.Svc == nil || opts.Svc.DB == nil {
		return nil, errors.New("evalharness: metadata db required for recording")
	}
	gitSHA, gitDirty := detectGitState(opts.RepoRoot)
	bundle := NewBundle(gitSHA, gitDirty, time.Now().UTC().Format(time.RFC3339))

	templates, err := application.RecordProviderTemplates(ctx, opts.Svc)
	if err != nil {
		return nil, fmt.Errorf("record provider templates: %w", err)
	}
	for _, tpl := range templates {
		bundle.ProviderTemplates[tpl.Name] = tpl
		// Also alias by explicit system_prompt_profile if not yet populated.
		prof := "default"
		if v, ok := tpl.Configuration["system_prompt_profile"].(string); ok && v != "" {
			prof = v
		}
		if _, exists := bundle.ProviderTemplates[prof]; !exists {
			bundle.ProviderTemplates[prof] = tpl
		}
	}

	flowNames := uniqueSorted(opts.FlowNames)
	dsInfos := map[string]application.DatasourceTargetInfo{}
	for _, fname := range flowNames {
		fm, err := application.RecordFlowMetadata(ctx, opts.Svc, fname)
		if err != nil {
			return nil, fmt.Errorf("record flow %q: %w", fname, err)
		}
		bundle.Flows[fname] = fm
		for _, st := range fm.Stages {
			dsInfos[st.DatasourceID] = application.DatasourceTargetInfo{
				ID: st.DatasourceID, Engine: st.Engine, CompatibilityMode: st.CompatibilityMode,
				Host: st.Host, Port: st.Port, DatabaseName: st.DatabaseName,
				IdentityFP: st.IdentityFP, Enabled: st.Enabled,
			}
		}
	}

	liveConns := map[string]*LiveDatasourceConn{}
	defer func() {
		for _, c := range liveConns {
			c.Close()
		}
	}()
	for dsID, info := range dsInfos {
		cred, mat, err := application.OpenDatasourceCredentials(ctx, opts.Svc, dsID)
		if err != nil {
			return nil, fmt.Errorf("open credentials for datasource %s: %w", dsID, err)
		}
		conn, err := OpenLiveDatasource(ctx, info, cred, mat)
		if err != nil {
			return nil, fmt.Errorf("open live datasource %s: %w", dsID, err)
		}
		liveConns[dsID] = conn
	}

	// Collect literal (schema, table) references and target schemas from corpus.
	schemasByDS := map[string]map[string]bool{}
	literalTablesByDS := map[string]map[string]map[string]bool{}
	addSchema := func(dsID, schema string) {
		if schema == "" || database.ValidateIdentifier(schema) != nil {
			return
		}
		if schemasByDS[dsID] == nil {
			schemasByDS[dsID] = map[string]bool{}
		}
		schemasByDS[dsID][schema] = true
	}
	addLiteral := func(dsID, schema, tbl string) {
		if schema == "" || tbl == "" || database.ValidateIdentifier(schema) != nil || database.ValidateIdentifier(tbl) != nil {
			return
		}
		addSchema(dsID, schema)
		if literalTablesByDS[dsID] == nil {
			literalTablesByDS[dsID] = map[string]map[string]bool{}
		}
		if literalTablesByDS[dsID][schema] == nil {
			literalTablesByDS[dsID][schema] = map[string]bool{}
		}
		literalTablesByDS[dsID][schema][tbl] = true
	}

	for dsID, conn := range liveConns {
		if conn.Target.CompatibilityMode == "mysql" && conn.Target.DatabaseName != "" {
			addSchema(dsID, conn.Target.DatabaseName)
		}
		if conn.Target.CompatibilityMode == "postgresql" {
			addSchema(dsID, "public")
		}
	}
	for _, c := range opts.Cases {
		fm := bundle.Flows[c.FlowName]
		if fm == nil {
			continue
		}
		for _, st := range fm.Stages {
			if c.TargetDatabase != "" {
				addSchema(st.DatasourceID, c.TargetDatabase)
			}
			refs := extractQualifiedRefs(c.SQL)
			defaultSchema := ""
			if st.CompatibilityMode == "mysql" && st.DatabaseName != nil {
				defaultSchema = *st.DatabaseName
			} else if st.CompatibilityMode == "postgresql" {
				defaultSchema = "public"
			}
			if c.TargetDatabase != "" {
				defaultSchema = c.TargetDatabase
			}
			for _, ref := range refs {
				if ref.schema != "" {
					addLiteral(st.DatasourceID, ref.schema, ref.table)
				} else if defaultSchema != "" {
					addLiteral(st.DatasourceID, defaultSchema, ref.table)
				}
			}
		}
	}

	// Capture datasource identity, current_user(), unbounded schema_census, ANALYZE, and full fact closure.
	for dsID, conn := range liveConns {
		recDS := &RecordedDatasource{
			DatasourceID:        dsID,
			Engine:              conn.Info.Engine,
			CompatibilityMode:   conn.Info.CompatibilityMode,
			Identity:            conn.Identity,
			PGRelationBaselines: map[string]application.PostgresRelationBaseline{},
			PGCallables:         map[string]RecordedPGCallable{},
		}
		driverName := "mysql"
		if conn.Info.CompatibilityMode == "postgresql" {
			driverName = "pgx"
		}
		sqlDB, err := sql.Open(driverName, conn.DirectDSN)
		if err != nil {
			return nil, fmt.Errorf("sql.Open %s: %w", dsID, err)
		}
		currentUser, err := queryCurrentUser(ctx, sqlDB, conn.Info.CompatibilityMode)
		if err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("query current_user %s: %w", dsID, err)
		}
		recDS.CurrentUser = currentUser

		var pgPath *application.FrozenPostgresSearchPath
		if conn.Info.CompatibilityMode == "postgresql" {
			execCred, execMat, ecErr := application.OpenDatasourceExecutionCredentials(ctx, opts.Svc, dsID)
			if ecErr != nil {
				_ = sqlDB.Close()
				return nil, fmt.Errorf("open execution credentials for pg search_path %s: %w", dsID, ecErr)
			}
			execPool, epErr := conn.Adapter.OpenPurposePool(ctx, database.PurposeExecution, execCred, execMat)
			if epErr != nil {
				_ = sqlDB.Close()
				return nil, fmt.Errorf("open pg execution pool %s: %w", dsID, epErr)
			}
			p, perr := database.ProbePostgresSearchPath(ctx, execPool)
			_ = execPool.Close()
			if perr != nil {
				_ = sqlDB.Close()
				return nil, fmt.Errorf("probe pg search_path %s: %w", dsID, perr)
			}
			fp := application.FrozenPostgresSearchPath{
				Version: p.SchemaVersion, CurrentUser: p.CurrentUser, Configured: p.Configured,
				Explicit:       append([]string(nil), p.Explicit...),
				Effective:      append([]string(nil), p.Effective...),
				CreationSchema: p.CreationSchema,
			}
			recDS.PGSearchPath = &fp
			pgPath = &fp
			for _, sc := range fp.Explicit {
				addSchema(dsID, sc)
			}
		}

		// Record DatasourceIdentity via production factSource.
		liveFS := application.NewLiveFactSourceFromPool(conn.Adapter, conn.Pool, conn.Target, "")
		rfs := &recordingFactSource{dsID: dsID, live: liveFS, bundle: bundle}
		_, _ = rfs.recordMap(KeyDatasourceIdentity(dsID), func() (map[string]any, error) {
			return liveFS.DatasourceIdentity(ctx)
		})

		schemaList := sortedKeys(schemasByDS[dsID])
		bundle.SchemaCensus[dsID] = map[string]*SchemaCensus{}
		for _, schema := range schemaList {
			census, cerr := buildSchemaCensus(ctx, sqlDB, conn.Info.CompatibilityMode, schema)
			if cerr != nil {
				_ = sqlDB.Close()
				return nil, fmt.Errorf("census %s.%s: %w", dsID, schema, cerr)
			}
			bundle.SchemaCensus[dsID][schema] = census

			if opts.Analyze && census.SchemaExists {
				analyzeRes, analyzeErrs := runBestEffortAnalyze(ctx, sqlDB, conn.Info.CompatibilityMode, schema, census.AllRelations)
				census.AnalyzeResults = analyzeRes
				if len(analyzeErrs) > 0 {
					fmt.Fprintf(os.Stderr, "warn: ANALYZE had %d failure(s) on %s.%s (first: %s)\n", len(analyzeErrs), dsID, schema, analyzeErrs[0])
				}
			}

			_, _ = rfs.recordMap(KeySchemaMetadata(dsID, schema), func() (map[string]any, error) {
				return liveFS.SchemaMetadata(ctx, schema)
			})

			// Record PolicyCatalog for this single schema (matching production per-stage scope).
			_ = rfs.recordPolicyCatalog([]string{schema})

			// Enumerate EVERY relation in census.AllRelations (including unsupported views/sequences).
			tableSet := map[string]bool{}
			for rel := range census.AllRelations {
				tableSet[rel] = true
			}
			for lit := range literalTablesByDS[dsID][schema] {
				tableSet[lit] = true
			}
			if opts.ExtraTbls != nil {
				for _, et := range opts.ExtraTbls[schema] {
					tableSet[et] = true
				}
			}
			allTables := sortedKeys(tableSet)
			for _, tbl := range allTables {
				if database.ValidateIdentifier(tbl) != nil {
					continue
				}
				_, _ = rfs.recordMap(KeyTableMetadata(dsID, schema, tbl), func() (map[string]any, error) {
					return liveFS.(tool.TableMetadataSource).TableMetadata(ctx, schema, tbl)
				})
				_, _ = rfs.recordMap(KeyTableStatistics(dsID, schema, tbl), func() (map[string]any, error) {
					return liveFS.TableStatistics(ctx, schema, tbl)
				})
				_, _ = rfs.recordMap(KeyIndexMetadata(dsID, schema, tbl), func() (map[string]any, error) {
					return liveFS.IndexMetadata(ctx, schema, tbl)
				})
			}

			// Pre-populate PG relation baselines for all known/literal tables.
			if conn.Info.CompatibilityMode == "postgresql" && pgPath != nil && len(allTables) > 0 {
				dbPath := database.PostgresSearchPath{
					SchemaVersion: pgPath.Version, CurrentUser: pgPath.CurrentUser, Configured: pgPath.Configured,
					Explicit: pgPath.Explicit, Effective: pgPath.Effective, CreationSchema: pgPath.CreationSchema,
				}
				extra := []string{}
				if !containsStr(dbPath.Effective, schema) && schema != "pg_catalog" {
					extra = append(extra, schema)
				}
				const batch = 64
				for i := 0; i < len(allTables); i += batch {
					end := i + batch
					if end > len(allTables) {
						end = len(allTables)
					}
					lookups, lerr := database.LookupPostgresRelations(ctx, conn.Pool, dbPath, allTables[i:end], extra...)
					if lerr == nil {
						for _, lk := range lookups {
							present := map[string]string{}
							for s, k := range lk.PresentBySchema {
								present[s] = string(k)
							}
							base := application.PostgresRelationBaseline{
								TableName: lk.Relation, PresentBySchema: present, OIDBySchema: lk.OIDBySchema,
							}
							recDS.PGRelationBaselines[KeyPGRelationLookup(*pgPath, extra, lk.Relation)] = base
						}
					}
				}
			}
		}

		// Record every 2-schema pair and the full sorted schema set so multi-schema PG scopes always hit.
		for i := 0; i < len(schemaList); i++ {
			for j := i + 1; j < len(schemaList); j++ {
				_ = rfs.recordPolicyCatalog([]string{schemaList[i], schemaList[j]})
			}
		}
		if len(schemaList) > 2 {
			_ = rfs.recordPolicyCatalog(schemaList)
		}

		_ = sqlDB.Close()
		bundle.Datasources[dsID] = recDS
	}

	// Run GroupingPreview across all corpus cases to discover every representative SQL and record SafeExplain plans.
	if err := recordSafeExplainClosure(ctx, bundle, liveConns, opts.Cases); err != nil {
		return nil, err
	}
	return bundle, nil
}
