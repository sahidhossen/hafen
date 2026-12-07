package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sahidhossen/hafen/internal/loadtest"
	"github.com/sahidhossen/hafen/runtimes/mock/server"
)

func startMock(t *testing.T, mutate func(*server.Config)) string {
	t.Helper()
	cfg := server.DefaultConfig()
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := server.New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new mock server: %v", err)
	}
	s.SetReady(true)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestUsageErrors(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "no model", args: []string{"--requests=1"}, wantErr: "--model is required"},
		{name: "no limit", args: []string{"--model=m"}, wantErr: "set --requests, --duration or both"},
		{name: "zero concurrency", args: []string{"--model=m", "--requests=1", "--concurrency=0"}, wantErr: "--concurrency 0"},
		{name: "negative requests", args: []string{"--model=m", "--requests=-1"}, wantErr: "--requests -1"},
		{name: "negative duration", args: []string{"--model=m", "--duration=-1s"}, wantErr: "--duration -1s"},
		{name: "zero max tokens", args: []string{"--model=m", "--requests=1", "--max-tokens=0"}, wantErr: "--max-tokens 0"},
		{name: "zero timeout", args: []string{"--model=m", "--requests=1", "--timeout=0s"}, wantErr: "--timeout 0s"},
		{name: "unknown output", args: []string{"--model=m", "--requests=1", "--output=yaml"}, wantErr: `--output "yaml"`},
		{name: "bad url", args: []string{"--model=m", "--requests=1", "--url=localhost:8000"}, wantErr: "absolute http"},
		{name: "unknown flag", args: []string{"--model=m", "--rps=3"}, wantErr: "flag provided but not defined"},
		{name: "unknown profile", args: []string{"--model=m", "--requests=1", "--profile=spike"}, wantErr: `--profile "spike"`},
		{name: "ramp flag under constant", args: []string{"--model=m", "--requests=1", "--ramp-duration=1s"},
			wantErr: "--ramp-duration: only applies to --profile=ramp"},
		{name: "burst flag under ramp", args: []string{"--model=m", "--requests=1", "--profile=ramp", "--ramp-duration=1s",
			"--burst-idle=1s"},
			wantErr: "--burst-idle: only applies to --profile=burst"},
		{name: "ramp without duration", args: []string{"--model=m", "--requests=1", "--profile=ramp"}, wantErr: "--ramp-duration 0s"},
		{name: "ramp negative start", args: []string{"--model=m", "--requests=1", "--profile=ramp", "--ramp-duration=1s",
			"--start-concurrency=-1"},
			wantErr: "--start-concurrency -1"},
		{name: "ramp zero concurrency", args: []string{"--model=m", "--requests=1", "--profile=ramp", "--ramp-duration=1s", "--concurrency=0"},
			wantErr: "--concurrency 0: must be at least 1"},
		{name: "burst without settings", args: []string{"--model=m", "--requests=1", "--profile=burst"},
			wantErr: "--burst-concurrency 0"},
		{name: "burst negative idle level", args: []string{"--model=m", "--requests=1", "--profile=burst", "--burst-concurrency=2",
			"--burst-length=1s", "--burst-idle=1s", "--concurrency=-1"}, wantErr: "--concurrency -1: must be at least 0"},
		{name: "burst idle above burst level", args: []string{"--model=m", "--requests=1", "--profile=burst", "--burst-concurrency=2",
			"--burst-length=1s", "--burst-idle=1s", "--concurrency=3"}, wantErr: "--concurrency 3: must not exceed --burst-concurrency 2"},
		{name: "negative report interval", args: []string{"--model=m", "--requests=1", "--report-interval=-1s"},
			wantErr: "--report-interval -1s"},
		{name: "positional argument", args: []string{"--model=m", "--requests=1", "extra"}, wantErr: "unexpected arguments: extra"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(context.Background(), tt.args, &stdout, &stderr); code != exitUsage {
				t.Errorf("exit code = %d, want %d", code, exitUsage)
			}
			if !strings.Contains(stderr.String(), tt.wantErr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantErr)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want nothing on a usage error", stdout.String())
			}
		})
	}
}

func TestHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"-h"}, &stdout, &stderr); code != exitOK {
		t.Errorf("exit code = %d, want %d", code, exitOK)
	}
	if !strings.Contains(stderr.String(), "-concurrency") {
		t.Errorf("help output = %q, want the flag list", stderr.String())
	}
}

func TestJSONOutput(t *testing.T) {
	url := startMock(t, func(c *server.Config) { c.OutputTokens = 5 })
	var stdout, stderr bytes.Buffer
	args := []string{"--url=" + url, "--model=" + server.DefaultModelName, "--requests=6", "--concurrency=3", "--output=json"}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
	}

	var r loadtest.Report
	dec := json.NewDecoder(&stdout)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if r.Requests != 6 || r.OK != 6 || r.OutputTokens != 30 {
		t.Errorf("report = %+v, want 6 ok requests and 30 tokens", r)
	}
}

func TestJSONFieldNames(t *testing.T) {
	var buf bytes.Buffer
	if err := write(&buf, outputJSON, loadtest.Report{Errors: map[string]int{"http_500": 1}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(buf.Bytes(), &fields); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, name := range []string{
		"profile", "requests", "ok", "failed", "error_rate", "errors", "duration_seconds", "send_duration_seconds", "interrupted",
		"ttft_seconds", "latency_seconds", "output_tokens", "output_tokens_per_second", "decode_tokens_per_second",
	} {
		if _, ok := fields[name]; !ok {
			t.Errorf("JSON report is missing %q: %s", name, buf.String())
		}
	}
	if len(fields) != 14 {
		t.Errorf("JSON report has %d fields, want 14: %s", len(fields), buf.String())
	}
}

func TestTextOutput(t *testing.T) {
	url := startMock(t, nil)
	var stdout, stderr bytes.Buffer
	args := []string{"--url=" + url, "--model=" + server.DefaultModelName, "--requests=2", "--stream=false"}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
	}
	for _, want := range []string{"2 total, 2 ok, 0 failed", "error rate", "sending", "ttft", "latency", "tokens/s", "decode speed"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("text output is missing %q:\n%s", want, stdout.String())
		}
	}
}

func TestAllFailedExitsOne(t *testing.T) {
	url := startMock(t, func(c *server.Config) { c.ErrorRate = 1 })
	var stdout, stderr bytes.Buffer
	args := []string{"--url=" + url, "--model=" + server.DefaultModelName, "--requests=3"}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitFailed {
		t.Errorf("exit code = %d, want %d", code, exitFailed)
	}
	if !strings.Contains(stdout.String(), "errors") || !strings.Contains(stdout.String(), "http_500: 3") {
		t.Errorf("text output does not show the errors:\n%s", stdout.String())
	}
}

func TestBurstWithIdleConcurrency(t *testing.T) {
	url := startMock(t, nil)
	var stdout, stderr bytes.Buffer
	args := []string{
		"--url=" + url, "--model=" + server.DefaultModelName, "--output=json", "--requests=4",
		"--profile=burst", "--burst-concurrency=2", "--burst-length=1s", "--burst-idle=1s", "--concurrency=0",
	}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
	}
	var r loadtest.Report
	if err := json.Unmarshal(stdout.Bytes(), &r); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	if r.Profile != loadtest.ProfileBurst || r.OK != 4 {
		t.Errorf("report = profile %q with %d ok, want burst with 4", r.Profile, r.OK)
	}
}

func TestReportIntervalGoesToStderr(t *testing.T) {
	url := startMock(t, func(c *server.Config) { c.TokensPerSecond = 200 })
	var stdout, stderr bytes.Buffer
	args := []string{
		"--url=" + url, "--model=" + server.DefaultModelName, "--output=json",
		"--duration=250ms", "--report-interval=100ms", "--concurrency=2",
	}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "concurrency=2 in_flight=") || !strings.Contains(stderr.String(), "ttft_p95=") {
		t.Errorf("stderr = %q, want interval lines", stderr.String())
	}
	var r loadtest.Report
	if err := json.Unmarshal(stdout.Bytes(), &r); err != nil {
		t.Fatalf("stdout is not a single JSON report: %v\n%s", err, stdout.String())
	}
}

func TestReportIntervalIncludesFinalPartialInterval(t *testing.T) {
	url := startMock(t, nil)
	var stdout, stderr bytes.Buffer
	args := []string{
		"--url=" + url, "--model=" + server.DefaultModelName, "--output=json",
		"--duration=50ms", "--report-interval=1s", "--concurrency=2",
	}
	if code := run(context.Background(), args, &stdout, &stderr); code != exitOK {
		t.Fatalf("exit code = %d, stderr = %s", code, stderr.String())
	}
	if got := strings.Count(stderr.String(), "concurrency="); got != 1 {
		t.Errorf("stderr has %d interval lines, want exactly one final partial interval line: %q", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "concurrency=2 in_flight=0 completed=") || !strings.Contains(stderr.String(), "ttft_p95=") {
		t.Errorf("stderr = %q, want the final partial interval summary", stderr.String())
	}
}
