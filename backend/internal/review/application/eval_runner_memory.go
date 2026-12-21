//go:build revieweval

// eval_runner_memory.go implements the in-memory narrow store adapters and ephemeral keyring
// used exclusively by StandaloneEvalRunner under the revieweval build tag.
package application

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/cookieY/YearningX/backend/internal/crypto"
	"github.com/cookieY/YearningX/backend/internal/platform/systz"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

type memoryStageMetadataStore struct {
	flows map[string]*RecordedFlowMetadata
}

func (m memoryStageMetadataStore) LoadFlowStages(_ context.Context, _ *gorm.DB, flowID string) ([]stageRow, error) {
	fm, ok := m.flows[flowID]
	if !ok {
		return nil, ErrNotFound
	}
	out := make([]stageRow, 0, len(fm.Stages))
	for _, st := range fm.Stages {
		out = append(out, stageRow{
			ID: st.ID, Position: st.Position, DatasourceID: st.DatasourceID,
			Engine: st.Engine, CompatibilityMode: st.CompatibilityMode,
			Host: st.Host, Port: st.Port, DatabaseName: st.DatabaseName,
			IdentityFP: st.IdentityFP, Enabled: st.Enabled,
		})
	}
	return out, nil
}

func (m memoryStageMetadataStore) LoadDatasourceTarget(_ context.Context, _ *gorm.DB, datasourceID string) (datasourceTargetRow, error) {
	for _, fm := range m.flows {
		for _, st := range fm.Stages {
			if st.DatasourceID == datasourceID {
				return datasourceTargetRow{
					ID: st.DatasourceID, Engine: st.Engine, CompatibilityMode: st.CompatibilityMode,
					Host: st.Host, Port: st.Port, DatabaseName: st.DatabaseName,
					IdentityFP: st.IdentityFP, Enabled: st.Enabled,
				}, nil
			}
		}
	}
	return datasourceTargetRow{}, ErrNotFound
}

func (m memoryStageMetadataStore) LoadFrozenFlowSchemaMeta(_ context.Context, _ *gorm.DB, flowID string) (flowRow, string, []frozenFlowStageRow, error) {
	fm, ok := m.flows[flowID]
	if !ok {
		return flowRow{}, "", nil, ErrNotFound
	}
	fr := flowRow{
		ID: fm.FlowID, FlowType: fm.FlowType, Status: fm.FlowStatus,
		RuleSetID: fm.RuleSetID, Version: fm.FlowVersion,
	}
	rows := make([]frozenFlowStageRow, 0, len(fm.Stages))
	for _, st := range fm.Stages {
		rows = append(rows, frozenFlowStageRow{
			Position:          int32(st.Position),
			CompatibilityMode: st.CompatibilityMode,
			DatabaseName:      st.DatabaseName,
		})
	}
	return fr, fm.FlowHash, rows, nil
}

type memoryProviderChainStore struct {
	endpoints []provider.Endpoint
}

func (m memoryProviderChainStore) LoadProviderChainForHead(_ context.Context, _ *gorm.DB, head string, dial func(provider.Endpoint) (provider.Client, error)) (*provider.Chain, error) {
	eps := append([]provider.Endpoint(nil), m.endpoints...)
	sort.SliceStable(eps, func(i, j int) bool {
		return eps[i].SelectionPriority < eps[j].SelectionPriority
	})
	eps = provider.FilterEndpointsForHead(eps, head)
	return provider.NewChain(eps, dial)
}

type memoryBudgetLedger struct {
	mu    sync.Mutex
	byRun map[string]*StandaloneEvalUsage
}

func newMemoryBudgetLedger() *memoryBudgetLedger {
	return &memoryBudgetLedger{byRun: map[string]*StandaloneEvalUsage{}}
}

func (l *memoryBudgetLedger) BudgetDay(ctx context.Context, _ *gorm.DB, now time.Time) string {
	return systz.BusinessDay(now, systz.Location(ctx, nil))
}

func (l *memoryBudgetLedger) LoadBudgetSettings(_ context.Context, _ *gorm.DB) (BudgetSettings, error) {
	return BudgetSettings{Enforced: false, Currency: "USD", DailyBudgetMinor: 10000, AlertThresholdPercent: 80}, nil
}

func (l *memoryBudgetLedger) Reserve(_ context.Context, _ *gorm.DB, _, _ string, _ BudgetSettings, _ int64) error {
	return nil
}

func (l *memoryBudgetLedger) Release(_ context.Context, _ *gorm.DB, _, _ string, _ int64) error {
	return nil
}

func (l *memoryBudgetLedger) Settle(_ context.Context, _ *gorm.DB, runID, _, modelName string, _ int16, inputTokens, outputTokens, _ int64, _, _, _ string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.byRun[runID]
	if u == nil {
		u = &StandaloneEvalUsage{}
		l.byRun[runID] = u
	}
	u.ModelName = modelName
	u.InputTokens += inputTokens
	u.OutputTokens += outputTokens
	u.Turns++
	return nil
}

func (l *memoryBudgetLedger) RecordCallUsage(_ context.Context, _ *gorm.DB, runID string, _ int32, _, _ int, rec provider.CallRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.byRun[runID]
	if u == nil {
		u = &StandaloneEvalUsage{}
		l.byRun[runID] = u
	}
	u.ProviderName = rec.ProviderID
	u.Calls++
	return nil
}

func (l *memoryBudgetLedger) take(runID string) StandaloneEvalUsage {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.byRun[runID]
	delete(l.byRun, runID)
	if u == nil {
		return StandaloneEvalUsage{}
	}
	return *u
}

// newEphemeralCrypter creates an isolated process-local keyring with distinct 32-byte random keys per purpose.
func newEphemeralCrypter() (*crypto.Crypter, error) {
	dir, err := os.MkdirTemp("", "revieweval-keyring-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	purposes := []struct{ id, purpose string }{
		{"eval-key-payload", "payload"},
		{"eval-key-sql-fp", "sql_fingerprint"},
		{"eval-key-identity", "identifier_token"},
		{"eval-key-settings", "settings_impact_token"},
		{"eval-key-oidc", "oidc_state"},
		{"eval-key-affinity", "cursor_affinity"},
	}
	type item struct {
		KeyID     string `json:"key_id"`
		Purpose   string `json:"purpose"`
		Status    string `json:"status"`
		CreatedAt string `json:"created_at"`
		KeyBase64 string `json:"key_base64"`
	}
	items := make([]item, 0, len(purposes))
	now := time.Now().UTC().Format(time.RFC3339)
	for _, p := range purposes {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return nil, err
		}
		items = append(items, item{
			KeyID: p.id, Purpose: p.purpose, Status: "encrypt_decrypt",
			CreatedAt: now, KeyBase64: base64.StdEncoding.EncodeToString(raw),
		})
	}
	doc := struct {
		ContractVersion int    `json:"contract_version"`
		DeploymentID    string `json:"deployment_id"`
		Keys            []item `json:"keys"`
	}{ContractVersion: 1, DeploymentID: "revieweval-ephemeral", Keys: items}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "keyring.json")
	if err := os.WriteFile(path, raw, 0o400); err != nil {
		return nil, err
	}
	ring, err := crypto.LoadKeyring(path)
	if err != nil {
		return nil, err
	}
	return crypto.NewCrypter(ring)
}
