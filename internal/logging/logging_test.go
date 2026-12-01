package logging

import (
	"bytes"
	"encoding/json"
	"flag"
	"strings"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func TestOptions(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantJSON bool
		wantDebg bool
	}{
		{name: "default is json at info", wantJSON: true},
		{name: "debug level flag", args: []string{"--zap-log-level=debug"}, wantJSON: true, wantDebg: true},
		{name: "console encoder flag", args: []string{"--zap-encoder=console"}},
		{name: "devel flag", args: []string{"--zap-devel"}, wantDebg: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := Options()
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			opts.BindFlags(fs)
			if err := fs.Parse(tt.args); err != nil {
				t.Fatalf("parse flags: %v", err)
			}
			var buf bytes.Buffer
			log := zap.New(zap.UseFlagOptions(&opts), zap.WriteTo(&buf))
			log.V(1).Info("debug line")
			log.Info("hello", "model", "m")

			lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
			if got := len(lines) == 2; got != tt.wantDebg {
				t.Fatalf("debug line emitted = %v, want %v: %q", got, tt.wantDebg, buf.String())
			}
			last := lines[len(lines)-1]
			var entry map[string]any
			isJSON := json.Unmarshal([]byte(last), &entry) == nil
			if isJSON != tt.wantJSON {
				t.Fatalf("json output = %v, want %v: %q", isJSON, tt.wantJSON, last)
			}
			if !isJSON {
				return
			}
			if entry["msg"] != "hello" || entry["model"] != "m" || entry["level"] != "info" {
				t.Errorf("unexpected entry %v", entry)
			}
			if ts, ok := entry["ts"].(string); !ok || !strings.Contains(ts, "T") {
				t.Errorf("ts = %v, want RFC3339 string", entry["ts"])
			}
		})
	}
}
