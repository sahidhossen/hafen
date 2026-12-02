package router

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"

	"github.com/sahidhossen/hafen/runtimes/mock/server"
)

// fakeDirectory serves fixed models and endpoints.
type fakeDirectory struct {
	models []Model

	mu        sync.Mutex
	endpoints map[string][]string
}

func (d *fakeDirectory) setEndpoints(key string, addrs ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.endpoints == nil {
		d.endpoints = map[string][]string{}
	}
	d.endpoints[key] = addrs
}

func (d *fakeDirectory) removeModel(ns, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.models = slices.DeleteFunc(d.models, func(m Model) bool { return m.Namespace == ns && m.Name == name })
}

func (d *fakeDirectory) Resolve(_ context.Context, model string) (Model, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var matches []Model
	var candidates []string
	for _, m := range d.models {
		if m.String() == model {
			return m, nil
		}
		if m.Name == model {
			matches = append(matches, m)
			candidates = append(candidates, m.String())
		}
	}
	switch len(matches) {
	case 0:
		return Model{}, ErrModelNotFound
	case 1:
		return matches[0], nil
	}
	return Model{}, &AmbiguousModelError{Name: model, Candidates: candidates}
}

func (d *fakeDirectory) Endpoints(_ context.Context, m types.NamespacedName, version string) ([]string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.endpoints[m.String()+"/"+version], nil
}

func (d *fakeDirectory) Models(context.Context) ([]ModelInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return modelInfos(d.models), nil
}

type recordingObserver struct {
	mu       sync.Mutex
	started  []Route
	finished []int
}

func (o *recordingObserver) Started(r Route) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.started = append(o.started, r)
}

func (o *recordingObserver) FirstToken(Route, time.Duration) {}

func (o *recordingObserver) Finished(_ Route, status int, _ time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.finished = append(o.finished, status)
}

func (o *recordingObserver) Rejected(Route, int)              {}
func (o *recordingObserver) Fallback(Route, string)           {}
func (o *recordingObserver) HoldStarted(types.NamespacedName) {}
func (o *recordingObserver) HoldEnded(types.NamespacedName)   {}

func (o *recordingObserver) finishedStatuses() []int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]int(nil), o.finished...)
}

func model(ns, name string) Model {
	return Model{Namespace: ns, Name: name, Created: time.Unix(1700000000, 0)}
}

func coldModel(name string, timeout time.Duration) Model {
	m := model("a", name)
	m.ColdStartTimeout = timeout
	return m
}

func hostOf(t *testing.T, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

func mockUpstream(t *testing.T, name string, mutate func(*server.Config)) *httptest.Server {
	t.Helper()
	cfg := server.DefaultConfig()
	cfg.ModelName = name
	cfg.OutputTokens = 4
	if mutate != nil {
		mutate(&cfg)
	}
	s, err := server.New(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("new mock server: %v", err)
	}
	s.SetReady(true)
	up := httptest.NewServer(s.Handler())
	t.Cleanup(up.Close)
	return up
}

func newRouter(t *testing.T, dir Directory, mutate func(*Config)) (*httptest.Server, *recordingObserver) {
	t.Helper()
	obs := &recordingObserver{}
	cfg := Config{Directory: dir, Observer: obs, Log: logr.Discard()}
	if mutate != nil {
		mutate(&cfg)
	}
	rt, err := New(cfg)
	if err != nil {
		t.Fatalf("new router: %v", err)
	}
	srv := httptest.NewServer(rt)
	t.Cleanup(srv.Close)
	return srv, obs
}

func post(t *testing.T, ctx context.Context, base, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	return resp
}

func decodeError(t *testing.T, resp *http.Response) apiError {
	t.Helper()
	var e errorResponse
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	return e.Error
}

func TestRouterErrors(t *testing.T) {
	dir := &fakeDirectory{
		models: []Model{model("a", "llama"), model("b", "llama"), coldModel("cold", time.Millisecond)},
	}
	srv, _ := newRouter(t, dir, func(c *Config) { c.MaxBodyBytes = 64 })

	tests := []struct {
		name       string
		path       string
		body       string
		status     int
		code       string
		retryAfter string
	}{
		{name: "unknown model", path: "/v1/chat/completions", body: `{"model":"mistral"}`, status: 404, code: codeModelNotFound},
		{name: "ambiguous model", path: "/v1/completions", body: `{"model":"llama"}`, status: 400, code: codeModelAmbiguous},
		{name: "missing model", path: "/v1/embeddings", body: `{"input":"x"}`, status: 400, code: codeModelRequired},
		{name: "invalid json", path: "/v1/embeddings", body: `{"model":`, status: 400, code: codeInvalidJSON},
		{name: "model not a string", path: "/v1/embeddings", body: `{"model":42}`, status: 400, code: codeModelInvalid},
		{name: "body too large", path: "/v1/embeddings", body: `{"model":"cold","input":"` + strings.Repeat("x", 100) + `"}`,
			status: 413, code: codeBodyTooLarge},
		{name: "no ready endpoint", path: "/v1/chat/completions", body: `{"model":"a/cold"}`, status: 503,
			code: codeNoReadyEndpoint, retryAfter: "5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := post(t, context.Background(), srv.URL, tt.path, tt.body)
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != tt.status {
				t.Fatalf("got status %d, want %d", resp.StatusCode, tt.status)
			}
			if got := resp.Header.Get("Retry-After"); got != tt.retryAfter {
				t.Errorf("got Retry-After %q, want %q", got, tt.retryAfter)
			}
			e := decodeError(t, resp)
			if e.Code == nil || *e.Code != tt.code {
				t.Fatalf("got error %+v, want code %s", e, tt.code)
			}
			if tt.code == codeModelAmbiguous && !strings.Contains(e.Message, "a/llama, b/llama") {
				t.Errorf("ambiguity message %q does not name the candidates", e.Message)
			}
		})
	}
}

func TestRouterProxiesToMockRuntime(t *testing.T) {
	up := mockUpstream(t, "llama", nil)
	dir := &fakeDirectory{
		models:    []Model{model("a", "llama"), model("b", "qwen")},
		endpoints: map[string][]string{"a/llama/stable": {hostOf(t, up.URL)}},
	}
	srv, obs := newRouter(t, dir, nil)

	for _, name := range []string{"llama", "a/llama"} {
		t.Run(name, func(t *testing.T) {
			resp := post(t, context.Background(), srv.URL, "/v1/chat/completions",
				`{"model":"`+name+`","messages":[{"role":"user","content":"hi"}]}`)
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("got status %d: %s", resp.StatusCode, body)
			}
			if !strings.Contains(string(body), `"model":"llama"`) {
				t.Fatalf("unexpected body %s", body)
			}
		})
	}
	if got := obs.finishedStatuses(); len(got) != 2 || got[0] != 200 || got[1] != 200 {
		t.Fatalf("observer saw statuses %v, want two 200s", got)
	}
}

func TestRouterStreamsFromMockRuntime(t *testing.T) {
	up := mockUpstream(t, "llama", func(c *server.Config) { c.OutputTokens = 3 })
	dir := &fakeDirectory{
		models:    []Model{model("a", "llama")},
		endpoints: map[string][]string{"a/llama/stable": {hostOf(t, up.URL)}},
	}
	srv, _ := newRouter(t, dir, nil)

	resp := post(t, context.Background(), srv.URL, "/v1/completions", `{"model":"llama","prompt":"hi","stream":true}`)
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("got content type %q", ct)
	}
	var events []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			events = append(events, data)
		}
	}
	if len(events) < 4 || events[len(events)-1] != "[DONE]" {
		t.Fatalf("got events %v, want token chunks ending in [DONE]", events)
	}
}

func TestRouterFlushesEachChunk(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(up.Close)
	defer close(release)
	dir := &fakeDirectory{
		models:    []Model{model("a", "llama")},
		endpoints: map[string][]string{"a/llama/stable": {hostOf(t, up.URL)}},
	}
	srv, _ := newRouter(t, dir, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp := post(t, ctx, srv.URL, "/v1/chat/completions", `{"model":"llama","stream":true}`)
	defer func() { _ = resp.Body.Close() }()
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != "data: first\n" {
		t.Fatalf("got %q, %v before the upstream finished, want the first chunk", line, err)
	}
}

func TestRouterForwardsClientCancellation(t *testing.T) {
	upstreamCancelled := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			close(upstreamCancelled)
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(up.Close)
	dir := &fakeDirectory{
		models:    []Model{model("a", "llama")},
		endpoints: map[string][]string{"a/llama/stable": {hostOf(t, up.URL)}},
	}
	bal := NewBalancer()
	srv, _ := newRouter(t, dir, func(c *Config) { c.Balancer = bal })

	ctx, cancel := context.WithCancel(context.Background())
	resp := post(t, ctx, srv.URL, "/v1/chat/completions", `{"model":"llama","stream":true}`)
	if n := bal.InFlight(hostOf(t, up.URL)); n != 1 {
		t.Errorf("in flight while streaming = %d, want 1", n)
	}
	cancel()
	_ = resp.Body.Close()

	select {
	case <-upstreamCancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream request was not cancelled")
	}
	deadline := time.Now().Add(5 * time.Second)
	for bal.InFlight(hostOf(t, up.URL)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("in-flight count was not released after cancellation")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRouterUpstreamDown(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	addr := hostOf(t, up.URL)
	up.Close()
	dir := &fakeDirectory{
		models:    []Model{model("a", "llama")},
		endpoints: map[string][]string{"a/llama/stable": {addr}},
	}
	srv, _ := newRouter(t, dir, nil)
	resp := post(t, context.Background(), srv.URL, "/v1/chat/completions", `{"model":"llama"}`)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("got status %d, want 502", resp.StatusCode)
	}
	if e := decodeError(t, resp); e.Type != errTypeServer {
		t.Fatalf("got error type %q", e.Type)
	}
}

func TestRouterModelsAndProbes(t *testing.T) {
	dir := &fakeDirectory{models: []Model{model("b", "llama"), model("a", "llama"), model("a", "qwen")}}
	var ready atomic.Bool
	srv, _ := newRouter(t, dir, func(c *Config) { c.Ready = ready.Load })

	get := func(path string) *http.Response {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("get %s: %v", path, err)
		}
		return resp
	}

	ready.Store(true)
	resp := get("/v1/models")
	var list modelList
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatalf("decode models: %v", err)
	}
	_ = resp.Body.Close()
	ids := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		ids = append(ids, m.ID)
		if m.Object != "model" || m.OwnedBy != "hafen" || m.Created != 1700000000 {
			t.Errorf("unexpected model object %+v", m)
		}
	}
	if list.Object != "list" || strings.Join(ids, ",") != "a/llama,b/llama,qwen" {
		t.Fatalf("got %+v", list)
	}

	for _, tt := range []struct {
		path  string
		ready bool
		want  int
	}{
		{path: "/healthz", want: 200},
		{path: "/readyz", want: 503},
		{path: "/readyz", ready: true, want: 200},
	} {
		ready.Store(tt.ready)
		resp := get(tt.path)
		_ = resp.Body.Close()
		if resp.StatusCode != tt.want {
			t.Errorf("%s with ready=%v: got %d, want %d", tt.path, tt.ready, resp.StatusCode, tt.want)
		}
	}
}

func TestNewRequiresDirectory(t *testing.T) {
	if _, err := New(Config{}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Fatalf("got %v, want a missing directory error", err)
	}
}

func TestRouterSendsChunkedBodyWithLength(t *testing.T) {
	type seen struct {
		contentLength    int64
		transferEncoding []string
		body             string
	}
	got := make(chan seen, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- seen{contentLength: r.ContentLength, transferEncoding: r.TransferEncoding, body: string(b)}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(up.Close)
	dir := &fakeDirectory{
		models:    []Model{model("a", "llama")},
		endpoints: map[string][]string{"a/llama/stable": {hostOf(t, up.URL)}},
	}
	srv, _ := newRouter(t, dir, nil)

	body := `{"model":"llama","input":"hi"}`
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, body)
		_ = pw.Close()
	}()
	// A body of unknown length makes the client send it chunked.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/embeddings", pr)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got status %d, want 200", resp.StatusCode)
	}
	s := <-got
	if s.contentLength != int64(len(body)) || len(s.transferEncoding) != 0 || s.body != body {
		t.Fatalf("upstream saw length %d, transfer encoding %v, body %q", s.contentLength, s.transferEncoding, s.body)
	}
}

func TestRouterNotReady(t *testing.T) {
	dir := &fakeDirectory{models: []Model{model("a", "llama")}}
	srv, _ := newRouter(t, dir, func(c *Config) { c.Ready = func() bool { return false } })

	for _, tt := range []struct{ method, path, body string }{
		{method: http.MethodPost, path: "/v1/chat/completions", body: `{"model":"mistral"}`},
		{method: http.MethodGet, path: "/v1/models"},
	} {
		t.Run(tt.path, func(t *testing.T) {
			req, err := http.NewRequestWithContext(context.Background(), tt.method, srv.URL+tt.path, strings.NewReader(tt.body))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "5" {
				t.Fatalf("got status %d, Retry-After %q, want 503 and 5", resp.StatusCode, resp.Header.Get("Retry-After"))
			}
			if e := decodeError(t, resp); e.Code == nil || *e.Code != codeNotReady {
				t.Fatalf("got error %+v, want code %s", e, codeNotReady)
			}
		})
	}
}

func TestRouterBodyReadTimeout(t *testing.T) {
	dir := &fakeDirectory{models: []Model{model("a", "llama")}}
	srv, _ := newRouter(t, dir, func(c *Config) { c.BodyReadTimeout = 200 * time.Millisecond })

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", hostOf(t, srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// The body promises 100 bytes and sends 10, then stalls.
	req := "POST /v1/chat/completions HTTP/1.1\r\nHost: router\r\nContent-Type: application/json\r\n" +
		"Content-Length: 100\r\n\r\n{\"model\":\""
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("got response after %s, want it soon after the 200ms deadline", elapsed)
	}
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("got status %d, want 408", resp.StatusCode)
	}
	if e := decodeError(t, resp); e.Code == nil || *e.Code != codeBodyTimeout {
		t.Errorf("got error %+v, want code %s", e, codeBodyTimeout)
	}
}
