//go:build revieweval

// wiretap_sse.go streams text/event-stream responses through WireTapTransport in real time
// without blocking circuit breakers, while preserving trace capture and optional
// SyntheticOpsEvidenceID stripping on operational_context cases.
package evalharness

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"sync"
)

const maxSSEWireTapCaptureBytes = 512 * 1024

type sseWireTapBody struct {
	src      io.ReadCloser
	wc       *WireCaseContext
	trace    WireTurnTrace
	stripOps bool

	// Direct passthrough mode (!stripOps): zero buffering delay.
	captureBuf bytes.Buffer

	// Strip-ops mode (stripOps): streams reasoning chunks immediately and buffers
	// only the final JSON delta.content payload to strip SyntheticOpsEvidenceID.
	reader     *bufio.Reader
	outBuf     bytes.Buffer
	inJSON     bool
	sawNonWS   bool
	tagTail    string
	jsonBuf    strings.Builder
	tailUsage  json.RawMessage
	tailFinish *string
	eof        bool

	recordOnce sync.Once
}

func newSSEWireTapBody(src io.ReadCloser, wc *WireCaseContext, trace WireTurnTrace, stripOps bool) io.ReadCloser {
	b := &sseWireTapBody{
		src:      src,
		wc:       wc,
		trace:    trace,
		stripOps: stripOps,
	}
	if stripOps {
		b.reader = bufio.NewReaderSize(src, 16*1024)
	}
	return b
}

func (b *sseWireTapBody) appendCapture(data []byte) {
	if !b.wc.CaptureBodies || len(data) == 0 {
		return
	}
	rem := maxSSEWireTapCaptureBytes - b.captureBuf.Len()
	if rem <= 0 {
		return
	}
	if len(data) > rem {
		data = data[:rem]
	}
	_, _ = b.captureBuf.Write(data)
}

func (b *sseWireTapBody) finalizeTrace() {
	b.recordOnce.Do(func() {
		if b.wc.CaptureBodies {
			b.trace.RawResponseBody = b.captureBuf.String()
		}
		b.wc.appendTrace(b.trace)
	})
}

func (b *sseWireTapBody) Read(p []byte) (int, error) {
	if !b.stripOps {
		n, err := b.src.Read(p)
		if n > 0 {
			b.appendCapture(p[:n])
		}
		if err == io.EOF {
			b.finalizeTrace()
		}
		return n, err
	}
	return b.readStripOps(p)
}

func (b *sseWireTapBody) Close() error {
	err := b.src.Close()
	b.finalizeTrace()
	return err
}

func (b *sseWireTapBody) readStripOps(p []byte) (int, error) {
	for b.outBuf.Len() == 0 {
		if b.eof {
			b.finalizeTrace()
			return 0, io.EOF
		}
		line, err := b.reader.ReadBytes('\n')
		if len(line) > 0 {
			b.appendCapture(line)
			b.processSSELine(line)
		}
		if err != nil {
			b.flushBufferedJSON()
			b.eof = true
			if err != io.EOF {
				b.finalizeTrace()
				if b.outBuf.Len() > 0 {
					return b.outBuf.Read(p)
				}
				return 0, err
			}
		}
	}
	return b.outBuf.Read(p)
}

type sseWireChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content,omitempty"`
			ReasoningContent string `json:"reasoning_content,omitempty"`
			Reasoning        string `json:"reasoning,omitempty"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason,omitempty"`
	} `json:"choices,omitempty"`
	Error json.RawMessage `json:"error,omitempty"`
	Usage json.RawMessage `json:"usage,omitempty"`
}

func (b *sseWireTapBody) processSSELine(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		if !b.inJSON {
			_, _ = b.outBuf.Write(line)
		}
		return
	}
	payload := bytes.TrimSpace(trimmed[len("data:"):])
	if bytes.Equal(payload, []byte("[DONE]")) {
		b.flushBufferedJSON()
		_, _ = b.outBuf.WriteString("data: [DONE]\n\n")
		b.eof = true
		return
	}
	var chunk sseWireChunk
	if json.Unmarshal(payload, &chunk) != nil {
		if !b.inJSON {
			_, _ = b.outBuf.Write(line)
		}
		return
	}
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		b.flushBufferedJSON()
		_, _ = b.outBuf.Write(line)
		return
	}
	if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
		b.tailUsage = append(b.tailUsage[:0], chunk.Usage...)
	}
	if len(chunk.Choices) == 0 {
		if !b.inJSON {
			_, _ = b.outBuf.Write(line)
		}
		return
	}
	ch := chunk.Choices[0]
	if ch.FinishReason != nil && *ch.FinishReason != "" {
		fr := *ch.FinishReason
		b.tailFinish = &fr
	}
	content := ch.Delta.Content
	if !b.inJSON {
		if content == "" {
			// Pure reasoning_content / metadata chunk: pass through immediately.
			_, _ = b.outBuf.Write(line)
			return
		}
		// Match </think> even when split across consecutive delta.content chunks.
		combined := b.tagTail + content
		if idx := strings.Index(combined, "</think>"); idx >= 0 {
			endInContent := idx + len("</think>") - len(b.tagTail)
			if endInContent > 0 {
				b.emitContentChunk(content[:endInContent])
			}
			b.inJSON = true
			b.sawNonWS = true
			b.tagTail = ""
			if endInContent < len(content) {
				b.jsonBuf.WriteString(content[max(0, endInContent):])
			}
			return
		}
		// Only classify leading '{' or '```' as JSON start at the very beginning of content
		// (when no inline <think> / prefixless reasoning prose has started).
		if !b.sawNonWS {
			trimmedContent := strings.TrimSpace(content)
			if trimmedContent != "" {
				b.sawNonWS = true
				if strings.HasPrefix(trimmedContent, "{") || strings.HasPrefix(trimmedContent, "```") {
					b.inJSON = true
					b.tagTail = ""
					b.jsonBuf.WriteString(content)
					return
				}
			}
		}
		// Still inside reasoning prose: pass through immediately for real-time loop detection
		// and retain up to 8 trailing bytes to detect split </think> boundaries.
		if len(combined) > 8 {
			b.tagTail = combined[len(combined)-8:]
		} else {
			b.tagTail = combined
		}
		_, _ = b.outBuf.Write(line)
		return
	}
	if content != "" {
		b.jsonBuf.WriteString(content)
	}
}

func (b *sseWireTapBody) emitContentChunk(content string) {
	frame, err := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{"delta": map[string]any{"content": content}},
		},
	})
	if err != nil {
		return
	}
	_, _ = b.outBuf.WriteString("data: ")
	_, _ = b.outBuf.Write(frame)
	_, _ = b.outBuf.WriteString("\n\n")
}

func (b *sseWireTapBody) flushBufferedJSON() {
	if !b.inJSON {
		return
	}
	rawJSON := b.jsonBuf.String()
	b.jsonBuf.Reset()
	b.inJSON = false
	if rawJSON != "" {
		if stripped, changed := StripSyntheticOpsContent(rawJSON); changed {
			rawJSON = stripped
			b.trace.OpsStripped = true
		}
		choice := map[string]any{
			"delta": map[string]any{"content": rawJSON},
		}
		if b.tailFinish != nil {
			choice["finish_reason"] = *b.tailFinish
		}
		frameObj := map[string]any{
			"choices": []map[string]any{choice},
		}
		if len(b.tailUsage) > 0 {
			frameObj["usage"] = b.tailUsage
		}
		if encoded, err := json.Marshal(frameObj); err == nil {
			_, _ = b.outBuf.WriteString("data: ")
			_, _ = b.outBuf.Write(encoded)
			_, _ = b.outBuf.WriteString("\n\n")
		}
		b.tailFinish = nil
		b.tailUsage = nil
		return
	}
	if b.tailFinish != nil || len(b.tailUsage) > 0 {
		frameObj := map[string]any{}
		if b.tailFinish != nil {
			frameObj["choices"] = []map[string]any{{"delta": map[string]any{}, "finish_reason": *b.tailFinish}}
		}
		if len(b.tailUsage) > 0 {
			frameObj["usage"] = b.tailUsage
		}
		if encoded, err := json.Marshal(frameObj); err == nil {
			_, _ = b.outBuf.WriteString("data: ")
			_, _ = b.outBuf.Write(encoded)
			_, _ = b.outBuf.WriteString("\n\n")
		}
		b.tailFinish = nil
		b.tailUsage = nil
	}
}
