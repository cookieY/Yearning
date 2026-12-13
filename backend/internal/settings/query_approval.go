package settings

import (
	"context"
	"encoding/json"

	"gorm.io/gorm"
)

// DefaultQueryApprovalEnabled is the fail-closed fallback when query.approval_enabled has not been configured.
const DefaultQueryApprovalEnabled = true

// ParseQueryApprovalEnabled parses query.approval_enabled from raw JSON settings,
// defaulting to DefaultQueryApprovalEnabled when absent, null, or invalid.
func ParseQueryApprovalEnabled(raw []byte) bool {
	if len(raw) == 0 {
		return DefaultQueryApprovalEnabled
	}
	var payload struct {
		ApprovalEnabled *bool `json:"approval_enabled"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.ApprovalEnabled == nil {
		return DefaultQueryApprovalEnabled
	}
	return *payload.ApprovalEnabled
}

// ReadQueryApprovalEnabled loads query.approval_enabled from system_settings, defaulting to true when absent or invalid.
func ReadQueryApprovalEnabled(ctx context.Context, db *gorm.DB) bool {
	if db == nil {
		return DefaultQueryApprovalEnabled
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var row struct {
		Settings json.RawMessage
	}
	if err := db.WithContext(ctx).Raw(
		`select settings from system_settings where namespace = ?`,
		storageNamespace(NsQuery),
	).Scan(&row).Error; err != nil {
		return DefaultQueryApprovalEnabled
	}
	return ParseQueryApprovalEnabled(row.Settings)
}
