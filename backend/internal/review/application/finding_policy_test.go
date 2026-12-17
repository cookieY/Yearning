package application

import (
	"sort"
	"testing"
	"time"

	"github.com/cookieY/YearningX/backend/internal/review/domain"
)

func TestGovernFindingSeverity(t *testing.T) {
	policy := map[string]string{
		"builtin.drop-table":    "critical",
		"builtin.where-guard":   "high",
		"skill.legacy-nonblock": "medium",
	}
	advisory := map[string]string{
		"exp.info":   "info",
		"exp.low":    "low",
		"exp.medium": "medium",
		"exp.legacy": "critical",
	}
	tests := []struct {
		name, key, severity, want string
		accept                    bool
	}{
		{name: "mandatory critical from info", key: "builtin.drop-table", severity: "info", want: "critical", accept: true},
		{name: "mandatory critical from low", key: "builtin.drop-table", severity: "low", want: "critical", accept: true},
		{name: "mandatory critical from medium", key: "builtin.drop-table", severity: "medium", want: "critical", accept: true},
		{name: "mandatory critical from high", key: "builtin.drop-table", severity: "high", want: "critical", accept: true},
		{name: "mandatory critical from critical", key: "builtin.drop-table", severity: "critical", want: "critical", accept: true},
		{name: "mandatory high from info", key: "builtin.where-guard", severity: "info", want: "high", accept: true},
		{name: "mandatory high from low", key: "builtin.where-guard", severity: "low", want: "high", accept: true},
		{name: "mandatory high from medium", key: "builtin.where-guard", severity: "medium", want: "high", accept: true},
		{name: "mandatory high from high", key: "builtin.where-guard", severity: "high", want: "high", accept: true},
		{name: "mandatory high from critical", key: "builtin.where-guard", severity: "critical", want: "high", accept: true},
		{name: "legacy non-blocking mandatory fails closed to critical", key: "skill.legacy-nonblock", severity: "low", want: "critical", accept: true},
		{name: "knowledge info caps critical", key: "exp.info", severity: "critical", want: "info", accept: true},
		{name: "knowledge low caps high", key: "exp.low", severity: "high", want: "low", accept: true},
		{name: "knowledge low preserves info", key: "exp.low", severity: "info", want: "info", accept: true},
		{name: "knowledge medium caps critical", key: "exp.medium", severity: "critical", want: "medium", accept: true},
		{name: "legacy critical knowledge capped at medium", key: "exp.legacy", severity: "critical", want: "medium", accept: true},
		{name: "observation high capped", key: "agent.lock-risk", severity: "high", want: "medium", accept: true},
		{name: "observation critical capped", key: "agent.data-loss", severity: "critical", want: "medium", accept: true},
		{name: "observation medium preserved", key: "agent.style", severity: "medium", want: "medium", accept: true},
		{name: "observation low preserved", key: "agent.style", severity: "low", want: "low", accept: true},
		{name: "invalid severity rejected", key: "builtin.drop-table", severity: "severe", accept: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := governFindingSeverity(tt.key, tt.severity, policy, advisory)
			if ok != tt.accept || got != tt.want {
				t.Fatalf("governFindingSeverity()=(%q,%v), want (%q,%v)", got, ok, tt.want, tt.accept)
			}
		})
	}
}

func TestSortStageFindingsByPriority(t *testing.T) {
	findings := []mappedFinding{
		{cause: "agent_observation", severity: domain.SeverityMedium, title: "obs-med"},
		{cause: "knowledge_advisory", severity: domain.SeverityLow, title: "exp-low"},
		{cause: "knowledge_advisory", severity: domain.SeverityMedium, title: "exp-med"},
		{cause: "policy_finding", severity: domain.SeverityCritical, title: "skill-crit"},
		{cause: "proven_invalid_execution", severity: domain.SeverityCritical, title: "valid-crit"},
	}

	sortStageFindingsByPriority(findings)

	wantTitles := []string{"valid-crit", "skill-crit", "exp-med", "exp-low", "obs-med"}
	for i, want := range wantTitles {
		if findings[i].title != want {
			t.Fatalf("sorted[%d] = %q, want %q (all=%+v)", i, findings[i].title, want, findings)
		}
	}

	// Verify descending-microsecond CreatedAt preserves priority order under (created_at DESC, id DESC).
	baseTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	type stampedFinding struct {
		id        string
		title     string
		createdAt time.Time
	}
	stamped := make([]stampedFinding, len(findings))
	// Deliberately assign smaller UUID to higher-priority item so only CreatedAt decides order.
	ids := []string{"00000001", "00000002", "00000003", "00000004", "ffffffff"}
	for i, f := range findings {
		stamped[i] = stampedFinding{
			id:        ids[i],
			title:     f.title,
			createdAt: baseTime.Add(-time.Duration(i) * time.Microsecond),
		}
	}
	// Reverse input before sorting by ListEphemeralRunFindings/ListRunFindings comparator.
	for i, j := 0, len(stamped)-1; i < j; i, j = i+1, j-1 {
		stamped[i], stamped[j] = stamped[j], stamped[i]
	}
	sort.SliceStable(stamped, func(i, j int) bool {
		ti := stamped[i].createdAt.UTC().Truncate(time.Microsecond)
		tj := stamped[j].createdAt.UTC().Truncate(time.Microsecond)
		if ti.Equal(tj) {
			return stamped[i].id > stamped[j].id
		}
		return ti.After(tj)
	})
	for i, want := range wantTitles {
		if stamped[i].title != want {
			t.Fatalf("readOrder[%d] = %q, want %q", i, stamped[i].title, want)
		}
	}
}
