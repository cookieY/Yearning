//go:build revieweval

// bundle.go defines the revieweval-bundle-v1 offline snapshot schema and exact-spelling key builders.
package evalharness

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/application"
)

const BundleVersion = "revieweval-bundle-v1"

// ErrReplayHarnessMiss indicates a tool or catalog lookup was absent from the offline bundle.
// Callers must record this separately from model mistakes and invalidate the checkpoint run.
var ErrReplayHarnessMiss = errors.New("evalharness: replay harness miss")

// Bundle is the immutable, secret-free offline evaluation snapshot for zero-DB checkpoint sweeps.
type Bundle struct {
	BundleVersion     string                                          `json:"bundle_version"`
	GitSHA            string                                          `json:"git_sha"`
	GitDirty          bool                                            `json:"git_dirty"`
	RecordedAt        string                                          `json:"recorded_at"`
	PolicyDigest      string                                          `json:"policy_digest"`
	ProviderTemplates map[string]application.RecordedProviderTemplate `json:"provider_templates"`
	Flows             map[string]*application.RecordedFlowMetadata    `json:"flows"`
	Datasources       map[string]*RecordedDatasource                  `json:"datasources"`
	SchemaCensus      map[string]map[string]*SchemaCensus             `json:"schema_census"`
	Facts             map[string]*RecordedFact                        `json:"facts"`
}

// RecordedPGCallable records both present and explicitly absent callable lookups so unrecorded misses fail closed.
type RecordedPGCallable struct {
	Found      bool                                `json:"found"`
	Resolution database.PostgresCallableResolution `json:"resolution,omitempty"`
}

// RecordedDatasource stores identity, current_user(), and PostgreSQL path/catalog snapshots for one datasource.
type RecordedDatasource struct {
	DatasourceID        string                                          `json:"datasource_id"`
	Engine              string                                          `json:"engine"`
	CompatibilityMode   string                                          `json:"compatibility_mode"`
	CurrentUser         string                                          `json:"current_user"`
	Identity            database.ServerIdentity                         `json:"identity"`
	PGSearchPath        *application.FrozenPostgresSearchPath           `json:"pg_search_path,omitempty"`
	PGRelationBaselines map[string]application.PostgresRelationBaseline `json:"pg_relation_baselines,omitempty"`
	PGCallables         map[string]RecordedPGCallable                   `json:"pg_callables,omitempty"`
}

// SchemaCensus stores the unbounded catalog census for one exact (datasource_id, schema) pair.
type SchemaCensus struct {
	SchemaExists      bool              `json:"schema_exists"`
	MetadataPrivilege bool              `json:"metadata_privilege"`
	AllRelations      map[string]string `json:"all_relations"`
	AnalyzeResults    map[string]string `json:"analyze_results,omitempty"`
}

// RecordedFact captures either a JSON-serializable tool/catalog payload or a classified error sentinel.
type RecordedFact struct {
	OK      bool            `json:"ok"`
	Payload json.RawMessage `json:"payload,omitempty"`
	ErrKind string          `json:"err_kind,omitempty"`
	ErrMsg  string          `json:"err_msg,omitempty"`
}

// Error kinds persisted inside RecordedFact.ErrKind for exact sentinel restoration.
const (
	ErrKindFactUnavailable     = "fact_source_unavailable"
	ErrKindUnsupportedRelation = "unsupported_relation_type"
	ErrKindVisibilityUnproven  = "metadata_visibility_unproven"
	ErrKindPolicySchemaUnavail = "policy_catalog_schema_unavailable"
	ErrKindPolicyUnavailable   = "policy_catalog_unavailable"
	ErrKindInvalidIdentifier   = "invalid_identifier"
	ErrKindGeneric             = "generic_error"
)

// NewBundle allocates an initialized Bundle.
func NewBundle(gitSHA string, gitDirty bool, recordedAt string) *Bundle {
	return &Bundle{
		BundleVersion:     BundleVersion,
		GitSHA:            gitSHA,
		GitDirty:          gitDirty,
		RecordedAt:        recordedAt,
		ProviderTemplates: map[string]application.RecordedProviderTemplate{},
		Flows:             map[string]*application.RecordedFlowMetadata{},
		Datasources:       map[string]*RecordedDatasource{},
		SchemaCensus:      map[string]map[string]*SchemaCensus{},
		Facts:             map[string]*RecordedFact{},
	}
}

// LoadBundle reads and validates a Bundle JSON file.
func LoadBundle(path string) (*Bundle, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var b Bundle
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("evalharness: decode bundle %s: %w", path, err)
	}
	if b.BundleVersion != BundleVersion {
		return nil, fmt.Errorf("evalharness: unsupported bundle version %q", b.BundleVersion)
	}
	if b.Flows == nil {
		b.Flows = map[string]*application.RecordedFlowMetadata{}
	}
	if b.Datasources == nil {
		b.Datasources = map[string]*RecordedDatasource{}
	}
	if b.SchemaCensus == nil {
		b.SchemaCensus = map[string]map[string]*SchemaCensus{}
	}
	if b.Facts == nil {
		b.Facts = map[string]*RecordedFact{}
	}
	return &b, nil
}

// SaveBundle writes a deterministic JSON bundle and returns its SHA-256 hex digest.
func SaveBundle(path string, b *Bundle) (string, error) {
	b.PolicyDigest = computeBundlePolicyDigest(b.Flows)
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return "", err
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func computeBundlePolicyDigest(flows map[string]*application.RecordedFlowMetadata) string {
	keys := make([]string, 0, len(flows))
	for k := range flows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fm := flows[k]
		if fm == nil {
			continue
		}
		fmt.Fprintf(h, "%s\x00%s\n", k, fm.PolicyCanonicalHash)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Exact-spelling fact key builders (zero case folding — preserves live echo byte parity).

func KeyDatasourceIdentity(dsID string) string {
	return dsID + "|DatasourceIdentity"
}

func KeySchemaMetadata(dsID, schema string) string {
	return fmt.Sprintf("%s|SchemaMetadata|%s", dsID, schema)
}

func KeyTableMetadata(dsID, schema, table string) string {
	return fmt.Sprintf("%s|TableMetadata|%s|%s", dsID, schema, table)
}

func KeyTableStatistics(dsID, schema, table string) string {
	return fmt.Sprintf("%s|TableStatistics|%s|%s", dsID, schema, table)
}

func KeyIndexMetadata(dsID, schema, table string) string {
	return fmt.Sprintf("%s|IndexMetadata|%s|%s", dsID, schema, table)
}

func KeyPolicyCatalog(dsID string, schemas []string) string {
	sorted := append([]string(nil), schemas...)
	sort.Strings(sorted)
	return fmt.Sprintf("%s|PolicyCatalog|%s", dsID, strings.Join(sorted, ","))
}

func KeySafeExplain(dsID, schema, repSQL string) string {
	sum := sha256.Sum256([]byte(repSQL))
	return fmt.Sprintf("%s|SafeExplain|%s|%s", dsID, schema, hex.EncodeToString(sum[:]))
}

func KeySafeExplainPG(dsID, schema string, path application.FrozenPostgresSearchPath, repSQL string) string {
	sum := sha256.Sum256([]byte(repSQL))
	return fmt.Sprintf("%s|SafeExplainPG|%s|%s|%s", dsID, schema, CanonicalPostgresPathKey(path), hex.EncodeToString(sum[:]))
}

// CanonicalPostgresPathKey produces a deterministic identity string for a frozen PG search_path.
func CanonicalPostgresPathKey(p application.FrozenPostgresSearchPath) string {
	return fmt.Sprintf("v%d|u=%s|c=%s|exp=%s|eff=%s",
		p.Version,
		p.CurrentUser,
		p.CreationSchema,
		strings.Join(p.Explicit, ","),
		strings.Join(p.Effective, ","),
	)
}

func KeyPGRelation(schema, relName string) string {
	return schema + "\x00" + relName
}

// KeyPGRelationLookup keys a PG relation baseline by exact (path, sorted unique extra schemas, table).
func KeyPGRelationLookup(path application.FrozenPostgresSearchPath, extra []string, relName string) string {
	uniq := make([]string, 0, len(extra))
	seen := make(map[string]bool, len(extra))
	for _, s := range extra {
		if s != "" && !seen[s] {
			seen[s] = true
			uniq = append(uniq, s)
		}
	}
	sort.Strings(uniq)
	return fmt.Sprintf("%s|extra=%s|tbl=%s", CanonicalPostgresPathKey(path), strings.Join(uniq, ","), relName)
}

func KeyPGCallable(kind, name string) string {
	return database.PostgresCallablePayloadKey(database.PostgresCallableKind(kind), name)
}

func classifyError(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	switch {
	case errors.Is(err, database.ErrUnsupportedRelationType):
		return ErrKindUnsupportedRelation, err.Error()
	case errors.Is(err, database.ErrMetadataVisibilityUnproven):
		return ErrKindVisibilityUnproven, err.Error()
	case errors.Is(err, database.ErrPolicyCatalogSchemaUnavailable):
		return ErrKindPolicySchemaUnavail, err.Error()
	case errors.Is(err, database.ErrPolicyCatalogUnavailable):
		return ErrKindPolicyUnavailable, err.Error()
	case errors.Is(err, application.ErrFactSourceUnavailable):
		return ErrKindFactUnavailable, err.Error()
	case errors.Is(err, database.ErrIdentifierInvalid):
		return ErrKindInvalidIdentifier, err.Error()
	default:
		return ErrKindGeneric, err.Error()
	}
}

func restoreError(rf *RecordedFact) error {
	switch rf.ErrKind {
	case ErrKindUnsupportedRelation:
		return database.ErrUnsupportedRelationType
	case ErrKindVisibilityUnproven:
		return database.ErrMetadataVisibilityUnproven
	case ErrKindPolicySchemaUnavail:
		return database.ErrPolicyCatalogSchemaUnavailable
	case ErrKindPolicyUnavailable:
		return database.ErrPolicyCatalogUnavailable
	case ErrKindFactUnavailable:
		return application.ErrFactSourceUnavailable
	case ErrKindInvalidIdentifier:
		return database.ErrIdentifierInvalid
	default:
		if rf.ErrMsg != "" {
			return errors.New(rf.ErrMsg)
		}
		return application.ErrFactSourceUnavailable
	}
}
