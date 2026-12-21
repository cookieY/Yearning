//go:build revieweval

package evalharness

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/database"
	"github.com/cookieY/YearningX/backend/internal/review/application"
)

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func makeTestBundle(allRels map[string]string, schemaExists, metaPriv bool) *Bundle {
	b := NewBundle("abc123", false, "2026-12-20T00:00:00Z")
	b.SchemaCensus["ds-1"] = map[string]*SchemaCensus{
		"app": {
			SchemaExists:      schemaExists,
			MetadataPrivilege: metaPriv,
			AllRelations:      allRels,
		},
	}
	return b
}

func testTarget(engine string) application.FrozenDatasourceTarget {
	return application.FrozenDatasourceTarget{
		DatasourceID:      "ds-1",
		Engine:            engine,
		CompatibilityMode: engine,
		DatabaseName:      "app",
	}
}

func TestReplayFactSource_IdentifierValidationBeforeMiss(t *testing.T) {
	b := makeTestBundle(map[string]string{"orders": "BASE TABLE"}, true, true)
	mt := NewMissTracker()
	src := NewReplayFactSource(b, "ds-1", testTarget("mysql"), "run-1", mt)

	if _, err := src.TableMetadata(context.Background(), "bad;schema", "orders"); !errors.Is(err, database.ErrIdentifierInvalid) {
		t.Fatalf("expected ErrIdentifierInvalid for bad schema, got %v", err)
	}
	if _, err := src.TableStatistics(context.Background(), "app", "bad`table"); !errors.Is(err, database.ErrIdentifierInvalid) {
		t.Fatalf("expected ErrIdentifierInvalid for bad table, got %v", err)
	}
	if keys := mt.Keys(); len(keys) != 0 {
		t.Fatalf("invalid identifier must not record harness_miss, got %v", keys)
	}
}

func TestReplayFactSource_FailClosedOnEveryUnrecordedTableMiss(t *testing.T) {
	// Under H2(a), synthetic absent-table branches are removed: every unrecorded lookup fails closed.
	b := makeTestBundle(map[string]string{"v_orders": "v", "orders": "r"}, true, true)
	b.Facts[KeyTableMetadata("ds-1", "app", "v_orders")] = &RecordedFact{
		OK: false, ErrKind: ErrKindUnsupportedRelation, ErrMsg: database.ErrUnsupportedRelationType.Error(),
	}
	b.Facts[KeyTableMetadata("ds-1", "app", "missing_recorded")] = &RecordedFact{
		OK: true, Payload: mustJSON(t, application.AbsentTableMetadataFact("app", "missing_recorded")),
	}
	mt := NewMissTracker()
	src := NewReplayFactSource(b, "ds-1", testTarget("postgresql"), "run-1", mt)

	if _, err := src.TableMetadata(context.Background(), "app", "v_orders"); !errors.Is(err, database.ErrUnsupportedRelationType) {
		t.Fatalf("expected ErrUnsupportedRelationType, got %v", err)
	}
	if fact, err := src.TableMetadata(context.Background(), "app", "missing_recorded"); err != nil || fact["existence"] != "absent" {
		t.Fatalf("expected recorded absent fact, got fact=%v err=%v", fact, err)
	}
	// Any unrecorded table — whether nonexistent, case-variant, or under !schema_exists — must be harness_miss.
	for _, rel := range []string{"unrecorded_tbl", "ORDERS", "mv_orders"} {
		if _, err := src.TableMetadata(context.Background(), "app", rel); !errors.Is(err, ErrReplayHarnessMiss) {
			t.Fatalf("expected ErrReplayHarnessMiss for %s, got %v", rel, err)
		}
	}
	if len(mt.Keys()) != 3 {
		t.Fatalf("expected 3 harness miss keys, got %v", mt.Keys())
	}
}

func TestReplayFactSource_PrivilegeAndSchemaMissesFailClosed(t *testing.T) {
	bNoPriv := makeTestBundle(map[string]string{}, false, false)
	bNoPriv.Facts[KeyTableMetadata("ds-1", "app", "secret_tbl")] = &RecordedFact{
		OK: false, ErrKind: ErrKindVisibilityUnproven, ErrMsg: database.ErrMetadataVisibilityUnproven.Error(),
	}
	mt := NewMissTracker()
	src := NewReplayFactSource(bNoPriv, "ds-1", testTarget("postgresql"), "run-1", mt)
	if _, err := src.TableMetadata(context.Background(), "app", "secret_tbl"); !errors.Is(err, database.ErrMetadataVisibilityUnproven) {
		t.Fatalf("expected ErrMetadataVisibilityUnproven, got %v", err)
	}
	if _, err := src.TableMetadata(context.Background(), "app", "unrecorded_missing"); !errors.Is(err, ErrReplayHarnessMiss) {
		t.Fatalf("expected ErrReplayHarnessMiss even when schema_exists=false, got %v", err)
	}
}

func TestReplayFactSource_EchoParityAndExplainListRoundTrip(t *testing.T) {
	b := makeTestBundle(map[string]string{"users": "BASE TABLE"}, true, true)
	b.Facts[KeySchemaMetadata("ds-1", "APP")] = &RecordedFact{
		OK: true, Payload: mustJSON(t, map[string]any{"schema": "APP", "table_count": 1, "tables": []string{"users"}, "metadata_complete": true, "truncated": false}),
	}
	b.Facts[KeyTableMetadata("ds-1", "app", "USERS")] = &RecordedFact{
		OK: true, Payload: mustJSON(t, map[string]any{"schema": "app", "table": "USERS", "existence": "present", "metadata_complete": true}),
	}
	b.Facts[KeyDatasourceIdentity("ds-1")] = &RecordedFact{
		OK: true, Payload: mustJSON(t, map[string]any{"engine": "mysql", "index_names": nil, "warnings": nil}),
	}
	mt := NewMissTracker()
	src := NewReplayFactSource(b, "ds-1", testTarget("mysql"), "run-1", mt)

	sm, err := src.SchemaMetadata(context.Background(), "APP")
	if err != nil || sm["schema"] != "APP" {
		t.Fatalf("SchemaMetadata echo mismatch: %v %v", sm, err)
	}
	tm, err := src.TableMetadata(context.Background(), "app", "USERS")
	if err != nil || tm["schema"] != "app" || tm["table"] != "USERS" {
		t.Fatalf("TableMetadata echo mismatch: %v %v", tm, err)
	}
	if _, err := src.TableMetadata(context.Background(), "app", "Users"); !errors.Is(err, ErrReplayHarnessMiss) {
		t.Fatalf("expected ErrReplayHarnessMiss on case-variant miss, got %v", err)
	}
	// L1: nil explain list fields round-trip as typed empty []string{}.
	rf := &RecordedFact{OK: true, Payload: mustJSON(t, map[string]any{"access_method": "ALL", "index_names": nil, "warnings": nil})}
	decoded, derr := decodeMapFact(rf)
	if derr != nil {
		t.Fatalf("decodeMapFact: %v", derr)
	}
	if idx, ok := decoded["index_names"].([]string); !ok || len(idx) != 0 {
		t.Fatalf("expected empty []string for index_names, got %T %v", decoded["index_names"], decoded["index_names"])
	}
	if warn, ok := decoded["warnings"].([]string); !ok || len(warn) != 0 {
		t.Fatalf("expected empty []string for warnings, got %T %v", decoded["warnings"], decoded["warnings"])
	}
}

func TestReplayPGResolvers_FailClosedOnMiss(t *testing.T) {
	path := application.FrozenPostgresSearchPath{
		Version: 1, CurrentUser: "yr", Configured: "public",
		Explicit: []string{"public"}, Effective: []string{"pg_catalog", "public"}, CreationSchema: "public",
	}
	b := NewBundle("abc123", false, "2026-12-20T00:00:00Z")
	relKey := KeyPGRelationLookup(path, nil, "orders")
	callFoundKey := KeyPGCallable("function", "lower")
	callAbsentKey := KeyPGCallable("function", "no_such_fn")
	b.Datasources["ds-pg"] = &RecordedDatasource{
		DatasourceID:      "ds-pg",
		CompatibilityMode: "postgresql",
		PGRelationBaselines: map[string]application.PostgresRelationBaseline{
			relKey: {TableName: "orders", PresentBySchema: map[string]string{"public": "table"}, OIDBySchema: map[string]uint32{"public": 42}},
		},
		PGCallables: map[string]RecordedPGCallable{
			callFoundKey: {
				Found: true,
				Resolution: database.PostgresCallableResolution{
					Request: database.PostgresCallableRequest{Kind: database.PostgresCallableFunction, Name: "lower"},
					Winners: []database.PostgresCallableWinner{{Schema: "pg_catalog", Signature: "text", OID: 1, PgCatalog: true}},
				},
			},
			callAbsentKey: {Found: false},
		},
	}

	target := application.PostgresSearchTarget{DatasourceID: "ds-pg"}
	mt := NewMissTracker()
	ctx := WithMissTracker(context.Background(), mt)

	relResolver := PGRelationBatchResolverFromBundle(b)
	if got, err := relResolver(ctx, target, path, []string{"orders"}); err != nil || len(got) != 1 || got[0].TableName != "orders" {
		t.Fatalf("expected recorded relation baseline, got %v err=%v", got, err)
	}
	if _, err := relResolver(ctx, target, path, []string{"unrecorded_tbl"}); !errors.Is(err, ErrReplayHarnessMiss) {
		t.Fatalf("expected ErrReplayHarnessMiss for unrecorded PG relation, got %v", err)
	}

	callResolver := PGCallableResolverFromBundle(b)
	gotCalls, err := callResolver(ctx, target, path, []database.PostgresCallableRequest{
		{Kind: database.PostgresCallableFunction, Name: "lower"},
		{Kind: database.PostgresCallableFunction, Name: "no_such_fn"},
	})
	if err != nil || len(gotCalls) != 1 || gotCalls[0].Request.Name != "lower" {
		t.Fatalf("expected 1 found callable and 1 recorded absent callable, got %v err=%v", gotCalls, err)
	}
	if _, err := callResolver(ctx, target, path, []database.PostgresCallableRequest{
		{Kind: database.PostgresCallableFunction, Name: "unrecorded_fn"},
	}); !errors.Is(err, ErrReplayHarnessMiss) {
		t.Fatalf("expected ErrReplayHarnessMiss for unrecorded PG callable, got %v", err)
	}
	if len(mt.Keys()) != 2 {
		t.Fatalf("expected 2 miss keys (relation + callable), got %v", mt.Keys())
	}
}

func TestReplayFactSource_SafeExplainBadGroupIDNotHarnessMiss(t *testing.T) {
	b := makeTestBundle(map[string]string{"users": "r"}, true, true)
	mt := NewMissTracker()
	src := NewReplayFactSource(b, "ds-1", testTarget("postgresql"), "run-1", mt)

	if _, err := src.SafeExplain(context.Background(), "app", "bad-group-id"); !errors.Is(err, application.ErrFactSourceUnavailable) {
		t.Fatalf("expected ErrFactSourceUnavailable, got %v", err)
	}
	path := application.FrozenPostgresSearchPath{
		Version: 1, CurrentUser: "yr", Configured: "public",
		Explicit: []string{"public"}, Effective: []string{"pg_catalog", "public"}, CreationSchema: "public",
	}
	if _, err := src.SafeExplainWithPostgresSearchPath(context.Background(), "app", "bad-group-id", path); !errors.Is(err, application.ErrFactSourceUnavailable) {
		t.Fatalf("expected ErrFactSourceUnavailable for PG explain, got %v", err)
	}
	if keys := mt.Keys(); len(keys) != 0 {
		t.Fatalf("bad group_id must never record harness_miss, got %v", keys)
	}
}
