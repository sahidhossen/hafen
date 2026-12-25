// Package router implements Hafen's shared OpenAI-compatible proxy. It routes
// each request by its model field to a ready pod of the matching
// ModelDeployment.
package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// DefaultMaxBodyBytes bounds request bodies so a bad client cannot
	// exhaust memory.
	DefaultMaxBodyBytes = 10 << 20
	// DefaultBodyReadTimeout bounds how long a client may take to send its
	// request body, so a slow client cannot hold a goroutine and a buffer.
	DefaultBodyReadTimeout = 30 * time.Second
	// DefaultRetryAfter is sent with 503 when a model has no ready endpoint.
	DefaultRetryAfter = 5 * time.Second
	// DefaultColdStartTimeout is how long a request is held for a model
	// whose ModelDeployment does not set scaling.coldStartTimeout. It matches
	// the CRD default.
	DefaultColdStartTimeout = 180 * time.Second
	// DefaultMaxPendingPerModel bounds the requests held for one model, so a
	// burst against a cold model cannot exhaust the router's memory.
	DefaultMaxPendingPerModel = 1000
	// DefaultMaxHeldBytes bounds the bodies held for all models together, so
	// they cannot pile up past the chart's 256Mi limit during a cold start.
	// It does not cover bodies still being read or already forwarded.
	DefaultMaxHeldBytes = 64 << 20
)

// Route is the model version a request is sent to.
type Route struct {
	Model   types.NamespacedName
	Version string
}

// VersionPicker chooses the version of a model that serves one request.
type VersionPicker func(Model) string

// StableOnly sends every request to the stable version.
func StableOnly(Model) string { return VersionStable }

// Observer is told about every proxied request, so metrics per model and
// version can be recorded without the proxy knowing about them.
type Observer interface {
	Started(r Route)
	// FirstToken is called at most once per request with the time to first
	// token of a response with a status below 400. See observedWriter for
	// how it is measured.
	FirstToken(r Route, sinceStart time.Duration)
	Finished(r Route, status int, sinceStart time.Duration)
	// Rejected is called for a routed request the router answers itself,
	// without proxying it.
	Rejected(r Route, status int)
	// Fallback is called when the version picked for a request has no
	// ready endpoint and the request goes to version to instead.
	Fallback(picked Route, to string)
	// HoldStarted and HoldEnded bracket the time a request waits for model
	// to get a ready endpoint.
	HoldStarted(model types.NamespacedName)
	HoldEnded(model types.NamespacedName)
}

type nopObserver struct{}

func (nopObserver) Started(Route)                      {}
func (nopObserver) FirstToken(Route, time.Duration)    {}
func (nopObserver) Finished(Route, int, time.Duration) {}
func (nopObserver) Rejected(Route, int)                {}
func (nopObserver) Fallback(Route, string)             {}
func (nopObserver) HoldStarted(types.NamespacedName)   {}
func (nopObserver) HoldEnded(types.NamespacedName)     {}

// Config configures a Router. Directory is required.
type Config struct {
	Directory    Directory
	Balancer     *Balancer
	PickVersion  VersionPicker
	Observer     Observer
	MaxBodyBytes int64
	// BodyReadTimeout bounds reading the request body. It covers only the
	// body, not the held or streamed response that follows.
	BodyReadTimeout time.Duration
	RetryAfter      time.Duration
	// MaxPendingPerModel bounds the requests held for one model while it
	// has no ready endpoint. Requests beyond it get 503 at once.
	MaxPendingPerModel int
	// MaxHeldBytes bounds the body bytes of the requests held for all
	// models together. Requests that do not fit get 503 at once.
	MaxHeldBytes int64
	// Ready reports whether the router may receive traffic, typically once
	// its caches have synced. Nil means always ready.
	Ready     func() bool
	Transport http.RoundTripper
	Log       logr.Logger
}

// Router is the HTTP handler of the proxy.
type Router struct {
	cfg   Config
	proxy *httputil.ReverseProxy
	mux   *http.ServeMux
	holds *holds

	draining  chan struct{}
	drainOnce sync.Once
}

type targetKey struct{}

// New returns a Router for cfg, filling in defaults for unset fields.
func New(cfg Config) (*Router, error) {
	if cfg.Directory == nil {
		return nil, errors.New("router config: directory is required")
	}
	if cfg.Balancer == nil {
		cfg.Balancer = NewBalancer()
	}
	if cfg.PickVersion == nil {
		cfg.PickVersion = StableOnly
	}
	if cfg.Observer == nil {
		cfg.Observer = nopObserver{}
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if cfg.BodyReadTimeout <= 0 {
		cfg.BodyReadTimeout = DefaultBodyReadTimeout
	}
	if cfg.RetryAfter <= 0 {
		cfg.RetryAfter = DefaultRetryAfter
	}
	if cfg.MaxPendingPerModel <= 0 {
		cfg.MaxPendingPerModel = DefaultMaxPendingPerModel
	}
	if cfg.MaxHeldBytes <= 0 {
		cfg.MaxHeldBytes = DefaultMaxHeldBytes
	}
	if cfg.Ready == nil {
		cfg.Ready = func() bool { return true }
	}

	rt := &Router{cfg: cfg, holds: newHolds(cfg.MaxPendingPerModel, cfg.MaxHeldBytes), draining: make(chan struct{})}
	rt.proxy = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(pr.In.Context().Value(targetKey{}).(*url.URL))
			pr.SetXForwarded()
		},
		Transport: cfg.Transport,
		// Flush every write so streamed tokens reach the client at once.
		FlushInterval: -1,
		ErrorHandler:  rt.proxyError,
	}

	mux := http.NewServeMux()
	for _, p := range []string{"/v1/chat/completions", "/v1/completions", "/v1/embeddings"} {
		mux.HandleFunc("POST "+p, rt.serveInference)
	}
	mux.HandleFunc("GET /v1/models", rt.serveModels)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", rt.serveReady)
	rt.mux = mux
	return rt, nil
}

// ModelChanged wakes the requests held for model, so they resolve it and
// read its endpoints again. Call it on every change to the ModelDeployment or
// its EndpointSlices, deletes included.
func (rt *Router) ModelChanged(model types.NamespacedName) {
	rt.holds.notify(model)
}

// Drain answers every held request with 503 and Retry-After, and fails the
// readiness probe, so clients retry against another replica. Requests that
// would be held afterwards get 503 at once. Call it before shutting down the
// HTTP server, whose graceful shutdown would otherwise wait on held requests.
func (rt *Router) Drain() {
	rt.drainOnce.Do(func() { close(rt.draining) })
}

func (rt *Router) isDraining() bool {
	select {
	case <-rt.draining:
		return true
	default:
		return false
	}
}

// ServeHTTP implements http.Handler.
func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rt.mux.ServeHTTP(w, r)
}

func (rt *Router) serveReady(w http.ResponseWriter, _ *http.Request) {
	if !rt.cfg.Ready() || rt.isDraining() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (rt *Router) serveModels(w http.ResponseWriter, r *http.Request) {
	if !rt.ready(w) {
		return
	}
	infos, err := rt.cfg.Directory.Models(r.Context())
	if err != nil {
		rt.cfg.Log.Error(err, "Failed to list models")
		rt.writeError(w, http.StatusInternalServerError, "failed to list models", "", "")
		return
	}
	list := modelList{Object: "list", Data: make([]modelObject, 0, len(infos))}
	for _, m := range infos {
		list.Data = append(list.Data, modelObject{ID: m.ID, Object: "model", Created: m.Created.Unix(), OwnedBy: "hafen"})
	}
	if err := writeJSON(w, http.StatusOK, list); err != nil {
		rt.cfg.Log.V(1).Info("Failed to write model list", "err", err)
	}
}

// readBody reads the request body under BodyReadTimeout. The deadline is
// cleared afterwards, since the connection then stays open for the hold at
// zero and the response stream, which may both take minutes.
func (rt *Router) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(rt.cfg.BodyReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, fmt.Errorf("set body read deadline: %w", err)
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, rt.cfg.MaxBodyBytes))
	if err != nil {
		return nil, err
	}
	if err := rc.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return nil, fmt.Errorf("clear body read deadline: %w", err)
	}
	return body, nil
}

func (rt *Router) serveInference(w http.ResponseWriter, r *http.Request) {
	if !rt.ready(w) {
		return
	}
	ctx := r.Context()
	body, err := rt.readBody(w, r)
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			rt.writeError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("request body is larger than %d bytes", rt.cfg.MaxBodyBytes), "", codeBodyTooLarge)
			return
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			rt.writeError(w, http.StatusRequestTimeout,
				fmt.Sprintf("request body not received within %s", rt.cfg.BodyReadTimeout), "", codeBodyTimeout)
			return
		}
		rt.writeError(w, http.StatusBadRequest, "failed to read request body", "", "")
		return
	}

	requested, err := parseModel(body)
	switch {
	case errors.Is(err, errModelMissing):
		rt.writeError(w, http.StatusBadRequest, "you must provide a model parameter", paramModel, codeModelRequired)
		return
	case errors.Is(err, errModelType):
		rt.writeError(w, http.StatusBadRequest, "invalid model param, it must be a string", paramModel, codeModelInvalid)
		return
	case err != nil:
		rt.writeError(w, http.StatusBadRequest, "request body is not valid JSON", "", codeInvalidJSON)
		return
	}

	model, err := rt.cfg.Directory.Resolve(ctx, requested)
	if err != nil {
		rt.resolveError(w, requested, err)
		return
	}
	// The runtime serves the ModelDeployment name (ADR 0012), so a
	// namespace-qualified name is only for the router.
	if requested != model.Name {
		if body, err = replaceModel(body, model.Name); err != nil {
			rt.writeError(w, http.StatusBadRequest, "request body is not valid JSON", "", codeInvalidJSON)
			return
		}
	}

	route, addrs, err := rt.route(ctx, model)
	if err == nil && len(addrs) == 0 {
		route, addrs, err = rt.hold(ctx, requested, model, route, int64(len(body)))
	}
	if err != nil {
		rt.holdError(w, r, route, requested, err)
		return
	}

	addr, release := rt.cfg.Balancer.Acquire(route.Model.String()+"/"+route.Version, addrs)
	defer release()

	r.Body = io.NopCloser(bytes.NewReader(body))
	// The body is now fully buffered, so send it with a fixed length even if
	// the client used chunked encoding.
	r.ContentLength = int64(len(body))
	r.TransferEncoding = nil
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }

	start := time.Now()
	rec := &observedWriter{ResponseWriter: w, status: http.StatusOK, start: start,
		onFirstToken: func(d time.Duration) { rt.cfg.Observer.FirstToken(route, d) }}
	rt.cfg.Observer.Started(route)
	defer func() {
		rec.finish()
		rt.cfg.Observer.Finished(route, rec.status, time.Since(start))
	}()

	target := &url.URL{Scheme: "http", Host: addr}
	rt.proxy.ServeHTTP(rec, r.WithContext(context.WithValue(ctx, targetKey{}, target)))
}

var (
	errHoldTimeout    = errors.New("no ready endpoint before the cold start timeout")
	errTooManyPending = errors.New("too many requests held for the model")
	errHeldBytesFull  = errors.New("the held requests of all models reached the size limit")
	errDraining       = errors.New("the router is shutting down")
)

func coldStartTimeout(m Model) time.Duration {
	if m.ColdStartTimeout > 0 {
		return m.ColdStartTimeout
	}
	return DefaultColdStartTimeout
}

// hold waits until the requested model has a ready endpoint, the timeout
// passes, the client goes away or the router drains, which covers a model
// scaling up from zero. Every wake resolves the model again, since it may have
// been deleted or its traffic split may have changed. It returns the route the
// request ends up on. size is the length of the request body, which stays in
// memory for the wait.
func (rt *Router) hold(ctx context.Context, requested string, m Model, route Route, size int64) (Route, []string, error) {
	key := m.NamespacedName
	if rt.isDraining() {
		return route, nil, errDraining
	}
	if err := rt.holds.enter(key, size); err != nil {
		return route, nil, err
	}
	defer rt.holds.leave(key, size)
	rt.cfg.Observer.HoldStarted(key)
	defer rt.cfg.Observer.HoldEnded(key)

	start := time.Now()
	timer := time.NewTimer(coldStartTimeout(m))
	defer timer.Stop()
	for {
		wake := rt.holds.wakeup(key)
		m, err := rt.cfg.Directory.Resolve(ctx, requested)
		if err != nil {
			return route, nil, err
		}
		var addrs []string
		route, addrs, err = rt.route(ctx, m)
		if err != nil || len(addrs) > 0 {
			if err == nil {
				rt.cfg.Log.V(1).Info("Released held request", "model", route.Model, "version", route.Version,
					"waited", time.Since(start), "endpoints", len(addrs))
			}
			return route, addrs, err
		}
		select {
		case <-wake:
		case <-timer.C:
			return route, nil, errHoldTimeout
		case <-ctx.Done():
			return route, nil, ctx.Err()
		case <-rt.draining:
			return route, nil, errDraining
		}
	}
}

// route picks the version of m for one request and returns its ready
// endpoints. When the picked version has none, it falls back to the other
// version if that one has some. No endpoints for either means the request has
// to be held.
func (rt *Router) route(ctx context.Context, m Model) (Route, []string, error) {
	route := Route{Model: m.NamespacedName, Version: rt.cfg.PickVersion(m)}
	addrs, err := rt.cfg.Directory.Endpoints(ctx, route.Model, route.Version)
	if err != nil || len(addrs) > 0 {
		return route, addrs, err
	}
	other, ok := fallbackVersion(m, route.Version)
	if !ok {
		return route, nil, nil
	}
	alt, err := rt.cfg.Directory.Endpoints(ctx, route.Model, other)
	if err != nil || len(alt) == 0 {
		return route, nil, err
	}
	rt.cfg.Observer.Fallback(route, other)
	return Route{Model: route.Model, Version: other}, alt, nil
}

func (rt *Router) holdError(w http.ResponseWriter, r *http.Request, route Route, requested string, err error) {
	_, ambiguous := errors.AsType[*AmbiguousModelError](err)
	switch {
	case errors.Is(err, ErrModelNotFound) || ambiguous:
		rt.resolveError(w, requested, err)
	case errors.Is(err, errDraining):
		rt.cfg.Observer.Rejected(route, http.StatusServiceUnavailable)
		rt.setRetryAfter(w)
		rt.writeError(w, http.StatusServiceUnavailable, "the router is shutting down, retry", "", codeNotReady)
	case errors.Is(err, errHoldTimeout):
		rt.cfg.Log.Info("Held request timed out", "model", route.Model, "version", route.Version,
			"pending", rt.holds.pending(route.Model))
		rt.reject(w, route, http.StatusServiceUnavailable,
			fmt.Sprintf("model %s has no ready replicas", requested), codeNoReadyEndpoint)
	case errors.Is(err, errTooManyPending):
		rt.cfg.Log.Info("Too many held requests", "model", route.Model, "max", rt.cfg.MaxPendingPerModel)
		rt.reject(w, route, http.StatusServiceUnavailable,
			fmt.Sprintf("model %s is starting and has too many waiting requests", requested), codeTooManyPending)
	case errors.Is(err, errHeldBytesFull):
		rt.cfg.Log.Info("Held requests reached the size limit", "model", route.Model, "maxBytes", rt.cfg.MaxHeldBytes)
		rt.cfg.Observer.Rejected(route, http.StatusServiceUnavailable)
		rt.setRetryAfter(w)
		rt.writeError(w, http.StatusServiceUnavailable,
			fmt.Sprintf("model %s is starting and the router has no room to hold this request, retry", requested),
			"", codeHeldBytesFull)
	case r.Context().Err() != nil:
		rt.cfg.Log.V(1).Info("Client cancelled held request", "model", route.Model, "version", route.Version)
		// The client is gone, so the status only reaches the observer.
		rt.cfg.Observer.Rejected(route, 499)
	default:
		rt.cfg.Log.Error(err, "Failed to find endpoints", "model", route.Model, "version", route.Version)
		rt.cfg.Observer.Rejected(route, http.StatusInternalServerError)
		rt.writeError(w, http.StatusInternalServerError, "failed to find endpoints", "", "")
	}
}

func (rt *Router) reject(w http.ResponseWriter, route Route, status int, msg, code string) {
	rt.cfg.Observer.Rejected(route, status)
	rt.setRetryAfter(w)
	rt.writeError(w, status, msg, paramModel, code)
}

// ready answers 503 until the router's caches have synced, since an empty
// cache would otherwise turn every model into a 404.
func (rt *Router) ready(w http.ResponseWriter) bool {
	if rt.cfg.Ready() {
		return true
	}
	rt.setRetryAfter(w)
	rt.writeError(w, http.StatusServiceUnavailable, "the router is starting, retry shortly", "", codeNotReady)
	return false
}

func (rt *Router) setRetryAfter(w http.ResponseWriter) {
	w.Header().Set("Retry-After", strconv.Itoa(int(rt.cfg.RetryAfter.Round(time.Second)/time.Second)))
}

func (rt *Router) resolveError(w http.ResponseWriter, requested string, err error) {
	if amb, ok := errors.AsType[*AmbiguousModelError](err); ok {
		rt.writeError(w, http.StatusBadRequest, amb.Error(), paramModel, codeModelAmbiguous)
		return
	}
	if errors.Is(err, ErrModelNotFound) {
		rt.writeError(w, http.StatusNotFound,
			fmt.Sprintf("the model %q does not exist", requested), paramModel, codeModelNotFound)
		return
	}
	rt.cfg.Log.Error(err, "Failed to resolve model", "model", requested)
	rt.writeError(w, http.StatusInternalServerError, "failed to resolve model", "", "")
}

func (rt *Router) proxyError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		rt.cfg.Log.V(1).Info("Client cancelled request", "upstream", r.URL.Host, "path", r.URL.Path)
		// The client is gone, so the status only reaches the observer.
		w.WriteHeader(499)
		return
	}
	rt.cfg.Log.Error(err, "Upstream request failed", "upstream", r.URL.Host, "path", r.URL.Path)
	rt.writeError(w, http.StatusBadGateway, "the model server did not respond", "", codeUpstream)
}

func (rt *Router) writeError(w http.ResponseWriter, status int, msg, param, code string) {
	if err := writeError(w, status, msg, param, code); err != nil {
		rt.cfg.Log.V(1).Info("Failed to write error response", "status", status, "err", err)
	}
}

// observedWriter records the response status and the time to first token,
// measured from start, the moment the request is sent upstream. For a
// server-sent event stream that is the first event carrying generated output,
// or the first body byte when none is found within maxTTFTScanBytes or before
// the stream ends. For any other response it is the time to the response
// headers, which for a non-streaming completion includes the whole
// generation. Error responses are not timed: a failing version often answers
// fast, which would make it look better, and errors are counted on their own.
type observedWriter struct {
	http.ResponseWriter
	status       int
	wroteHeader  bool
	start        time.Time
	onFirstToken func(time.Duration)

	timed     bool
	stream    *sseTokenScanner
	firstByte time.Duration
}

func (o *observedWriter) WriteHeader(code int) {
	// Informational responses come before the real one.
	if !o.wroteHeader && code >= http.StatusOK {
		o.status, o.wroteHeader = code, true
		switch {
		case code >= http.StatusBadRequest:
			o.timed = true
		case strings.HasPrefix(o.Header().Get("Content-Type"), "text/event-stream"):
			o.stream = newSSETokenScanner(maxTTFTScanBytes)
			o.firstByte = -1
		default:
			o.observe(time.Since(o.start))
		}
	}
	o.ResponseWriter.WriteHeader(code)
}

func (o *observedWriter) Write(b []byte) (int, error) {
	if !o.wroteHeader {
		o.WriteHeader(http.StatusOK)
	}
	if o.stream != nil && !o.timed && len(b) > 0 {
		now := time.Since(o.start)
		if o.firstByte < 0 {
			o.firstByte = now
		}
		switch found, exhausted := o.stream.feed(b); {
		case found:
			o.observe(now)
		case exhausted:
			o.observe(o.firstByte)
		}
	}
	return o.ResponseWriter.Write(b)
}

// finish times a stream that ended without generated output at its first
// byte.
func (o *observedWriter) finish() {
	if o.stream != nil && !o.timed && o.firstByte >= 0 {
		o.observe(o.firstByte)
	}
}

func (o *observedWriter) observe(d time.Duration) {
	if o.timed {
		return
	}
	o.timed = true
	o.stream = nil
	o.onFirstToken(d)
}

// Unwrap lets http.ResponseController reach Flush on the real writer, which
// ReverseProxy needs to stream.
func (o *observedWriter) Unwrap() http.ResponseWriter { return o.ResponseWriter }
