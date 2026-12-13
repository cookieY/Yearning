//go:build integration

package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/cookieY/YearningX/backend/internal/review/changeset"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/fingerprint"
	"github.com/cookieY/YearningX/backend/internal/review/privacy"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func TestDraft_And_Ephemeral_Lifecycle_CoverageBoost(t *testing.T) {
	b := newB7Fixture(t)
	ctx := context.Background()

	// ParseRequestedSchedule
	now := time.Now().UTC()
	futureStr := now.Add(2 * time.Hour).Format(time.RFC3339)
	sched, err := ParseRequestedSchedule(futureStr, now)
	if err != nil || sched == nil {
		t.Fatalf("ParseRequestedSchedule valid future failed: %v", err)
	}
	if _, err := ParseRequestedSchedule(now.Add(-time.Hour).Format(time.RFC3339), now); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for past schedule, got %v", err)
	}
	if _, err := ParseRequestedSchedule("not-a-time", now); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for malformed schedule, got %v", err)
	}

	// CreateDraft with schedule and rollbackEnabled=false
	rbFalse := false
	d1, err := b.svc.CreateDraft(ctx, b.owner, CreateDraftInput{
		FlowID:                b.flowID,
		Title:                 "draft-1",
		Description:           "desc-1",
		RequestedScheduledFor: sched,
		RollbackEnabled:       &rbFalse,
	})
	if err != nil || d1.RollbackEnabled || d1.RequestedScheduledFor == nil {
		t.Fatalf("CreateDraft failed: %+v, err=%v", d1, err)
	}
	d2 := b.createDraftWithSQL(t, "SELECT 1;")

	// ListDrafts pagination
	list1, cursor, err := b.svc.ListDrafts(ctx, b.owner, 1, "", "")
	if err != nil || len(list1) != 1 || cursor == nil {
		t.Fatalf("ListDrafts page 1 failed: len=%d cursor=%v err=%v", len(list1), cursor, err)
	}
	parts := strings.Split(*cursor, "|")
	list2, _, err := b.svc.ListDrafts(ctx, b.owner, 10, parts[1], parts[0])
	if err != nil || len(list2) == 0 {
		t.Fatalf("ListDrafts page 2 failed: len=%d err=%v", len(list2), err)
	}

	// UpdateDraft: update title, description, clear RequestedScheduledFor, toggle RollbackEnabled, reconfirm flow
	newTitle := "updated-title"
	newDesc := "updated-desc"
	var nilTime *time.Time
	rbTrue := true
	// Bump flow version first to test flowReconfirmed branch
	if err := b.db.Exec(`update flows set version = version + 1 where id = ?`, b.flowID).Error; err != nil {
		t.Fatal(err)
	}
	flowIDCopy := b.flowID
	updated, err := b.svc.UpdateDraft(ctx, b.owner, d1.ID, UpdateDraftInput{
		Title:                 &newTitle,
		Description:           &newDesc,
		FlowID:                &flowIDCopy,
		RequestedScheduledFor: &nilTime,
		RollbackEnabled:       &rbTrue,
		ExpectVersion:         d1.Version,
	})
	if err != nil || updated.RequestedScheduledFor != nil || !updated.RollbackEnabled {
		t.Fatalf("UpdateDraft failed: %+v, err=%v", updated, err)
	}
	reloadedDraft, err := b.svc.GetDraft(ctx, b.owner, d1.ID)
	if err != nil || reloadedDraft.Title != newTitle || reloadedDraft.Description != newDesc {
		t.Fatalf("GetDraft after UpdateDraft failed: %+v, err=%v", reloadedDraft, err)
	}

	// RevealDraftSQL
	revealed, err := b.svc.RevealDraftSQL(ctx, b.owner, RequestMeta{
		RequestID: uuid.NewString(), SourceIP: "127.0.0.1", UserAgent: "test",
	}, d2.ID, "review_check")
	if err != nil || revealed.SQL != "SELECT 1;" || revealed.Watermark == "" {
		t.Fatalf("RevealDraftSQL failed: %+v, err=%v", revealed, err)
	}
	// Non-owner RevealDraftSQL
	if _, err := b.svc.RevealDraftSQL(ctx, Actor{UserID: uuid.NewString()}, RequestMeta{}, d2.ID, "inspect"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-owner RevealDraftSQL, got %v", err)
	}

	// EphemeralStore & Ephemeral read surface tests
	erSeeded, err := b.svc.SeedEphemeralRunForTest(uuid.NewString(), b.owner.UserID, b.flowID, domain.RunStateReady, []byte("SELECT 1;"))
	if err != nil {
		t.Fatalf("SeedEphemeralRunForTest failed: %v", err)
	}
	if erSeeded.IDForTest() == "" || !erSeeded.TerminalForTest() || erSeeded.StatementCount() != 1 {
		t.Fatalf("unexpected seeded ephemeral run state")
	}
	if b.svc.LookupEphemeralRun(erSeeded.ID, b.owner.UserID) == nil {
		t.Fatalf("expected LookupEphemeralRun to find seeded run")
	}
	if b.svc.EphemeralTTL() <= 0 {
		t.Fatalf("expected positive EphemeralTTL, got %v", b.svc.EphemeralTTL())
	}
	taken := b.svc.EphemeralTake(erSeeded.ID, b.owner.UserID)
	if taken == nil {
		t.Fatalf("expected EphemeralTake to return run")
	}
	b.svc.EphemeralPutBack(taken)
	b.svc.EphemeralPutBack(nil)

	// Run a real ephemeral precheck with findings & evidence and exercise ephemeral read methods BEFORE materializing!
	deps := b.fakeDial(func(req provider.Request) ([]byte, int, error) {
		withTool := len(req.NormalizedEvidence) == 0
		return b.validProviderBody(req.AnonymizedStatementGroups[0].GroupID, withTool)(req)
	})
	erLive, liveRunID := b.startEphemeralTerminal(t, b.owner, deps, EphemeralStartInput{
		FlowID: b.flowID, DraftID: d1.ID, SQL: []byte("UPDATE orders SET amount = amount + 1 WHERE id = 1;"),
		IdempotencyKey: "ephem-read-1",
	})
	ephemView, err := b.svc.GetEphemeralRunOwned(ctx, b.owner, liveRunID, RequestMeta{RequestID: uuid.NewString()})
	if err != nil || ephemView.ID != liveRunID {
		t.Fatalf("GetEphemeralRunOwned failed: %+v, err=%v", ephemView, err)
	}
	ephemFindings, ephemNext, err := b.svc.ListEphemeralRunFindings(ctx, b.owner, liveRunID, 1, "")
	if err != nil || len(ephemFindings) != 1 {
		t.Fatalf("ListEphemeralRunFindings failed: len=%d err=%v", len(ephemFindings), err)
	}
	if ephemNext != nil {
		_, _, _ = b.svc.ListEphemeralRunFindings(ctx, b.owner, liveRunID, 10, *ephemNext)
	}
	if len(erLive.Facts) > 0 {
		// Attach fact ID to finding in memory so ListEphemeralFindingEvidence & RevealRawEvidence cover the ephemeral branch
		factID := erLive.Facts[0].ID
		erLive.Findings[0].Evidence = []string{factID}
		findingID := erLive.Findings[0].ID
		if _, f := b.svc.EphemeralFindFinding(findingID, b.owner.UserID); f == nil {
			t.Fatalf("expected EphemeralFindFinding to find %s", findingID)
		}
		if _, f := b.svc.EphemeralFindFact(factID, b.owner.UserID); f == nil {
			t.Fatalf("expected EphemeralFindFact to find %s", factID)
		}
		evList, err := b.svc.ListEphemeralFindingEvidence(ctx, b.owner, findingID)
		if err != nil || len(evList) != 1 {
			t.Fatalf("ListEphemeralFindingEvidence failed: len=%d err=%v", len(evList), err)
		}
		rawRes, err := b.svc.RevealRawEvidence(ctx, b.owner, RequestMeta{RequestID: uuid.NewString()}, factID, "ephem_inspect")
		if err != nil || len(rawRes.RawPayload) == 0 {
			t.Fatalf("RevealRawEvidence (ephemeral branch) failed: %v", err)
		}
		if err := b.svc.RecordEvidenceCopy(ctx, b.owner, RequestMeta{RequestID: uuid.NewString()}, factID, rawRes.RevealID); err != nil {
			t.Fatalf("RecordEvidenceCopy (ephemeral branch) failed: %v", err)
		}
	}

	// PersistDraftSQLPayloadTx
	err = b.db.Transaction(func(tx *gorm.DB) error {
		mac, perr := b.svc.PersistDraftSQLPayloadTx(ctx, tx, d1.ID, []byte("SELECT 1;"), 1)
		if perr != nil || mac == "" {
			return fmt.Errorf("PersistDraftSQLPayloadTx: %w", perr)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Test sweepNow on EphemeralStore
	erSeeded.mu.Lock()
	erSeeded.expiresAt = time.Now().Add(-time.Minute)
	erSeeded.mu.Unlock()
	b.svc.Ephemeral.sweepNow(time.Now().Add(20 * time.Minute))
}

func TestDraft_Delete_And_FlowChange_CoverageBoost(t *testing.T) {
	b := newB7Fixture(t)
	ctx := context.Background()

	// Seed a second granted flow so we can test flowChanged on UpdateDraft
	var dsID, rsID, pgID string
	_ = b.db.Raw(`select datasource_id::text from flow_stages where flow_id = ? limit 1`, b.flowID).Scan(&dsID).Error
	_ = b.db.Raw(`select rule_set_id::text from flows where id = ?`, b.flowID).Scan(&rsID).Error
	_ = b.db.Raw(`select permission_group_id::text from permission_group_flow_grants where flow_id = ? limit 1`, b.flowID).Scan(&pgID).Error
	flow2ID := uuid.NewString()
	if err := b.db.Exec(`
		insert into flows (id, name, flow_type, status, rule_set_id, version, created_by_user_id, created_at, updated_at)
		values (?, ?, 'change_review', 'enabled', ?, 1, ?, now(), now())`,
		flow2ID, "flow2-"+flow2ID[:8], rsID, b.userID).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.db.Exec(`
		insert into flow_stages (id, flow_id, position, datasource_id,
			schema_mapping_ciphertext, schema_mapping_nonce, schema_mapping_key_id, schema_mapping_algorithm)
		values (?, ?, 1, ?, ?, ?, 'k1', 'aes-256-gcm')`, uuid.NewString(), flow2ID, dsID, []byte{1}, []byte{2}).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.db.Exec(`insert into permission_group_flow_grants (permission_group_id, flow_id) values (?, ?)`, pgID, flow2ID).Error; err != nil {
		t.Fatal(err)
	}

	draft := b.createDraftWithSQL(t, "SELECT 1;")
	schedFuture := time.Now().UTC().Add(3 * time.Hour)
	schedPtr := &schedFuture
	updatedFlow, err := b.svc.UpdateDraft(ctx, b.owner, draft.ID, UpdateDraftInput{
		FlowID:                &flow2ID,
		RequestedScheduledFor: &schedPtr,
		ExpectVersion:         draft.Version,
	})
	if err != nil || updatedFlow.FlowID != flow2ID {
		t.Fatalf("UpdateDraft flowChanged failed: %+v, err=%v", updatedFlow, err)
	}
	replacedSQLDraft, err := b.svc.ReplaceSQL(ctx, b.owner, draft.ID, []byte("SELECT 2;"), updatedFlow.Version)
	if err != nil {
		t.Fatalf("ReplaceSQL failed: %v", err)
	}

	// Test DeleteDraft error branches and success
	if err := b.svc.DeleteDraft(ctx, Actor{UserID: uuid.NewString()}, draft.ID, replacedSQLDraft.Version); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-owner DeleteDraft, got %v", err)
	}
	if err := b.svc.DeleteDraft(ctx, b.owner, draft.ID, replacedSQLDraft.Version+99); !errors.Is(err, ErrConcurrent) {
		t.Fatalf("expected ErrConcurrent for stale version DeleteDraft, got %v", err)
	}
	if err := b.svc.DeleteDraft(ctx, b.owner, draft.ID, replacedSQLDraft.Version); err != nil {
		t.Fatalf("DeleteDraft failed: %v", err)
	}
}

func TestAgentRunnerSchemaRetryThen502Fails_Integration(t *testing.T) {
	b := newB7Fixture(t)

	// AgentRunner with provider.ErrSchemaInvalid retry followed by 502 error -> failed run
	callSeq := 0
	depsSchemaRetry := b.fakeDial(func(req provider.Request) ([]byte, int, error) {
		callSeq++
		if callSeq == 1 {
			// Return malformed schema response so OpenAICompatibleAdapter returns ErrSchemaInvalid
			return []byte(`{"schema_version": 999}`), 200, nil
		}
		return []byte(`{"error":"upstream failure"}`), 502, nil
	})
	er, _ := runEphemeralAndWait(t, b, NewAgentRunner(b.svc, depsSchemaRetry), "UPDATE orders SET amount = 1 WHERE id = 1;\n", false)
	if er.State() != domain.RunStateFailed {
		t.Fatalf("expected failed run after schema retry + 502 error, got %s", er.State())
	}
}

func TestServicesCRUDAndRunnerDeepBranches_Integration(t *testing.T) {
	b := newB7Fixture(t)
	ctx := context.Background()
	otherActor := Actor{UserID: "99999999-9999-4999-8999-999999999999", Username: "other"}

	// 0. analyzeRunStatements with IN list sizes & expectedCount mismatch
	prof, _ := fingerprint.ParseProfile("mysql/mysql")
	sqlText := []byte("UPDATE orders SET amount = 1 WHERE id IN (1, 2, 3, 4);\nINSERT INTO orders (id, amount) VALUES (1, 10), (2, 20);\n")
	split := changeset.NewSplitter(bytes.NewReader(sqlText), prof, 0)
	if _, _, err := analyzeRunStatements(split, prof, privacy.NewRunMapper(), b.svc.Engine, 99, nil); err == nil {
		t.Fatal("expected error when expectedCount mismatches actual count")
	}
	split2 := changeset.NewSplitter(bytes.NewReader(sqlText), prof, 0)
	if stmts, aggs, err := analyzeRunStatements(split2, prof, privacy.NewRunMapper(), b.svc.Engine, 2, nil); err != nil || len(stmts) != 2 || len(aggs) != 2 {
		t.Fatalf("expected 2 stmts and 2 aggs, got stmts=%d aggs=%d err=%v", len(stmts), len(aggs), err)
	}

	// 1. CallActiveProviderJSON & ListProviderModels with stored provider
	if _, err := b.svc.CallActiveProviderJSON(ctx, "sys", "user"); err == nil {
		t.Fatal("expected error when no active provider is enabled")
	}
	if _, err := b.svc.ListProviderModels(ctx, "https://127.0.0.1:1", "", "99999999-9999-4999-8999-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for nonexistent provider in ListProviderModels, got %v", err)
	}
	provView, err := b.svc.CreateAIProvider(ctx, b.owner.UserID, CreateAIProviderInput{
		Name:              "prov-models-test",
		ProviderKind:      "openai_compatible",
		BaseURL:           "https://127.0.0.1:1/v1",
		ModelName:         "gpt-4o-mini",
		Enabled:           false,
		SelectionPriority: 77,
		APIKey:            "sk-secret-key-123456",
	})
	if err != nil {
		t.Fatal(err)
	}
	// ListProviderModels with empty apiKey and valid providerID (decrypts secret and attempts unreachable upstream call)
	if _, err := b.svc.ListProviderModels(ctx, "https://127.0.0.1:1/v1", "", provView.ID); err == nil {
		t.Fatal("expected ListProviderModels failure against closed loopback port")
	}
	// Enable provider directly in DB so CallActiveProviderJSON loads it and attempts callEndpointJSON
	if err := b.db.Exec(`UPDATE ai_providers SET enabled = true WHERE id = ?`, provView.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := b.svc.CallActiveProviderJSON(ctx, "sys", "user"); err == nil {
		t.Fatal("expected CallActiveProviderJSON failure against closed loopback port")
	}
	// Corrupt secret_ciphertext to cover decryption failure in ListProviderModels & LoadProviderChain / CallActiveProviderJSON
	if err := b.db.Exec(`UPDATE ai_providers SET secret_ciphertext = decode('00', 'hex') WHERE id = ?`, provView.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := b.svc.ListProviderModels(ctx, "https://127.0.0.1:1/v1", "", provView.ID); err == nil {
		t.Fatal("expected error when provider secret decryption fails in ListProviderModels")
	}
	if _, err := b.svc.CallActiveProviderJSON(ctx, "sys", "user"); err == nil {
		t.Fatal("expected error when provider secret decryption fails in CallActiveProviderJSON")
	}
	_ = b.db.Exec(`DELETE FROM ai_providers WHERE id = ?`, provView.ID)

	// 2. Draft CRUD error/edge branches
	if _, err := b.svc.CreateDraft(ctx, b.owner, CreateDraftInput{FlowID: "99999999-9999-4999-8999-999999999999", Title: "t"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for nonexistent flow, got %v", err)
	}
	if _, err := b.svc.CreateDraft(ctx, otherActor, CreateDraftInput{FlowID: b.flowID, Title: "t"}); err == nil {
		t.Fatal("expected error for ungranted flow")
	}
	rbFalse := false
	d1, err := b.svc.CreateDraft(ctx, b.owner, CreateDraftInput{
		FlowID:          b.flowID,
		Title:           "d1",
		RollbackEnabled: &rbFalse,
	})
	if err != nil {
		t.Fatal(err)
	}
	d2 := b.createDraftWithSQL(t, "UPDATE orders SET amount = 1 WHERE id = 1;\n")
	if list, next, err := b.svc.ListDrafts(ctx, b.owner, 1, "", ""); err != nil || len(list) != 1 || next == nil {
		t.Fatalf("expected paginated ListDrafts with next cursor, got len=%d next=%v err=%v", len(list), next, err)
	} else {
		parts := strings.SplitN(*next, "|", 2)
		if len(parts) == 2 {
			_, _, _ = b.svc.ListDrafts(ctx, b.owner, 0, parts[1], parts[0])
		}
	}
	if _, err := b.svc.GetDraft(ctx, otherActor, d1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner on GetDraft, got %v", err)
	}
	if _, err := b.svc.UpdateDraft(ctx, otherActor, d1.ID, UpdateDraftInput{ExpectVersion: d1.Version}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner on UpdateDraft, got %v", err)
	}
	// UpdateDraft flow re-confirmation when draft is in 'draft' state and flow version increased
	var initialFlowVerSeen int64
	if err := b.db.Raw(`SELECT flow_version_seen FROM change_drafts WHERE id = ?`, d2.ID).Scan(&initialFlowVerSeen).Error; err != nil {
		t.Fatal(err)
	}
	if err := b.db.Exec(`UPDATE flows SET version = version + 1 WHERE id = ?`, b.flowID).Error; err != nil {
		t.Fatal(err)
	}
	flowIDCopy := b.flowID
	updatedD2, err := b.svc.UpdateDraft(ctx, b.owner, d2.ID, UpdateDraftInput{
		FlowID:        &flowIDCopy,
		ExpectVersion: d2.Version,
	})
	if err != nil {
		t.Fatalf("expected UpdateDraft flow re-confirmation to succeed, got %v", err)
	}
	var updatedFlowVerSeen int64
	if err := b.db.Raw(`SELECT flow_version_seen FROM change_drafts WHERE id = ?`, d2.ID).Scan(&updatedFlowVerSeen).Error; err != nil {
		t.Fatal(err)
	}
	if updatedD2.State != string(domain.DraftStateDraft) || updatedFlowVerSeen <= initialFlowVerSeen {
		t.Fatalf("expected UpdateDraft flow re-confirmation to update flow_version_seen in draft state, got state=%s ver=%d (was %d)", updatedD2.State, updatedFlowVerSeen, initialFlowVerSeen)
	}
	// Reset flow version for subsequent tests
	var curFlowVer int64
	_ = b.db.Raw(`SELECT version FROM flows WHERE id = ?`, b.flowID).Scan(&curFlowVer).Error
	_ = b.db.Exec(`UPDATE change_drafts SET flow_version_seen = ?, state = 'draft' WHERE id = ?`, curFlowVer, d1.ID)

	// ReplaceSQL & RevealDraftSQL error branches
	if _, err := b.svc.ReplaceSQL(ctx, b.owner, d1.ID, nil, d1.Version); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for empty SQL, got %v", err)
	}
	if _, err := b.svc.ReplaceSQL(ctx, otherActor, d1.ID, []byte("SELECT 1;"), d1.Version); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner in ReplaceSQL, got %v", err)
	}
	if _, err := b.svc.RevealDraftSQL(ctx, otherActor, RequestMeta{}, d1.ID, "audit"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner in RevealDraftSQL, got %v", err)
	}
	if _, err := b.svc.RevealDraftSQL(ctx, b.owner, RequestMeta{}, d1.ID, "audit"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound when draft has no SQL payload, got %v", err)
	}
	// Corrupt plaintext_hmac on d2 and call RevealDraftSQL
	if err := b.db.Exec(`UPDATE draft_sql_payloads SET plaintext_hmac = ? WHERE draft_id = ?`, strings.Repeat("0", 64), d2.ID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := b.svc.RevealDraftSQL(ctx, b.owner, RequestMeta{}, d2.ID, "audit"); err == nil {
		t.Fatal("expected error when plaintext_hmac mismatches in RevealDraftSQL")
	}
	if err := b.svc.DeleteDraft(ctx, otherActor, d1.ID, d1.Version); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for wrong owner in DeleteDraft, got %v", err)
	}
	if err := b.svc.DeleteDraft(ctx, b.owner, d1.ID, d1.Version+99); !errors.Is(err, ErrConcurrent) {
		t.Fatalf("expected ErrConcurrent for stale version in DeleteDraft, got %v", err)
	}

	// 3. PromptTools & RuleSets CRUD error/edge branches
	validDef := PromptToolDefinition{
		KnowledgeText: "Ensure UPDATE has WHERE clause.",
		MaxSeverity:   "medium",
		Version:       1,
	}
	tooLongDesc := strings.Repeat("d", MaxPromptToolDescriptionRunes+5)
	if _, err := b.svc.CreatePromptToolForEngine(ctx, b.owner.UserID, "", "draft", "all", nil, validDef, ""); err == nil {
		t.Fatal("expected error for empty name")
	}
	if _, err := b.svc.CreatePromptToolForEngine(ctx, b.owner.UserID, "pt-bad-desc", "draft", "all", nil, validDef, tooLongDesc); err == nil {
		t.Fatal("expected error for overly long description")
	}
	if _, err := b.svc.CreatePromptToolForEngine(ctx, b.owner.UserID, "pt-bad-state", "invalid", "all", nil, validDef, ""); err == nil {
		t.Fatal("expected error for invalid state")
	}
	if _, err := b.svc.CreatePromptToolForEngine(ctx, b.owner.UserID, "pt-bad-eng", "draft", "oracle", nil, validDef, ""); err == nil {
		t.Fatal("expected error for invalid engine")
	}
	pt1, err := b.svc.CreatePromptToolForEngine(ctx, b.owner.UserID, "pt-cov-1", "", "", nil, validDef, "desc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.svc.CreatePromptToolForEngine(ctx, b.owner.UserID, "pt-cov-1", "draft", "all", nil, validDef, "desc"); err == nil {
		t.Fatal("expected conflict error for duplicate prompt tool name")
	}
	if list, next, err := b.svc.ListPromptTools(ctx, 1, "", ""); err != nil || len(list) != 1 || next == nil {
		t.Fatalf("expected paginated ListPromptTools, got len=%d next=%v err=%v", len(list), next, err)
	} else {
		_, _, _ = b.svc.ListPromptTools(ctx, 10, *next, "pt-cov")
	}
	if _, err := b.svc.GetPromptTool(ctx, "99999999-9999-4999-8999-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for GetPromptTool, got %v", err)
	}
	if _, err := b.svc.ReplacePromptToolForEngine(ctx, pt1.ID, pt1.Version, pt1.Name, "draft", "oracle", nil, validDef, ""); err == nil {
		t.Fatal("expected error for invalid engine in ReplacePromptToolForEngine")
	}
	if _, err := b.svc.ReplacePromptToolForEngine(ctx, pt1.ID, pt1.Version, pt1.Name, "draft", "all", nil, validDef, tooLongDesc); err == nil {
		t.Fatal("expected error for invalid description in ReplacePromptToolForEngine")
	}
	if _, err := b.svc.ReplacePromptToolForEngine(ctx, "99999999-9999-4999-8999-999999999999", 1, "x", "draft", "all", nil, validDef, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound in ReplacePromptToolForEngine, got %v", err)
	}
	if _, err := b.svc.ReplacePromptToolForEngine(ctx, pt1.ID, pt1.Version+99, pt1.Name, "draft", "all", nil, validDef, ""); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict in ReplacePromptToolForEngine, got %v", err)
	}
	if err := b.svc.DeletePromptTool(ctx, pt1.ID, pt1.Version+99); !errors.Is(err, ErrConcurrent) {
		t.Fatalf("expected ErrConcurrent for stale version in DeletePromptTool, got %v", err)
	}

	// RuleSets branches
	var ruleSetID string
	if err := b.db.Raw(`SELECT rule_set_id::text FROM flows WHERE id = ?`, b.flowID).Scan(&ruleSetID).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := b.svc.ReplaceRuleSet(ctx, "99999999-9999-4999-8999-999999999999", 1, "rs", true, json.RawMessage(`{}`), nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound in ReplaceRuleSet, got %v", err)
	}
	if _, err := b.svc.ReplaceRuleSet(ctx, ruleSetID, 999, "rs", true, json.RawMessage(`{}`), nil); !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict in ReplaceRuleSet, got %v", err)
	}
	if err := b.svc.DeleteRuleSet(ctx, ruleSetID, 1); !errors.Is(err, ErrRuleSetReferenced) {
		t.Fatalf("expected ErrRuleSetReferenced when deleting flow-referenced rule set, got %v", err)
	}
	if _, err := b.svc.GetRuleSet(ctx, "99999999-9999-4999-8999-999999999999"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound in GetRuleSet, got %v", err)
	}
	if list, _, err := b.svc.ListRuleSets(ctx, 1, "", "rule"); err != nil || len(list) == 0 {
		t.Fatalf("expected non-empty ListRuleSets, got len=%d err=%v", len(list), err)
	}

	// 4. StartEphemeralRun validation & draft checks
	agentRunner := NewAgentRunner(b.svc, b.fakeDial(func(req provider.Request) ([]byte, int, error) {
		return []byte(`{"schema_version":1,"review_run_id":"` + req.ReviewRunID + `","outcome":"complete","summary":"ok","findings":[],"tool_requests":[]}`), 200, nil
	}))
	if _, err := b.svc.StartEphemeralRun(ctx, b.owner, nil, EphemeralStartInput{FlowID: b.flowID, SQL: []byte("SELECT 1;")}); err == nil {
		t.Fatal("expected error when runner is nil")
	}
	if _, err := b.svc.StartEphemeralRun(ctx, b.owner, agentRunner, EphemeralStartInput{FlowID: "", SQL: []byte("SELECT 1;")}); err == nil {
		t.Fatal("expected error when FlowID is empty")
	}
	if _, err := b.svc.StartEphemeralRun(ctx, b.owner, agentRunner, EphemeralStartInput{FlowID: b.flowID, SQL: nil}); err == nil {
		t.Fatal("expected error when SQL is empty")
	}
	if _, err := b.svc.StartEphemeralRun(ctx, otherActor, agentRunner, EphemeralStartInput{FlowID: b.flowID, SQL: []byte("SELECT 1;")}); err == nil {
		t.Fatal("expected error for ungranted flow in StartEphemeralRun")
	}
	if _, err := b.svc.StartEphemeralRun(ctx, otherActor, agentRunner, EphemeralStartInput{FlowID: b.flowID, DraftID: d1.ID, SQL: []byte("SELECT 1;")}); err == nil {
		t.Fatal("expected error for wrong owner in StartEphemeralRun")
	}
}

type fakeProbeClient struct {
	healthErr error
}

func (f *fakeProbeClient) ValidateConfiguration(ctx context.Context) error { return nil }
func (f *fakeProbeClient) NegotiateOutputMode(ctx context.Context) (string, error) {
	return "json_schema", nil
}
func (f *fakeProbeClient) ReviewStructured(ctx context.Context, req provider.Request) (provider.CallOutcome, error) {
	return provider.CallOutcome{}, nil
}
func (f *fakeProbeClient) Health(ctx context.Context) error { return f.healthErr }
