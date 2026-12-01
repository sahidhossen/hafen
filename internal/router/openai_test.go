package router

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestParseModel(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		want    string
		wantErr error
		anyErr  bool
	}{
		{name: "chat", body: `{"model":"llama","messages":[]}`, want: "llama"},
		{name: "namespaced", body: `{"input":"hi","model":"team-a/llama"}`, want: "team-a/llama"},
		{name: "missing", body: `{"messages":[]}`, wantErr: errModelMissing},
		{name: "empty", body: `{"model":""}`, wantErr: errModelMissing},
		{name: "null", body: `{"model":null}`, wantErr: errModelMissing},
		{name: "not a string", body: `{"model":42}`, wantErr: errModelType},
		{name: "object", body: `{"model":{"name":"llama"}}`, wantErr: errModelType},
		{name: "invalid json", body: `{"model":`, anyErr: true},
		{name: "array", body: `[]`, anyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseModel([]byte(tt.body))
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got err %v, want %v", err, tt.wantErr)
				}
			case tt.anyErr:
				if err == nil {
					t.Fatalf("got model %q, want an error", got)
				}
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			case got != tt.want:
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestReplaceModel(t *testing.T) {
	out, err := replaceModel([]byte(`{"model":"team-a/llama","stream":true,"messages":[{"role":"user","content":"hi"}]}`), "llama")
	if err != nil {
		t.Fatalf("replace model: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["model"] != "llama" || got["stream"] != true || len(got["messages"].([]any)) != 1 {
		t.Fatalf("unexpected body %s", out)
	}
}
