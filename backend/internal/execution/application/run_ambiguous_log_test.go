package application

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestLogDMLAmbiguousError(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	svc := &Services{Logger: zap.New(core)}

	rawErr := fmt.Errorf("metadata inspect failed: %w", &mysql.MySQLError{
		Number:  1054,
		Message: "Unknown column 'secret_col' in SELECT * FROM secret_tbl",
	})
	svc.logDMLAmbiguousError("attempt-1", "order-1", 2, "mysql", true, rawErr)

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 log entry, got %d", len(entries))
	}
	entry := entries[0]
	if entry.Level != zapcore.WarnLevel || entry.Message != "dml_execution_ambiguous" {
		t.Fatalf("unexpected entry header: level=%v msg=%q", entry.Level, entry.Message)
	}
	ctx := entry.ContextMap()
	if ctx["attempt_id"] != "attempt-1" || ctx["order_id"] != "order-1" ||
		ctx["statement_ordinal"] != int64(2) || ctx["engine"] != "mysql" ||
		ctx["rollback_enabled"] != true || ctx["error_class"] != "not_found" ||
		ctx["failure_name"] != "undefined_column" || ctx["engine_code"] != "1054" {
		t.Fatalf("unexpected log fields: %+v", ctx)
	}
	for k, v := range ctx {
		s := fmt.Sprint(v)
		if strings.Contains(s, "secret_col") || strings.Contains(s, "secret_tbl") {
			t.Fatalf("log field %q leaked raw driver text: %q", k, s)
		}
	}

	// Nil logger and nil receiver must be safe no-ops.
	(&Services{}).logDMLAmbiguousError("attempt-1", "order-1", 1, "mysql", false, rawErr)
	var nilSvc *Services
	nilSvc.logDMLAmbiguousError("attempt-1", "order-1", 1, "mysql", false, rawErr)
}
