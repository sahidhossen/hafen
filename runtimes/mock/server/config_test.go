package server

import (
	"strings"
	"testing"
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
			want: Config{Port: 8000, ModelName: "mock-model", OutputTokens: 16},
		},
		{
			name: "all set",
			env: map[string]string{
				EnvPort:            "9000",
				EnvModelName:       "llama-3-8b",
				EnvOutputTokens:    "32",
				EnvTokensPerSecond: "12.5",
			},
			want: Config{Port: 9000, ModelName: "llama-3-8b", OutputTokens: 32, TokensPerSecond: 12.5},
		},
		{
			name: "whitespace is trimmed and blank means default",
			env:  map[string]string{EnvPort: " 8080 ", EnvModelName: "   "},
			want: Config{Port: 8080, ModelName: "mock-model", OutputTokens: 16},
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
