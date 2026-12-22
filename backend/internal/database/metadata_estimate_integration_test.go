//go:build integration

package database_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cookieY/YearningX/backend/internal/database"
)

func TestAdapterSuite_MetadataEstimateCapability(t *testing.T) {
	runBothEngines(t, func(t *testing.T, env *suiteEnv) {
		ctx := context.Background()
		exists, err := database.TableExists(ctx, env.adapter, env.review, env.schema, "items")
		if err != nil || !exists {
			t.Fatalf("observed table existence = %v, %v", exists, err)
		}
		exists, err = database.TableExists(ctx, env.adapter, env.review, env.schema, "metadata_missing_table")
		if err != nil || exists {
			t.Fatalf("observed missing table existence = %v, %v", exists, err)
		}

		rows, supported, err := database.TableRowEstimate(ctx, env.adapter, env.review, env.schema, "items")
		if err != nil || !supported {
			t.Fatalf("row estimate capability = rows:%v supported:%v err:%v", rows, supported, err)
		}
		if rows != nil && *rows < 0 {
			t.Fatalf("row estimate must not be negative: %d", *rows)
		}

		rows, supported, err = database.TableRowEstimate(ctx, env.adapter, env.review, env.schema, "metadata_missing_table")
		if err != nil || !supported || rows != nil {
			t.Fatalf("missing table estimate must be supported unknown = rows:%v supported:%v err:%v",
				rows, supported, err)
		}

		indexes, err := env.adapter.ListIndexes(ctx, env.review, env.schema, "items")
		if err != nil {
			t.Fatal(err)
		}
		foundPrimary := false
		for _, index := range indexes {
			if index.Primary {
				foundPrimary = true
				break
			}
		}
		if !foundPrimary {
			t.Fatalf("primary index flag missing: %+v", indexes)
		}
	})
}

// TestAdapterSuite_HiddenMetadataIsVisibilityUnproven proves that a restricted
// review credential cannot convert catalog filtering into a fabricated absence.
// The fixture creates an object the review account cannot see, grants only an
// explicit table-level read on "items", and requires the existence API to keep
// the hidden lookup unknown while the granted object remains observable.
func TestAdapterSuite_HiddenMetadataIsVisibilityUnproven(t *testing.T) {
	runBothEngines(t, func(t *testing.T, env *suiteEnv) {
		ctx := context.Background()
		suffix := fmt.Sprintf("%d", time.Now().UnixNano())
		user := "r012_" + suffix[len(suffix)-12:]
		password := "R012fixture9aZ"
		hidden := "r012_hidden_table"

		switch env.target.mode {
		case "mysql":
			if _, err := env.admin.ExecContext(ctx,
				"CREATE TABLE `"+env.schema+"`.`"+hidden+"` (id BIGINT PRIMARY KEY)"); err != nil {
				t.Fatalf("create hidden table: %v", err)
			}
			if _, err := env.admin.ExecContext(ctx,
				"CREATE USER '"+user+"'@'%' IDENTIFIED BY '"+password+"'"); err != nil {
				t.Fatalf("create restricted user: %v", err)
			}
			t.Cleanup(func() {
				_, _ = env.admin.ExecContext(context.Background(),
					"DROP USER IF EXISTS '"+user+"'@'%'")
			})
			if _, err := env.admin.ExecContext(ctx,
				"GRANT SELECT ON `"+env.schema+"`.`items` TO '"+user+"'@'%'"); err != nil {
				t.Fatalf("grant visible table: %v", err)
			}
		case "postgresql":
			if _, err := env.admin.ExecContext(ctx,
				`CREATE TABLE "`+env.schema+`"."`+hidden+`" (id BIGINT PRIMARY KEY)`); err != nil {
				t.Fatalf("create hidden table: %v", err)
			}
			if _, err := env.admin.ExecContext(ctx,
				`CREATE ROLE "`+user+`" LOGIN PASSWORD '`+password+`' NOSUPERUSER NOCREATEDB NOCREATEROLE`); err != nil {
				t.Fatalf("create restricted role: %v", err)
			}
			t.Cleanup(func() {
				_, _ = env.admin.ExecContext(context.Background(), `DROP ROLE IF EXISTS "`+user+`"`)
			})
		default:
			t.Fatalf("unsupported adapter fixture %q", env.target.mode)
		}

		restrictedAdapter := env.adapter
		if env.target.mode == "mysql" {
			endpoint := env.target.endpoint()
			endpoint.DatabaseName = env.schema
			restrictedAdapter = database.NewMySQLAdapter(endpoint, database.AdapterOptions{})
			t.Cleanup(func() { _ = restrictedAdapter.Close() })
		}
		pool, err := restrictedAdapter.OpenPurposePool(ctx, database.PurposeReview, database.Credential{
			Username: user,
			Password: password,
		}, nil)
		if err != nil {
			t.Fatalf("open restricted review pool: %v", err)
		}
		t.Cleanup(func() { _ = pool.Close() })

		if env.target.mode == "mysql" {
			visible, err := database.TableExists(ctx, restrictedAdapter, pool, env.schema, "items")
			if err != nil || !visible {
				t.Fatalf("explicitly granted table visibility = %v, %v", visible, err)
			}
		}
		if _, err := database.TableExists(ctx, restrictedAdapter, pool, env.schema, hidden); !errors.Is(
			err, database.ErrMetadataVisibilityUnproven,
		) {
			t.Fatalf("hidden table must stay unproven, got %v", err)
		}
	})
}

func TestAdapterSuite_NonBaseRelationIsNotReportedAbsent(t *testing.T) {
	runBothEnginesWithLoopbackForTest(t, func(t *testing.T, env *suiteEnv) {
		ctx := context.Background()
		viewName := "r012_catalog_view"
		var err error
		switch env.target.mode {
		case "mysql":
			_, err = env.admin.ExecContext(ctx,
				"CREATE VIEW `"+env.schema+"`.`"+viewName+"` AS SELECT id FROM `"+env.schema+"`.`items`")
		case "postgresql":
			_, err = env.admin.ExecContext(ctx,
				`CREATE VIEW "`+env.schema+`"."`+viewName+`" AS SELECT id FROM "`+env.schema+`"."items"`)
		}
		if err != nil {
			t.Fatalf("create same-namespace view: %v", err)
		}
		exists, err := database.TableExists(ctx, env.adapter, env.review, env.schema, viewName)
		if exists || !errors.Is(err, database.ErrUnsupportedRelationType) {
			t.Fatalf("view existence = %v, %v; want unsupported relation", exists, err)
		}
	})
}

func TestAdapterSuite_PostgresUnanalyzedRowEstimate(t *testing.T) {
	runBothEnginesWithLoopbackForTest(t, func(t *testing.T, env *suiteEnv) {
		if env.target.mode != "postgresql" {
			return
		}
		ctx := context.Background()
		emptyTbl := "r_est_empty"
		popTbl := "r_est_pop"
		partTbl := "r_est_part"
		for _, stmt := range []string{
			fmt.Sprintf(`CREATE TABLE "%s"."%s" (id INT, note TEXT)`, env.schema, emptyTbl),
			fmt.Sprintf(`CREATE TABLE "%s"."%s" (id INT, note TEXT)`, env.schema, popTbl),
			fmt.Sprintf(`INSERT INTO "%s"."%s" (id, note) SELECT g, 'x' FROM generate_series(1, 50) g`, env.schema, popTbl),
			fmt.Sprintf(`CREATE TABLE "%s"."%s" (id INT, part_key INT) PARTITION BY RANGE (part_key)`, env.schema, partTbl),
		} {
			if _, err := env.admin.ExecContext(ctx, stmt); err != nil {
				t.Fatalf("setup SQL %q failed: %v", stmt, err)
			}
		}

		rows, supported, err := database.TableRowEstimate(ctx, env.adapter, env.review, env.schema, emptyTbl)
		if err != nil || !supported || rows == nil || *rows != 0 {
			t.Fatalf("empty unanalyzed table = rows:%v supported:%v err:%v; want 0", rows, supported, err)
		}

		rows, supported, err = database.TableRowEstimate(ctx, env.adapter, env.review, env.schema, popTbl)
		if err != nil || !supported || rows != nil {
			t.Fatalf("populated unanalyzed table = rows:%v supported:%v err:%v; want nil (unknown)", rows, supported, err)
		}

		if _, err := env.admin.ExecContext(ctx, fmt.Sprintf(`ANALYZE "%s"."%s"`, env.schema, popTbl)); err != nil {
			t.Fatalf("ANALYZE failed: %v", err)
		}
		rows, supported, err = database.TableRowEstimate(ctx, env.adapter, env.review, env.schema, popTbl)
		if err != nil || !supported || rows == nil || *rows <= 0 {
			t.Fatalf("analyzed populated table = rows:%v supported:%v err:%v; want >0", rows, supported, err)
		}

		rows, supported, err = database.TableRowEstimate(ctx, env.adapter, env.review, env.schema, partTbl)
		if err != nil || !supported || rows != nil {
			t.Fatalf("unanalyzed partitioned table = rows:%v supported:%v err:%v; want nil (unknown)", rows, supported, err)
		}

		suffix := fmt.Sprintf("%d", time.Now().UnixNano())
		user := "r_est_" + suffix[len(suffix)-10:]
		password := "RestFixture9aZ"
		if _, err := env.admin.ExecContext(ctx,
			fmt.Sprintf(`CREATE ROLE "%s" LOGIN PASSWORD '%s' NOSUPERUSER NOCREATEDB NOCREATEROLE`, user, password)); err != nil {
			t.Fatalf("create restricted role: %v", err)
		}
		t.Cleanup(func() {
			_, _ = env.admin.ExecContext(context.Background(), fmt.Sprintf(`DROP ROLE IF EXISTS "%s"`, user))
		})
		if _, err := env.admin.ExecContext(ctx, fmt.Sprintf(`GRANT USAGE ON SCHEMA "%s" TO "%s"`, env.schema, user)); err != nil {
			t.Fatalf("grant schema usage: %v", err)
		}
		pool, err := env.adapter.OpenPurposePool(ctx, database.PurposeReview, database.Credential{Username: user, Password: password}, nil)
		if err != nil {
			t.Fatalf("open restricted review pool: %v", err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		rows, supported, err = database.TableRowEstimate(ctx, env.adapter, pool, env.schema, emptyTbl)
		if err != nil || !supported || rows == nil || *rows != 0 {
			t.Fatalf("restricted role empty unanalyzed table = rows:%v supported:%v err:%v; want 0", rows, supported, err)
		}
	})
}
