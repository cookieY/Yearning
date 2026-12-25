//go:build revieweval

// wiretap.go provides a concurrency-safe http.RoundTripper for operational_context injection,
// synthetic evidence_id stripping, and per-turn canonical request/response hashing.
package evalharness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
)

// SyntheticOpsEvidenceID matches paper/blind200_gen/run_blind200_gen.py.
const SyntheticOpsEvidenceID = "00000000-0000-4000-8000-000000000999"

type wireContextKey struct{}

// WireTurnTrace captures one outbound/inbound LLM HTTP exchange for parity diffing and auditing.
type WireTurnTrace struct {
	Turn             int    `json:"turn"`
	RawRequestSHA256 string `json:"raw_request_sha256"`
	NormReqSHA256    string `json:"norm_request_sha256"`
	NormRequestJSON  string `json:"norm_request_json,omitempty"`
	StatusCode       int    `json:"status_code"`
	RawResponseBody  string `json:"raw_response_body,omitempty"`
	OpsInjected      bool   `json:"ops_injected"`
	OpsStripped      bool   `json:"ops_stripped"`
}

// WireCaseContext carries per-case operational_context and collects Turn 1..N traces safely across goroutines.
type WireCaseContext struct {
	CaseID             string
	OperationalContext map[string]any
	CaptureBodies      bool

	mu     sync.Mutex
	traces []WireTurnTrace
}

// WithWireCaseContext binds a WireCaseContext into ctx.
func WithWireCaseContext(ctx context.Context, wc *WireCaseContext) context.Context {
	return context.WithValue(ctx, wireContextKey{}, wc)
}

func wireCaseContextFromContext(ctx context.Context) *WireCaseContext {
	if ctx == nil {
		return nil
	}
	wc, _ := ctx.Value(wireContextKey{}).(*WireCaseContext)
	return wc
}

// Traces returns a snapshot of recorded HTTP turns.
func (w *WireCaseContext) Traces() []WireTurnTrace {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]WireTurnTrace(nil), w.traces...)
}

func (w *WireCaseContext) appendTrace(tr WireTurnTrace) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	tr.Turn = len(w.traces) + 1
	w.traces = append(w.traces, tr)
}

// WireTapTransport wraps an http.RoundTripper with per-context ops injection/stripping and trace capture.
type WireTapTransport struct {
	Base http.RoundTripper
}

func (t *WireTapTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.Base
	if base == nil {
		return nil, errors.New("evalharness: WireTapTransport.Base is required")
	}
	wc := wireCaseContextFromContext(req.Context())
	if wc == nil || req.Body == nil || !strings.HasSuffix(req.URL.Path, "/chat/completions") {
		return base.RoundTrip(req)
	}

	rawReq, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	outBody := rawReq
	opsInjected := false
	if len(wc.OperationalContext) > 0 {
		var payload map[string]any
		if json.Unmarshal(rawReq, &payload) == nil {
			if msgs, ok := payload["messages"].([]any); ok {
				if injectOpsIntoMessages(msgs, wc.OperationalContext) {
					payload["messages"] = msgs
					if encoded, merr := json.Marshal(payload); merr == nil {
						outBody = encoded
						opsInjected = true
					}
				}
			}
		}
	}

	cloned := req.Clone(req.Context())
	cloned.Body = io.NopCloser(bytes.NewReader(outBody))
	cloned.ContentLength = int64(len(outBody))

	rawSum := sha256.Sum256(outBody)
	normBytes := NormalizeWireJSONForParity(outBody)
	normSum := sha256.Sum256(normBytes)

	trace := WireTurnTrace{
		RawRequestSHA256: hex.EncodeToString(rawSum[:]),
		NormReqSHA256:    hex.EncodeToString(normSum[:]),
		OpsInjected:      opsInjected,
	}
	if wc.CaptureBodies {
		trace.NormRequestJSON = string(normBytes)
	}

	resp, rerr := base.RoundTrip(cloned)
	if rerr != nil {
		wc.appendTrace(trace)
		return nil, rerr
	}
	trace.StatusCode = resp.StatusCode
	if resp.StatusCode >= 200 && resp.StatusCode < 300 &&
		strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		resp.Body = newSSEWireTapBody(resp.Body, wc, trace, len(wc.OperationalContext) > 0)
		resp.ContentLength = -1
		return resp, nil
	}
	rawResp, berr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if berr != nil {
		wc.appendTrace(trace)
		return nil, berr
	}
	if wc.CaptureBodies {
		trace.RawResponseBody = string(rawResp)
	}

	respBytes := rawResp
	if len(wc.OperationalContext) > 0 && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if stripped, changed := stripSyntheticOpsFromCompletionBody(rawResp); changed {
			respBytes = stripped
			trace.OpsStripped = true
		}
	}
	wc.appendTrace(trace)

	resp.Body = io.NopCloser(bytes.NewReader(respBytes))
	resp.ContentLength = int64(len(respBytes))
	return resp, nil
}

func injectOpsIntoMessages(messages []any, opsCtx map[string]any) bool {
	schemaVer := any(2)
	if v, ok := opsCtx["fact_schema_version"]; ok {
		schemaVer = v
	}
	evEntry := map[string]any{
		"evidence_id":         SyntheticOpsEvidenceID,
		"source_kind":         "operational_context",
		"fact_schema_version": schemaVer,
		"operational_context": opsCtx,
	}
	for i := len(messages) - 1; i >= 0; i-- {
		m, ok := messages[i].(map[string]any)
		if !ok || m["role"] != "user" {
			continue
		}
		c, ok := m["content"].(string)
		if !ok {
			continue
		}
		idx := strings.Index(c, "{")
		if idx < 0 {
			continue
		}
		prefix := c[:idx]
		var payload map[string]any
		if json.Unmarshal([]byte(c[idx:]), &payload) != nil || payload == nil {
			continue
		}
		ne, _ := payload["normalized_evidence"].([]any)
		filtered := make([]any, 0, len(ne)+1)
		for _, item := range ne {
			if im, ok := item.(map[string]any); ok && im["evidence_id"] == SyntheticOpsEvidenceID {
				continue
			}
			filtered = append(filtered, item)
		}
		filtered = append(filtered, evEntry)
		payload["normalized_evidence"] = filtered
		// Note: json.Marshal reorders map keys and escapes HTML chars (<>&), differing in raw bytes from the Python proxy
		// (semantically identical JSON; affects only the 12 operational_context cases).
		encoded, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		m["content"] = prefix + string(encoded)
		return true
	}
	return false
}

func stripSyntheticOpsFromCompletionBody(rawResp []byte) ([]byte, bool) {
	var body map[string]any
	if err := json.Unmarshal(rawResp, &body); err != nil {
		return rawResp, false
	}
	choices, ok := body["choices"].([]any)
	if !ok || len(choices) == 0 {
		return rawResp, false
	}
	changedAny := false
	for _, ch := range choices {
		chMap, ok := ch.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := chMap["message"].(map[string]any)
		if !ok {
			continue
		}
		content, ok := msg["content"].(string)
		if !ok || !strings.Contains(content, SyntheticOpsEvidenceID) {
			continue
		}
		stripped, changed := StripSyntheticOpsContent(content)
		if changed {
			msg["content"] = stripped
			changedAny = true
		}
	}
	if !changedAny {
		return rawResp, false
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return rawResp, false
	}
	return encoded, true
}

// StripSyntheticOpsContent removes SyntheticOpsEvidenceID from assistant JSON evidence_ids.
func StripSyntheticOpsContent(rawContent string) (string, bool) {
	prefix := ""
	jsonText := rawContent
	if idx := strings.Index(rawContent, "</think>"); idx >= 0 {
		prefix = rawContent[:idx+len("</think>")] + "\n"
		jsonText = strings.TrimSpace(rawContent[idx+len("</think>"):])
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonText), &parsed); err != nil || parsed == nil {
		return rawContent, false
	}
	modified := false
	stripList := func(holder map[string]any) bool {
		rawIDs, ok := holder["evidence_ids"].([]any)
		if !ok {
			return false
		}
		kept := make([]any, 0, len(rawIDs))
		removed := false
		for _, id := range rawIDs {
			if s, ok := id.(string); ok && s == SyntheticOpsEvidenceID {
				removed = true
				continue
			}
			kept = append(kept, id)
		}
		if !removed {
			return false
		}
		holder["evidence_ids"] = kept
		if len(kept) == 0 {
			holder["fact_basis"] = "model_only"
		}
		return true
	}
	if findings, ok := parsed["findings"].([]any); ok {
		for _, f := range findings {
			if fm, ok := f.(map[string]any); ok && stripList(fm) {
				modified = true
			}
		}
	}
	if rawIDs, ok := parsed["evidence_ids"].([]any); ok {
		kept := make([]any, 0, len(rawIDs))
		removed := false
		for _, id := range rawIDs {
			if s, ok := id.(string); ok && s == SyntheticOpsEvidenceID {
				removed = true
				continue
			}
			kept = append(kept, id)
		}
		if removed {
			parsed["evidence_ids"] = kept
			modified = true
		}
	}
	if !modified {
		return rawContent, false
	}
	encoded, err := json.Marshal(parsed)
	if err != nil {
		return rawContent, false
	}
	return prefix + string(encoded), true
}

var uuidRe = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// NormalizeWireJSONForParity canonicalizes JSON key ordering and replaces dynamic UUIDs
// (preserving SyntheticOpsEvidenceID) with deterministic positional placeholders.
func NormalizeWireJSONForParity(raw []byte) []byte {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	seen := map[string]string{}
	idx := 0
	return uuidRe.ReplaceAllFunc(canonical, func(m []byte) []byte {
		s := string(m)
		if s == SyntheticOpsEvidenceID {
			return m
		}
		if rep, ok := seen[s]; ok {
			return []byte(rep)
		}
		idx++
		rep := "<UUID_" + string(rune('0'+idx%10)) + ">"
		if idx >= 10 {
			rep = "<UUID_" + itoa(idx) + ">"
		}
		seen[s] = rep
		return []byte(rep)
	})
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
