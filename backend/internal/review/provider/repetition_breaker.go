// repetition_breaker.go implements SSE chat-completion streaming and a low-overhead
// repetition loop circuit breaker that aborts pathological model looping early and
// releases upstream inference slots immediately.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/cookieY/YearningX/backend/internal/review/promptprofile"
	"go.uber.org/zap"
)

const (
	repetitionMinPatternBytes    = 32
	repetitionMaxPatternBytes    = 256
	repetitionMinConsecutive     = 6
	repetitionTailWindowBytes    = 4096
	repetitionCheckStrideBytes   = 64
	repetitionThinkCollapseBytes = 12000
	repetitionCollapseBlockBytes = 32
	repetitionCollapseMaxUnique  = 31 // < 25% unique across 128 x 32-byte blocks in 4096 bytes
)

// useStreamLoopBreaker reports whether OpenAIAdapter should enable SSE streaming
// with repetition loop circuit breaking for ep.
// Explicit endpoint config wins; otherwise defaults to true for "san" and false for "default".
func useStreamLoopBreaker(ep Endpoint) bool {
	if ep.Configuration != nil {
		if b, ok := ep.Configuration[ConfigKeyEnableStreamLoopBreaker].(bool); ok {
			return b
		}
	}
	return ep.EffectivePromptProfile() == promptprofile.ProfileSAN
}

type repetitionDetector struct {
	channel     string
	tail        []byte
	totalBytes  int
	sinceCheck  int
	sawNonWS    bool
	closedThink bool
}

func newRepetitionDetector(channel string) *repetitionDetector {
	return &repetitionDetector{
		channel: channel,
		tail:    make([]byte, 0, repetitionTailWindowBytes+256),
	}
}

// Feed appends a streamed text delta and reports whether pathological repetition
// has been detected. Normal long <think> reasoning without heavy repetition never trips.
func (d *repetitionDetector) Feed(chunk string) (bool, string) {
	if len(chunk) == 0 {
		return false, ""
	}
	d.totalBytes += len(chunk)
	d.sinceCheck += len(chunk)
	d.tail = append(d.tail, chunk...)
	if len(d.tail) > repetitionTailWindowBytes {
		excess := len(d.tail) - repetitionTailWindowBytes
		copy(d.tail, d.tail[excess:])
		d.tail = d.tail[:repetitionTailWindowBytes]
	}
	if d.channel == "content" && !d.sawNonWS {
		for i := 0; i < len(chunk); i++ {
			switch chunk[i] {
			case ' ', '\t', '\n', '\r':
				continue
			default:
				d.sawNonWS = true
				if chunk[i] == '{' || chunk[i] == '[' || chunk[i] == '`' {
					// Pure JSON or fenced JSON content (reasoning delivered separately via reasoning_content):
					// disable think-collapse heuristic so large multi-finding JSON never false-trips.
					d.closedThink = true
				}
			}
			break
		}
	}
	if d.channel == "content" && !d.closedThink && bytes.Contains(d.tail, []byte("</think>")) {
		d.closedThink = true
	}
	if d.sinceCheck < repetitionCheckStrideBytes && len(chunk) < repetitionMinPatternBytes {
		return false, ""
	}
	d.sinceCheck = 0

	if reason, ok := detectConsecutiveRepeat(d.tail); ok {
		return true, reason
	}
	if (d.channel == "reasoning" || !d.closedThink) &&
		d.totalBytes >= repetitionThinkCollapseBytes &&
		len(d.tail) >= repetitionTailWindowBytes {
		if reason, ok := detectThinkEntropyCollapse(d.tail, d.totalBytes); ok {
			return true, reason
		}
	}
	return false, ""
}

// detectConsecutiveRepeat checks whether tail ends with any window of length L
// (32..256 bytes) repeated consecutively >= 6 times.
func detectConsecutiveRepeat(tail []byte) (string, bool) {
	n := len(tail)
	maxL := n / repetitionMinConsecutive
	if maxL < repetitionMinPatternBytes {
		return "", false
	}
	if maxL > repetitionMaxPatternBytes {
		maxL = repetitionMaxPatternBytes
	}
	b0, b1, b2, b3 := tail[n-4], tail[n-3], tail[n-2], tail[n-1]
	for l := repetitionMinPatternBytes; l <= maxL; l++ {
		if tail[n-l-4] != b0 || tail[n-l-3] != b1 || tail[n-l-2] != b2 || tail[n-l-1] != b3 {
			continue
		}
		span := l * repetitionMinConsecutive
		if bytes.Equal(tail[n-span:n-l], tail[n-span+l:n]) {
			return fmt.Sprintf("consecutive_repeat_len=%d_x%d", l, repetitionMinConsecutive), true
		}
	}
	return "", false
}

// detectThinkEntropyCollapse catches near-duplicate runaway reasoning loops
// where >= 75% of 32-byte blocks in the trailing 4 KiB are repeated.
func detectThinkEntropyCollapse(tail []byte, totalBytes int) (string, bool) {
	if len(tail) < repetitionTailWindowBytes {
		return "", false
	}
	win := tail[len(tail)-repetitionTailWindowBytes:]
	blocks := repetitionTailWindowBytes / repetitionCollapseBlockBytes
	seen := make(map[[repetitionCollapseBlockBytes]byte]struct{}, blocks)
	var key [repetitionCollapseBlockBytes]byte
	for off := 0; off < repetitionTailWindowBytes; off += repetitionCollapseBlockBytes {
		copy(key[:], win[off:off+repetitionCollapseBlockBytes])
		seen[key] = struct{}{}
	}
	if len(seen) <= repetitionCollapseMaxUnique {
		return fmt.Sprintf("think_collapse_unique=%d_of_%d_bytes=%d", len(seen), blocks, totalBytes), true
	}
	return "", false
}

type sseChatChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Type    string `json:"type"`
		Code    any    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Usage json.RawMessage `json:"usage,omitempty"`
}

type sseStreamAccumulator struct {
	ep           Endpoint
	cancelStream context.CancelFunc
	contentDet   *repetitionDetector
	reasoningDet *repetitionDetector
	contentBuf   bytes.Buffer
	finishReason string
	rawUsage     json.RawMessage
	sawAnyChunk  bool
}

func (a *sseStreamAccumulator) feedChannel(det *repetitionDetector, delta string) error {
	tripped, reason := det.Feed(delta)
	if !tripped {
		return nil
	}
	if a.cancelStream != nil {
		a.cancelStream()
	}
	zap.L().Warn("provider_repetition_loop_aborted",
		zap.String("provider_id", a.ep.ProviderID),
		zap.String("model_name", a.ep.ModelName),
		zap.String("channel", det.channel),
		zap.String("reason", reason),
		zap.Int("accumulated_bytes", det.totalBytes))
	return fmt.Errorf("%w: channel=%s %s", ErrRepetitionLoopAborted, det.channel, reason)
}

func (a *sseStreamAccumulator) consumePayload(payload []byte) error {
	var chunk sseChatChunk
	if uerr := json.Unmarshal(payload, &chunk); uerr != nil {
		return fmt.Errorf("%w: invalid sse chunk: %v", ErrSchemaInvalid, uerr)
	}
	a.sawAnyChunk = true
	if chunk.Error != nil {
		msg := chunk.Error.Message
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("provider: api error type=%s: %s", chunk.Error.Type, msg)
	}
	if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
		a.rawUsage = append(a.rawUsage[:0], chunk.Usage...)
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	ch := chunk.Choices[0]
	if ch.FinishReason != nil && *ch.FinishReason != "" {
		a.finishReason = *ch.FinishReason
	}
	reasoningDelta := ch.Delta.ReasoningContent
	if reasoningDelta == "" {
		reasoningDelta = ch.Delta.Reasoning
	}
	if reasoningDelta != "" {
		if err := a.feedChannel(a.reasoningDet, reasoningDelta); err != nil {
			return err
		}
	}
	if ch.Delta.Content != "" {
		a.contentBuf.WriteString(ch.Delta.Content)
		if err := a.feedChannel(a.contentDet, ch.Delta.Content); err != nil {
			return err
		}
	}
	return nil
}

func readSSEChatCompletion(
	ctx context.Context,
	body io.Reader,
	cancelStream context.CancelFunc,
	ep Endpoint,
) ([]byte, string, Usage, *UsageDetail, error) {
	reader := bufio.NewReaderSize(io.LimitReader(body, MaxResponseByte+1), 16*1024)
	acc := &sseStreamAccumulator{
		ep:           ep,
		cancelStream: cancelStream,
		contentDet:   newRepetitionDetector("content"),
		reasoningDet: newRepetitionDetector("reasoning"),
	}

	totalRead := 0
	for {
		line, err := reader.ReadBytes('\n')
		totalRead += len(line)
		if totalRead > MaxResponseByte {
			return nil, "", Usage{}, nil, errors.New("provider: response exceeds 4MiB")
		}
		trimmed := bytes.TrimSpace(line)
		if bytes.HasPrefix(trimmed, []byte("data:")) {
			payload := bytes.TrimSpace(trimmed[len("data:"):])
			if bytes.Equal(payload, []byte("[DONE]")) {
				break
			}
			if len(payload) > 0 {
				if perr := acc.consumePayload(payload); perr != nil {
					detail, usage := parseSSEUsage(acc.rawUsage)
					return nil, "", usage, detail, perr
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", Usage{}, nil, ctx.Err()
			}
			return nil, "", Usage{}, nil, err
		}
	}

	detail, usage := parseSSEUsage(acc.rawUsage)
	if !acc.sawAnyChunk && acc.contentBuf.Len() == 0 {
		return nil, "", usage, detail, fmt.Errorf("%w: empty sse stream", ErrSchemaInvalid)
	}
	return acc.contentBuf.Bytes(), acc.finishReason, usage, detail, nil
}

func parseSSEUsage(raw json.RawMessage) (*UsageDetail, Usage) {
	detail := parseUsageDetail(raw)
	usage := Usage{}
	if detail != nil {
		if detail.InputTokens != nil {
			usage.InputTokens = *detail.InputTokens
		}
		if detail.OutputTokens != nil {
			usage.OutputTokens = *detail.OutputTokens
		}
	}
	return detail, usage
}
