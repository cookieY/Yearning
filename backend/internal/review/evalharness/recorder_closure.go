//go:build revieweval

// recorder_closure.go holds live PostgreSQL probe/resolver adapters, SafeExplain closure capture,
// catalog census, SQL-safe ANALYZE execution, and small deterministic helpers for RecordBundle.
package evalharness

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/application"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
	"github.com/cookieY/YearningX/backend/internal/review/tool"
)

// LivePGPathProbe returns a PostgresPathProbe backed directly by live target connections (zero bundle reads).
func LivePGPathProbe(liveConns map[string]*LiveDatasourceConn) application.PostgresPathProbe {
	return func(ctx context.Context, target application.PostgresSearchTarget) (application.FrozenPostgresSearchPath, error) {
		c := liveConns[target.DatasourceID]
		if c == nil {
			return application.FrozenPostgresSearchPath{}, application.ErrFactSourceUnavailable
		}
		execCred := c.Cred
		if c.ExecCred != nil {
			execCred = *c.ExecCred
		}
		execPool, err := c.Adapter.OpenPurposePool(ctx, database.PurposeExecution, execCred, c.TLSMat)
		if err != nil {
			return application.FrozenPostgresSearchPath{}, err
		}
		defer func() { _ = execPool.Close() }()
		p, err := database.ProbePostgresSearchPath(ctx, execPool)
		if err != nil {
			return application.FrozenPostgresSearchPath{}, err
		}
		return application.FrozenPostgresSearchPath{
			Version:        p.SchemaVersion,
			CurrentUser:    p.CurrentUser,
			Configured:     p.Configured,
			Explicit:       append([]string(nil), p.Explicit...),
			Effective:      append([]string(nil), p.Effective...),
			CreationSchema: p.CreationSchema,
		}, nil
	}
}

// LivePGRelationBatchResolver returns a PostgresRelationBatchResolver backed directly by live target connections.
func LivePGRelationBatchResolver(liveConns map[string]*LiveDatasourceConn) application.PostgresRelationBatchResolver {
	return func(ctx context.Context, target application.PostgresSearchTarget, path application.FrozenPostgresSearchPath, tables []string) ([]application.PostgresRelationBaseline, error) {
		c := liveConns[target.DatasourceID]
		if c == nil {
			return nil, application.ErrFactSourceUnavailable
		}
		dbPath := database.PostgresSearchPath{
			SchemaVersion: path.Version, CurrentUser: path.CurrentUser, Configured: path.Configured,
			Explicit: path.Explicit, Effective: path.Effective, CreationSchema: path.CreationSchema,
		}
		extra := application.PostgresExtraSchemasFromContext(ctx)
		lookups, err := database.LookupPostgresRelations(ctx, c.Pool, dbPath, tables, extra...)
		if err != nil {
			return nil, err
		}
		out := make([]application.PostgresRelationBaseline, 0, len(lookups))
		for _, lk := range lookups {
			present := make(map[string]string, len(lk.PresentBySchema))
			for s, k := range lk.PresentBySchema {
				present[s] = string(k)
			}
			out = append(out, application.PostgresRelationBaseline{
				TableName:       lk.Relation,
				PresentBySchema: present,
				OIDBySchema:     lk.OIDBySchema,
			})
		}
		return out, nil
	}
}

// LivePGCallableResolver returns a PostgresCallableResolver backed directly by live target connections.
func LivePGCallableResolver(liveConns map[string]*LiveDatasourceConn) application.PostgresCallableResolver {
	return func(ctx context.Context, target application.PostgresSearchTarget, path application.FrozenPostgresSearchPath, reqs []database.PostgresCallableRequest) ([]database.PostgresCallableResolution, error) {
		c := liveConns[target.DatasourceID]
		if c == nil {
			return nil, application.ErrFactSourceUnavailable
		}
		dbPath := database.PostgresSearchPath{
			SchemaVersion: path.Version, CurrentUser: path.CurrentUser, Configured: path.Configured,
			Explicit: path.Explicit, Effective: path.Effective, CreationSchema: path.CreationSchema,
		}
		return database.ResolvePostgresCallables(ctx, c.Pool, dbPath, reqs)
	}
}

func recordSafeExplainClosure(
	ctx context.Context,
	bundle *Bundle,
	liveConns map[string]*LiveDatasourceConn,
	cases []CorpusCase,
) error {
	var recMu sync.Mutex
	liveRel := LivePGRelationBatchResolver(liveConns)
	liveCall := LivePGCallableResolver(liveConns)
	recRel := func(rctx context.Context, target application.PostgresSearchTarget, path application.FrozenPostgresSearchPath, tables []string) ([]application.PostgresRelationBaseline, error) {
		vals, err := liveRel(rctx, target, path, tables)
		if err != nil {
			return nil, err
		}
		extra := application.PostgresExtraSchemasFromContext(rctx)
		recMu.Lock()
		if dsRec := bundle.Datasources[target.DatasourceID]; dsRec != nil {
			if dsRec.PGRelationBaselines == nil {
				dsRec.PGRelationBaselines = map[string]application.PostgresRelationBaseline{}
			}
			for _, v := range vals {
				dsRec.PGRelationBaselines[KeyPGRelationLookup(path, extra, v.TableName)] = v
			}
		}
		recMu.Unlock()
		return vals, nil
	}
	recCall := func(rctx context.Context, target application.PostgresSearchTarget, path application.FrozenPostgresSearchPath, reqs []database.PostgresCallableRequest) ([]database.PostgresCallableResolution, error) {
		vals, err := liveCall(rctx, target, path, reqs)
		if err != nil {
			return nil, err
		}
		byKey := make(map[string]database.PostgresCallableResolution, len(vals))
		for _, res := range vals {
			byKey[KeyPGCallable(string(res.Request.Kind), res.Request.Name)] = res
		}
		recMu.Lock()
		if dsRec := bundle.Datasources[target.DatasourceID]; dsRec != nil {
			if dsRec.PGCallables == nil {
				dsRec.PGCallables = map[string]RecordedPGCallable{}
			}
			for _, req := range reqs {
				k := KeyPGCallable(string(req.Kind), req.Name)
				if res, ok := byKey[k]; ok {
					dsRec.PGCallables[k] = RecordedPGCallable{Found: true, Resolution: res}
				} else {
					dsRec.PGCallables[k] = RecordedPGCallable{Found: false}
				}
			}
		}
		recMu.Unlock()
		return vals, nil
	}

	dummyEP := provider.Endpoint{
		ProviderID: "rec-dummy", Name: "rec-dummy", ProviderKind: "openai_compatible",
		BaseURL: "http://127.0.0.1:1/v1", ModelName: "stub", APIKey: "EMPTY",
		SelectionPriority:   1,
		PrivacyContractHash: provider.PrivacyContractHashForProfile("san"),
		OutputSchemaHash:    provider.OutputSchemaHash,
		Configuration:       map[string]any{"system_prompt_profile": "san"},
	}
	evalRunner, err := application.NewStandaloneEvalRunner(application.StandaloneEvalConfig{
		Flows:     bundle.Flows,
		Endpoints: []provider.Endpoint{dummyEP},
		FactSourceFor: func(_ context.Context, dsID string, target application.FrozenDatasourceTarget, runID string) (tool.FactSource, func(), error) {
			c := liveConns[dsID]
			return application.NewLiveFactSourceFromPool(c.Adapter, c.Pool, target, runID), func() {}, nil
		},
		DatasourceIdentityProbe:       IdentityProbeFromBundle(bundle),
		PostgresPathProbe:             PGPathProbeFromBundle(bundle),
		PostgresRelationBatchResolver: recRel,
		PostgresCallableResolver:      recCall,
		AllowEmptyBinding:             true,
	})
	if err != nil {
		return err
	}
	seenExplain := map[string]bool{}
	for _, c := range cases {
		dsIDs, repByGroup, gerr := evalRunner.GroupingPreview(ctx, application.StandaloneEvalCaseInput{
			FlowKey: c.FlowName, SQL: []byte(c.SQL), TargetDatabase: c.TargetDatabase, OutputLocale: c.Locale,
		})
		if gerr != nil {
			// Invalid syntax / out-of-scope cases legitimately fail grouping and have no SafeExplain calls.
			continue
		}
		for _, dsID := range dsIDs {
			conn := liveConns[dsID]
			if conn == nil {
				continue
			}
			dsRec := bundle.Datasources[dsID]
			schema := c.TargetDatabase
			if schema == "" {
				if conn.Info.CompatibilityMode == "mysql" && conn.Info.DatabaseName != nil {
					schema = *conn.Info.DatabaseName
				} else if conn.Info.CompatibilityMode == "postgresql" {
					schema = "public"
				}
			}
			if schema == "" {
				continue
			}
			for _, repSQL := range repByGroup {
				if conn.Info.CompatibilityMode == "postgresql" && dsRec != nil && dsRec.PGSearchPath != nil {
					pgPath := *dsRec.PGSearchPath
					// PG EXPLAIN depends only on search_path, not the caller's validated scope schema;
					// execute once per (dsID, repSQL) and index under every recorded census schema (e.g. public, demo).
					targetSchemas := sortedKeys(bundle.SchemaCensus[dsID])
					if len(targetSchemas) == 0 {
						targetSchemas = []string{schema}
					} else if !containsStr(targetSchemas, schema) {
						targetSchemas = append(targetSchemas, schema)
					}
					primaryKey := KeySafeExplainPG(dsID, schema, pgPath, repSQL)
					if seenExplain[primaryKey] {
						continue
					}
					seenExplain[primaryKey] = true
					dbPath := database.PostgresSearchPath{
						SchemaVersion: pgPath.Version, CurrentUser: pgPath.CurrentUser, Configured: pgPath.Configured,
						Explicit: pgPath.Explicit, Effective: pgPath.Effective, CreationSchema: pgPath.CreationSchema,
					}
					var rf *RecordedFact
					explainer, ok := conn.Adapter.(interface {
						ExplainWithPostgresSearchPath(context.Context, *database.PurposePool, database.PostgresSearchPath, string) (*database.ExplainFact, error)
					})
					if !ok {
						rf = &RecordedFact{OK: false, ErrKind: ErrKindFactUnavailable, ErrMsg: application.ErrFactSourceUnavailable.Error()}
					} else if fact, eerr := explainer.ExplainWithPostgresSearchPath(ctx, conn.Pool, dbPath, repSQL); eerr != nil {
						kind, msg := classifyError(eerr)
						rf = &RecordedFact{OK: false, ErrKind: kind, ErrMsg: msg}
					} else if raw, merr := json.Marshal(normalizedExplainMap(fact)); merr == nil {
						rf = &RecordedFact{OK: true, Payload: raw}
					}
					if rf != nil {
						for _, sc := range targetSchemas {
							k := KeySafeExplainPG(dsID, sc, pgPath, repSQL)
							seenExplain[k] = true
							bundle.Facts[k] = rf
						}
					}
				} else {
					mySchemas := []string{schema}
					for _, ref := range extractQualifiedRefs(repSQL) {
						if ref.schema != "" && !containsStr(mySchemas, ref.schema) {
							if _, exists := bundle.SchemaCensus[dsID][ref.schema]; exists {
								mySchemas = append(mySchemas, ref.schema)
							}
						}
					}
					for _, sc := range mySchemas {
						key := KeySafeExplain(dsID, sc, repSQL)
						if seenExplain[key] {
							continue
						}
						seenExplain[key] = true
						fact, eerr := conn.Adapter.ExplainWithoutExecution(ctx, conn.Pool, sc, repSQL)
						if eerr != nil {
							kind, msg := classifyError(eerr)
							bundle.Facts[key] = &RecordedFact{OK: false, ErrKind: kind, ErrMsg: msg}
							continue
						}
						raw, merr := json.Marshal(normalizedExplainMap(fact))
						if merr == nil {
							bundle.Facts[key] = &RecordedFact{OK: true, Payload: raw}
						}
					}
				}
			}
		}
	}
	return nil
}

// normalizedExplainMap mirrors factsource.go normalizedExplainFact byte-for-byte.
func normalizedExplainMap(fact *database.ExplainFact) map[string]any {
	if fact == nil {
		return nil
	}
	idxNames := fact.IndexNames
	if idxNames == nil {
		idxNames = []string{}
	}
	warnings := fact.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	return map[string]any{
		"access_method":  fact.AccessMethod,
		"estimated_rows": fact.EstimatedRows,
		"estimated_cost": fact.EstimatedCost,
		"index_names":    idxNames,
		"warnings":       warnings,
		"estimate":       true,
	}
}

func queryCurrentUser(ctx context.Context, db *sql.DB, engine string) (string, error) {
	q := "SELECT current_user()"
	if engine == "postgresql" {
		q = "SELECT current_user"
	}
	var u string
	if err := db.QueryRowContext(ctx, q).Scan(&u); err != nil {
		return "", err
	}
	return u, nil
}

func buildSchemaCensus(ctx context.Context, db *sql.DB, engine, schema string) (*SchemaCensus, error) {
	census := &SchemaCensus{AllRelations: map[string]string{}}
	if engine == "postgresql" {
		var schemaCount, hasUsage int64
		err := db.QueryRowContext(ctx, `
			SELECT
				(SELECT COUNT(*) FROM pg_catalog.pg_namespace n WHERE n.nspname = $1),
				CASE WHEN EXISTS (
					SELECT 1 FROM pg_catalog.pg_namespace n
					WHERE n.nspname = $1 AND pg_catalog.has_schema_privilege(n.oid, 'USAGE')
				) THEN 1 ELSE 0 END`, schema).Scan(&schemaCount, &hasUsage)
		if err != nil {
			return nil, err
		}
		census.SchemaExists = schemaCount > 0
		census.MetadataPrivilege = hasUsage > 0
		rows, err := db.QueryContext(ctx, `
			SELECT c.relname, c.relkind::text
			FROM pg_catalog.pg_class c
			JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = $1`, schema)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var name, kind string
			if err := rows.Scan(&name, &kind); err != nil {
				return nil, err
			}
			census.AllRelations[name] = kind
		}
		return census, rows.Err()
	}

	// MySQL: exact table_schema = ? matching database/mysql.go:41-54 (no case normalization per Plan v4 Low-3).
	var schemaCount, hasPriv int64
	err := db.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM information_schema.schemata WHERE schema_name = ?),
			CASE WHEN
				EXISTS (SELECT 1 FROM information_schema.user_privileges
					WHERE replace(grantee, '''', '') = current_user() AND privilege_type = 'SELECT')
				OR EXISTS (SELECT 1 FROM information_schema.schema_privileges
					WHERE replace(grantee, '''', '') = current_user() AND table_schema = ? AND privilege_type = 'SELECT')
			THEN 1 ELSE 0 END`, schema, schema).Scan(&schemaCount, &hasPriv)
	if err != nil {
		return nil, err
	}
	census.SchemaExists = schemaCount > 0
	census.MetadataPrivilege = hasPriv > 0
	rows, err := db.QueryContext(ctx, `
		SELECT table_name, table_type
		FROM information_schema.tables
		WHERE table_schema = ?`, schema)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return nil, err
		}
		census.AllRelations[name] = kind
	}
	return census, rows.Err()
}

// QueryCurrentUser executes current_user() / current_user against a LiveDatasourceConn so --live-db verifies role parity.
func QueryCurrentUser(ctx context.Context, conn *LiveDatasourceConn) (string, error) {
	if conn == nil {
		return "", errors.New("evalharness: nil live datasource connection")
	}
	driverName := "mysql"
	if conn.Info.CompatibilityMode == "postgresql" {
		driverName = "pgx"
	}
	db, err := sql.Open(driverName, conn.DirectDSN)
	if err != nil {
		return "", err
	}
	defer func() { _ = db.Close() }()
	return queryCurrentUser(ctx, db, conn.Info.CompatibilityMode)
}

func quotePGIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quoteMySQLIdent(ident string) string {
	return "`" + strings.ReplaceAll(ident, "`", "``") + "`"
}

func runBestEffortAnalyze(ctx context.Context, db *sql.DB, engine, schema string, allRels map[string]string) (map[string]string, []string) {
	results := make(map[string]string)
	var errs []string
	if database.ValidateIdentifier(schema) != nil {
		msg := "invalid schema identifier"
		results[schema] = "error: " + msg
		return results, []string{schema + ": " + msg}
	}
	names := sortedKeys(allRels)
	if engine == "postgresql" {
		for _, name := range names {
			kind := allRels[name]
			if kind != "r" && kind != "p" {
				continue
			}
			if database.ValidateIdentifier(name) != nil {
				results[name] = "error: invalid identifier"
				errs = append(errs, name+": invalid identifier")
				continue
			}
			if _, err := db.ExecContext(ctx, "ANALYZE "+quotePGIdent(schema)+"."+quotePGIdent(name)); err != nil {
				results[name] = "error: " + err.Error()
				errs = append(errs, name+": "+err.Error())
				continue
			}
			results[name] = "ok"
		}
		return results, errs
	}
	for _, name := range names {
		kind := allRels[name]
		if kind != "BASE TABLE" {
			continue
		}
		if database.ValidateIdentifier(name) != nil {
			results[name] = "error: invalid identifier"
			errs = append(errs, name+": invalid identifier")
			continue
		}
		if _, err := db.ExecContext(ctx, "ANALYZE TABLE "+quoteMySQLIdent(schema)+"."+quoteMySQLIdent(name)); err != nil {
			results[name] = "error: " + err.Error()
			errs = append(errs, name+": "+err.Error())
			continue
		}
		results[name] = "ok"
	}
	return results, errs
}

type sqlObjRef struct {
	schema string
	table  string
}

var sqlTableRefRe = regexp.MustCompile("(?i)\\b(?:FROM|JOIN|UPDATE|INTO|TABLE|TO|VIEW)\\s+([`\"]?[a-zA-Z0-9_]+[`\"]?(?:\\.[`\"]?[a-zA-Z0-9_]+[`\"]?)?)")

func extractQualifiedRefs(sqlText string) []sqlObjRef {
	matches := sqlTableRefRe.FindAllStringSubmatch(sqlText, -1)
	out := make([]sqlObjRef, 0, len(matches))
	for _, m := range matches {
		ident := strings.ReplaceAll(strings.ReplaceAll(m[1], "`", ""), "\"", "")
		if strings.Contains(ident, ".") {
			parts := strings.SplitN(ident, ".", 2)
			out = append(out, sqlObjRef{schema: parts[0], table: parts[1]})
		} else {
			out = append(out, sqlObjRef{table: ident})
		}
	}
	return out
}

func detectGitState(repoRoot string) (string, bool) {
	if repoRoot == "" {
		repoRoot = "."
	}
	shaOut, err := exec.Command("git", "-C", repoRoot, "rev-parse", "HEAD").Output()
	sha := "unknown"
	if err == nil {
		sha = strings.TrimSpace(string(shaOut))
	}
	stOut, err := exec.Command("git", "-C", repoRoot, "status", "--porcelain", "--untracked-files=no").Output()
	dirty := err == nil && len(strings.TrimSpace(string(stOut))) > 0
	return sha, dirty
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func uniqueSorted(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func containsStr(list []string, target string) bool {
	for _, s := range list {
		if s == target {
			return true
		}
	}
	return false
}
