package router

import (
	"strings"
	"testing"
)

func TestSSETokenScanner(t *testing.T) {
	tests := []struct {
		name   string
		writes []string
		limit  int
		found  int // index of the write that finds a token, -1 for none
		capped bool
	}{
		{
			name:   "role then chat content",
			writes: []string{roleChunk, contentChunk},
			found:  1,
		},
		{
			name:   "completions text",
			writes: []string{`data: {"choices":[{"text":"Hi"}]}` + "\n\n"},
			found:  0,
		},
		{
			name:   "reasoning content",
			writes: []string{`data: {"choices":[{"delta":{"reasoning_content":"hmm"}}]}` + "\n\n"},
			found:  0,
		},
		{
			name:   "tool call",
			writes: []string{`data: {"choices":[{"delta":{"tool_calls":[{"index":0}]}}]}` + "\n\n"},
			found:  0,
		},
		{
			name:   "event split across writes with CRLF",
			writes: []string{`data: {"choices":[{"delta":`, `{"content":"Hi"}}]}` + "\r\n", "\r\n"},
			found:  2,
		},
		{
			name:   "data over several lines",
			writes: []string{"data: {\"choices\":\ndata: [{\"text\":\"Hi\"}]}\n\n"},
			found:  0,
		},
		{
			name:   "no output",
			writes: []string{roleChunk, `data: {"choices":[{"delta":{"tool_calls":null}}]}` + "\n\n", ": comment\n\n", "data: [DONE]\n\n"},
			found:  -1,
		},
		{
			name:   "event not ended",
			writes: []string{`data: {"choices":[{"text":"Hi"}]}` + "\n"},
			found:  -1,
		},
		{
			name:   "content past the limit",
			writes: []string{roleChunk, contentChunk},
			limit:  len(roleChunk) + 5,
			found:  -1,
			capped: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit := tt.limit
			if limit == 0 {
				limit = maxTTFTScanBytes
			}
			s := newSSETokenScanner(limit)
			found, capped := -1, false
			for i, w := range tt.writes {
				f, exhausted := s.feed([]byte(w))
				if f {
					found = i
					break
				}
				if exhausted {
					capped = true
					break
				}
			}
			if found != tt.found || capped != tt.capped {
				t.Fatalf("found at write %d, capped %v; want %d, %v", found, capped, tt.found, tt.capped)
			}
		})
	}
}

func TestSSETokenScannerBoundsMemory(t *testing.T) {
	s := newSSETokenScanner(1024)
	// One endless line must not grow the buffer past the limit.
	for range 100 {
		if _, exhausted := s.feed([]byte(strings.Repeat("x", 100))); exhausted {
			break
		}
	}
	if len(s.partial) > 1024 {
		t.Fatalf("buffered %d bytes, want at most 1024", len(s.partial))
	}
}
