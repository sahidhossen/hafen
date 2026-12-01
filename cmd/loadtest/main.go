// Command loadtest sends chat completion requests to an OpenAI-compatible
// endpoint and reports time to first token, latency, tokens per second and
// error rate.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/sahidhossen/hafen/internal/loadtest"
)

// Exit codes. exitFailed means no request succeeded.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

const (
	outputText = "text"
	outputJSON = "json"
)

type options struct {
	url         string
	model       string
	concurrency int
	requests    int
	duration    time.Duration
	stream      bool
	prompt      string
	maxTokens   int
	timeout     time.Duration
	output      string
}

func main() {
	ctx, cancel := context.WithCancel(context.Background())
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigs
		// Restore the default handler so a second Ctrl-C ends the process
		// without waiting for requests in flight.
		signal.Stop(sigs)
		_, _ = fmt.Fprintln(os.Stderr, "loadtest: interrupted, waiting for requests in flight (Ctrl-C again to quit now)")
		cancel()
	}()

	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	cancel()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, err := parseFlags(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err != nil {
		return fail(stderr, exitUsage, err)
	}

	client, err := loadtest.NewClient(loadtest.ClientConfig{
		BaseURL:     opts.url,
		Model:       opts.model,
		Prompt:      opts.prompt,
		MaxTokens:   opts.maxTokens,
		Stream:      opts.stream,
		Timeout:     opts.timeout,
		Connections: opts.concurrency,
	})
	if err != nil {
		return fail(stderr, exitUsage, err)
	}

	report, err := loadtest.Run(ctx, loadtest.Options{
		Sender:   client,
		Profile:  loadtest.ClosedLoop{Concurrency: opts.concurrency},
		Requests: opts.requests,
		Duration: opts.duration,
	})
	if err != nil {
		return fail(stderr, exitUsage, err)
	}

	if err := write(stdout, opts.output, report); err != nil {
		return fail(stderr, exitFailed, fmt.Errorf("write report: %w", err))
	}
	if report.OK == 0 {
		return exitFailed
	}
	return exitOK
}

// fail prints err to stderr and returns code.
func fail(stderr io.Writer, code int, err error) int {
	_, _ = fmt.Fprintf(stderr, "loadtest: %v\n", err)
	return code
}

func parseFlags(args []string, stderr io.Writer) (options, error) {
	var o options
	fs := flag.NewFlagSet("loadtest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.url, "url", "http://localhost:8000", "base URL of the OpenAI-compatible server")
	fs.StringVar(&o.model, "model", "", "model name to request (required)")
	fs.IntVar(&o.concurrency, "concurrency", 1, "number of requests kept in flight")
	fs.IntVar(&o.requests, "requests", 0, "total requests to send, 0 for no limit")
	fs.DurationVar(&o.duration, "duration", 0,
		"how long to start new requests, such as 30s, 0 for no limit; requests in flight then finish, for up to --timeout")
	fs.BoolVar(&o.stream, "stream", true, "stream responses and measure time to first token")
	fs.StringVar(&o.prompt, "prompt", "Write a short story about a lighthouse keeper.", "user message sent in every request")
	fs.IntVar(&o.maxTokens, "max-tokens", 64, "max_tokens for every request")
	fs.DurationVar(&o.timeout, "timeout", 60*time.Second, "timeout per request")
	fs.StringVar(&o.output, "output", outputText, "report format: text or json")
	if err := fs.Parse(args); err != nil {
		return o, err
	}

	var errs []error
	if fs.NArg() > 0 {
		errs = append(errs, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	if strings.TrimSpace(o.model) == "" {
		errs = append(errs, errors.New("--model is required"))
	}
	if o.concurrency < 1 {
		errs = append(errs, fmt.Errorf("--concurrency %d: must be at least 1", o.concurrency))
	}
	if o.requests < 0 {
		errs = append(errs, fmt.Errorf("--requests %d: must not be negative", o.requests))
	}
	if o.duration < 0 {
		errs = append(errs, fmt.Errorf("--duration %v: must not be negative", o.duration))
	}
	if o.requests == 0 && o.duration == 0 {
		errs = append(errs, errors.New("set --requests, --duration or both"))
	}
	if o.maxTokens < 1 {
		errs = append(errs, fmt.Errorf("--max-tokens %d: must be at least 1", o.maxTokens))
	}
	if o.timeout <= 0 {
		errs = append(errs, fmt.Errorf("--timeout %v: must be positive", o.timeout))
	}
	if o.output != outputText && o.output != outputJSON {
		errs = append(errs, fmt.Errorf("--output %q: must be %s or %s", o.output, outputText, outputJSON))
	}
	return o, errors.Join(errs...)
}

func write(w io.Writer, format string, r loadtest.Report) error {
	if format == outputJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(r)
	}
	return writeText(w, r)
}

func writeText(w io.Writer, r loadtest.Report) error {
	status := ""
	if r.Interrupted {
		status = " (interrupted)"
	}
	kinds := r.ErrorKinds()
	lines := make([]string, 0, 8+len(kinds))
	lines = append(lines,
		fmt.Sprintf("requests\t%d total, %d ok, %d failed", r.Requests, r.OK, r.Failed),
		fmt.Sprintf("error rate\t%.2f%%", r.ErrorRate*100),
		fmt.Sprintf("duration\t%s%s", seconds(r.DurationSeconds), status),
		fmt.Sprintf("sending\t%s", seconds(r.SendDurationSeconds)),
		fmt.Sprintf("ttft\tp50 %s\tp95 %s\tmax %s",
			seconds(r.TTFTSeconds.P50), seconds(r.TTFTSeconds.P95), seconds(r.TTFTSeconds.Max)),
		fmt.Sprintf("latency\tp50 %s\tp95 %s\tmax %s",
			seconds(r.LatencySeconds.P50), seconds(r.LatencySeconds.P95), seconds(r.LatencySeconds.Max)),
		fmt.Sprintf("output tokens\t%d\t%.1f tokens/s", r.OutputTokens, r.OutputTokensPerSecond),
		fmt.Sprintf("decode speed\tp50 %.1f tokens/s", r.DecodeTokensPerSecond.P50),
	)
	for _, kind := range kinds {
		lines = append(lines, fmt.Sprintf("errors\t%s: %d", kind, r.Errors[kind]))
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := io.WriteString(tw, strings.Join(lines, "\n")+"\n"); err != nil {
		return err
	}
	return tw.Flush()
}

func seconds(s float64) string {
	return time.Duration(s * float64(time.Second)).Round(100 * time.Microsecond).String()
}
