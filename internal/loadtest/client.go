package loadtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Error kinds reported in Report.Errors. HTTP failures use "http_<status>".
const (
	KindTimeout         = "timeout"
	KindConnection      = "connection"
	KindInvalidResponse = "invalid_response"
	KindOther           = "other"
)

// maxErrorBody bounds how much of a failed response is read for its message.
const maxErrorBody = 4 << 10

// requestError tags a failed request with the kind it is counted under.
type requestError struct {
	kind string
	err  error
}

func (e *requestError) Error() string { return e.kind + ": " + e.err.Error() }
func (e *requestError) Unwrap() error { return e.err }

// ClientConfig describes the requests a Client sends.
type ClientConfig struct {
	// BaseURL is the server root, such as http://localhost:8000.
	BaseURL   string
	Model     string
	Prompt    string
	MaxTokens int
	Stream    bool
	// Timeout bounds each request, including reading the whole response.
	Timeout time.Duration
	// Connections is the number of idle connections kept to the server. Set
	// it to the concurrency so connections are reused instead of reopened.
	Connections int
}

// Client sends chat completion requests to an OpenAI-compatible server.
type Client struct {
	url     string
	body    []byte
	stream  bool
	timeout time.Duration
	http    *http.Client
}

type chatRequest struct {
	Model         string         `json:"model"`
	Messages      []chatMessage  `json:"messages"`
	MaxTokens     int            `json:"max_tokens"`
	Stream        bool           `json:"stream"`
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatResponse struct {
	Usage *struct {
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

type errorResponse struct {
	Error struct {
		Message string `json:"message"`
	} `json:"error"`
}

// NewClient validates cfg and returns a Client.
func NewClient(cfg ClientConfig) (*Client, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse url %q: %w", cfg.BaseURL, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("url %q: must be an absolute http or https URL", cfg.BaseURL)
	}
	if strings.TrimSpace(cfg.Model) == "" {
		return nil, errors.New("model: must not be empty")
	}
	if cfg.MaxTokens < 1 {
		return nil, fmt.Errorf("max tokens %d: must be at least 1", cfg.MaxTokens)
	}
	if cfg.Timeout <= 0 {
		return nil, fmt.Errorf("timeout %v: must be positive", cfg.Timeout)
	}

	req := chatRequest{
		Model:     cfg.Model,
		Messages:  []chatMessage{{Role: "user", Content: cfg.Prompt}},
		MaxTokens: cfg.MaxTokens,
		Stream:    cfg.Stream,
	}
	if cfg.Stream {
		req.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = max(cfg.Connections, 1)
	transport.MaxIdleConns = max(cfg.Connections, transport.MaxIdleConns)

	return &Client{
		url:     strings.TrimRight(cfg.BaseURL, "/") + "/v1/chat/completions",
		body:    body,
		stream:  cfg.Stream,
		timeout: cfg.Timeout,
		http:    &http.Client{Transport: transport},
	}, nil
}

// Send sends one chat completion request and measures it. Failures are
// returned in Sample.Err, never as a separate error, so the runner records
// every request.
func (c *Client) Send(ctx context.Context) Sample {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	start := time.Now()
	s, err := c.send(ctx, start)
	if err != nil {
		s.Latency = time.Since(start)
		s.Err = classify(ctx, err)
	}
	return s
}

func (c *Client) send(ctx context.Context, start time.Time) (Sample, error) {
	s := Sample{Streamed: c.stream}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(c.body))
	if err != nil {
		return s, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.stream {
		req.Header.Set("Accept", "text/event-stream")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return s, &requestError{kind: KindConnection, err: err}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return s, &requestError{
			kind: fmt.Sprintf("http_%d", resp.StatusCode),
			err:  fmt.Errorf("status %d: %s", resp.StatusCode, errorMessage(resp.Body)),
		}
	}

	if c.stream {
		var first time.Time
		st, err := readStream(resp.Body, func() { first = time.Now() })
		if err != nil {
			return s, &requestError{kind: KindInvalidResponse, err: err}
		}
		s.Latency = time.Since(start)
		s.TTFT = s.Latency
		if !first.IsZero() {
			s.TTFT = first.Sub(start)
		}
		s.OutputTokens = st.outputTokens()
		return s, nil
	}

	var body chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return s, &requestError{kind: KindInvalidResponse, err: fmt.Errorf("decode response: %w", err)}
	}
	s.Latency = time.Since(start)
	s.TTFT = s.Latency
	if body.Usage != nil {
		s.OutputTokens = body.Usage.CompletionTokens
	}
	return s, nil
}

// classify reports a request that ran out of time as a timeout, whatever
// step it was in, since the transport wraps the deadline in different errors.
func classify(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &requestError{kind: KindTimeout, err: err}
	}
	return err
}

// errorMessage extracts the message of an OpenAI-style error body, or
// returns the start of the raw body.
func errorMessage(r io.Reader) string {
	raw, _ := io.ReadAll(io.LimitReader(r, maxErrorBody))
	var e errorResponse
	if json.Unmarshal(raw, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	return truncate(strings.TrimSpace(string(raw)), 200)
}
