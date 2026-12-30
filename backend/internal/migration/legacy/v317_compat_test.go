package legacy

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func newTestLegacyCtx(t *testing.T) *TransformContext {
	t.Helper()
	c, err := NewCrypter([]byte(strings.Repeat("k", 32)), "key-1", "deploy-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	tc := NewTransformContext(mustUUID("11111111-1111-1111-1111-111111111111"), c, mustLocation("Asia/Shanghai"))
	uid := mustUUID("22222222-2222-2222-2222-222222222222")
	tc.Users["alice"] = uid
	tc.Usernames[uid] = "alice"
	return tc
}

func v317TestEvidence() *StatusEvidence {
	return &StatusEvidence{
		SourceCommit: "v3.1.7",
		CoreSQLOrders: []StatusMapping{
			{LegacyValue: 0, LegacyLabel: "rejected", Activity: "terminal", TargetValue: "rejected", Confidence: "verified"},
			{LegacyValue: 1, LegacyLabel: "success", Activity: "terminal", TargetValue: "completed", Confidence: "ambiguous"},
			{LegacyValue: 4, LegacyLabel: "execution_error_or_terminated_delay", Activity: "terminal", TargetValue: "failed", Confidence: "ambiguous"},
			{LegacyValue: 6, LegacyLabel: "withdrawn", Activity: "terminal", TargetValue: "withdrawn", Confidence: "verified"},
			{LegacyValue: 7, LegacyLabel: "terminated", Activity: "terminal", TargetValue: "cancelled", Confidence: "ambiguous"},
		},
		CoreQueryOrders: []StatusMapping{
			{LegacyValue: 3, LegacyLabel: "query_access_closed", Activity: "terminal", TargetValue: "grant_active_then_relinquished_with_legacy_ambiguous_reason", Confidence: "verified"},
			{LegacyValue: 4, LegacyLabel: "access_rejected", Activity: "terminal", TargetValue: "access_rejected", Confidence: "verified"},
		},
	}
}

func TestV317ParseLegacyTimeMinutePrecision(t *testing.T) {
	tc := newTestLegacyCtx(t)
	cases := []struct {
		input string
		want  string
	}{
		{"2026-08-21 10:05", "2026-08-21T02:05:00Z"},
		{"2026-08-21T10:05", "2026-08-21T02:05:00Z"},
	}
	for _, c := range cases {
		got, err := tc.parseLegacyTime(c.input, "date")
		if err != nil {
			t.Fatalf("parseLegacyTime(%q) error: %v", c.input, err)
		}
		if got.Format(time.RFC3339) != c.want {
			t.Fatalf("parseLegacyTime(%q) = %s, want %s", c.input, got.Format(time.RFC3339), c.want)
		}
	}
	if _, err := tc.parseLegacyTime("0000-00-00 00:00", "date"); err == nil {
		t.Fatal("expected zero minute-precision date to be rejected")
	}
}

func TestV317TransformGlobalConfigSnakeCaseAndUnknownKeyOrder(t *testing.T) {
	tc := newTestLegacyCtx(t)
	ok, err := tc.TransformGlobalConfig(Row{
		"id":      int64(1),
		"ldap":    `{"url":"ldap://ldap.example.test:389","user":"cn=admin","password":"pw","type":"uid","sc":"dc=example","ldaps":false,"map":"","test_user":"","test_password":""}`,
		"message": `{"host":"smtp.example.test","port":25,"user":"mailer","to_user":"ops@example.test","password":"pw","web_hook":"https://hook.example.test","mail":true,"ding":true,"ssl":false,"push_type":false,"key":"","format":"text"}`,
		"other":   `{"idc":["Aliyun"],"limit":1000,"query":true,"domain":"https://y.example.test","export":true,"register":false,"ex_query_time":60}`,
		"ai":      `{"base_url":"https://ai.example.test/v1","api_key":"k","model":"m","max_tokens":128,"temperature":0.2,"top_p":0.9,"frequency_penalty":0,"presence_penalty":0,"proxy_url":""}`,
		"board":   "<b>notice</b>",
	})
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v quarantine=%+v", ok, err, tc.Quarantine)
	}
	if len(tc.Quarantine) != 0 {
		t.Fatalf("unexpected quarantines: %+v", tc.Quarantine)
	}
	counts := map[string]int{}
	var generalSettings map[string]any
	for _, w := range tc.writes {
		counts[w.Table]++
		switch m := w.Model.(type) {
		case SystemSettingModel:
			if err := json.Unmarshal([]byte(m.Settings), &generalSettings); err != nil {
				t.Fatal(err)
			}
		case IdentityProviderModel:
			if m.Enabled {
				t.Fatalf("migrated identity provider must default disabled: %+v", m)
			}
		case NotificationChannelModel:
			if m.Enabled {
				t.Fatalf("migrated notification channel must default disabled: %+v", m)
			}
		case AIProviderModel:
			if m.Enabled {
				t.Fatalf("migrated ai provider must default disabled: %+v", m)
			}
		}
	}
	if counts["identity_providers"] != 1 || counts["notification_channels"] != 2 || counts["system_settings"] != 1 || counts["ai_providers"] != 1 || counts["announcement_revisions"] != 1 {
		t.Fatalf("unexpected write counts: %+v", counts)
	}
	if generalSettings["domain"] != "https://y.example.test" || generalSettings["ex_query_time"] != float64(60) {
		t.Fatalf("unexpected settings: %+v", generalSettings)
	}

	tcBad := newTestLegacyCtx(t)
	ok, err = tcBad.TransformGlobalConfig(Row{
		"id":      int64(2),
		"ldap":    `{"url":"ldap://ldap.example.test:389","user":"cn=admin","password":"pw","type":"uid","sc":"dc=example"}`,
		"message": `{"host":"smtp.example.test","port":25,"user":"mailer","to_user":"ops@example.test","password":"pw","web_hook":"https://hook.example.test"}`,
		"other":   `{"z_extra":1,"a_extra":2,"limit":100}`,
	})
	if err != nil || ok {
		t.Fatalf("expected quarantine for unknown keys: ok=%v err=%v", ok, err)
	}
	if len(tcBad.Quarantine) != 1 || tcBad.Quarantine[0].Reason != "unknown json keys: a_extra,z_extra" {
		t.Fatalf("expected sorted unknown keys quarantine, got %+v", tcBad.Quarantine)
	}
	if len(tcBad.writes) != 0 {
		t.Fatalf("quarantined global config must not emit partial writes: %+v", tcBad.writes)
	}
}

func TestV317AllowlistNormalizeCanonicalPrecedence(t *testing.T) {
	canonical := map[string]string{
		"limit": "limit", "Limit": "limit",
		"ddl_source": "ddl_source", "DDLSource": "ddl_source",
	}
	for i := 0; i < 50; i++ {
		out, unknown := allowlistNormalize(map[string]any{
			"Limit":      int64(200),
			"limit":      int64(100),
			"DDLSource":  []string{"old"},
			"ddl_source": []string{"canonical"},
		}, canonical)
		if len(unknown) != 0 {
			t.Fatalf("unexpected unknown keys: %v", unknown)
		}
		if out["limit"] != int64(100) {
			t.Fatalf("iteration %d: canonical limit lost precedence: %v", i, out["limit"])
		}
		ddl, _ := out["ddl_source"].([]string)
		if len(ddl) != 1 || ddl[0] != "canonical" {
			t.Fatalf("iteration %d: canonical ddl_source lost precedence: %v", i, out["ddl_source"])
		}
	}
}

func TestV317IsLegacyDelaySetAndWhitespaceErrorEnvelope(t *testing.T) {
	for _, falsy := range []any{false, "false", "FALSE", "none", "null", "0", "", int64(0), "0000-00-00 00:00"} {
		if isLegacyDelaySet(falsy) {
			t.Fatalf("isLegacyDelaySet(%#v) = true, want false", falsy)
		}
	}
	for _, truthy := range []any{true, "2026-08-22 15:00", int64(3600)} {
		if !isLegacyDelaySet(truthy) {
			t.Fatalf("isLegacyDelaySet(%#v) = false, want true", truthy)
		}
	}

	tc := newTestLegacyCtx(t)
	tc.attemptOfOrder["W-WS"] = mustUUID("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa")
	now := time.Date(2026, 8, 21, 10, 0, 0, 0, time.UTC)
	tc.orderTerminalAt["W-WS"] = &now
	ok, err := tc.TransformSQLRecord(Row{
		"id": int64(99), "work_id": "W-WS", "state": "\u6267\u884c\u6210\u529f",
		"affectrow": int64(1), "time": "2.45538ms", "error": "   \t\n ",
	})
	if err != nil || !ok {
		t.Fatalf("ok=%v err=%v q=%+v", ok, err, tc.Quarantine)
	}
	if len(tc.writes) != 1 {
		t.Fatalf("expected 1 write, got %+v", tc.writes)
	}
	stmt := tc.writes[0].Model.(ExecutionStatementModel)
	if stmt.State != "succeeded" || stmt.BusinessErrCode != nil || stmt.FailureName != nil || len(stmt.ErrorDetailCiphertext) != 0 {
		t.Fatalf("whitespace-only error violated execution_failure_fields invariant: %+v", stmt)
	}
}

func TestV317TransformRoleGroupSnakeCaseAndNoPartialWrite(t *testing.T) {
	tc := newTestLegacyCtx(t)
	err := tc.TransformRoleGroup(Row{
		"id":          int64(1),
		"group_id":    "grp-1",
		"name":        "dev",
		"permissions": `{"ddl_source":["u1"],"dml_source":["u1"],"query_source":["u1"]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tc.Quarantine) != 0 {
		t.Fatalf("unexpected quarantines: %+v", tc.Quarantine)
	}
	if len(tc.writes) != 1 || tc.writes[0].Table != "permission_groups" {
		t.Fatalf("expected 1 permission_groups write, got %+v", tc.writes)
	}

	tcBad := newTestLegacyCtx(t)
	err = tcBad.TransformRoleGroup(Row{
		"id":          int64(2),
		"group_id":    "grp-2",
		"name":        "bad",
		"permissions": `{"ddl_source":["u1"],"extra_z":1,"extra_a":2}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(tcBad.Quarantine) != 1 || tcBad.Quarantine[0].Reason != "unknown json keys: extra_a,extra_z" {
		t.Fatalf("expected sorted unknown key quarantine, got %+v", tcBad.Quarantine)
	}
	if len(tcBad.writes) != 0 {
		t.Fatalf("quarantined role group must not emit partial writes: %+v", tcBad.writes)
	}
	if len(tcBad.groupIDs) != 0 {
		t.Fatalf("quarantined role group must not register groupIDs: %+v", tcBad.groupIDs)
	}
}

func TestV317TransformWorkflowTplArrayStepsAndFlowIDBinding(t *testing.T) {
	tc := newTestLegacyCtx(t)
	ev := v317TestEvidence()
	if err := tc.TransformDataSource(Row{
		"id": int64(10), "source_id": "uuid-ds-10", "source": "mysql-prod",
		"ip": "10.0.0.10", "port": int64(3306), "db_type": int64(0),
		"username": "rw", "password": "pw", "is_query": int64(0), "flow_id": "7",
	}, ev); err != nil {
		t.Fatal(err)
	}
	if err := tc.TransformWorkflowTpl(Row{
		"id":     int64(7),
		"source": "prod-default-flow",
		"steps":  `[{"desc":"step1","auditor":["alice"]},{"desc":"step2","auditor":["admin"]}]`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tc.TransformWorkflowTpl(Row{
		"id":     int64(8),
		"source": "unattached-flow",
		"steps":  `[{"desc":"step1","auditor":["alice"]}]`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := tc.TransformDataSource(Row{
		"id": int64(11), "source_id": "uuid-dup-1", "source": "dup-ds",
		"ip": "10.0.0.11", "port": int64(3306), "db_type": int64(0),
		"username": "rw", "password": "pw", "is_query": int64(0), "flow_id": "",
	}, ev); err != nil {
		t.Fatal(err)
	}
	if err := tc.TransformDataSource(Row{
		"id": int64(12), "source_id": "uuid-dup-2", "source": "dup-ds",
		"ip": "10.0.0.12", "port": int64(3306), "db_type": int64(0),
		"username": "rw", "password": "pw", "is_query": int64(0), "flow_id": "",
	}, ev); err != nil {
		t.Fatal(err)
	}
	if err := tc.TransformWorkflowTpl(Row{
		"id":     int64(10),
		"source": "dup-ds",
		"steps":  `[{"desc":"step1","auditor":["alice"]}]`,
	}); err != nil {
		t.Fatal(err)
	}
	if len(tc.Quarantine) != 0 {
		t.Fatalf("unexpected quarantines: %+v", tc.Quarantine)
	}
	byRef := map[string]ManifestCandidate{}
	for _, c := range tc.Candidates {
		if len(c.SourceRefs) > 0 {
			byRef[c.SourceRefs[0]] = c
		}
	}
	bound, ok := byRef["core_workflow_tpls:7"]
	if !ok || bound.Kind != "multi_stage_flow" || bound.Risk != "possible_expansion" {
		t.Fatalf("expected bound multi_stage_flow candidate, got %+v (ok=%v)", bound, ok)
	}
	if len(tc.flowTemplates) != 1 || tc.flowTemplates[0].Datasource != tc.Datasources["uuid-ds-10"] {
		t.Fatalf("expected flow template bound via flow_id, got %+v", tc.flowTemplates)
	}
	unattached, ok := byRef["core_workflow_tpls:8"]
	if !ok || unattached.Risk != "unmapped" {
		t.Fatalf("expected unattached flow candidate risk=unmapped, got %+v (ok=%v)", unattached, ok)
	}
	dupTpl, ok := byRef["core_workflow_tpls:10"]
	if !ok || dupTpl.Risk != "unmapped" {
		t.Fatalf("expected duplicate-name flow candidate risk=unmapped, got %+v (ok=%v)", dupTpl, ok)
	}

	if err := tc.TransformWorkflowTpl(Row{
		"id":     int64(9),
		"source": "broken-flow",
		"steps":  `[not-json`,
	}); err != nil {
		t.Fatal(err)
	}
	if len(tc.Quarantine) != 1 || tc.Quarantine[0].Reason != "steps json parse failed" {
		t.Fatalf("expected steps json parse quarantine, got %+v", tc.Quarantine)
	}
}

func TestV317SQLOrderAndSQLRecordExecutionShapes(t *testing.T) {
	tc := newTestLegacyCtx(t)
	ev := v317TestEvidence()
	if err := tc.TransformDataSource(Row{
		"id": int64(1), "source_id": "uuid-sql-1", "source": "mysql-prod",
		"ip": "10.0.0.11", "port": int64(3306), "db_type": int64(0),
		"username": "rw", "password": "pw", "is_query": int64(0), "flow_id": "",
	}, ev); err != nil {
		t.Fatal(err)
	}
	wantDS := tc.Datasources["uuid-sql-1"]

	// Preload status evidence mirroring runner.preloadEvidence with real v3.1.7 Chinese states.
	sOK1, fOK1 := classifyLegacySQLRecordState("\u6267\u884c&\u5907\u4efd \u6210\u529f", "")
	sOK2, fOK2 := classifyLegacySQLRecordState("\u6267\u884c\u6210\u529f", "")
	sFail, fFail := classifyLegacySQLRecordState("\u6267\u884c\u5931\u8d25", "")
	tc.Records["W-OK"] = []recordMeta{{Success: sOK1, HasError: fOK1}, {Success: sOK2, HasError: fOK2}}
	tc.Records["W-FAIL"] = []recordMeta{{Success: sFail, HasError: fFail}}
	tc.Records["W-DELAY-FAIL"] = []recordMeta{{Success: sFail, HasError: fFail}}

	ok, blocking, err := tc.TransformSQLOrder(Row{
		"id": int64(1), "work_id": "W-OK", "username": "alice", "real_name": "Alice",
		"status": int64(1), "type": int64(1), "sql": "update t set a=1;",
		"source_id": "uuid-sql-1", "source": "mysql-prod",
		"date": "2026-08-21 10:00", "execute_time": "2026-08-21 10:05", "delay": "none",
	}, ev)
	if err != nil || !ok || blocking {
		t.Fatalf("W-OK ok=%v blocking=%v err=%v q=%+v", ok, blocking, err, tc.Quarantine)
	}

	ok, blocking, err = tc.TransformSQLOrder(Row{
		"id": int64(2), "work_id": "W-FAIL", "username": "alice", "real_name": "Alice",
		"status": int64(4), "type": int64(1), "sql": "update t set a=2;",
		"source_id": "uuid-sql-1", "source": "mysql-prod",
		"date": "2026-08-21 11:00", "execute_time": "2026-08-21 11:02", "delay": "none",
	}, ev)
	if err != nil || !ok || blocking {
		t.Fatalf("W-FAIL ok=%v blocking=%v err=%v q=%+v", ok, blocking, err, tc.Quarantine)
	}

	ok, blocking, err = tc.TransformSQLOrder(Row{
		"id": int64(3), "work_id": "W-DELAY-CANCEL", "username": "alice", "real_name": "Alice",
		"status": int64(4), "type": int64(1), "sql": "update t set a=3;",
		"source_id": "uuid-sql-1", "source": "mysql-prod",
		"date": "2026-08-22 10:00", "execute_time": "2026-08-22 14:00", "delay": "2026-08-22 15:00",
	}, ev)
	if err != nil || !ok || blocking {
		t.Fatalf("W-DELAY-CANCEL ok=%v blocking=%v err=%v q=%+v", ok, blocking, err, tc.Quarantine)
	}

	ok, blocking, err = tc.TransformSQLOrder(Row{
		"id": int64(4), "work_id": "W-DELAY-FAIL", "username": "alice", "real_name": "Alice",
		"status": int64(4), "type": int64(1), "sql": "update t set a=4;",
		"source_id": "uuid-sql-1", "source": "mysql-prod",
		"date": "2026-08-22 10:00", "execute_time": "2026-08-22 14:00", "delay": "2026-08-22 15:00",
	}, ev)
	if err != nil || !ok || blocking {
		t.Fatalf("W-DELAY-FAIL ok=%v blocking=%v err=%v q=%+v", ok, blocking, err, tc.Quarantine)
	}

	// Transform SQL records with Go duration strings and empty failed time.
	for _, rec := range []Row{
		{"id": int64(10), "work_id": "W-OK", "state": "\u6267\u884c&\u5907\u4efd \u6210\u529f", "affectrow": int64(1), "time": "15.242369ms", "error": ""},
		{"id": int64(11), "work_id": "W-OK", "state": "\u6267\u884c\u6210\u529f", "affectrow": int64(2), "time": "774.842\u00b5s", "error": ""},
		{"id": int64(12), "work_id": "W-FAIL", "state": "\u6267\u884c\u5931\u8d25", "affectrow": int64(0), "time": "", "error": ""},
	} {
		ok, err := tc.TransformSQLRecord(rec)
		if err != nil || !ok {
			t.Fatalf("sql record %v ok=%v err=%v q=%+v", rec["id"], ok, err, tc.Quarantine)
		}
	}
	if len(tc.Quarantine) != 0 {
		t.Fatalf("unexpected quarantines: %+v", tc.Quarantine)
	}

	// Unrecognized non-empty state must quarantine without echoing the raw value.
	if ok, err := tc.TransformSQLRecord(Row{
		"id": int64(13), "work_id": "W-OK", "state": "skipped", "affectrow": int64(0), "time": "1ms", "error": "",
	}); err != nil || ok {
		t.Fatalf("expected unrecognized sql record state quarantine: ok=%v err=%v", ok, err)
	}
	if len(tc.Quarantine) != 1 || tc.Quarantine[0].Reason != "unrecognized sql record state" {
		t.Fatalf("unexpected quarantine for unrecognized state: %+v", tc.Quarantine)
	}

	states := map[string]string{}
	var gotStage OrderStageModel
	var gotReview StageReviewSnapshotModel
	stmts := map[string]ExecutionStatementModel{}
	for _, w := range tc.writes {
		switch m := w.Model.(type) {
		case ChangeOrderModel:
			states[m.Title] = m.State
		case OrderStageModel:
			if m.OrderID == tc.Orders["W-OK"].String() {
				gotStage = m
			}
		case StageReviewSnapshotModel:
			if m.ReviewRunID == tc.detID("review_runs", "W-OK").String() {
				gotReview = m
			}
		case ExecutionStatementModel:
			stmts[m.ID] = m
		}
	}
	if states["Legacy order W-OK"] != "completed" || states["Legacy order W-FAIL"] != "failed" || states["Legacy order W-DELAY-CANCEL"] != "withdrawn" || states["Legacy order W-DELAY-FAIL"] != "failed" {
		t.Fatalf("unexpected order states: %+v", states)
	}
	wantFP := tc.DSFingerprint[wantDS]
	if gotStage.DatasourceID != wantDS.String() || gotStage.DatasourceNameSnapshot != "mysql-prod" || gotStage.DatasourceEngineSnapshot != "mysql" || gotStage.DatasourceIdentityFingerprint != wantFP {
		t.Fatalf("unexpected order_stages snapshot: %+v (want ds=%s fp=%s)", gotStage, wantDS, wantFP)
	}
	if gotReview.DatasourceID != wantDS.String() || gotReview.DatasourceIdentityFingerprint != wantFP {
		t.Fatalf("unexpected stage_review_snapshots ds/fp: %+v (want ds=%s fp=%s)", gotReview, wantDS, wantFP)
	}
	shanghai := mustLocation("Asia/Shanghai")
	wantOKTime := time.Date(2026, 8, 21, 10, 5, 0, 0, shanghai).UTC()
	wantFailTime := time.Date(2026, 8, 21, 11, 2, 0, 0, shanghai).UTC()
	okStmt := stmts[tc.detID("execution_statements", "10").String()]
	if okStmt.State != "succeeded" || okStmt.FinishedAt == nil || !okStmt.FinishedAt.Equal(wantOKTime) {
		t.Fatalf("unexpected ok stmt: %+v", okStmt)
	}
	microStmt := stmts[tc.detID("execution_statements", "11").String()]
	if microStmt.State != "succeeded" || microStmt.FinishedAt == nil || !microStmt.FinishedAt.Equal(wantOKTime) {
		t.Fatalf("unexpected microsecond ok stmt: %+v", microStmt)
	}
	failStmt := stmts[tc.detID("execution_statements", "12").String()]
	if failStmt.State != "failed" || failStmt.BusinessErrCode == nil || failStmt.FailureName == nil || failStmt.FinishedAt == nil || !failStmt.FinishedAt.Equal(wantFailTime) {
		t.Fatalf("unexpected fail stmt: %+v (want finished_at=%s)", failStmt, wantFailTime)
	}
}

func TestV317QueryOrderAndQueryRecordWithoutSourceIDOrUsername(t *testing.T) {
	tc := newTestLegacyCtx(t)
	ev := v317TestEvidence()
	if err := tc.TransformDataSource(Row{
		"id": int64(2), "source_id": "uuid-q-2", "source": "mysql-prod",
		"ip": "10.0.0.12", "port": int64(3306), "db_type": int64(0),
		"username": "ro", "password": "pw", "is_query": int64(1), "flow_id": "",
	}, ev); err != nil {
		t.Fatal(err)
	}
	wantDS := tc.Datasources["uuid-q-2"]
	wantUID := tc.Users["alice"]

	ok, blocking, err := tc.TransformQueryOrder(Row{
		"id": int64(1), "work_id": "Q-1", "username": "alice", "real_name": "Alice",
		"status": int64(3), "source_id": "", "export": int64(0),
		"text": "report", "assigned": "admin", "date": "2026-08-21 09:00", "approval_time": "2026-08-21 09:10",
	}, ev)
	if err != nil || !ok || blocking {
		t.Fatalf("Q-1 ok=%v blocking=%v err=%v q=%+v", ok, blocking, err, tc.Quarantine)
	}

	ok, err = tc.TransformQueryRecord(Row{
		"id": int64(1), "work_id": "Q-1", "sql": "select 1;",
		"ex_time": int64(15), "time": "2026-08-21 09:40", "source": "mysql-prod", "schema": "app_db",
	})
	if err != nil || !ok {
		t.Fatalf("query record ok=%v err=%v q=%+v", ok, err, tc.Quarantine)
	}
	var gotExec QueryExecutionModel
	foundExec := false
	for _, w := range tc.writes {
		if m, ok := w.Model.(QueryExecutionModel); ok {
			gotExec = m
			foundExec = true
		}
	}
	if !foundExec {
		t.Fatal("missing query_executions write")
	}
	if gotExec.DatasourceID != wantDS.String() || gotExec.UserIDSnapshot != wantUID.String() {
		t.Fatalf("query exec ds=%s user=%s, want ds=%s user=%s", gotExec.DatasourceID, gotExec.UserIDSnapshot, wantDS, wantUID)
	}
	if gotExec.ElapsedMs == nil || *gotExec.ElapsedMs != 15 {
		t.Fatalf("elapsed_ms = %v, want 15", gotExec.ElapsedMs)
	}

	// Quarantined query records must not leave orphan query_grants or query_sessions writes.
	ok, blocking, err = tc.TransformQueryOrder(Row{
		"id": int64(2), "work_id": "Q-BAD", "username": "alice", "real_name": "Alice",
		"status": int64(3), "source_id": "", "export": int64(0),
		"text": "report", "assigned": "admin", "date": "2026-08-21 09:00", "approval_time": "2026-08-21 09:10",
	}, ev)
	if err != nil || !ok || blocking {
		t.Fatalf("Q-BAD ok=%v blocking=%v err=%v", ok, blocking, err)
	}
	writesBefore := len(tc.writes)
	if ok, err := tc.TransformQueryRecord(Row{
		"id": int64(2), "work_id": "Q-BAD", "sql": "select 2;",
		"ex_time": int64(10), "time": "2026-08-21 09:41", "source": "missing-ds", "schema": "app_db",
	}); err != nil || ok {
		t.Fatalf("expected unresolved datasource quarantine: ok=%v err=%v", ok, err)
	}
	if ok, err := tc.TransformQueryRecord(Row{
		"id": int64(3), "work_id": "Q-BAD", "sql": "select 3;",
		"time": "2026-08-21 09:42", "source": "mysql-prod", "schema": "app_db",
	}); err != nil || ok {
		t.Fatalf("expected missing ex_time quarantine: ok=%v err=%v", ok, err)
	}
	if len(tc.writes) != writesBefore {
		t.Fatalf("quarantined query records emitted orphan writes: %+v", tc.writes[writesBefore:])
	}
}

func TestV317RunnerCountsDomainTableQuarantines(t *testing.T) {
	dir := t.TempDir()
	schemas := map[string][]ColumnSpec{}
	for _, table := range SourceTables {
		schemas[table] = []ColumnSpec{{Name: "id", DataType: "bigint"}}
	}
	rawSchema, err := json.Marshal(schemas)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "_schema.json"), rawSchema, 0o600); err != nil {
		t.Fatal(err)
	}
	roleRow := `{"id":1,"group_id":"g1","name":"bad","permissions":"{\"unexpected_key\":[]}"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "core_role_groups.jsonl"), []byte(roleRow), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := OpenSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	crypter, err := NewCrypter([]byte(strings.Repeat("k", 32)), "key-1", "deploy-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{
		Src:      src,
		Cfg:      &Config{SourceTimezone: "Asia/Shanghai", BatchRows: 100},
		Crypter:  crypter,
		Evidence: v317TestEvidence(),
	}
	pass, err := r.runPass(context.Background(), uuid.MustParse("33333333-3333-3333-3333-333333333333"))
	if err != nil {
		t.Fatal(err)
	}
	res := pass.TableCounts["core_role_groups"]
	if res == nil || res.Read != 1 || res.Quarantined != 1 {
		t.Fatalf("core_role_groups counts = %+v, want read=1 quarantined=1", res)
	}
	if !pass.Blocking {
		t.Fatal("unknown json keys in core_role_groups must set pass.Blocking = true")
	}

	// Verify core_global_configurations unknown json keys also set pass.Blocking and increment Quarantined.
	cfgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cfgDir, "_schema.json"), rawSchema, 0o600); err != nil {
		t.Fatal(err)
	}
	cfgRow := `{"id":1,"other":"{\"unknown_flag\":true}"}` + "\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "core_global_configurations.jsonl"), []byte(cfgRow), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgSrc, err := OpenSnapshot(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	cfgRunner := &Runner{
		Src:      cfgSrc,
		Cfg:      &Config{SourceTimezone: "Asia/Shanghai", BatchRows: 100},
		Crypter:  crypter,
		Evidence: v317TestEvidence(),
	}
	cfgPass, err := cfgRunner.runPass(context.Background(), uuid.MustParse("44444444-4444-4444-4444-444444444444"))
	if err != nil {
		t.Fatal(err)
	}
	cfgRes := cfgPass.TableCounts["core_global_configurations"]
	if cfgRes == nil || cfgRes.Read != 1 || cfgRes.Quarantined != 1 {
		t.Fatalf("core_global_configurations counts = %+v, want read=1 quarantined=1", cfgRes)
	}
	if !cfgPass.Blocking {
		t.Fatal("unknown json keys in core_global_configurations must set pass.Blocking = true")
	}
}

func TestV317QueryRecordUnresolvedUserAndExTimeRange(t *testing.T) {
	tc := newTestLegacyCtx(t)
	ev := v317TestEvidence()
	if err := tc.TransformDataSource(Row{
		"id": int64(2), "source_id": "uuid-q-2", "source": "mysql-prod",
		"ip": "10.0.0.12", "port": int64(3306), "db_type": int64(0),
		"username": "ro", "password": "pw", "is_query": int64(1), "flow_id": "",
	}, ev); err != nil {
		t.Fatal(err)
	}
	if err := tc.TransformDataSource(Row{
		"id": int64(3), "source_id": "uuid-q-dup-1", "source": "dup-query",
		"ip": "10.0.0.13", "port": int64(3306), "db_type": int64(0),
		"username": "ro", "password": "pw", "is_query": int64(1), "flow_id": "",
	}, ev); err != nil {
		t.Fatal(err)
	}
	if err := tc.TransformDataSource(Row{
		"id": int64(4), "source_id": "uuid-q-dup-2", "source": "dup-query",
		"ip": "10.0.0.14", "port": int64(3306), "db_type": int64(0),
		"username": "ro", "password": "pw", "is_query": int64(1), "flow_id": "",
	}, ev); err != nil {
		t.Fatal(err)
	}
	if ok, blocking, err := tc.TransformQueryOrder(Row{
		"id": int64(1), "work_id": "Q-EDGE", "username": "alice", "real_name": "Alice",
		"status": int64(3), "source_id": "uuid-q-2", "export": int64(0),
		"text": "report", "assigned": "admin", "date": "2026-08-21 09:00", "approval_time": "2026-08-21 09:10",
	}, ev); err != nil || !ok || blocking {
		t.Fatalf("Q-EDGE ok=%v blocking=%v err=%v", ok, blocking, err)
	}

	writesBefore := len(tc.writes)
	// Non-empty unknown username must quarantine instead of falling back to parent requester.
	if ok, err := tc.TransformQueryRecord(Row{
		"id": int64(1), "work_id": "Q-EDGE", "username": "ghost",
		"sql": "select 1;", "ex_time": int64(5), "time": "2026-08-21 09:40", "source": "mysql-prod",
	}); err != nil || ok {
		t.Fatalf("expected unresolved requester quarantine: ok=%v err=%v", ok, err)
	}
	// Out-of-range ex_time (negative and > math.MaxInt32) must emit a range-specific quarantine reason.
	if ok, err := tc.TransformQueryRecord(Row{
		"id": int64(2), "work_id": "Q-EDGE",
		"sql": "select 1;", "ex_time": int64(-1), "time": "2026-08-21 09:40", "source": "mysql-prod",
	}); err != nil || ok {
		t.Fatalf("expected ex_time out of range quarantine (negative): ok=%v err=%v", ok, err)
	}
	if ok, err := tc.TransformQueryRecord(Row{
		"id": int64(3), "work_id": "Q-EDGE",
		"sql": "select 1;", "ex_time": int64(math.MaxInt32) + 1, "time": "2026-08-21 09:40", "source": "mysql-prod",
	}); err != nil || ok {
		t.Fatalf("expected ex_time out of range quarantine (overflow): ok=%v err=%v", ok, err)
	}
	// Ambiguous duplicate datasource name must quarantine with zero orphan writes.
	if ok, err := tc.TransformQueryRecord(Row{
		"id": int64(4), "work_id": "Q-EDGE",
		"sql": "select 1;", "ex_time": int64(5), "time": "2026-08-21 09:40", "source": "dup-query",
	}); err != nil || ok {
		t.Fatalf("expected ambiguous datasource quarantine: ok=%v err=%v", ok, err)
	}
	if len(tc.writes) != writesBefore {
		t.Fatalf("quarantined query records emitted orphan writes: %+v", tc.writes[writesBefore:])
	}
	if len(tc.Quarantine) != 4 ||
		tc.Quarantine[0].Reason != "requester unresolved" ||
		tc.Quarantine[1].Reason != "ex_time out of range" ||
		tc.Quarantine[2].Reason != "ex_time out of range" ||
		tc.Quarantine[3].Reason != "datasource name ambiguous" {
		t.Fatalf("unexpected quarantines: %+v", tc.Quarantine)
	}
	// Omitting both source_id and source falls back to queryOrderDatasource[workID].
	if ok, err := tc.TransformQueryRecord(Row{
		"id": int64(5), "work_id": "Q-EDGE",
		"sql": "select 1;", "ex_time": int64(0), "time": "2026-08-21 09:40",
	}); err != nil || !ok {
		t.Fatalf("expected parent datasource fallback to succeed: ok=%v err=%v q=%+v", ok, err, tc.Quarantine)
	}
}

func TestV317SQLOrderStatus7DelayKillAdjudication(t *testing.T) {
	tc := newTestLegacyCtx(t)
	ev := v317TestEvidence()

	// Positive: status=7 + delay=kill with no execution records and no workflow events -> withdrawn.
	ok, blocking, err := tc.TransformSQLOrder(Row{
		"id": int64(1), "work_id": "W-KILL-OK", "username": "alice", "real_name": "Alice",
		"status": int64(7), "type": int64(1), "sql": "update t set a=1;",
		"source_id": "uuid-sql-1", "source": "mysql-prod",
		"date": "2026-06-17 18:26", "execute_time": "", "delay": "kill",
	}, ev)
	if err != nil || !ok || blocking {
		t.Fatalf("W-KILL-OK ok=%v blocking=%v err=%v q=%+v", ok, blocking, err, tc.Quarantine)
	}
	if len(tc.Quarantine) != 0 {
		t.Fatalf("unexpected quarantines: %+v", tc.Quarantine)
	}
	var gotState string
	for _, w := range tc.writes {
		if m, ok := w.Model.(ChangeOrderModel); ok && m.Title == "Legacy order W-KILL-OK" {
			gotState = m.State
		}
	}
	if gotState != "withdrawn" {
		t.Fatalf("W-KILL-OK state = %q, want withdrawn", gotState)
	}

	// Negative (fail-closed): status=7 + delay=kill with execution success record and no terminate event -> blocking quarantine.
	tc.Records["W-KILL-CONFLICT"] = []recordMeta{{Success: true}}
	ok, blocking, err = tc.TransformSQLOrder(Row{
		"id": int64(2), "work_id": "W-KILL-CONFLICT", "username": "alice", "real_name": "Alice",
		"status": int64(7), "type": int64(1), "sql": "update t set a=2;",
		"source_id": "uuid-sql-1", "source": "mysql-prod",
		"date": "2026-06-17 18:26", "execute_time": "2026-06-17 18:30", "delay": "kill",
	}, ev)
	if err != nil || ok || !blocking {
		t.Fatalf("W-KILL-CONFLICT ok=%v blocking=%v err=%v, want quarantine blocking", ok, blocking, err)
	}
	if len(tc.Quarantine) != 1 || !strings.Contains(tc.Quarantine[0].Reason, "row evidence inconclusive") {
		t.Fatalf("unexpected quarantine for W-KILL-CONFLICT: %+v", tc.Quarantine)
	}
}
