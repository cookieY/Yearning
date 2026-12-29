// Validate checks Definition constraints: non-empty body, template is a Finding subset, allowlist is within controlledSeverities, and version >= 1.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func modeTestEndpoint(base string) Endpoint {
	return Endpoint{ProviderID: "p1", Name: "t", BaseURL: base, ModelName: "m", APIKey: "k",
		PrivacyContractHash: strings.Repeat("a", 64), OutputSchemaHash: strings.Repeat("b", 64)}
}

func modeTestAdapter(t *testing.T, srv *httptest.Server, cfg map[string]any) *OpenAIAdapter {
	t.Helper()
	ep := modeTestEndpoint(srv.URL)
	ep.Configuration = cfg
	adapter, err := NewOpenAIAdapter(ep, &HTTPClient{Inner: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return adapter
}

func validChatBody() map[string]any {
	return map[string]any{
		"choices": []map[string]any{{
			"message": map[string]any{
				"content": `{"schema_version":1,"review_run_id":"` + ProbeRunID + `","outcome":"complete","summary":"s","findings":[],"tool_requests":[]}`,
			},
		}},
	}
}

// ComputeConfigHash computes the immutable configuration hash (canonical JSON of name+scope+definition). Excludes state/timestamps/creator — identical definitions in different states do not alter the semantic key outside the hash.
func requestMode(t *testing.T, r *http.Request) (string, string) {
	t.Helper()
	var req struct {
		ResponseFormat *struct {
			Type string `json:"type"`
		} `json:"response_format"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Fatal(err)
	}
	mode := ""
	if req.ResponseFormat != nil {
		mode = req.ResponseFormat.Type
	}
	sys := ""
	for _, m := range req.Messages {
		if m.Role == "system" {
			sys = m.Content
		}
	}
	return mode, sys
}

func TestNegotiateOutputModeStrictFirst(t *testing.T) {
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		mode, _ := requestMode(t, r)
		if mode != OutputModeJSONSchema {
			t.Fatalf("expected strict first, got %q", mode)
		}
		_ = json.NewEncoder(w).Encode(validChatBody())
	}))
	defer srv.Close()
	mode, err := modeTestAdapter(t, srv, nil).NegotiateOutputMode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if mode != OutputModeJSONSchema || calls != 1 {
		t.Fatalf("mode=%q calls=%d", mode, calls)
	}
}

func TestNegotiateOutputModeFallsBackOn400(t *testing.T) {
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		mode, sys := requestMode(t, r)
		if mode == OutputModeJSONSchema {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"only json_object is supported"}}`))
			return
		}
		// TouchedObjects is the exact set of objects touched by a single Stage (scope matching input; derived by the application layer from decrypted payloads during freezing, with plaintext residing only in memory). DatasourceID, DatabaseName, and Tables must come from the same Stage and must not be split into unrelated sets across multiple Stages, otherwise same-named tables would falsely match across datasources or schemas.
		if !strings.Contains(sys, "OUTPUT FORMAT") || !strings.Contains(sys, "JSON Schema") || !strings.Contains(sys, "json") {
			t.Fatalf("json_object replay missing schema prompt: %.120q", sys)
		}
		_ = json.NewEncoder(w).Encode(validChatBody())
	}))
	defer srv.Close()
	mode, err := modeTestAdapter(t, srv, nil).NegotiateOutputMode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if mode != OutputModeJSONObject || calls != 2 {
		t.Fatalf("mode=%q calls=%d", mode, calls)
	}
}

func TestNegotiateOutputModeBothFailSurfacesFallbackReason(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode, _ := requestMode(t, r)
		w.WriteHeader(http.StatusBadRequest)
		if mode == OutputModeJSONSchema {
			_, _ = w.Write([]byte(`{"error":{"message":"json_schema unsupported"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":{"message":"Model Not Exist"}}`))
	}))
	defer srv.Close()
	_, err := modeTestAdapter(t, srv, nil).NegotiateOutputMode(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "Model Not Exist") {
		t.Fatalf("fallback attempt reason not surfaced: %v", err)
	}
}

func TestNegotiateOutputModeNoFallbackOnAuth(t *testing.T) {
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Authentication Fails"}}`))
	}))
	defer srv.Close()
	_, err := modeTestAdapter(t, srv, nil).NegotiateOutputMode(context.Background())
	if !errors.Is(err, ErrRejected) {
		t.Fatalf("expected ErrRejected, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("auth failure must not trigger fallback, calls=%d", calls)
	}
}

func TestReviewStructuredUsesConfiguredMode(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mode, sys := requestMode(t, r)
		if mode != OutputModeJSONObject {
			t.Fatalf("expected configured json_object, got %q", mode)
		}
		if !strings.Contains(sys, "OUTPUT FORMAT") {
			t.Fatal("json_object runtime must inject schema prompt")
		}
		_ = json.NewEncoder(w).Encode(validChatBody())
	}))
	defer srv.Close()
	adapter := modeTestAdapter(t, srv, map[string]any{ConfigKeyOutputMode: OutputModeJSONObject})
	if _, err := adapter.ReviewStructured(context.Background(), Request{ReviewRunID: ProbeRunID}); err != nil {
		t.Fatal(err)
	}
}

func TestListModelsSuccessSortedDedup(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Fatalf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Fatal("missing bearer credential")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": []map[string]any{{"id": "deepseek-chat"}, {"id": "deepseek-reasoner"}, {"id": "deepseek-chat"}},
		})
	}))
	defer srv.Close()
	restore := modelsHTTPClient
	modelsHTTPClient = &HTTPClient{Inner: srv.Client()}
	defer func() { modelsHTTPClient = restore }()
	models, err := ListModels(context.Background(), srv.URL, "k")
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0] != "deepseek-chat" || models[1] != "deepseek-reasoner" {
		t.Fatalf("unexpected models %v", models)
	}
}

func TestListModelsUpstreamFailures(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Authentication Fails, Your api key: ****xx is invalid"}}`))
	}))
	defer srv.Close()
	restore := modelsHTTPClient
	modelsHTTPClient = &HTTPClient{Inner: srv.Client()}
	defer func() { modelsHTTPClient = restore }()
	_, err := ListModels(context.Background(), srv.URL, "bad")
	if !errors.Is(err, ErrRejected) || !strings.Contains(err.Error(), "Authentication Fails") {
		t.Fatalf("expected rejected with snapshot, got %v", err)
	}
}

func TestListModelsHTTPSEnforced(t *testing.T) {
	if _, err := ListModels(context.Background(), "ftp://api.example.com", "k"); err == nil {
		t.Fatal("non-http scheme must be rejected")
	}
	if _, err := ListModels(context.Background(), "http://169.254.169.254/latest/meta-data", "k"); err == nil {
		t.Fatal("cloud metadata base_url must be rejected")
	}
}

func TestResponsesAPIRelayRequiresJSONInUserMessageAndFallsBackOn500FormatError(t *testing.T) {
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req struct {
			ResponseFormat *struct {
				Type string `json:"type"`
			} `json:"response_format"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		userContent := ""
		for _, m := range req.Messages {
			if m.Role == "user" {
				userContent = m.Content
			}
		}
		if !strings.Contains(strings.ToLower(userContent), "json") {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"Response input messages must contain the word 'json' in some form to use '[upstream]' of type 'json_object'."}}`))
			return
		}
		if req.ResponseFormat != nil && req.ResponseFormat.Type == OutputModeJSONSchema {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream does not support response_format json_schema"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(validChatBody())
	}))
	defer srv.Close()
	mode, err := modeTestAdapter(t, srv, nil).NegotiateOutputMode(context.Background())
	if err != nil {
		t.Fatalf("expected relay negotiation to succeed, got: %v", err)
	}
	if mode != OutputModeJSONObject || calls != 2 {
		t.Fatalf("expected OutputModeJSONObject in 2 calls (no 500 retry loop on format error), got mode=%q calls=%d", mode, calls)
	}
}

func TestReviewStructuredFallsBackOnJSONSchemaRejectionAndUnwrapsMarkdownFence(t *testing.T) {
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		mode, _ := requestMode(t, r)
		if mode == OutputModeJSONSchema {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"response_format json_schema is not supported by this model"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{
					"content": "<think>\nchecking sql\n</think>\n```json\n{\"schema_version\":1,\"review_run_id\":\"" + ProbeRunID + "\",\"outcome\":\"complete\",\"summary\":\"ok\",\"findings\":[],\"tool_requests\":[]}\n```",
				},
			}},
		})
	}))
	defer srv.Close()
	out, err := modeTestAdapter(t, srv, nil).ReviewStructured(context.Background(), Request{ReviewRunID: ProbeRunID})
	if err != nil {
		t.Fatalf("expected runtime fallback and markdown fence unwrapping to succeed, got: %v", err)
	}
	if out.Response == nil || out.Response.Summary != "ok" || len(out.Calls) != 2 {
		t.Fatalf("unexpected outcome: %+v", out)
	}
}

func TestReviewStructuredTruncatedRepairCompactsPromptAndWrapsErrOutputTruncated(t *testing.T) {
	type capturedReq struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	var requests []capturedReq
	truncatedJSON := `{"schema_version":1,"review_run_id":"` + ProbeRunID + `","outcome":"complete","summary":"` + strings.Repeat("a", 3900)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req capturedReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		requests = append(requests, req)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"finish_reason": "length",
				"message": map[string]any{
					"content": truncatedJSON,
				},
			}},
		})
	}))
	defer srv.Close()

	_, err := modeTestAdapter(t, srv, nil).ReviewStructured(context.Background(), Request{ReviewRunID: ProbeRunID})
	if !errors.Is(err, ErrOutputTruncated) || !errors.Is(err, ErrSchemaInvalid) {
		t.Fatalf("expected ErrOutputTruncated wrapping ErrSchemaInvalid, got: %v", err)
	}
	if len(requests) != 2 {
		t.Fatalf("expected 2 requests (initial + 1 repair), got %d", len(requests))
	}
	if len(requests[1].Messages) != 4 {
		t.Fatalf("expected 4 messages in repair request, got %d", len(requests[1].Messages))
	}
	assistantEcho := requests[1].Messages[2].Content
	if len(assistantEcho) > 265 {
		t.Fatalf("expected compact repair snippet <= 265 bytes, got %d", len(assistantEcho))
	}
	if !strings.Contains(requests[1].Messages[3].Content, "truncated") {
		t.Fatalf("expected truncation instruction in repair prompt, got %q", requests[1].Messages[3].Content)
	}
}

func TestNegotiateOutputModeProbeBounds(t *testing.T) {
	t.Run("caps_large_max_tokens_and_preserves_small_or_omitted", func(t *testing.T) {
		cases := []struct {
			name string
			cfg  map[string]any
			want int
		}{
			{name: "caps_8192_to_1024", cfg: map[string]any{"max_tokens": 8192.0}, want: 1024},
			{name: "keeps_512", cfg: map[string]any{"max_tokens": 512.0}, want: 512},
			{name: "omits_when_unset", cfg: nil, want: 0},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := -1
				srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req struct {
						MaxTokens int `json:"max_tokens"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Fatalf("decode req: %v", err)
					}
					got = req.MaxTokens
					_ = json.NewEncoder(w).Encode(validChatBody())
				}))
				defer srv.Close()
				mode, err := modeTestAdapter(t, srv, tc.cfg).NegotiateOutputMode(context.Background())
				if err != nil {
					t.Fatalf("NegotiateOutputMode: %v", err)
				}
				if mode != OutputModeJSONSchema || got != tc.want {
					t.Fatalf("mode=%q max_tokens=%d, want %d", mode, got, tc.want)
				}
			})
		}
	})

	t.Run("skips_schema_repair_in_json_schema_mode_and_falls_back_immediately", func(t *testing.T) {
		var modes []string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mode, _ := requestMode(t, r)
			modes = append(modes, mode)
			if mode == OutputModeJSONSchema {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{
						"message": map[string]any{"content": "not-json"},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(validChatBody())
		}))
		defer srv.Close()
		mode, err := modeTestAdapter(t, srv, nil).NegotiateOutputMode(context.Background())
		if err != nil {
			t.Fatalf("NegotiateOutputMode: %v", err)
		}
		if mode != OutputModeJSONObject || len(modes) != 2 || modes[0] != OutputModeJSONSchema || modes[1] != OutputModeJSONObject {
			t.Fatalf("expected immediate fallback in 2 calls, got mode=%q modes=%v", mode, modes)
		}
	})

	t.Run("withDefaultPerAttemptTimeout_preserves_tighter_caller_timeout", func(t *testing.T) {
		tight := 250 * time.Millisecond
		ctx := withDefaultPerAttemptTimeout(WithPerAttemptTimeout(context.Background(), tight), probeAttemptTimeout)
		got, ok := ctx.Value(perAttemptTimeoutKey{}).(time.Duration)
		if !ok || got != tight {
			t.Fatalf("expected caller timeout %v, got %v (ok=%v)", tight, got, ok)
		}
		defCtx := withDefaultPerAttemptTimeout(context.Background(), probeAttemptTimeout)
		gotDef, ok := defCtx.Value(perAttemptTimeoutKey{}).(time.Duration)
		if !ok || gotDef != probeAttemptTimeout {
			t.Fatalf("expected default timeout %v, got %v (ok=%v)", probeAttemptTimeout, gotDef, ok)
		}
	})

	t.Run("omits_reasoning_effort_on_probes_and_keeps_it_on_reviews", func(t *testing.T) {
		var gotEffort []string
		var gotMax []int
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				MaxTokens       int    `json:"max_tokens"`
				ReasoningEffort string `json:"reasoning_effort"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode req: %v", err)
			}
			gotMax = append(gotMax, req.MaxTokens)
			gotEffort = append(gotEffort, req.ReasoningEffort)
			_ = json.NewEncoder(w).Encode(validChatBody())
		}))
		defer srv.Close()
		adapter := modeTestAdapter(t, srv, map[string]any{"max_tokens": 8192.0, "reasoning_effort": "high"})
		if _, err := adapter.NegotiateOutputMode(context.Background()); err != nil {
			t.Fatalf("NegotiateOutputMode: %v", err)
		}
		if err := adapter.ValidateConfiguration(context.Background()); err != nil {
			t.Fatalf("ValidateConfiguration: %v", err)
		}
		if _, err := adapter.ReviewStructured(context.Background(), ProbeRequest()); err != nil {
			t.Fatalf("ReviewStructured: %v", err)
		}
		if len(gotEffort) != 3 || gotEffort[0] != "" || gotEffort[1] != "" || gotEffort[2] != "high" {
			t.Fatalf("expected reasoning_effort omitted on probes and kept on review, got %v", gotEffort)
		}
		if gotMax[0] != 1024 || gotMax[1] != 1024 || gotMax[2] != 8192 {
			t.Fatalf("expected max_tokens [1024 1024 8192], got %v", gotMax)
		}
	})
}
