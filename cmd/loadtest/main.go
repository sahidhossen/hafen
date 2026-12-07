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

// Flags that only apply to one profile. Setting one under another profile
// is a usage error, so a typo in --profile cannot silently change the load.
var profileFlags = map[string]string{
	"start-concurrency": loadtest.ProfileRamp,
	"ramp-duration":     loadtest.ProfileRamp,
	"burst-concurrency": loadtest.ProfileBurst,
	"burst-length":      loadtest.ProfileBurst,
	"burst-idle":        loadtest.ProfileBurst,
}

type options struct {
	url            string
	model          string
	profile        string
	concurrency    int
	requests       int
	duration       time.Duration
	stream         bool
	prompt         string
	maxTokens      int
	timeout        time.Duration
	output         string
	reportInterval time.Duration

	startConcurrency int
	rampDuration     time.Duration
	burstConcurrency int
	burstLength      time.Duration
	burstIdle        time.Duration
}

// trafficProfile builds the profile selected by the flags.
func (o options) trafficProfile() loadtest.Profile {
	switch o.profile {
	case loadtest.ProfileRamp:
		return loadtest.Ramp{Start: o.startConcurrency, End: o.concurrency, Duration: o.rampDuration}
	case loadtest.ProfileBurst:
		return loadtest.Burst{High: o.burstConcurrency, HighFor: o.burstLength, Low: o.concurrency, LowFor: o.burstIdle}
	default:
		return loadtest.Constant{Concurrency: o.concurrency}
	}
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

	profile := opts.trafficProfile()
	client, err := loadtest.NewClient(loadtest.ClientConfig{
		BaseURL:     opts.url,
		Model:       opts.model,
		Prompt:      opts.prompt,
		MaxTokens:   opts.maxTokens,
		Stream:      opts.stream,
		Timeout:     opts.timeout,
		Connections: profile.Peak(),
	})
	if err != nil {
		return fail(stderr, exitUsage, err)
	}

	report, err := loadtest.Run(ctx, loadtest.Options{
		Sender:         client,
		Profile:        profile,
		Requests:       opts.requests,
		Duration:       opts.duration,
		ReportInterval: opts.reportInterval,
		OnInterval: func(iv loadtest.Interval) {
			_, _ = fmt.Fprintf(stderr, "t=%s concurrency=%d in_flight=%d completed=%d failed=%d ttft_p95=%s\n",
				iv.Elapsed.Round(100*time.Millisecond), iv.Concurrency, iv.InFlight, iv.Completed, iv.Failed, seconds(iv.TTFTP95))
		},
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
	fs.StringVar(&o.profile, "profile", loadtest.ProfileConstant, "traffic profile: constant, ramp or burst")
	fs.IntVar(&o.concurrency, "concurrency", 1,
		"requests kept in flight; final level for ramp, between-burst level (0 for idle) for burst; burst level must be at least this high")
	fs.IntVar(&o.startConcurrency, "start-concurrency", 1, "ramp: requests in flight at the start of the ramp")
	fs.DurationVar(&o.rampDuration, "ramp-duration", 0, "ramp: time to go from --start-concurrency to --concurrency")
	fs.IntVar(&o.burstConcurrency, "burst-concurrency", 0, "burst: requests in flight during a burst")
	fs.DurationVar(&o.burstLength, "burst-length", 0, "burst: how long each burst lasts")
	fs.DurationVar(&o.burstIdle, "burst-idle", 0, "burst: how long to stay at --concurrency between bursts")
	fs.DurationVar(&o.reportInterval, "report-interval", 0,
		"print progress to stderr at this interval, such as 5s; includes a final partial interval, 0 to disable")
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
	switch o.profile {
	case loadtest.ProfileConstant, loadtest.ProfileRamp, loadtest.ProfileBurst:
		errs = append(errs, profileErrors(fs, o)...)
	default:
		errs = append(errs, fmt.Errorf("--profile %q: must be %s, %s or %s",
			o.profile, loadtest.ProfileConstant, loadtest.ProfileRamp, loadtest.ProfileBurst))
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
	if o.reportInterval < 0 {
		errs = append(errs, fmt.Errorf("--report-interval %v: must not be negative", o.reportInterval))
	}
	if o.output != outputText && o.output != outputJSON {
		errs = append(errs, fmt.Errorf("--output %q: must be %s or %s", o.output, outputText, outputJSON))
	}
	return o, errors.Join(errs...)
}

// profileErrors rejects flags meant for another profile and checks the
// values of the selected one.
func profileErrors(fs *flag.FlagSet, o options) []error {
	var errs []error
	fs.Visit(func(f *flag.Flag) {
		if want, ok := profileFlags[f.Name]; ok && want != o.profile {
			errs = append(errs, fmt.Errorf("--%s: only applies to --profile=%s", f.Name, want))
		}
	})
	minConcurrency := 1
	if o.profile == loadtest.ProfileBurst {
		minConcurrency = 0
	}
	if o.concurrency < minConcurrency {
		errs = append(errs, fmt.Errorf("--concurrency %d: must be at least %d for --profile=%s", o.concurrency, minConcurrency, o.profile))
	}
	switch o.profile {
	case loadtest.ProfileRamp:
		if o.startConcurrency < 0 {
			errs = append(errs, fmt.Errorf("--start-concurrency %d: must not be negative", o.startConcurrency))
		}
		if o.rampDuration <= 0 {
			errs = append(errs, fmt.Errorf("--ramp-duration %v: must be positive", o.rampDuration))
		}
	case loadtest.ProfileBurst:
		if o.burstConcurrency < 1 {
			errs = append(errs, fmt.Errorf("--burst-concurrency %d: must be at least 1", o.burstConcurrency))
		}
		if o.concurrency > o.burstConcurrency {
			errs = append(errs, fmt.Errorf("--concurrency %d: must not exceed --burst-concurrency %d "+
				"for --profile=burst", o.concurrency, o.burstConcurrency))
		}
		if o.burstLength <= 0 {
			errs = append(errs, fmt.Errorf("--burst-length %v: must be positive", o.burstLength))
		}
		if o.burstIdle <= 0 {
			errs = append(errs, fmt.Errorf("--burst-idle %v: must be positive", o.burstIdle))
		}
	}
	return errs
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
	lines := make([]string, 0, 9+len(kinds))
	lines = append(lines,
		fmt.Sprintf("profile\t%s", r.Profile),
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
