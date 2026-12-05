package server

import (
	"strings"
	"testing"
	"time"
)

func TestConfigFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		want    Config
		wantErr []string
	}{
		{
			name: "defaults",
			env:  map[string]string{},
			want: Config{Port: 8000, ModelName: "mock-model", OutputTokens: 16, KVCachePerRequest: 0.1},
		},
		{
			name: "all set",
			env: map[string]string{
				EnvPort:              "9000",
				EnvModelName:         "llama-3-8b",
				EnvOutputTokens:      "32",
				EnvResponseText:      "hello readable world",
				EnvTokensPerSecond:   "12.5",
				EnvTTFT:              "250ms",
				EnvErrorRate:         "0.25",
				EnvMaxConcurrency:    "4",
				EnvKVCachePerRequest: "0.2",
				EnvStartupDelay:      "3s",
			},
			want: Config{
				Port: 9000, ModelName: "llama-3-8b", OutputTokens: 32, ResponseText: "hello readable world", TokensPerSecond: 12.5,
				TTFT: 250 * time.Millisecond, ErrorRate: 0.25, MaxConcurrency: 4,
				KVCachePerRequest: 0.2, StartupDelay: 3 * time.Second,
			},
		},
		{
			name: "whitespace is trimmed and blank means default",
			env:  map[string]string{EnvPort: " 8080 ", EnvModelName: "   "},
			want: Config{Port: 8080, ModelName: "mock-model", OutputTokens: 16, KVCachePerRequest: 0.1},
		},
		{
			name: "served model name is the fallback",
			env:  map[string]string{EnvServedModelName: "chat"},
			want: Config{Port: 8000, ModelName: "chat", OutputTokens: 16, KVCachePerRequest: 0.1},
		},
		{
			name: "blank mock model name falls back to served model name",
			env:  map[string]string{EnvModelName: "  ", EnvServedModelName: "chat"},
			want: Config{Port: 8000, ModelName: "chat", OutputTokens: 16, KVCachePerRequest: 0.1},
		},
		{
			name: "mock model name wins over served model name",
			env:  map[string]string{EnvModelName: "llama-3-8b", EnvServedModelName: "chat"},
			want: Config{Port: 8000, ModelName: "llama-3-8b", OutputTokens: 16, KVCachePerRequest: 0.1},
		},
		{
			name:    "port not a number",
			env:     map[string]string{EnvPort: "http"},
			wantErr: []string{"MOCK_PORT=\"http\""},
		},
		{
			name:    "port out of range",
			env:     map[string]string{EnvPort: "70000"},
			wantErr: []string{"port 70000"},
		},
		{
			name:    "port zero",
			env:     map[string]string{EnvPort: "0"},
			wantErr: []string{"port 0"},
		},
		{
			name:    "output tokens not a number",
			env:     map[string]string{EnvOutputTokens: "many"},
			wantErr: []string{"MOCK_OUTPUT_TOKENS=\"many\""},
		},
		{
			name:    "output tokens zero",
			env:     map[string]string{EnvOutputTokens: "0"},
			wantErr: []string{"output tokens 0"},
		},
		{
			name:    "tokens per second negative",
			env:     map[string]string{EnvTokensPerSecond: "-1"},
			wantErr: []string{"tokens per second -1"},
		},
		{
			name:    "tokens per second NaN",
			env:     map[string]string{EnvTokensPerSecond: "NaN"},
			wantErr: []string{"tokens per second NaN"},
		},
		{
			name:    "tokens per second not a number",
			env:     map[string]string{EnvTokensPerSecond: "fast"},
			wantErr: []string{"MOCK_TOKENS_PER_SECOND=\"fast\""},
		},
		{
			name:    "ttft not a duration",
			env:     map[string]string{EnvTTFT: "100"},
			wantErr: []string{"MOCK_TTFT=\"100\": not a duration"},
		},
		{
			name:    "ttft negative",
			env:     map[string]string{EnvTTFT: "-1s"},
			wantErr: []string{"ttft -1s"},
		},
		{
			name:    "error rate above one",
			env:     map[string]string{EnvErrorRate: "1.5"},
			wantErr: []string{"error rate 1.5"},
		},
		{
			name:    "error rate negative",
			env:     map[string]string{EnvErrorRate: "-0.1"},
			wantErr: []string{"error rate -0.1"},
		},
		{
			name:    "error rate not a number",
			env:     map[string]string{EnvErrorRate: "half"},
			wantErr: []string{"MOCK_ERROR_RATE=\"half\""},
		},
		{
			name:    "max concurrency negative",
			env:     map[string]string{EnvMaxConcurrency: "-2"},
			wantErr: []string{"max concurrency -2"},
		},
		{
			name:    "max concurrency not an integer",
			env:     map[string]string{EnvMaxConcurrency: "1.5"},
			wantErr: []string{"MOCK_MAX_CONCURRENCY=\"1.5\""},
		},
		{
			name:    "kv cache per request above one",
			env:     map[string]string{EnvKVCachePerRequest: "2"},
			wantErr: []string{"kv cache per request 2"},
		},
		{
			name:    "startup delay negative",
			env:     map[string]string{EnvStartupDelay: "-5s"},
			wantErr: []string{"startup delay -5s"},
		},
		{
			name:    "startup delay not a duration",
			env:     map[string]string{EnvStartupDelay: "soon"},
			wantErr: []string{"MOCK_STARTUP_DELAY=\"soon\""},
		},
		{
			name: "faults apply to the fault revision",
			env: map[string]string{
				EnvFaultRevision: "v2-bad", EnvModelRevision: "v2-bad",
				EnvErrorRate: "0.5", EnvTTFT: "1s",
			},
			want: Config{
				Port: 8000, ModelName: "mock-model", OutputTokens: 16, KVCachePerRequest: 0.1,
				ErrorRate: 0.5, TTFT: time.Second,
			},
		},
		{
			name: "faults are dropped for any other revision",
			env: map[string]string{
				EnvFaultRevision: "v2-bad", EnvModelRevision: "main",
				EnvErrorRate: "0.5", EnvTTFT: "1s", EnvTokensPerSecond: "20",
			},
			want: Config{
				Port: 8000, ModelName: "mock-model", OutputTokens: 16, KVCachePerRequest: 0.1,
				TokensPerSecond: 20,
			},
		},
		{
			name:    "fault settings are validated for every revision",
			env:     map[string]string{EnvFaultRevision: "v2-bad", EnvModelRevision: "main", EnvErrorRate: "2"},
			wantErr: []string{"error rate"},
		},
		{
			name:    "every parse error is reported",
			env:     map[string]string{EnvPort: "x", EnvOutputTokens: "y"},
			wantErr: []string{"MOCK_PORT", "MOCK_OUTPUT_TOKENS"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ConfigFromEnv(func(k string) string { return tt.env[k] })
			if len(tt.wantErr) > 0 {
				if err == nil {
					t.Fatalf("expected error containing %q, got config %+v", tt.wantErr, got)
				}
				for _, want := range tt.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not contain %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestConfigValidateEmptyModel(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ModelName = ""
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "model name") {
		t.Fatalf("expected model name error, got %v", err)
	}
}
