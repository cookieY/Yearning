//go:build revieweval

package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/cookieY/YearningX/backend/internal/authorization/auditlog"
	"github.com/cookieY/YearningX/backend/internal/crypto"
	"github.com/cookieY/YearningX/backend/internal/platform/addrguard"
	"github.com/cookieY/YearningX/backend/internal/review/application"
	"github.com/cookieY/YearningX/backend/internal/review/evalharness"
)

type corpusFile struct {
	ContractVersion any             `json:"contract_version"`
	Flows           map[string]any  `json:"flows"`
	Cases           []rawCorpusCase `json:"cases"`
}

type rawCorpusCase struct {
	CaseID             string         `json:"case_id"`
	FlowName           string         `json:"flow_name"`
	Dialect            string         `json:"dialect"`
	Engine             string         `json:"engine"`
	Locale             string         `json:"locale"`
	SQL                string         `json:"sql"`
	SQLGenerator       string         `json:"sql_generator"`
	TargetDatabase     string         `json:"target_database"`
	OperationalContext map[string]any `json:"operational_context"`
}

// materializeSQL matches paper/regression100/run_sql_review_eval.py byte-for-byte.
func materializeSQL(rc rawCorpusCase) (string, error) {
	if rc.SQLGenerator == "" {
		return rc.SQL, nil
	}
	var b strings.Builder
	switch rc.SQLGenerator {
	case "batch_insert_1005":
		b.WriteString("INSERT INTO t_batch_log (code, status) VALUES ")
		for i := 1; i <= 1005; i++ {
			if i > 1 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "('B%04d', 'new')", i)
		}
		b.WriteByte(';')
		return b.String(), nil
	case "exact_batch_insert_1000":
		b.WriteString("INSERT INTO t_batch_log (code, status) VALUES ")
		for i := 1; i <= 1000; i++ {
			if i > 1 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "('E%04d', 'new')", i)
		}
		b.WriteByte(';')
		return b.String(), nil
	case "big_in_delete_1005":
		b.WriteString("DELETE FROM demo.t_big_events WHERE id IN (")
		for i := 1; i <= 1005; i++ {
			if i > 1 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%d", i)
		}
		b.WriteString(");")
		return b.String(), nil
	case "exact_in_delete_1000":
		b.WriteString("DELETE FROM demo.t_big_events WHERE id IN (")
		for i := 1; i <= 1000; i++ {
			if i > 1 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%d", i)
		}
		b.WriteString(");")
		return b.String(), nil
	case "many_homomorphic_updates_10005":
		const stmt = "UPDATE accounts SET balance = balance + 1 WHERE id = 1;\n"
		return strings.Repeat(stmt, 10005), nil
	case "oversized_statement_270k":
		b.WriteString("UPDATE demo.items SET label = '")
		for i := 0; i < 270000; i++ {
			b.WriteByte('x')
		}
		b.WriteString("' WHERE id = 1;")
		return b.String(), nil
	default:
		return "", fmt.Errorf("unknown sql_generator %q for case %s", rc.SQLGenerator, rc.CaseID)
	}
}

func loadCorpusCases(path string) ([]evalharness.CorpusCase, []string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var cf corpusFile
	if err := json.Unmarshal(raw, &cf); err != nil {
		return nil, nil, fmt.Errorf("decode corpus %s: %w", path, err)
	}
	cases := make([]evalharness.CorpusCase, 0, len(cf.Cases))
	flowSet := map[string]bool{}
	for _, rc := range cf.Cases {
		eng := rc.Engine
		if eng == "" {
			eng = rc.Dialect
		}
		sqlText, merr := materializeSQL(rc)
		if merr != nil {
			return nil, nil, merr
		}
		cases = append(cases, evalharness.CorpusCase{
			CaseID:             rc.CaseID,
			FlowName:           rc.FlowName,
			Engine:             eng,
			Locale:             rc.Locale,
			SQL:                sqlText,
			TargetDatabase:     rc.TargetDatabase,
			OperationalContext: rc.OperationalContext,
		})
		if rc.FlowName != "" {
			flowSet[rc.FlowName] = true
		}
	}
	flows := make([]string, 0, len(flowSet))
	for f := range flowSet {
		flows = append(flows, f)
	}
	return cases, flows, nil
}

func cmdRecord(args []string) error {
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	corpusPath := fs.String("corpus", "paper/blind200_gen/blind200_gen_corpus.json", "Path to corpus JSON")
	suite := fs.String("suite", "", "Suite label for bundle naming (default inferred from corpus filename)")
	targetDBFlag := fs.String("target-database", "", "Fallback target_database for cases that omit it")
	outputLocaleFlag := fs.String("output-locale", "", "Fallback output_locale for cases that omit it")
	workdir := fs.String("workdir", "/tmp/yearning-f12-integration", "f12_stack workdir (reads work/stack.env and work/keyring.json)")
	pgMetaDSN := fs.String("pg-meta-dsn", "", "Optional explicit PostgreSQL 18 metadata DSN")
	keyringPath := fs.String("keyring-path", "", "Optional explicit keyring.json path")
	outPath := fs.String("out", "", "Output bundle JSON path (default auto-named under paper/)")
	repoRoot := fs.String("repo-root", ".", "Repository root path for git SHA stamping")
	analyze := fs.Bool("analyze", true, "Run best-effort ANALYZE on target schemas before recording")
	allowLoopback := fs.Bool("allow-loopback-datasource", true, "Allow loopback datasource targets during recording")
	extraFlows := fs.String("extra-flows", "", "Comma-separated extra flow names to include")
	extraTables := fs.String("extra-tables", "", "Comma-separated schema.table entries to probe explicitly (e.g. demo.nonexistent_tbl)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *allowLoopback {
		addrguard.SetAllowLoopbackDatasource(true)
	}

	envMap := loadStackEnvFile(filepath.Join(*workdir, "work", "stack.env"))
	dsn := *pgMetaDSN
	if dsn == "" {
		metaHost := envOr(envMap, "F12_METADATA_HOST", "127.0.0.1")
		metaPort := envOr(envMap, "F12_METADATA_PORT", "54332")
		metaDB := envOr(envMap, "F12_METADATA_DB", "yearning_f12b")
		metaUser := envOr(envMap, "F12_METADATA_USER", "yearning")
		metaPW := envOr(envMap, "F12_METADATA_PASSWORD", "")
		if metaPW == "" {
			pwBytes, err := os.ReadFile(filepath.Join(*workdir, "work", "meta-password.txt"))
			if err != nil {
				return fmt.Errorf("missing metadata password (pass --pg-meta-dsn): %w", err)
			}
			metaPW = strings.TrimSpace(string(pwBytes))
		}
		u := url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword(metaUser, metaPW),
			Host:     metaHost + ":" + metaPort,
			Path:     "/" + metaDB,
			RawQuery: "sslmode=disable",
		}
		dsn = u.String()
	}
	krPath := *keyringPath
	if krPath == "" {
		krPath = filepath.Join(*workdir, "work", "keyring.json")
	}

	ring, err := crypto.LoadKeyring(krPath)
	if err != nil {
		return fmt.Errorf("load keyring: %w", err)
	}
	crypter, err := crypto.NewCrypter(ring)
	if err != nil {
		return fmt.Errorf("new crypter: %w", err)
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return fmt.Errorf("open metadata db: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	defer func() { _ = sqlDB.Close() }()

	rec, err := auditlog.NewRecorder(db)
	if err != nil {
		return fmt.Errorf("init audit recorder: %w", err)
	}
	svc, err := application.NewServices(db, crypter, rec, nil)
	if err != nil {
		return fmt.Errorf("init review services: %w", err)
	}

	cases, flowNames, err := loadCorpusCases(*corpusPath)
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
	for _, f := range splitCSV(*extraFlows) {
		flowNames = append(flowNames, f)
	}
	extraTblMap := map[string][]string{}
	for _, spec := range splitCSV(*extraTables) {
		parts := strings.SplitN(spec, ".", 2)
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			extraTblMap[parts[0]] = append(extraTblMap[parts[0]], parts[1])
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	bundle, err := evalharness.RecordBundle(ctx, evalharness.RecordOptions{
		Svc:       svc,
		FlowNames: flowNames,
		Cases:     cases,
		Analyze:   *analyze,
		ExtraTbls: extraTblMap,
		RepoRoot:  *repoRoot,
	})
	if err != nil {
		return err
	}

	targetOut := *outPath
	if targetOut == "" {
		// Compute policy digest before naming output file.
		tmpPath := filepath.Join(os.TempDir(), "revieweval-bundle-tmp.json")
		if _, serr := evalharness.SaveBundle(tmpPath, bundle); serr != nil {
			return serr
		}
		_ = os.Remove(tmpPath)
		p8 := firstN(bundle.PolicyDigest, 8)
		g8 := firstN(bundle.GitSHA, 8)
		suiteName := strings.TrimSpace(*suite)
		if suiteName == "" {
			suiteName = inferSuiteName(*corpusPath)
		}
		targetOut = filepath.Join(*repoRoot, "paper", fmt.Sprintf("eval_bundle_%s_%s_%s.json", suiteName, p8, g8))
	}
	if err := os.MkdirAll(filepath.Dir(targetOut), 0o755); err != nil {
		return err
	}
	digest, err := evalharness.SaveBundle(targetOut, bundle)
	if err != nil {
		return err
	}
	shaPath := targetOut + ".sha256"
	if err := os.WriteFile(shaPath, []byte(fmt.Sprintf("%s  %s\n", digest, filepath.Base(targetOut))), 0o644); err != nil {
		return err
	}
	fmt.Printf("bundle recorded: %s\n", targetOut)
	fmt.Printf("sha256: %s (%s)\n", digest, shaPath)
	fmt.Printf("flows=%d datasources=%d census_schemas=%d facts=%d git_sha=%s dirty=%v\n",
		len(bundle.Flows), len(bundle.Datasources), countCensusSchemas(bundle), len(bundle.Facts), firstN(bundle.GitSHA, 12), bundle.GitDirty)
	return nil
}

func countCensusSchemas(b *evalharness.Bundle) int {
	n := 0
	for _, m := range b.SchemaCensus {
		n += len(m)
	}
	return n
}

func loadStackEnvFile(path string) map[string]string {
	out := map[string]string{}
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "export ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		out[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
	}
	return out
}

func envOr(m map[string]string, key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	if v := strings.TrimSpace(m[key]); v != "" {
		return v
	}
	return fallback
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func inferSuiteName(corpusPath string) string {
	low := strings.ToLower(filepath.Base(corpusPath))
	switch {
	case strings.Contains(low, "blind200"):
		return "blind200_gen"
	case strings.Contains(low, "blind100"):
		return "blind100"
	case strings.Contains(low, "sql-review-100"), strings.Contains(low, "old100"):
		return "old100"
	default:
		base := strings.TrimSuffix(low, filepath.Ext(low))
		if base == "" {
			return "custom"
		}
		return base
	}
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
