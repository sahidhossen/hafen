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
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
)

const (
	// DefaultMaxBodyBytes bounds request bodies so a bad client cannot
	// exhaust memory.
	DefaultMaxBodyBytes = 10 << 20
	// DefaultRetryAfter is sent with 503 when a model has no ready endpoint.
	DefaultRetryAfter = 5 * time.Second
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
	// FirstByte is called when the first response body byte is written.
	FirstByte(r Route, sinceStart time.Duration)
	Finished(r Route, status int, sinceStart time.Duration)
}

type nopObserver struct{}

func (nopObserver) Started(Route)                      {}
func (nopObserver) FirstByte(Route, time.Duration)     {}
func (nopObserver) Finished(Route, int, time.Duration) {}

// Config configures a Router. Directory is required.
type Config struct {
	Directory    Directory
	Balancer     *Balancer
	PickVersion  VersionPicker
	Observer     Observer
	MaxBodyBytes int64
	RetryAfter   time.Duration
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
	if cfg.RetryAfter <= 0 {
		cfg.RetryAfter = DefaultRetryAfter
	}
	if cfg.Ready == nil {
		cfg.Ready = func() bool { return true }
	}

	rt := &Router{cfg: cfg}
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

// ServeHTTP implements http.Handler.
func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rt.mux.ServeHTTP(w, r)
}

func (rt *Router) serveReady(w http.ResponseWriter, _ *http.Request) {
	if !rt.cfg.Ready() {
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

func (rt *Router) serveInference(w http.ResponseWriter, r *http.Request) {
	if !rt.ready(w) {
		return
	}
	ctx := r.Context()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, rt.cfg.MaxBodyBytes))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			rt.writeError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("request body is larger than %d bytes", rt.cfg.MaxBodyBytes), "", codeBodyTooLarge)
			return
		}
		rt.writeError(w, http.StatusBadRequest, "failed to read request body", "", "")
		return
	}

	requested, err := parseModel(body)
	switch {
	case errors.Is(err, errModelMissing):
		rt.writeError(w, http.StatusBadRequest, "you must provide a model parameter", "model", codeModelRequired)
		return
	case errors.Is(err, errModelType):
		rt.writeError(w, http.StatusBadRequest, "invalid model param, it must be a string", "model", codeModelInvalid)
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

	route := Route{Model: model.NamespacedName, Version: rt.cfg.PickVersion(model)}
	addrs, err := rt.cfg.Directory.Endpoints(ctx, route.Model, route.Version)
	if err != nil {
		rt.cfg.Log.Error(err, "Failed to list endpoints", "model", route.Model, "version", route.Version)
		rt.writeError(w, http.StatusInternalServerError, "failed to find endpoints", "", "")
		return
	}
	if len(addrs) == 0 {
		rt.setRetryAfter(w)
		rt.writeError(w, http.StatusServiceUnavailable,
			fmt.Sprintf("model %s has no ready replicas", requested), "model", codeNoReadyEndpoint)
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
	rec := &observedWriter{ResponseWriter: w, status: http.StatusOK, onFirstByte: func() {
		rt.cfg.Observer.FirstByte(route, time.Since(start))
	}}
	rt.cfg.Observer.Started(route)
	defer func() { rt.cfg.Observer.Finished(route, rec.status, time.Since(start)) }()

	target := &url.URL{Scheme: "http", Host: addr}
	rt.proxy.ServeHTTP(rec, r.WithContext(context.WithValue(ctx, targetKey{}, target)))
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
		rt.writeError(w, http.StatusBadRequest, amb.Error(), "model", codeModelAmbiguous)
		return
	}
	if errors.Is(err, ErrModelNotFound) {
		rt.writeError(w, http.StatusNotFound,
			fmt.Sprintf("the model %q does not exist", requested), "model", codeModelNotFound)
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

// observedWriter records the response status and the first body write.
type observedWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	wroteBody   bool
	onFirstByte func()
}

func (o *observedWriter) WriteHeader(code int) {
	if !o.wroteHeader {
		o.status, o.wroteHeader = code, true
	}
	o.ResponseWriter.WriteHeader(code)
}

func (o *observedWriter) Write(b []byte) (int, error) {
	o.wroteHeader = true
	if !o.wroteBody && len(b) > 0 {
		o.wroteBody = true
		o.onFirstByte()
	}
	return o.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach Flush on the real writer, which
// ReverseProxy needs to stream.
func (o *observedWriter) Unwrap() http.ResponseWriter { return o.ResponseWriter }
