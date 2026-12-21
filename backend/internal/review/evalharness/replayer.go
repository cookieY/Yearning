//go:build revieweval

// replayer.go implements the zero-DB ReplayFactSource and MissTracker obeying strict fail-closed exact-spelling semantics.
package evalharness

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/application"
)

type missTrackerKey struct{}

// MissTracker collects exact replay misses per evaluation run without mixing them into model errors.
type MissTracker struct {
	mu   sync.Mutex
	keys []string
	seen map[string]bool
}

// NewMissTracker allocates an empty MissTracker.
func NewMissTracker() *MissTracker {
	return &MissTracker{seen: map[string]bool{}}
}

// WithMissTracker binds a MissTracker into ctx.
func WithMissTracker(ctx context.Context, mt *MissTracker) context.Context {
	return context.WithValue(ctx, missTrackerKey{}, mt)
}

func missTrackerFromContext(ctx context.Context) *MissTracker {
	if ctx == nil {
		return nil
	}
	mt, _ := ctx.Value(missTrackerKey{}).(*MissTracker)
	return mt
}

// Record appends a unique missing key to the tracker.
func (m *MissTracker) Record(key string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.seen[key] {
		return
	}
	m.seen[key] = true
	m.keys = append(m.keys, key)
}

// Keys returns a sorted copy of all recorded missing keys.
func (m *MissTracker) Keys() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.keys) == 0 {
		return nil
	}
	out := append([]string(nil), m.keys...)
	sort.Strings(out)
	return out
}

// ReplayFactSource replays recorded target-DB facts with zero network or database connections.
// It satisfies tool.FactSource, tool.TableMetadataSource, policyCatalogSource, and postgresSearchPathExplainSource.
type ReplayFactSource struct {
	bundle       *Bundle
	datasourceID string
	runID        string
	target       application.FrozenDatasourceTarget
	engine       string // "mysql" or "postgresql"
	missTracker  *MissTracker
}

// NewReplayFactSource constructs a ReplayFactSource pinned to a frozen target.
func NewReplayFactSource(b *Bundle, datasourceID string, target application.FrozenDatasourceTarget, runID string, tracker *MissTracker) *ReplayFactSource {
	engine := target.CompatibilityMode
	if engine == "" {
		engine = target.Engine
	}
	return &ReplayFactSource{
		bundle:       b,
		datasourceID: datasourceID,
		runID:        runID,
		target:       target,
		engine:       engine,
		missTracker:  tracker,
	}
}

func (r *ReplayFactSource) recordMiss(ctx context.Context, key string) error {
	if r.missTracker != nil {
		r.missTracker.Record(key)
	}
	if mt := missTrackerFromContext(ctx); mt != nil && mt != r.missTracker {
		mt.Record(key)
	}
	return fmt.Errorf("%w: %s", ErrReplayHarnessMiss, key)
}

func (r *ReplayFactSource) lookupFact(ctx context.Context, key string) (*RecordedFact, bool) {
	rf, ok := r.bundle.Facts[key]
	if ok {
		return rf, true
	}
	return nil, false
}

func decodeMapFact(rf *RecordedFact) (map[string]any, error) {
	if !rf.OK {
		return nil, restoreError(rf)
	}
	var out map[string]any
	if err := json.Unmarshal(rf.Payload, &out); err != nil {
		return nil, fmt.Errorf("evalharness: decode map fact: %w", err)
	}
	// Preserve typed empty slices for explain list fields matching factsource.go / factprivacy.go.
	if v, exists := out["index_names"]; exists && v == nil {
		out["index_names"] = []string{}
	}
	if v, exists := out["warnings"]; exists && v == nil {
		out["warnings"] = []string{}
	}
	return out, nil
}

func (r *ReplayFactSource) DatasourceIdentity(ctx context.Context) (map[string]any, error) {
	key := KeyDatasourceIdentity(r.datasourceID)
	rf, ok := r.lookupFact(ctx, key)
	if !ok {
		return nil, r.recordMiss(ctx, key)
	}
	return decodeMapFact(rf)
}

func (r *ReplayFactSource) SchemaMetadata(ctx context.Context, schema string) (map[string]any, error) {
	if err := database.ValidateIdentifier(schema); err != nil {
		return nil, err
	}
	key := KeySchemaMetadata(r.datasourceID, schema)
	rf, ok := r.lookupFact(ctx, key)
	if !ok {
		return nil, r.recordMiss(ctx, key)
	}
	return decodeMapFact(rf)
}

func (r *ReplayFactSource) lookupExactTableFact(ctx context.Context, key, schema, table string) (map[string]any, error) {
	// Step 1: exact production identifier validation BEFORE bundle lookup (never harness_miss).
	if err := database.ValidateIdentifier(schema); err != nil {
		return nil, err
	}
	if err := database.ValidateIdentifier(table); err != nil {
		return nil, err
	}
	// Step 2: strict exact-spelling lookup (zero case folding, zero unverified absent synthesis).
	rf, ok := r.lookupFact(ctx, key)
	if !ok {
		return nil, r.recordMiss(ctx, key)
	}
	return decodeMapFact(rf)
}

func (r *ReplayFactSource) TableMetadata(ctx context.Context, schema, table string) (map[string]any, error) {
	return r.lookupExactTableFact(ctx, KeyTableMetadata(r.datasourceID, schema, table), schema, table)
}

func (r *ReplayFactSource) TableStatistics(ctx context.Context, schema, table string) (map[string]any, error) {
	return r.lookupExactTableFact(ctx, KeyTableStatistics(r.datasourceID, schema, table), schema, table)
}

func (r *ReplayFactSource) IndexMetadata(ctx context.Context, schema, table string) (map[string]any, error) {
	return r.lookupExactTableFact(ctx, KeyIndexMetadata(r.datasourceID, schema, table), schema, table)
}

func (r *ReplayFactSource) SafeExplain(ctx context.Context, schema, groupID string) (map[string]any, error) {
	sqlText, ok, err := application.ResolveRepresentativeSQLFromContext(ctx, r.runID, groupID)
	if !ok {
		return nil, application.ErrFactSourceUnavailable
	}
	if err != nil {
		return nil, err
	}
	key := KeySafeExplain(r.datasourceID, schema, sqlText)
	rf, found := r.lookupFact(ctx, key)
	if !found {
		return nil, r.recordMiss(ctx, key)
	}
	return decodeMapFact(rf)
}

func (r *ReplayFactSource) SafeExplainWithPostgresSearchPath(
	ctx context.Context,
	schema string,
	groupID string,
	path application.FrozenPostgresSearchPath,
) (map[string]any, error) {
	// Mirror factsource.go:480-485 pre-checks exactly (never harness_miss).
	if r == nil ||
		r.target.CompatibilityMode != "postgresql" ||
		path.Validate() != nil || path.HasTemporarySchema() ||
		database.ValidateIdentifier(schema) != nil {
		return nil, application.ErrFactSourceUnavailable
	}
	sqlText, ok, err := application.ResolveRepresentativeSQLFromContext(ctx, r.runID, groupID)
	if !ok {
		return nil, application.ErrFactSourceUnavailable
	}
	if err != nil {
		return nil, err
	}
	key := KeySafeExplainPG(r.datasourceID, schema, path, sqlText)
	rf, found := r.lookupFact(ctx, key)
	if !found {
		return nil, r.recordMiss(ctx, key)
	}
	return decodeMapFact(rf)
}

func (r *ReplayFactSource) PolicyCatalog(ctx context.Context, schemas []string) (database.PolicyCatalog, error) {
	key := KeyPolicyCatalog(r.datasourceID, schemas)
	rf, ok := r.lookupFact(ctx, key)
	if !ok {
		return database.PolicyCatalog{}, r.recordMiss(ctx, key)
	}
	if !rf.OK {
		return database.PolicyCatalog{}, restoreError(rf)
	}
	var cat database.PolicyCatalog
	if err := json.Unmarshal(rf.Payload, &cat); err != nil {
		return database.PolicyCatalog{}, fmt.Errorf("evalharness: decode policy catalog: %w", err)
	}
	return cat, nil
}

// IdentityProbe returns a StandaloneEvalConfig DatasourceIdentityProbe backed by the Bundle.
func IdentityProbeFromBundle(b *Bundle) func(context.Context, string, application.DatasourceTargetInfo) (database.ServerIdentity, error) {
	return func(_ context.Context, dsID string, _ application.DatasourceTargetInfo) (database.ServerIdentity, error) {
		ds, ok := b.Datasources[dsID]
		if !ok || ds == nil {
			return database.ServerIdentity{}, fmt.Errorf("%w: datasource identity %s", ErrReplayHarnessMiss, dsID)
		}
		return ds.Identity, nil
	}
}

// PGPathProbeFromBundle returns a PostgresPathProbe backed by the Bundle.
func PGPathProbeFromBundle(b *Bundle) application.PostgresPathProbe {
	return func(_ context.Context, target application.PostgresSearchTarget) (application.FrozenPostgresSearchPath, error) {
		ds, ok := b.Datasources[target.DatasourceID]
		if !ok || ds == nil || ds.PGSearchPath == nil {
			return application.FrozenPostgresSearchPath{}, fmt.Errorf("%w: pg_search_path %s", ErrReplayHarnessMiss, target.DatasourceID)
		}
		return *ds.PGSearchPath, nil
	}
}

// PGRelationBatchResolverFromBundle returns a fail-closed PostgresRelationBatchResolver backed by the Bundle.
// Every requested (path, extra, table) must exist verbatim in ds.PGRelationBaselines or ErrReplayHarnessMiss is returned.
func PGRelationBatchResolverFromBundle(b *Bundle) application.PostgresRelationBatchResolver {
	return func(ctx context.Context, target application.PostgresSearchTarget, path application.FrozenPostgresSearchPath, tables []string) ([]application.PostgresRelationBaseline, error) {
		ds, ok := b.Datasources[target.DatasourceID]
		if !ok || ds == nil {
			key := fmt.Sprintf("pg_relation_baselines|%s", target.DatasourceID)
			missTrackerFromContext(ctx).Record(key)
			return nil, fmt.Errorf("%w: %s", ErrReplayHarnessMiss, key)
		}
		extra := application.PostgresExtraSchemasFromContext(ctx)
		out := make([]application.PostgresRelationBaseline, 0, len(tables))
		for _, tbl := range tables {
			key := KeyPGRelationLookup(path, extra, tbl)
			base, exists := ds.PGRelationBaselines[key]
			if !exists {
				missTrackerFromContext(ctx).Record(key)
				return nil, fmt.Errorf("%w: %s", ErrReplayHarnessMiss, key)
			}
			present := make(map[string]string, len(base.PresentBySchema))
			for s, k := range base.PresentBySchema {
				present[s] = k
			}
			oids := make(map[string]uint32, len(base.OIDBySchema))
			for s, o := range base.OIDBySchema {
				oids[s] = o
			}
			out = append(out, application.PostgresRelationBaseline{
				TableName:       base.TableName,
				PresentBySchema: present,
				OIDBySchema:     oids,
			})
		}
		return out, nil
	}
}

// PGCallableResolverFromBundle returns a fail-closed PostgresCallableResolver backed by the Bundle.
// Unrecorded callables return ErrReplayHarnessMiss rather than silently returning a shorter slice.
func PGCallableResolverFromBundle(b *Bundle) application.PostgresCallableResolver {
	return func(ctx context.Context, target application.PostgresSearchTarget, _ application.FrozenPostgresSearchPath, reqs []database.PostgresCallableRequest) ([]database.PostgresCallableResolution, error) {
		ds, ok := b.Datasources[target.DatasourceID]
		if !ok || ds == nil {
			key := fmt.Sprintf("pg_callables|%s", target.DatasourceID)
			missTrackerFromContext(ctx).Record(key)
			return nil, fmt.Errorf("%w: %s", ErrReplayHarnessMiss, key)
		}
		out := make([]database.PostgresCallableResolution, 0, len(reqs))
		for _, req := range reqs {
			key := KeyPGCallable(string(req.Kind), req.Name)
			entry, exists := ds.PGCallables[key]
			if !exists {
				missTrackerFromContext(ctx).Record(key)
				return nil, fmt.Errorf("%w: %s", ErrReplayHarnessMiss, key)
			}
			if entry.Found {
				out = append(out, entry.Resolution)
			}
		}
		return out, nil
	}
}
