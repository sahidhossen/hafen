/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package metrics

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
)

const (
	// DefaultTimeout bounds one scrape, so a hung pod cannot stall a scaling tick.
	DefaultTimeout = 2 * time.Second
	// DefaultMaxBytes bounds one response body. A vLLM pod exposes well under 1 MiB.
	DefaultMaxBytes int64 = 4 << 20

	contentTypeOpenMetrics = "application/openmetrics-text"
	contentTypeText        = "text/plain"
	// Prefer the classic format, which expfmt parses natively.
	acceptHeader = "text/plain;version=0.0.4;q=1,application/openmetrics-text;version=1.0.0;q=0.5,*/*;q=0.1"
)

// defaultHTTP never follows redirects, so a pod cannot point the operator at
// another host.
var defaultHTTP = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// ErrTooLarge is returned when a response body exceeds the client's MaxBytes.
var ErrTooLarge = errors.New("metrics response too large")

// Client scrapes Prometheus endpoints. The zero value uses the defaults.
type Client struct {
	// HTTP is the client used for requests. Nil means a client that does not
	// follow redirects.
	HTTP *http.Client
	// Timeout bounds each request. Zero means DefaultTimeout.
	Timeout time.Duration
	// MaxBytes bounds each response body. Zero means DefaultMaxBytes.
	MaxBytes int64
}

// Scrape fetches url and parses the Prometheus text or OpenMetrics response.
func (c *Client) Scrape(ctx context.Context, url string) (Sample, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	limit := c.MaxBytes
	if limit <= 0 {
		limit = DefaultMaxBytes
	}
	hc := c.HTTP
	if hc == nil {
		hc = defaultHTTP
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Sample{}, fmt.Errorf("scrape %s: %w", url, err)
	}
	req.Header.Set("Accept", acceptHeader)

	resp, err := hc.Do(req)
	if err != nil {
		return Sample{}, fmt.Errorf("scrape %s: %w", url, err)
	}
	// Draining a little of an unread body lets the connection be reused
	// after an error status or an oversized response.
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return Sample{}, fmt.Errorf("scrape %s: unexpected status %s", url, resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return Sample{}, fmt.Errorf("scrape %s: read body: %w", url, err)
	}
	if int64(len(body)) > limit {
		return Sample{}, fmt.Errorf("scrape %s: %w: over %d bytes", url, ErrTooLarge, limit)
	}

	s, err := Parse(body, resp.Header.Get("Content-Type"))
	if err != nil {
		return Sample{}, fmt.Errorf("scrape %s: %w", url, err)
	}
	return s, nil
}

// Parse parses a metrics body served with the given Content-Type. An empty
// or unknown type is read as the classic text format.
func Parse(body []byte, contentType string) (Sample, error) {
	mediaType := contentTypeText
	if contentType != "" {
		mt, _, err := mime.ParseMediaType(contentType)
		if err != nil {
			return Sample{}, fmt.Errorf("parse content type %q: %w", contentType, err)
		}
		mediaType = mt
	}
	switch mediaType {
	case contentTypeOpenMetrics:
		body = openMetricsToText(body)
	case "application/vnd.google.protobuf":
		return Sample{}, fmt.Errorf("unsupported content type %q", contentType)
	}

	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(body))
	if err != nil {
		return Sample{}, fmt.Errorf("parse metrics: %w", err)
	}
	return newSample(families), nil
}

// openMetricsToText rewrites OpenMetrics into lines the classic parser
// accepts. Metadata lines go because OpenMetrics adds types (info, stateset)
// and directives (# EOF, # UNIT) the classic parser rejects; the samples then
// parse as untyped, which is all the extraction needs. Timestamps and
// exemplars go because OpenMetrics writes timestamps in float seconds.
func openMetricsToText(body []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(body))
	for line := range strings.Lines(string(body)) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		end := seriesEnd(line)
		fields := strings.Fields(line[end:])
		if len(fields) == 0 {
			// Let the parser report the malformed line.
			out.WriteString(line)
		} else {
			out.WriteString(line[:end])
			out.WriteByte(' ')
			out.WriteString(fields[0])
		}
		out.WriteByte('\n')
	}
	return out.Bytes()
}

// seriesEnd returns the index just past the metric name and label set of a
// sample line, skipping braces and spaces inside quoted label values.
func seriesEnd(line string) int {
	inQuotes, escaped, depth := false, false, 0
	for i, r := range line {
		switch {
		case escaped:
			escaped = false
		case inQuotes && r == '\\':
			escaped = true
		case r == '"':
			inQuotes = !inQuotes
		case inQuotes:
		case r == '{':
			depth++
		case r == '}':
			depth--
			if depth == 0 {
				return i + 1
			}
		case depth == 0 && (r == ' ' || r == '\t'):
			return i
		}
	}
	return len(line)
}

// Target is one endpoint to scrape, such as a pod.
type Target struct {
	// Name identifies the target in results, for example the pod name.
	Name string
	URL  string
}

// Result is the outcome of scraping one Target.
type Result struct {
	Target Target
	Sample Sample
	Err    error
}

// ScrapeAll scrapes targets with at most concurrency requests in flight and
// returns one Result per target, in the order given. A failed target does not
// fail the others. A concurrency below 1 means one request at a time.
func (c *Client) ScrapeAll(ctx context.Context, targets []Target, concurrency int) []Result {
	results := make([]Result, len(targets))
	sem := make(chan struct{}, max(concurrency, 1))
	var wg sync.WaitGroup
	for i, t := range targets {
		results[i].Target = t
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				results[i].Err = fmt.Errorf("scrape %s: %w", t.URL, ctx.Err())
				return
			}
			defer func() { <-sem }()
			results[i].Sample, results[i].Err = c.Scrape(ctx, t.URL)
		})
	}
	wg.Wait()
	return results
}
