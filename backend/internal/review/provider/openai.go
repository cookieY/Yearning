// openai.go implements the OpenAI-compatible Chat Completions adapter with structured output
// mode negotiation, duplicate-key/trailing-content rejection, bounded retries, and per-call recording.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
)

// OpenAIAdapter sends structured review requests to an OpenAI-compatible endpoint.
type OpenAIAdapter struct {
	Endpoint Endpoint
	Client   *HTTPClient
}

// Supported structured output mode identifiers stored under Endpoint.Configuration.
const (
	OutputModeJSONSchema = "json_schema"
	OutputModeJSONObject = "json_object"
	ConfigKeyOutputMode  = "structured_output_mode"

	probeAttemptTimeout  = 20 * time.Second
	probeMaxTokensCap    = 1024
	probeMaxHTTPRequests = 2
)

type structuredCallOptions struct {
	maxHTTPRequests     int
	allowSchemaRepair   bool
	maxTokensCap        int
	omitReasoningEffort bool
}

func capMaxTokens(maxTokens, capVal int) int {
	if capVal > 0 && maxTokens > capVal {
		return capVal
	}
	return maxTokens
}

func configuredOutputMode(cfg map[string]any) string {
	if cfg[ConfigKeyOutputMode] == OutputModeJSONObject {
		return OutputModeJSONObject
	}
	return OutputModeJSONSchema
}

// jsonObjectPromptSuffix embeds the output schema and required "json" keyword for json_object endpoints.
func jsonObjectPromptSuffix() string {
	b, err := json.Marshal(compileOutputSchema())
	if err != nil {
		return ""
	}
	return "\n\n=== OUTPUT FORMAT (mandatory) ===\n" +
		"Respond with a single json object strictly conforming to this JSON Schema. " +
		"Do not add fields; do not wrap the json in markdown fences. " +
		"Constraints: schema_version MUST be 1; review_run_id MUST equal the input review_run_id; " +
		"finding_key MUST match ^[a-z][a-z0-9._-]{0,127}$; fingerprint_group_ids MUST be non-empty UUIDs from anonymized_groups; " +
		"if fact_basis is 'model_only', evidence_ids MUST be []; if fact_basis is 'evidence', evidence_ids MUST be non-empty tool_call_id UUIDs from evidence_references; " +
		"every tool_requests[].tool_call_id MUST be a valid UUID v4 string (e.g. '550e8400-e29b-41d4-a716-446655440000'). " +
		"Keep internal reasoning concise so the JSON output is never truncated:\n" + string(b)
}

// NewOpenAIAdapter constructs an OpenAIAdapter after validating ep and initializing an SSRF-safe client.
func NewOpenAIAdapter(ep Endpoint, hc *HTTPClient) (*OpenAIAdapter, error) {
	if err := ep.Validate(); err != nil {
		return nil, err
	}
	if hc == nil {
		hc = NewHTTPClient()
	}
	return &OpenAIAdapter{Endpoint: ep, Client: hc}, nil
}

type sanWireRequest struct {
	RequestSchemaVersion      int                     `json:"request_schema_version"`
	ReviewRunID               string                  `json:"review_run_id"`
	EngineProfile             string                  `json:"engine_profile"`
	AnonymizedStatementGroups []AnonymizedGroup       `json:"anonymized_statement_groups"`
	NormalizedEvidence        []NormalizedEvidenceRef `json:"normalized_evidence"`
	AllowedToolDescriptors    []ToolDescriptor        `json:"allowed_tool_descriptors"`
}

// chatRequest is the JSON body serialized to POST /chat/completions.
type chatRequest struct {
	Model           string          `json:"model"`
	Messages        []chatMessage   `json:"messages"`
	ResponseFormat  *responseFormat `json:"response_format,omitempty"`
	MaxTokens       int             `json:"max_tokens,omitempty"`
	Temperature     *float64        `json:"temperature,omitempty"`
	ReasoningEffort string          `json:"reasoning_effort,omitempty"`
	Stream          bool            `json:"stream,omitempty"`
	StreamOptions   *streamOptions  `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responseFormat struct {
	Type       string            `json:"type"`
	JSONSchema *jsonSchemaFormat `json:"json_schema,omitempty"`
}

type jsonSchemaFormat struct {
	Name   string `json:"name"`
	Strict bool   `json:"strict"`
	Schema any    `json:"schema"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	// Usage is decoded lazily per field via parseUsageDetail so partial vendor fields retain valid numbers.
	Usage json.RawMessage `json:"usage,omitempty"`
}

// Usage aggregates input and output token counts from one structured call outcome.
type Usage struct {
	InputTokens  int64
	OutputTokens int64
}

func (a *OpenAIAdapter) probeRequest() Request {
	if a.Endpoint.EffectivePromptProfile() == promptprofile.ProfileSAN {
		return ProbeRequestSAN()
	}
	return ProbeRequest()
}

// ValidateConfiguration runs a structured probe request to verify connectivity and schema conformance.
func (a *OpenAIAdapter) ValidateConfiguration(ctx context.Context) error {
	ctx = withDefaultPerAttemptTimeout(ctx, probeAttemptTimeout)
	_, err := a.reviewStructuredWithOptions(ctx, a.probeRequest(), structuredCallOptions{
		maxHTTPRequests:     probeMaxHTTPRequests,
		allowSchemaRepair:   true,
		maxTokensCap:        probeMaxTokensCap,
		omitReasoningEffort: true,
	})
	return err
}

// Health verifies endpoint reachability and structured output responsiveness.
func (a *OpenAIAdapter) Health(ctx context.Context) error {
	return a.ValidateConfiguration(ctx)
}

// ReviewStructured dispatches a structured review call, falling back once to json_object only on format rejection.
func (a *OpenAIAdapter) ReviewStructured(ctx context.Context, req Request) (CallOutcome, error) {
	return a.reviewStructuredWithOptions(ctx, req, structuredCallOptions{
		maxHTTPRequests:   maxHTTPRequestsPerStructuredCall,
		allowSchemaRepair: true,
	})
}

func (a *OpenAIAdapter) reviewStructuredWithOptions(ctx context.Context, req Request, opts structuredCallOptions) (CallOutcome, error) {
	mode := configuredOutputMode(a.Endpoint.Configuration)
	out, err := a.reviewStructuredModeWithOptions(ctx, req, mode, opts)
	if err != nil && mode == OutputModeJSONSchema && isFormatStatusError(err) {
		fallbackOut, fallbackErr := a.reviewStructuredModeWithOptions(ctx, req, OutputModeJSONObject, opts)
		fallbackOut.Calls = append(out.Calls, fallbackOut.Calls...)
		fallbackOut.Usage.InputTokens += out.Usage.InputTokens
		fallbackOut.Usage.OutputTokens += out.Usage.OutputTokens
		return fallbackOut, fallbackErr
	}
	return out, err
}

func isFormatStatusError(err error) bool {
	var se *statusError
	if !errors.As(err, &se) {
		return false
	}
	if IsContextLengthOverflowError(se.code, se.bodyText()) {
		return false
	}
	if se.code == http.StatusBadRequest || se.code == http.StatusUnprocessableEntity {
		return true
	}
	return isRelayFormatError(se)
}

// NegotiateOutputMode tries strict json_schema first during provider setup and falls back to json_object on unsupported endpoints.
func (a *OpenAIAdapter) NegotiateOutputMode(ctx context.Context) (string, error) {
	ctx = withDefaultPerAttemptTimeout(ctx, probeAttemptTimeout)
	probe := a.probeRequest()
	if _, err := a.reviewStructuredModeWithOptions(ctx, probe, OutputModeJSONSchema, structuredCallOptions{
		maxHTTPRequests:     probeMaxHTTPRequests,
		allowSchemaRepair:   false,
		maxTokensCap:        probeMaxTokensCap,
		omitReasoningEffort: true,
	}); err == nil {
		return OutputModeJSONSchema, nil
	} else if !shouldFallbackToJSONObject(err) {
		return "", err
	}
	if _, err := a.reviewStructuredModeWithOptions(ctx, probe, OutputModeJSONObject, structuredCallOptions{
		maxHTTPRequests:     probeMaxHTTPRequests,
		allowSchemaRepair:   true,
		maxTokensCap:        probeMaxTokensCap,
		omitReasoningEffort: true,
	}); err != nil {
		return "", err
	}
	return OutputModeJSONObject, nil
}

func shouldFallbackToJSONObject(err error) bool {
	if errors.Is(err, ErrSchemaInvalid) {
		return true
	}
	var se *statusError
	if !errors.As(err, &se) {
		return false
	}
	if IsContextLengthOverflowError(se.code, se.bodyText()) {
		return false
	}
	if se.code == http.StatusBadRequest || se.code == http.StatusUnprocessableEntity {
		return true
	}
	return isRelayFormatError(se)
}

func isRelayFormatError(se *statusError) bool {
	if se == nil || se.code < http.StatusInternalServerError {
		return false
	}
	lower := strings.ToLower(se.snapshot)
	return strings.Contains(lower, "json_schema") ||
		strings.Contains(lower, "json_object") ||
		strings.Contains(lower, "response_format")
}

func (a *OpenAIAdapter) reviewStructuredMode(ctx context.Context, req Request, mode string) (CallOutcome, error) {
	return a.reviewStructuredModeWithOptions(ctx, req, mode, structuredCallOptions{
		maxHTTPRequests:   maxHTTPRequestsPerStructuredCall,
		allowSchemaRepair: true,
	})
}

func buildStructuredResponseFormat(mode string) *responseFormat {
	if mode == OutputModeJSONObject {
		return &responseFormat{Type: OutputModeJSONObject}
	}
	return &responseFormat{
		Type: OutputModeJSONSchema,
		JSONSchema: &jsonSchemaFormat{
			Name: "yearning_review_output", Strict: true,
			Schema: compileOutputSchema(),
		},
	}
}

func marshalStructuredRequestPayload(req Request, isSAN bool) ([]byte, error) {
	if !isSAN {
		// Strip SystemPrompt from the serialized JSON user message since it is already sent on the system channel.
		payloadCopy := req
		payloadCopy.SystemPrompt = ""
		return json.Marshal(payloadCopy)
	}
	groups := make([]AnonymizedGroup, len(req.AnonymizedStatementGroups))
	for i, grp := range req.AnonymizedStatementGroups {
		groups[i] = grp
		groups[i].RepresentativeAnonymizedSQL = promptprofile.TruncateSQL(grp.RepresentativeAnonymizedSQL)
	}
	ev := req.NormalizedEvidence
	if ev == nil {
		ev = []NormalizedEvidenceRef{}
	}
	return json.Marshal(sanWireRequest{
		RequestSchemaVersion:      req.RequestSchemaVersion,
		ReviewRunID:               req.ReviewRunID,
		EngineProfile:             req.EngineProfile,
		AnonymizedStatementGroups: groups,
		NormalizedEvidence:        ev,
		AllowedToolDescriptors:    []ToolDescriptor{},
	})
}

func (a *OpenAIAdapter) buildStructuredChatRequest(req Request, mode string, opts structuredCallOptions) (chatRequest, error) {
	isSAN := a.Endpoint.EffectivePromptProfile() == promptprofile.ProfileSAN
	sys := req.SystemPrompt
	if sys == "" {
		sys = "You are a database change review engine. Respond ONLY with JSON matching the provided schema."
	}
	if !isSAN && !strings.Contains(sys, "=== OUTPUT FORMAT (mandatory) ===") {
		sys += jsonObjectPromptSuffix()
	}
	payloadBytes, err := marshalStructuredRequestPayload(req, isSAN)
	if err != nil {
		return chatRequest{}, err
	}
	user := "Review request JSON payload follows. Respond ONLY with a single json object matching the required JSON Schema.\n" + string(payloadBytes)
	msgs := []chatMessage{{Role: "system", Content: sys}, {Role: "user", Content: user}}
	reasoningEffort := ""
	if !opts.omitReasoningEffort {
		reasoningEffort = configString(a.Endpoint.Configuration, "reasoning_effort")
	}
	cr := chatRequest{
		Model:           a.Endpoint.ModelName,
		Messages:        msgs,
		ResponseFormat:  buildStructuredResponseFormat(mode),
		MaxTokens:       capMaxTokens(ResolveMaxTokens(a.Endpoint.Configuration, toPromptMessages(msgs)), opts.maxTokensCap),
		Temperature:     configFloatPtr(a.Endpoint.Configuration, "temperature"),
		ReasoningEffort: reasoningEffort,
	}
	if useStreamLoopBreaker(a.Endpoint) {
		cr.Stream = true
		cr.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	return cr, nil
}

func (a *OpenAIAdapter) reviewStructuredModeWithOptions(ctx context.Context, req Request, mode string, opts structuredCallOptions) (CallOutcome, error) {
	cr, err := a.buildStructuredChatRequest(req, mode, opts)
	if err != nil {
		return CallOutcome{}, err
	}
	remainingBudget := opts.maxHTTPRequests
	if remainingBudget <= 0 {
		remainingBudget = maxHTTPRequestsPerStructuredCall
	}
	body, finishReason, usage, calls, effectiveMax, healed, streamOptsStripped, err := a.postWithOverflowRetry(ctx, cr, true, &remainingBudget)
	if err != nil {
		return CallOutcome{Calls: calls}, err
	}
	if streamOptsStripped {
		cr.StreamOptions = nil
	}
	out, decodeErr := decodeStructured(body, req.ReviewRunID)
	if decodeErr == nil {
		return CallOutcome{Response: out, Usage: usage, Calls: calls}, nil
	}
	// Preserve reported usage on schema_failed records (Usage-02), then attempt at most one schema repair turn.
	markLastCallOutcome(calls, CallOutcomeSchemaFailed)
	truncated1 := strings.EqualFold(finishReason, "length")
	if !opts.allowSchemaRepair || remainingBudget <= 0 {
		if truncated1 {
			return CallOutcome{Calls: calls}, fmt.Errorf("%w: %v", ErrOutputTruncated, decodeErr)
		}
		return CallOutcome{Calls: calls}, fmt.Errorf("%w: %v", ErrSchemaInvalid, decodeErr)
	}
	repair := cr
	if len(repair.Messages) == 2 {
		repairPrompt := "The previous response violated the required JSON schema (" +
			decodeErr.Error() + "). Respond again with JSON strictly matching the schema. Do not add fields."
		if truncated1 {
			repairPrompt = "The previous response was truncated before completing valid JSON. Respond again with a single complete, valid JSON object strictly matching the schema. Keep summary, titles, messages, and suggestions concise so the full JSON fits well within the token limit."
		}
		repair.Messages = append(repair.Messages,
			chatMessage{Role: "assistant", Content: compactRepairAssistantSnippet(body, truncated1)},
			chatMessage{Role: "user", Content: repairPrompt})
	} else {
		if truncated1 {
			return CallOutcome{Calls: calls}, fmt.Errorf("%w: %v", ErrOutputTruncated, decodeErr)
		}
		return CallOutcome{Calls: calls}, fmt.Errorf("%w: %v", ErrSchemaInvalid, decodeErr)
	}
	if healed && effectiveMax == 0 {
		// Initial request overflowed with an unparseable error and succeeded with max_tokens omitted;
		// keep max_tokens omitted on the larger repair prompt.
		repair.MaxTokens = 0
	} else {
		repair.MaxTokens = capMaxTokens(ResolveMaxTokens(a.Endpoint.Configuration, toPromptMessages(repair.Messages)), opts.maxTokensCap)
		if effectiveMax > 0 && repair.MaxTokens > effectiveMax {
			repair.MaxTokens = effectiveMax
		}
	}
	body2, finishReason2, usage2, calls2, _, _, _, err := a.postWithOverflowRetry(ctx, repair, !healed, &remainingBudget)
	calls = append(calls, calls2...)
	if err != nil {
		return CallOutcome{Calls: calls}, err
	}
	out2, decodeErr2 := decodeStructured(body2, req.ReviewRunID)
	if decodeErr2 != nil {
		markLastCallOutcome(calls, CallOutcomeSchemaFailed)
		if strings.EqualFold(finishReason2, "length") || truncated1 {
			return CallOutcome{Calls: calls}, fmt.Errorf("%w: %v", ErrOutputTruncated, decodeErr2)
		}
		return CallOutcome{Calls: calls}, fmt.Errorf("%w: %v", ErrSchemaInvalid, decodeErr2)
	}
	usage.InputTokens += usage2.InputTokens
	usage.OutputTokens += usage2.OutputTokens
	return CallOutcome{Response: out2, Usage: usage, Calls: calls}, nil
}

func compactRepairAssistantSnippet(body []byte, truncated bool) string {
	trimmed := strings.TrimSpace(string(body))
	limit := 1200
	if truncated {
		limit = 256
	}
	if len(trimmed) <= limit {
		return trimmed
	}
	cut := 0
	for i := range trimmed {
		if i > limit {
			break
		}
		cut = i
	}
	if cut == 0 {
		for cut < len(trimmed) && cut < limit {
			_, w := utf8.DecodeRuneInString(trimmed[cut:])
			if cut+w > limit {
				break
			}
			cut += w
		}
	}
	return trimmed[:cut] + "..."
}

func toPromptMessages(msgs []chatMessage) []PromptMessage {
	out := make([]PromptMessage, len(msgs))
	for i, m := range msgs {
		out[i] = PromptMessage{Role: m.Role, Content: m.Content}
	}
	return out
}

func (a *OpenAIAdapter) postWithOverflowRetry(ctx context.Context, cr chatRequest, allowRetry bool, remaining *int) ([]byte, string, Usage, []CallRecord, int, bool, bool, error) {
	body, finishReason, usage, calls, err := a.postBounded(ctx, cr, remaining)
	if err == nil {
		return body, finishReason, usage, calls, cr.MaxTokens, false, false, nil
	}
	var se *statusError
	if allowRetry && errors.As(err, &se) {
		rawBody := se.bodyText()
		if cr.Stream && cr.StreamOptions != nil && se.code == http.StatusBadRequest &&
			strings.Contains(strings.ToLower(rawBody), "stream_options") && *remaining > 0 {
			retryReq := cr
			retryReq.StreamOptions = nil
			body2, finishReason2, usage2, calls2, err2 := a.postBounded(ctx, retryReq, remaining)
			calls = append(calls, calls2...)
			return body2, finishReason2, usage2, calls, retryReq.MaxTokens, false, true, err2
		}
		if cr.MaxTokens > 0 {
			retry, nextMax, promptTooLong := ResolveContextOverflowRetry(cr.MaxTokens, se.code, rawBody)
			maxCtx, promptTokens, _ := ParseContextLengthOverflow(rawBody)
			if promptTooLong {
				RecordOverflowHeal(OverflowHealOutcomeFastFail, "review_provider", a.Endpoint.ModelName, cr.MaxTokens, 0, maxCtx, promptTokens)
				return nil, "", Usage{}, calls, cr.MaxTokens, false, false, fmt.Errorf("provider: prompt exceeds model context window: %w", err)
			}
			if retry && *remaining > 0 {
				retryReq := cr
				retryReq.MaxTokens = nextMax
				body2, finishReason2, usage2, calls2, err2 := a.postBounded(ctx, retryReq, remaining)
				calls = append(calls, calls2...)
				if err2 != nil {
					RecordOverflowHeal(OverflowHealOutcomeFastFail, "review_provider", a.Endpoint.ModelName, cr.MaxTokens, nextMax, maxCtx, promptTokens)
				} else if nextMax == 0 {
					RecordOverflowHeal(OverflowHealOutcomeFallbackNoMaxTokens, "review_provider", a.Endpoint.ModelName, cr.MaxTokens, 0, maxCtx, promptTokens)
				} else {
					RecordOverflowHeal(OverflowHealOutcomeHealed, "review_provider", a.Endpoint.ModelName, cr.MaxTokens, nextMax, maxCtx, promptTokens)
				}
				return body2, finishReason2, usage2, calls, nextMax, true, false, err2
			}
		}
	}
	return nil, "", Usage{}, calls, cr.MaxTokens, false, false, err
}

func markLastCallOutcome(calls []CallRecord, outcome string) {
	if len(calls) > 0 {
		calls[len(calls)-1].Outcome = outcome
	}
}

func unwrapJSONEnvelope(body []byte) []byte {
	trimmed := bytes.TrimSpace(body)
	// Fallback for reasoning templates (e.g. Qwen/DeepSeek) that omit an opening <think> tag:
	// strip up through the first </think> before checking explicit <think>...</think> blocks,
	// guarded against JSON objects/arrays/fences whose values contain literal </think>.
	if !bytes.HasPrefix(trimmed, []byte("<think>")) &&
		!bytes.HasPrefix(trimmed, []byte("{")) &&
		!bytes.HasPrefix(trimmed, []byte("[")) &&
		!bytes.HasPrefix(trimmed, []byte("```")) {
		if idx := bytes.Index(trimmed, []byte("</think>")); idx >= 0 {
			trimmed = bytes.TrimSpace(trimmed[idx+len("</think>"):])
		}
	}
	for bytes.HasPrefix(trimmed, []byte("<think>")) {
		idx := bytes.Index(trimmed, []byte("</think>"))
		if idx < 0 {
			break
		}
		trimmed = bytes.TrimSpace(trimmed[idx+len("</think>"):])
	}
	trimmed = unwrapMarkdownJSONFence(trimmed)
	return trimmed
}

// UnwrapJSONEnvelope strips optional <think> reasoning prefixes and markdown JSON code fences.
func UnwrapJSONEnvelope(body []byte) []byte {
	return unwrapJSONEnvelope(body)
}

// decodeStructured validates strict single-value JSON without duplicate object keys or unknown fields (SEC-0038).
func decodeStructured(body []byte, expectRunID string) (*Response, error) {
	body = unwrapJSONEnvelope(body)
	if err := rejectDuplicateKeys(body); err != nil {
		return nil, fmt.Errorf("%w: ambiguous JSON: %v", ErrSchemaInvalid, err)
	}
	var out Response
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	// Reject any trailing JSON value or non-whitespace content after the first object.
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%w: trailing JSON content", ErrSchemaInvalid)
	}
	if err := ValidateOutput(&out, expectRunID); err != nil {
		return nil, err
	}
	return &out, nil
}

// rejectDuplicateKeys performs a streaming token scan over JSON objects to reject duplicate keys before decode.
func rejectDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	type frame struct {
		object    bool
		seen      map[string]struct{}
		nextIsKey bool
	}
	var stack []frame
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if len(stack) == 0 {
			// Push root container frame onto the scanner stack.
			if d, ok := tok.(json.Delim); ok {
				switch d {
				case '{':
					stack = append(stack, frame{object: true, seen: map[string]struct{}{}, nextIsKey: true})
				case '[':
					stack = append(stack, frame{object: false})
				}
			}
			continue
		}
		top := &stack[len(stack)-1]
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				top.nextIsKey = true
				stack = append(stack, frame{object: true, seen: map[string]struct{}{}, nextIsKey: true})
			case '[':
				top.nextIsKey = true
				stack = append(stack, frame{object: false})
			case '}', ']':
				stack = stack[:len(stack)-1]
			}
		case string:
			if top.object && top.nextIsKey {
				if _, dup := top.seen[t]; dup {
					return fmt.Errorf("duplicate object key %q", t)
				}
				top.seen[t] = struct{}{}
				top.nextIsKey = false
			} else {
				top.nextIsKey = true
			}
		default:
			top.nextIsKey = true
		}
	}
	if len(stack) != 0 {
		return errors.New("unbalanced JSON")
	}
	return nil
}

// retryableStatus reports whether status is eligible for transient backoff retries (429 and 5xx).
func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

// maxHTTPRequestsPerStructuredCall caps upstream HTTP requests across transient backoff,
// overflow self-healing, and schema repair retries within a single reviewStructuredMode call.
const maxHTTPRequestsPerStructuredCall = 4

// postBounded issues at most 3 attempts with linear/exponential backoff for retryable upstream failures.
func (a *OpenAIAdapter) postBounded(ctx context.Context, cr chatRequest, remaining *int) ([]byte, string, Usage, []CallRecord, error) {
	var calls []CallRecord
	var lastErr error
	for attempt := 0; attempt < 3 && *remaining > 0; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, "", Usage{}, calls, ctx.Err()
			case <-time.After(time.Duration(attempt) * time.Second):
			}
		}
		*remaining--
		body, finishReason, usage, rec, err := a.post(ctx, cr)
		if rec.ProviderID != "" {
			calls = append(calls, rec)
		}
		if err == nil {
			return body, finishReason, usage, calls, nil
		}
		lastErr = err
		var se *statusError
		if errors.As(err, &se) && retryableStatus(se.code) && !isRelayFormatError(se) {
			continue
		}
		return nil, "", Usage{}, calls, err
	}
	return nil, "", Usage{}, calls, lastErr
}

type statusError struct {
	code     int
	snapshot string
	rawBody  string
}

func (e *statusError) Error() string {
	if e.snapshot != "" {
		return fmt.Sprintf("provider: status %d: %s", e.code, e.snapshot)
	}
	return fmt.Sprintf("provider: status %d", e.code)
}

func (e *statusError) HTTPStatus() int {
	return e.code
}

func (e *statusError) bodyText() string {
	if e.rawBody != "" {
		return e.rawBody
	}
	return e.snapshot
}

func upstreamSnapshot(body []byte) string {
	return UpstreamSnapshot(body)
}

func boundedErrorBody(body []byte) string {
	const max = 8192
	if len(body) > max {
		return string(body[:max])
	}
	return string(body)
}

// post executes one HTTP POST /chat/completions call and records a CallRecord for every sent request.
func (a *OpenAIAdapter) post(ctx context.Context, cr chatRequest) ([]byte, string, Usage, CallRecord, error) {
	reqCtx, cancelTimeout := withAttemptTimeout(ctx)
	defer cancelTimeout()
	reqCtx, cancel := context.WithCancel(reqCtx)
	defer cancel()
	raw, err := json.Marshal(cr)
	if err != nil {
		return nil, "", Usage{}, CallRecord{}, err
	}
	endpoint, err := ChatCompletionsURL(a.Endpoint.BaseURL)
	if err != nil {
		return nil, "", Usage{}, CallRecord{}, err
	}
	httpReq, err := NewChatCompletionsHTTPRequest(reqCtx, endpoint, a.Endpoint.APIKey, raw)
	if err != nil {
		return nil, "", Usage{}, CallRecord{}, err
	}
	rec := CallRecord{
		ProviderID:      a.Endpoint.ProviderID,
		ModelName:       a.Endpoint.ModelName,
		SentAt:          now().UTC(),
		ReasoningEffort: cr.ReasoningEffort,
		MaxTokens:       cr.MaxTokens,
		Temperature:     cr.Temperature,
	}
	resp, err := a.Client.Inner.Do(httpReq)
	if err != nil {
		rec.Outcome = CallOutcomeError
		return nil, "", Usage{}, rec, err
	}
	defer resp.Body.Close()
	rec.HTTPStatus = resp.StatusCode
	if resp.StatusCode >= 200 && resp.StatusCode < 300 &&
		strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		content, finishReason, usage, detail, serr := readSSEChatCompletion(reqCtx, resp.Body, cancel, a.Endpoint)
		rec.Detail = detail
		if serr != nil {
			rec.Outcome = CallOutcomeError
			return nil, "", usage, rec, serr
		}
		rec.Outcome = CallOutcomeOK
		return content, finishReason, usage, rec, nil
	}
	body, err := ReadBoundedResponseBody(resp.Body)
	if err != nil {
		rec.Outcome = CallOutcomeError
		return nil, "", Usage{}, rec, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		rec.Outcome = CallOutcomeError
		return nil, "", Usage{}, rec, fmt.Errorf("%w: status %d: %s", ErrRejected, resp.StatusCode, upstreamSnapshot(body))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rec.Outcome = CallOutcomeError
		return nil, "", Usage{}, rec, &statusError{
			code:     resp.StatusCode,
			snapshot: upstreamSnapshot(body),
			rawBody:  boundedErrorBody(body),
		}
	}
	var cr2 chatResponse
	if err := json.Unmarshal(body, &cr2); err != nil {
		rec.Outcome = CallOutcomeError
		return nil, "", Usage{}, rec, fmt.Errorf("%w: %v", ErrSchemaInvalid, err)
	}
	detail := parseUsageDetail(cr2.Usage)
	rec.Detail = detail
	usage := Usage{}
	if detail != nil {
		if detail.InputTokens != nil {
			usage.InputTokens = *detail.InputTokens
		}
		if detail.OutputTokens != nil {
			usage.OutputTokens = *detail.OutputTokens
		}
	}
	if cr2.Error != nil {
		rec.Outcome = CallOutcomeError
		msg := cr2.Error.Message
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, "", Usage{}, rec, fmt.Errorf("provider: api error type=%s: %s", cr2.Error.Type, msg)
	}
	if len(cr2.Choices) == 0 {
		rec.Outcome = CallOutcomeError
		return nil, "", Usage{}, rec, fmt.Errorf("%w: empty choices", ErrSchemaInvalid)
	}
	content := cr2.Choices[0].Message.Content
	finishReason := cr2.Choices[0].FinishReason
	rec.Outcome = CallOutcomeOK
	return []byte(content), finishReason, usage, rec, nil
}
