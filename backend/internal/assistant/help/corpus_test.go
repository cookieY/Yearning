package help_test

import (
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/assistant/domain"
	"github.com/cookieY/YearningX/backend/internal/assistant/help"
)

func TestResolveCitationsWithLocale_RoleFilteredAndNoInternalDocsLeaked(t *testing.T) {
	normalUser := domain.Actor{UserID: "u-1", Username: "alice", IsBuiltinAdmin: false}
	citations := help.ResolveCitationsWithLocale(normalUser, nil, "How do I submit a change order and pass AI review precheck?", "en-US")
	if len(citations) == 0 {
		t.Fatalf("expected non-empty citations")
	}
	foundOrdersNew := false
	for _, c := range citations {
		if strings.Contains(c.SourceRef, "AGENTS.md") || strings.Contains(c.SourceRef, "security-review") || strings.Contains(c.SourceRef, "docs/development") {
			t.Fatalf("internal doc leaked in citation: %+v", c)
		}
		if c.RoutePath != nil && strings.HasPrefix(*c.RoutePath, "/admin") {
			t.Fatalf("normal user should not receive /admin route citation: %+v", c)
		}
		if c.RoutePath != nil && *c.RoutePath == "/orders/new" {
			foundOrdersNew = true
		}
	}
	if !foundOrdersNew {
		t.Fatalf("expected /orders/new citation, got: %+v", citations)
	}

	// Non-admin queries for admin-only topics must never yield /admin citations even as fallback.
	citationsAdminTopic := help.ResolveCitationsWithLocale(normalUser, nil, "How do I configure admin datasource governance and system settings?", "en-US")
	for _, c := range citationsAdminTopic {
		if c.RoutePath != nil && strings.HasPrefix(*c.RoutePath, "/admin") {
			t.Fatalf("normal user should not receive /admin citation: %+v", c)
		}
	}

	// Explicit cited admin article IDs must be filtered for normal users and allowed for builtin_admin.
	adminUser := domain.Actor{UserID: "u-admin", Username: "admin", IsBuiltinAdmin: true}
	adminCitations := help.ResolveCitationsWithLocale(adminUser, nil, "How do I configure admin datasource governance and system settings?", "en-US")
	var adminSettingsID string
	for _, c := range adminCitations {
		if c.RoutePath != nil && *c.RoutePath == "/admin/settings" {
			adminSettingsID = c.CitationID
		}
	}
	if adminSettingsID == "" {
		t.Fatalf("expected builtin_admin to receive /admin/settings citation")
	}
	filteredForNormal := help.ResolveCitationsWithLocale(normalUser, []string{adminSettingsID}, "How do I configure admin datasource governance and system settings?", "en-US")
	for _, c := range filteredForNormal {
		if c.CitationID == adminSettingsID {
			t.Fatalf("normal user received restricted admin citation %q", adminSettingsID)
		}
	}
}

func TestClassifyCapability(t *testing.T) {
	if got := help.ClassifyCapability("anything", string(domain.CapabilityOutOfScope), false); got != domain.CapabilityOutOfScope {
		t.Fatalf("got %q, want out_of_scope", got)
	}
	if got := help.ClassifyCapability("Please insert a warehouse row", "sql_generate", false); got != domain.CapabilitySQLGenerate {
		t.Fatalf("got %q, want sql_generate", got)
	}
	if got := help.ClassifyCapability("Please analyze slow query SELECT * FROM orders", "sql_optimize", true); got != domain.CapabilitySQLOptimize {
		t.Fatalf("got %q, want sql_optimize", got)
	}
}

func TestEmbeddedMarkdownKnowledgeBaseAndTopKRetrieval(t *testing.T) {
	normalUser := domain.Actor{UserID: "u-1", Username: "alice", IsBuiltinAdmin: false}
	adminUser := domain.Actor{UserID: "u-admin", Username: "admin", IsBuiltinAdmin: true}

	normalArticles := help.VisibleArticles(normalUser)
	adminArticles := help.VisibleArticles(adminUser)
	if len(normalArticles) != 9 {
		t.Fatalf("expected 9 non-admin embedded articles, got %d", len(normalArticles))
	}
	if len(adminArticles) != 13 {
		t.Fatalf("expected 13 total embedded articles for builtin_admin, got %d", len(adminArticles))
	}

	// Verify Top-K retrieval ranks rollback and execution verification articles at the top
	rollbackRanked := help.RetrieveRelevantArticles(
		normalUser,
		"How do I generate a rollback ticket and what does conflicted status mean?",
		"",
		3,
	)
	if len(rollbackRanked) == 0 || rollbackRanked[0].ID != "help-rollback-orders" || !rollbackRanked[0].PrimaryMatch {
		t.Fatalf("expected help-rollback-orders as top primary match, got %+v", rollbackRanked[0])
	}
	primaryIDs := help.PrimaryMatchedArticleIDs(rollbackRanked)
	if len(primaryIDs) == 0 || len(primaryIDs) > 3 {
		t.Fatalf("expected between 1 and 3 primary matched IDs, got %v", primaryIDs)
	}

	// Verify system prompt includes Global Catalog Index for all visible articles and Detailed Guide for primary matches
	sysPrompt := help.BuildScopeGateSystemPrompt(domain.CapabilityPlatformHelp, rollbackRanked, false)
	if !strings.Contains(sysPrompt, "Global Module Catalog Index") {
		t.Fatalf("expected Global Module Catalog Index in system prompt")
	}
	if !strings.Contains(sysPrompt, "Detailed Documentation for Top-Matched Platform Guides") {
		t.Fatalf("expected Detailed Documentation section in system prompt")
	}
	if !strings.Contains(sysPrompt, "evidence_incomplete") {
		t.Fatalf("expected detailed rollback FAQ content in system prompt")
	}

	// Verify admin-only review rules and notifications/audit articles are retrieved for builtin_admin
	adminRanked := help.RetrieveRelevantArticles(
		adminUser,
		"Where do I configure webhook notifications and watermarked SQL reveal audit logs?",
		"",
		2,
	)
	if len(adminRanked) == 0 || adminRanked[0].ID != "help-admin-notifications-audit" {
		t.Fatalf("expected help-admin-notifications-audit as top match for admin, got %+v", adminRanked[0])
	}

	// Verify LDAP and OIDC configuration query ranks help-admin-governance and includes detailed LDAP/OIDC guide
	idpRanked := help.RetrieveRelevantArticles(
		adminUser,
		"How do I configure LDAP ldaps starttls and OIDC Single Sign-On in System Settings?",
		"",
		2,
	)
	if len(idpRanked) == 0 || idpRanked[0].ID != "help-admin-governance" {
		t.Fatalf("expected help-admin-governance as top match for LDAP/OIDC config, got %+v", idpRanked[0])
	}
	idpPrompt := help.BuildScopeGateSystemPrompt(domain.CapabilityPlatformHelp, idpRanked, false)
	if !strings.Contains(idpPrompt, "/admin/settings/general") || !strings.Contains(idpPrompt, "user_filter") || !strings.Contains(idpPrompt, "issuer_url") {
		t.Fatalf("expected detailed LDAP and OIDC configuration guide in system prompt")
	}

	// Verify Vigil-4B queries retrieve help-vigil-4b-private-model for both standard and admin users
	// with complete key facts and zero /admin route leakage for non-admin users.
	vigilQuery := "What is Vigil-4B, where can I download it, and how do I deploy it with vLLM or llama.cpp?"
	for _, tc := range []struct {
		name  string
		actor domain.Actor
	}{
		{"normal_user", normalUser},
		{"builtin_admin", adminUser},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranked := help.RetrieveRelevantArticles(tc.actor, vigilQuery, "", 2)
			if len(ranked) == 0 || ranked[0].ID != "help-vigil-4b-private-model" || !ranked[0].PrimaryMatch {
				t.Fatalf("expected help-vigil-4b-private-model as top primary match, got %+v", ranked[0])
			}
			prompt := help.BuildScopeGateSystemPrompt(domain.CapabilityPlatformHelp, ranked, false)
			for _, marker := range []string{
				"https://huggingface.co/yearningLab/Vigil-4B",
				"Qwen/Qwen3.5-4B",
				"Apache 2.0",
				"92.50%",
				"87.50%",
				"4.48 GB",
				"Q8_0",
				"vigil-4b",
				"Vigil-4B Dedicated Mode",
			} {
				if !strings.Contains(prompt, marker) {
					t.Fatalf("expected %q in Vigil-4B system prompt", marker)
				}
			}
			if !tc.actor.IsBuiltinAdmin {
				citations := help.ResolveCitationsWithLocale(tc.actor, []string{"help-vigil-4b-private-model"}, vigilQuery, "en-US")
				for _, c := range citations {
					if c.RoutePath != nil && strings.HasPrefix(*c.RoutePath, "/admin") {
						t.Fatalf("normal user must not receive /admin citation for Vigil-4B: %+v", c)
					}
				}
			}
		})
	}
}

func TestToPromptProfileArticles_FallbacksAndEnglishFields(t *testing.T) {
	articles := []help.Article{
		{
			ID:              "help-en",
			Title:           "Fallback Title Unused",
			TitleEN:         "AI Provider Setup",
			RoutePath:       "/admin/ai-providers",
			SummaryZH:       "Fallback Summary Unused",
			SummaryEN:       "Configure OpenAI-compatible AI providers.",
			StepsZH:         []string{"Unused step"},
			StepsEN:         []string{"Open Providers page.", "Save config."},
			DetailedGuideEN: "  Detailed guide for operators.  ",
			PrimaryMatch:    true,
		},
		{
			ID:           "help-fallback",
			Title:        "Fallback Title Used",
			RoutePath:    "/orders",
			SummaryZH:    "  Fallback Summary Used  ",
			StepsZH:      []string{"Fallback Step 1", "Fallback Step 2"},
			PrimaryMatch: false,
		},
	}

	converted := help.ToPromptProfileArticles(articles)
	if len(converted) != 2 {
		t.Fatalf("expected 2 converted articles, got %d", len(converted))
	}
	if converted[0].Title != "AI Provider Setup" ||
		converted[0].Summary != "Configure OpenAI-compatible AI providers." ||
		len(converted[0].Steps) != 2 ||
		converted[0].Steps[0] != "Open Providers page." ||
		converted[0].DetailedGuide != "Detailed guide for operators." ||
		!converted[0].PrimaryMatch {
		t.Fatalf("unexpected primary English article conversion: %+v", converted[0])
	}
	// Mutating caller Steps must not alias the converted output.
	articles[0].StepsEN[0] = "Mutated"
	if converted[0].Steps[0] != "Open Providers page." {
		t.Fatalf("Steps slice aliased input slice: %+v", converted[0].Steps)
	}

	if converted[1].Title != "Fallback Title Used" ||
		converted[1].Summary != "Fallback Summary Used" ||
		len(converted[1].Steps) != 2 ||
		converted[1].Steps[1] != "Fallback Step 2" ||
		converted[1].PrimaryMatch {
		t.Fatalf("unexpected fallback article conversion: %+v", converted[1])
	}
}
