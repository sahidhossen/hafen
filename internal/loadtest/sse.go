package loadtest

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// maxLineBytes bounds one SSE line. Chunks are small, but an error payload
// can carry a long message.
const maxLineBytes = 1 << 20

var errNoDone = errors.New("stream ended without [DONE]")

// streamChunk is the part of an OpenAI chat completion chunk the load
// tester reads. vLLM streams reasoning tokens in a separate delta field, and
// they count as output just like content. Errors arrive either as an
// OpenAI-style error object or, in older vLLM, as a chunk whose object is
// "error" with the message at the top level.
type streamChunk struct {
	Object  string `json:"object"`
	Message string `json:"message"`
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *struct {
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c streamChunk) hasText() bool {
	for _, ch := range c.Choices {
		if ch.Delta.Content != "" || ch.Delta.ReasoningContent != "" || ch.Delta.Reasoning != "" {
			return true
		}
	}
	return false
}

// streamStats is what readStream learns from one response stream.
type streamStats struct {
	contentChunks int
	usageTokens   int
	hasUsage      bool
}

// outputTokens prefers the server's usage count. Without it, each content
// chunk counts as one token, which is how vLLM streams.
func (s streamStats) outputTokens() int {
	if s.hasUsage {
		return s.usageTokens
	}
	return s.contentChunks
}

// readStream reads an OpenAI-style SSE stream until "data: [DONE]". It calls
// onFirstContent once, as soon as the first chunk with text is parsed.
// Comments, other SSE fields and blank lines are skipped. A data line that
// is not valid JSON, an error object, or a stream that ends without [DONE]
// fails the request.
func readStream(r io.Reader, onFirstContent func()) (streamStats, error) {
	var st streamStats
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxLineBytes)
	for sc.Scan() {
		data, ok := dataField(sc.Text())
		if !ok {
			continue
		}
		if data == "[DONE]" {
			return st, nil
		}
		var c streamChunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			return st, fmt.Errorf("decode chunk %q: %w", truncate(data, 80), err)
		}
		if c.Error != nil {
			return st, fmt.Errorf("server error in stream: %s", c.Error.Message)
		}
		if c.Object == "error" {
			return st, fmt.Errorf("server error in stream: %s", c.Message)
		}
		if c.Usage != nil {
			st.usageTokens = c.Usage.CompletionTokens
			st.hasUsage = true
		}
		if c.hasText() {
			st.contentChunks++
			if st.contentChunks == 1 && onFirstContent != nil {
				onFirstContent()
			}
		}
	}
	if err := sc.Err(); err != nil {
		return st, fmt.Errorf("read stream: %w", err)
	}
	return st, errNoDone
}

// dataField returns the value of an SSE "data:" line, without the single
// optional space after the colon.
func dataField(line string) (string, bool) {
	v, ok := strings.CutPrefix(line, "data:")
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(v, " "), true
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
