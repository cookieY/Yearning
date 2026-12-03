package application

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cookieY/YearningX/backend/internal/assistant/domain"
	"github.com/cookieY/YearningX/backend/internal/platform/addrguard"
	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
	"github.com/cookieY/YearningX/backend/internal/review/provider"
)

func TestAllowedHeadsAssistantSkipsReviewOnlySANAndUsesFallback(t *testing.T) {
	t.Cleanup(addrguard.SetLoopbackBypassForTest(true))
	ctx := context.Background()

	var hitModels []string
	ps := &ProviderSynthesizer{
		HTTPClient: &provider.HTTPClient{
			Inner: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					captured := decodeCapturedRequest(t, req)
					hitModels = append(hitModels, captured.Model)
					respJSON := `{"choices":[{"message":{"content":"{\"out_of_scope\":false,\"resolved_capability\":\"sql_generate\",\"session_title\":\"Order Query\",\"assistant_reply\":\"Done.\",\"sql\":\"SELECT id FROM orders LIMIT 10\",\"assumptions\":[],\"next_steps\":[],\"semantic_warnings\":[]}"}}]}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(respJSON)),
					}, nil
				}),
			},
		},
	}

	endpoints := []provider.Endpoint{
		{
			ProviderID:        "p1-san",
			Name:              "san-4b",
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

	out, err := ps.synthesizeWithEndpoints(ctx, endpoints, SynthesizeInput{
		Capability:       domain.CapabilitySQLGenerate,
		EngineProfile:    "mysql/mysql",
		OutputLocale:     "en-US",
		AnonymizedPrompt: "query orders",
		RawPrompt:        "query orders",
	})
	if err != nil {
		t.Fatalf("expected deepseek-flash fallback for ai-assistant, got err=%v", err)
	}
	if out.ModelName != "deepseek-flash" || out.UsedSANProfile {
		t.Fatalf("expected non-SAN deepseek-flash, got model=%q san=%v", out.ModelName, out.UsedSANProfile)
	}
	if len(hitModels) != 1 || hitModels[0] != "deepseek-flash" {
		t.Fatalf("expected priority-1 ai-review-only endpoint skipped completely, hitModels=%v", hitModels)
	}

	// All endpoints excluding ai-assistant -> clear diagnostic error.
	_, err = ps.synthesizeWithEndpoints(ctx, endpoints[:1], SynthesizeInput{
		Capability:       domain.CapabilitySQLGenerate,
		EngineProfile:    "mysql/mysql",
		OutputLocale:     "en-US",
		AnonymizedPrompt: "query orders",
	})
	if err == nil || !strings.Contains(err.Error(), "supports head ai-assistant") {
		t.Fatalf("expected clear ai-assistant head error, got %v", err)
	}

	// Verify ProviderSynthesizer.callEndpoint strips prefixless </think> + <think>...</think> via provider.UnwrapJSONEnvelope.
	psWrapped := &ProviderSynthesizer{
		HTTPClient: &provider.HTTPClient{
			Inner: &http.Client{
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					respJSON := `{"choices":[{"message":{"content":"think step 1\n</think>\n<think>think step 2</think>\n{\"out_of_scope\":false,\"resolved_capability\":\"sql_generate\",\"session_title\":\"Order Query\",\"assistant_reply\":\"Cleaned.\",\"sql\":\"SELECT id FROM orders LIMIT 5\",\"assumptions\":[],\"next_steps\":[],\"semantic_warnings\":[]}"}}]}`
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(respJSON)),
					}, nil
				}),
			},
		},
	}
	wout, werr := psWrapped.synthesizeWithEndpoints(ctx, endpoints, SynthesizeInput{
		Capability:       domain.CapabilitySQLGenerate,
		EngineProfile:    "mysql/mysql",
		OutputLocale:     "en-US",
		AnonymizedPrompt: "query orders",
		RawPrompt:        "query orders",
	})
	if werr != nil || wout == nil || wout.AssistantReply != "Cleaned." {
		t.Fatalf("expected assistant callEndpoint to unwrap reasoning prefix via UnwrapJSONEnvelope, out=%+v err=%v", wout, werr)
	}
}
