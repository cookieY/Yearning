package application

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/platform/addrguard"
	"github.com/cookieY/YearningX/backend/internal/review/domain"
	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func TestAllowedHeadsConfigurationValidationAndView(t *testing.T) {
	// Valid values (canonical + alias + empty clearing).
	for _, cfg := range []map[string]any{
		{"allowed_heads": []any{"ai-review"}},
		{"allowed_heads": []string{"ai-review", "ai-assistant", "ai-diagnose", "prompttool_ai"}},
		{"allowed_heads": []any{"review", "assistant", "diagnose", "prompttool"}},
		{"allowed_heads": []any{}},
	} {
		if err := ValidateProviderConfiguration(cfg); err != nil {
			t.Fatalf("expected valid allowed_heads config %+v, got %v", cfg, err)
		}
	}

	// Invalid values rejected with 1001 + meta.fields.allowed_heads.
	for _, bad := range []any{"ai-review", 123, []any{42}, []any{"ai-review", "unknown-head"}} {
		err := ValidateProviderConfiguration(map[string]any{"allowed_heads": bad})
		if err == nil {
			t.Fatalf("expected 1001 error for invalid allowed_heads %#v", bad)
		}
		var de *domain.Error
		if !errors.As(err, &de) || de.Code != 1001 || len(de.Fields["allowed_heads"]) == 0 {
			t.Fatalf("expected domain.Error 1001 with allowed_heads field, got %+v", err)
		}
	}

	// configurationView round-trips normalized allowed_heads and omits empty.
	view := configurationView([]byte(`{"system_prompt_profile":"san","allowed_heads":["review","ai-review"]}`))
	if view == nil || len(view.AllowedHeads) != 1 || view.AllowedHeads[0] != provider.HeadAIReview {
		t.Fatalf("expected normalized [ai-review] in view, got %+v", view)
	}
	if emptyView := configurationView([]byte(`{"allowed_heads":[]}`)); emptyView != nil {
		t.Fatalf("expected empty allowed_heads only to yield nil view, got %+v", emptyView)
	}

	// sanitizeProviderConfiguration strips empty allowed_heads and keeps canonical names.
	cleanedEmpty := sanitizeProviderConfiguration(map[string]any{"allowed_heads": []any{}})
	if _, exists := cleanedEmpty["allowed_heads"]; exists {
		t.Fatalf("expected empty allowed_heads pruned by sanitize, got %+v", cleanedEmpty)
	}
	cleanedValid := sanitizeProviderConfiguration(map[string]any{"allowed_heads": []any{"review", "diagnose"}})
	heads, _ := cleanedValid["allowed_heads"].([]string)
	if len(heads) != 2 || heads[0] != provider.HeadAIReview || heads[1] != provider.HeadAIDiagnose {
		t.Fatalf("expected canonicalized [ai-review ai-diagnose], got %#v", cleanedValid["allowed_heads"])
	}
}

func TestAllowedHeadsRoutingSkipsSANOnlyNodeAndReachesFallback(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	ctx := context.Background()

	var hitModels []string
	hc := &provider.HTTPClient{
		Inner: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(req.Body)
				var payload struct {
					Model string `json:"model"`
				}
				_ = json.Unmarshal(raw, &payload)
				hitModels = append(hitModels, payload.Model)
				respBytes, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{
						"message": map[string]any{"content": `{"knowledge_text":"refined rule"}`},
					}},
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(string(respBytes))),
				}, nil
			}),
		},
	}

	endpoints := []provider.Endpoint{
		{
			ProviderID:        "p1-san",
			Name:              "san-4b-review-only",
			ProviderKind:      "openai_compatible",
			BaseURL:           "http://192.168.10.20:8000/v1",
			ModelName:         "san-4b",
			SelectionPriority: 1,
			APIKey:            "sk-1",
			Configuration:     map[string]any{"system_prompt_profile": promptprofile.ProfileSAN, "allowed_heads": []string{provider.HeadAIReview}},
		},
		{
			ProviderID:        "p2-flash",
			Name:              "deepseek-flash",
			ProviderKind:      "openai_compatible",
			BaseURL:           "https://api.deepseek.com/v1",
			ModelName:         "deepseek-flash",
			SelectionPriority: 2,
			APIKey:            "sk-2",
		},
	}

	for _, head := range []string{provider.HeadPromptToolAI, provider.HeadAIDiagnose} {
		hitModels = nil
		res, err := callEndpointsJSONWithMetaForHead(ctx, hc, endpoints, head, func(ep provider.Endpoint) (string, string, error) {
			return "sys", "usr", nil
		})
		if err != nil {
			t.Fatalf("head=%s expected fallback to deepseek-flash, got err=%v", head, err)
		}
		if res.ModelName != "deepseek-flash" || len(hitModels) != 1 || hitModels[0] != "deepseek-flash" {
			t.Fatalf("head=%s expected direct route to deepseek-flash without hitting p1-san, got res=%+v hits=%v", head, res, hitModels)
		}
	}

	// All providers excluding requested head -> explicit diagnostic failure without fallback crash.
	onlyReview := endpoints[:1]
	_, err := callEndpointsJSONWithMetaForHead(ctx, hc, onlyReview, provider.HeadPromptToolAI, func(ep provider.Endpoint) (string, string, error) {
		return "sys", "usr", nil
	})
	if err == nil || !strings.Contains(err.Error(), "no active provider for head") {
		t.Fatalf("expected unmatched head error, got %v", err)
	}
	mapped := providerFailedError(err, "fallback")
	var de *domain.Error
	if !errors.As(mapped, &de) || !strings.Contains(de.Detail, "supports the requested task head") {
		t.Fatalf("expected diagnostic detail on unmatched head, got %+v", mapped)
	}

	// Verify UnwrapJSONEnvelope strips prefixless </think> + <think>...</think> across prompttool_ai / ai-diagnose path.
	hcWrapped := &provider.HTTPClient{
		Inner: &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				respBytes, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{{
						"message": map[string]any{"content": "reasoning preamble\n</think>\n<think>second pass</think>\n{\"knowledge_text\":\"ok\"}"},
					}},
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(string(respBytes))),
				}, nil
			}),
		},
	}
	wrappedRes, werr := callEndpointsJSONWithMetaForHead(ctx, hcWrapped, endpoints, provider.HeadPromptToolAI, func(ep provider.Endpoint) (string, string, error) {
		return "sys", "usr", nil
	})
	if werr != nil || wrappedRes == nil || wrappedRes.Content != `{"knowledge_text":"ok"}` {
		t.Fatalf("expected UnwrapJSONEnvelope to clean reasoning tags in prompttool_ai path, res=%+v err=%v", wrappedRes, werr)
	}

	// Verify ephemeralReview surfaces explicit head diagnostic detail when no active provider permits ai-review.
	runner := NewAgentRunner(&Services{DB: newNoopGormDB(t), Crypter: newTestCrypterForBatchUnit(t)}, AgentDeps{})
	er := &EphemeralRun{ID: "er-no-head"}
	revErr := runner.ephemeralReview(ctx, er)
	var revDE *domain.Error
	if !errors.As(revErr, &revDE) || revDE.Code != 2011 || revDE.Name != "provider_unavailable" || !strings.Contains(revDE.Detail, `permits head "ai-review"`) {
		t.Fatalf("expected 2011 provider_unavailable with head detail from ephemeralReview, got %+v", revErr)
	}
}
