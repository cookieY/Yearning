//go:build integration

package database_test

import (
	"context"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/execution/rollback"
)

func TestAdapterSuite_PostgresCommentRollback(t *testing.T) {
	runPostgresWithLoopbackForTest(t, func(t *testing.T, env *suiteEnv) {
		ctx := context.Background()
		name := rollback.QualifiedTable("postgresql", env.schema, "comment_demo")
		exec := func(sql string) {
			t.Helper()
			if _, err := env.admin.ExecContext(ctx, sql); err != nil {
				t.Fatal(err)
			}
		}
		var evidence []*rollback.StatementEvidence
		for i, sql := range []string{
			"CREATE TABLE " + name + " (id integer PRIMARY KEY)",
			"COMMENT ON TABLE " + name + " IS 'original'",
			"COMMENT ON COLUMN " + name + ".id IS 'identifier'",
			"COMMENT ON TABLE " + name + " IS NULL",
		} {
			p, err := rollback.AnalyzeStatement("postgresql", env.schema, sql)
			if err != nil {
				t.Fatal(err)
			}
			before, err := rollback.PrepareDDLPreExecution(ctx, env.exec, "postgresql", p)
			if err != nil {
				t.Fatal(err)
			}
			exec(sql)
			ev, err := rollback.FinalizeDDLPostExecution(ctx, env.exec, "postgresql", i+1, p, before)
			if err != nil {
				t.Fatal(err)
			}
			evidence = append(evidence, ev)
		}
		exec("COMMENT ON COLUMN " + name + ".id IS 'concurrent update'")
		if err := rollback.VerifyDDLStatementPrecondition(ctx, env.exec, "postgresql", *evidence[2]); err == nil {
			t.Fatal("missed comment drift")
		}
		exec("COMMENT ON COLUMN " + name + ".id IS 'identifier'")
		for i := len(evidence) - 1; i >= 0; i-- {
			ev := evidence[i]
			if err := rollback.VerifyDDLStatementPrecondition(ctx, env.exec, "postgresql", *ev); err != nil {
				t.Fatal(err)
			}
			for _, inverse := range ev.InverseStatements {
				exec(inverse)
			}
		}
		var removed bool
		if err := env.admin.QueryRowContext(ctx, "SELECT to_regclass($1) IS NULL", name).Scan(&removed); err != nil || !removed {
			t.Fatalf("table not rolled back: %v", err)
		}
	})
}
