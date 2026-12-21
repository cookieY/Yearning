// eval_stores.go defines narrow internal ports for stage metadata, provider chains, and budget ledgers.
// Production Services defaults every port to its original PostgreSQL implementation without eval flags.
package application

import (
	"context"
	"time"

	"gorm.io/gorm"

	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

type stageMetadataStore interface {
	LoadFlowStages(ctx context.Context, db *gorm.DB, flowID string) ([]stageRow, error)
	LoadDatasourceTarget(ctx context.Context, db *gorm.DB, datasourceID string) (datasourceTargetRow, error)
	LoadFrozenFlowSchemaMeta(ctx context.Context, db *gorm.DB, flowID string) (flowRow, string, []frozenFlowStageRow, error)
}

type providerChainStore interface {
	LoadProviderChainForHead(ctx context.Context, db *gorm.DB, head string, dial func(provider.Endpoint) (provider.Client, error)) (*provider.Chain, error)
}

type budgetLedgerStore interface {
	BudgetDay(ctx context.Context, db *gorm.DB, now time.Time) string
	LoadBudgetSettings(ctx context.Context, db *gorm.DB) (BudgetSettings, error)
	Reserve(ctx context.Context, db *gorm.DB, day, currency string, settings BudgetSettings, amountMinor int64) error
	Release(ctx context.Context, db *gorm.DB, day, currency string, amountMinor int64) error
	Settle(ctx context.Context, tx *gorm.DB, runID, providerID, modelName string, attempt int16, inputTokens, outputTokens, amountMinor int64, currency, day, outcome string) error
	RecordCallUsage(ctx context.Context, db *gorm.DB, runID string, stagePosition int32, modelTurn, callIndex int, rec provider.CallRecord) error
}

type dbStageMetadataStore struct {
	svc *Services
}

func (d dbStageMetadataStore) LoadFlowStages(ctx context.Context, db *gorm.DB, flowID string) ([]stageRow, error) {
	return d.svc.loadFlowStages(ctx, db, flowID)
}

func (d dbStageMetadataStore) LoadDatasourceTarget(ctx context.Context, db *gorm.DB, datasourceID string) (datasourceTargetRow, error) {
	return loadDatasourceTargetRow(ctx, db, datasourceID)
}

func (d dbStageMetadataStore) LoadFrozenFlowSchemaMeta(ctx context.Context, db *gorm.DB, flowID string) (flowRow, string, []frozenFlowStageRow, error) {
	var flow flowRow
	if err := db.WithContext(ctx).Raw(
		`select id, flow_type, status, rule_set_id, version from flows where id = ?`, flowID).Scan(&flow).Error; err != nil {
		return flowRow{}, "", nil, err
	}
	flowHash, _, _, err := d.svc.frozenHashes(ctx, db, flowID, flow)
	if err != nil {
		return flowRow{}, "", nil, err
	}
	var rows []frozenFlowStageRow
	if err := db.WithContext(ctx).Raw(`
		select fs.position, d.compatibility_mode, d.database_name
		from flow_stages fs
		join datasources d on d.id = fs.datasource_id
		where fs.flow_id = ? order by fs.position`, flowID).Scan(&rows).Error; err != nil {
		return flowRow{}, "", nil, err
	}
	return flow, flowHash, rows, nil
}

type dbProviderChainStore struct {
	svc *Services
}

func (d dbProviderChainStore) LoadProviderChainForHead(ctx context.Context, db *gorm.DB, head string, dial func(provider.Endpoint) (provider.Client, error)) (*provider.Chain, error) {
	return d.svc.LoadProviderChainForHead(ctx, db, head, dial)
}

type dbBudgetLedgerStore struct {
	svc *Services
}

func (d dbBudgetLedgerStore) BudgetDay(ctx context.Context, db *gorm.DB, now time.Time) string {
	return d.svc.budgetDayWithDB(ctx, db, now)
}

func (d dbBudgetLedgerStore) LoadBudgetSettings(ctx context.Context, db *gorm.DB) (BudgetSettings, error) {
	return d.svc.LoadBudgetSettings(ctx, db)
}

func (d dbBudgetLedgerStore) Reserve(ctx context.Context, db *gorm.DB, day, currency string, settings BudgetSettings, amountMinor int64) error {
	return d.svc.Reserve(ctx, db, day, currency, settings, amountMinor)
}

func (d dbBudgetLedgerStore) Release(ctx context.Context, db *gorm.DB, day, currency string, amountMinor int64) error {
	return d.svc.Release(ctx, db, day, currency, amountMinor)
}

func (d dbBudgetLedgerStore) Settle(ctx context.Context, tx *gorm.DB, runID, providerID, modelName string, attempt int16, inputTokens, outputTokens, amountMinor int64, currency, day, outcome string) error {
	return d.svc.Settle(ctx, tx, runID, providerID, modelName, attempt, inputTokens, outputTokens, amountMinor, currency, day, outcome)
}

func (d dbBudgetLedgerStore) RecordCallUsage(ctx context.Context, db *gorm.DB, runID string, stagePosition int32, modelTurn, callIndex int, rec provider.CallRecord) error {
	return d.svc.RecordCallUsage(ctx, db, runID, stagePosition, modelTurn, callIndex, rec)
}

func (s *Services) stageMetadata() stageMetadataStore {
	if s != nil && s.stageMeta != nil {
		return s.stageMeta
	}
	return dbStageMetadataStore{svc: s}
}

func (s *Services) providers() providerChainStore {
	if s != nil && s.providerStore != nil {
		return s.providerStore
	}
	return dbProviderChainStore{svc: s}
}

type postgresExtraSchemasKey struct{}

func withPostgresExtraSchemas(ctx context.Context, extra []string) context.Context {
	if len(extra) == 0 {
		return ctx
	}
	return context.WithValue(ctx, postgresExtraSchemasKey{}, append([]string(nil), extra...))
}

func (s *Services) ledger() budgetLedgerStore {
	if s != nil && s.budgetLedger != nil {
		return s.budgetLedger
	}
	return dbBudgetLedgerStore{svc: s}
}
