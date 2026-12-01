package router

import (
	"bytes"
	"encoding/json"
	"strings"
)

// maxTTFTScanBytes bounds how much of a streamed response is scanned for the
// first token. A stream whose first token is not within it is timed at its
// first byte instead.
const maxTTFTScanBytes = 64 << 10

// sseTokenScanner finds the first server-sent event of an OpenAI-compatible
// stream that carries generated output. vLLM sends the assistant role in a
// chunk of its own, possibly before prefill finishes, so the first byte of a
// stream is not its first token.
type sseTokenScanner struct {
	left    int
	partial []byte
	data    []byte
}

func newSSETokenScanner(limit int) *sseTokenScanner {
	return &sseTokenScanner{left: limit}
}

// feed scans the next bytes of the stream. found reports that an event with
// generated output ended within b; exhausted that the scan limit is reached
// without one, after which feed must not be called again.
func (s *sseTokenScanner) feed(b []byte) (found, exhausted bool) {
	if len(b) > s.left {
		b = b[:s.left]
	}
	s.left -= len(b)
	s.partial = append(s.partial, b...)
	// The SSE spec also allows a lone \r as a line ending; vLLM and other
	// OpenAI-compatible servers end lines with \n, so only \n and \r\n are
	// handled.
	for {
		i := bytes.IndexByte(s.partial, '\n')
		if i < 0 {
			break
		}
		line := bytes.TrimSuffix(s.partial[:i], []byte("\r"))
		s.partial = s.partial[i+1:]
		if s.line(line) {
			return true, false
		}
	}
	return false, s.left == 0
}

// line handles one line of the stream and reports whether it ended an event
// with generated output.
func (s *sseTokenScanner) line(line []byte) bool {
	if len(line) == 0 {
		data := s.data
		s.data = s.data[:0]
		return hasGeneratedOutput(data)
	}
	if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
		if len(s.data) > 0 {
			s.data = append(s.data, '\n')
		}
		s.data = append(s.data, bytes.TrimPrefix(v, []byte(" "))...)
	}
	return false
}

type streamChunk struct {
	Choices []struct {
		// Text is set by the completions API.
		Text  string `json:"text"`
		Delta struct {
			Content          string          `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			Reasoning        string          `json:"reasoning"`
			ToolCalls        json.RawMessage `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
}

// hasGeneratedOutput reports whether one event's data is a chat or completion
// chunk with non-empty content, reasoning, tool calls or text.
func hasGeneratedOutput(data []byte) bool {
	if len(data) == 0 || bytes.Equal(data, []byte("[DONE]")) {
		return false
	}
	var c streamChunk
	if err := json.Unmarshal(data, &c); err != nil {
		return false
	}
	for _, ch := range c.Choices {
		d := ch.Delta
		calls := strings.TrimSpace(string(d.ToolCalls))
		if ch.Text != "" || d.Content != "" || d.ReasoningContent != "" || d.Reasoning != "" ||
			(calls != "" && calls != "null" && calls != "[]") {
			return true
		}
	}
	return false
}
