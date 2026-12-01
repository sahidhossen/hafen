package loadtest

import (
	"errors"
	"strings"
	"testing"
)

func TestReadStream(t *testing.T) {
	const (
		role    = `data: {"choices":[{"delta":{"role":"assistant"}}]}`
		hello   = `data: {"choices":[{"delta":{"content":"hello"}}]}`
		world   = `data: {"choices":[{"delta":{"content":" world"}}]}`
		finish  = `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`
		usage   = `data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":7,"total_tokens":10}}`
		done    = `data: [DONE]`
		comment = `: keep-alive`
	)
	tests := []struct {
		name       string
		lines      []string
		wantChunks int
		wantTokens int
		wantUsage  bool
		wantFirst  int
		wantErr    string
	}{
		{
			name:       "usage overrides the chunk count",
			lines:      []string{role, "", hello, "", world, "", finish, "", usage, "", done, ""},
			wantChunks: 2, wantTokens: 7, wantUsage: true, wantFirst: 1,
		},
		{
			name:       "missing usage falls back to content chunks",
			lines:      []string{role, hello, world, finish, done},
			wantChunks: 2, wantTokens: 2, wantFirst: 1,
		},
		{
			name:       "data without a space after the colon",
			lines:      []string{`data:{"choices":[{"delta":{"content":"x"}}]}`, done},
			wantChunks: 1, wantTokens: 1, wantFirst: 1,
		},
		{
			name: "comments, other fields and blank lines are skipped",
			lines: []string{
				comment, "event: message", "id: 1", "retry: 100", "", hello, "",
				"not an sse line", done,
			},
			wantChunks: 1, wantTokens: 1, wantFirst: 1,
		},
		{
			name: "reasoning tokens count as output",
			lines: []string{
				`data: {"choices":[{"delta":{"reasoning_content":"hmm"}}]}`,
				`data: {"choices":[{"delta":{"reasoning":"ok"}}]}`,
				hello, done,
			},
			wantChunks: 3, wantTokens: 3, wantFirst: 1,
		},
		{
			name:  "no content",
			lines: []string{role, finish, done},
		},
		{
			name:       "lines after done are ignored",
			lines:      []string{hello, done, `data: {not json`},
			wantChunks: 1, wantTokens: 1, wantFirst: 1,
		},
		{
			name:       "malformed json fails",
			lines:      []string{hello, `data: {"choices":[`, done},
			wantChunks: 1, wantTokens: 1, wantFirst: 1,
			wantErr: "decode chunk",
		},
		{
			name:    "error object fails",
			lines:   []string{`data: {"error":{"message":"out of memory"}}`, done},
			wantErr: "out of memory",
		},
		{
			name: "older vllm error chunk fails",
			lines: []string{
				hello,
				`data: {"object":"error","message":"engine dead","type":"InternalServerError","code":500}`,
				done,
			},
			wantChunks: 1, wantTokens: 1, wantFirst: 1,
			wantErr: "engine dead",
		},
		{
			name:       "stream cut before done fails",
			lines:      []string{hello, world},
			wantChunks: 2, wantTokens: 2, wantFirst: 1,
			wantErr: errNoDone.Error(),
		},
		{
			name:    "empty body fails",
			wantErr: errNoDone.Error(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := 0
			st, err := readStream(strings.NewReader(strings.Join(tt.lines, "\n")), func() { first++ })
			if tt.wantErr == "" && err != nil {
				t.Fatalf("readStream() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("readStream() error = %v, want one containing %q", err, tt.wantErr)
			}
			if st.contentChunks != tt.wantChunks || st.outputTokens() != tt.wantTokens || st.hasUsage != tt.wantUsage {
				t.Errorf("stats = %d chunks, %d tokens, usage %v; want %d, %d, %v",
					st.contentChunks, st.outputTokens(), st.hasUsage, tt.wantChunks, tt.wantTokens, tt.wantUsage)
			}
			if first != tt.wantFirst {
				t.Errorf("onFirstContent called %d times, want %d", first, tt.wantFirst)
			}
		})
	}
}

func TestReadStreamLineTooLong(t *testing.T) {
	line := "data: " + strings.Repeat("x", maxLineBytes+1)
	_, err := readStream(strings.NewReader(line), nil)
	if err == nil || errors.Is(err, errNoDone) {
		t.Fatalf("readStream() error = %v, want a read error", err)
	}
}

func TestDataField(t *testing.T) {
	tests := []struct {
		line string
		want string
		ok   bool
	}{
		{line: "data: x", want: "x", ok: true},
		{line: "data:x", want: "x", ok: true},
		{line: "data:  x", want: " x", ok: true},
		{line: "data:", want: "", ok: true},
		{line: ": data: x"},
		{line: "event: data"},
		{line: ""},
	}
	for _, tt := range tests {
		got, ok := dataField(tt.line)
		if got != tt.want || ok != tt.ok {
			t.Errorf("dataField(%q) = %q, %v; want %q, %v", tt.line, got, ok, tt.want, tt.ok)
		}
	}
}
