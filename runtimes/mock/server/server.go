// Package server implements a mock model server that speaks the subset of
// vLLM's OpenAI-compatible API Hafen relies on, so tests can run without a
// real model.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// maxBodyBytes bounds request bodies so a bad client cannot exhaust memory.
	maxBodyBytes = 10 << 20

	finishStop   = "stop"
	finishLength = "length"

	errTypeInvalidRequest = "invalid_request_error"
	errTypeServer         = "server_error"
)

// Server serves the mock OpenAI-compatible API.
type Server struct {
	cfg     Config
	log     *slog.Logger
	ready   atomic.Bool
	nextID  atomic.Uint64
	created int64
	readyAt time.Time
	now     func() time.Time
	metrics *metrics
	limiter *limiter

	randMu sync.Mutex
	rand   *rand.Rand
}

// Option customizes a Server, mainly so tests can control time and chance.
type Option func(*Server)

// WithClock replaces time.Now for the startup delay and TTFT measurements.
func WithClock(now func() time.Time) Option {
	return func(s *Server) { s.now = now }
}

// WithRand sets the random source that decides which requests fail under
// Config.ErrorRate. A seeded source makes failures reproducible.
func WithRand(r *rand.Rand) Option {
	return func(s *Server) { s.rand = r }
}

// New returns a Server for cfg. /health reports not ready until SetReady(true)
// is called and Config.StartupDelay has passed since New.
func New(cfg Config, log *slog.Logger, opts ...Option) (*Server, error) {
	s := &Server{
		cfg: cfg,
		log: log,
		now: time.Now,
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.rand == nil {
		s.rand = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	}
	m, err := newMetrics(cfg.ModelName)
	if err != nil {
		return nil, fmt.Errorf("register metrics: %w", err)
	}
	s.metrics = m
	s.limiter = newLimiter(cfg.MaxConcurrency, s.observeLoad)
	start := s.now()
	s.created = start.Unix()
	s.readyAt = start.Add(cfg.StartupDelay)
	return s, nil
}

// SetReady controls whether /health reports the model as loaded.
func (s *Server) SetReady(ready bool) {
	s.ready.Store(ready)
}

func (s *Server) observeLoad(running, waiting int) {
	s.metrics.running.Set(float64(running))
	s.metrics.waiting.Set(float64(waiting))
	usage := min(1, float64(running)*s.cfg.KVCachePerRequest)
	s.metrics.kvCache.Set(usage)
	s.metrics.gpuCache.Set(usage)
}

// Handler returns the HTTP handler with all routes registered.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.Handle("GET /metrics", s.metrics.handler())
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("POST /v1/completions", s.handleCompletions)
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if !s.ready.Load() || s.now().Before(s.readyAt) {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, modelList{
		Object: "list",
		Data: []modelCard{{
			ID:      s.cfg.ModelName,
			Object:  "model",
			Created: s.created,
			OwnedBy: "hafen",
		}},
	})
}

func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	var req chatCompletionRequest
	if !s.decode(w, r, &req) || !s.checkModel(w, req.Model) {
		return
	}
	if len(req.Messages) == 0 {
		s.writeError(w, http.StatusBadRequest, "messages is required", "messages", "")
		return
	}
	texts := make([]string, 0, len(req.Messages))
	for i, m := range req.Messages {
		text, err := messageText(m.Content)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, fmt.Sprintf("messages[%d]: %v", i, err), "messages", "")
			return
		}
		texts = append(texts, text)
	}
	n, finish, ok := s.outputTokens(w, req.MaxTokens)
	if !ok {
		return
	}

	g := generation{
		endpoint:     "chat",
		id:           s.newID("chatcmpl"),
		start:        s.now(),
		promptTokens: countWords(texts...),
		tokens:       n,
		finish:       finish,
		stream:       req.Stream,
		includeUsage: req.StreamOptions != nil && req.StreamOptions.IncludeUsage,
	}
	release, ok := s.admit(w, r, g)
	if !ok {
		return
	}
	defer release()

	if g.stream {
		s.streamChat(w, r, g)
		return
	}
	text, err := s.generate(r.Context(), g, nil)
	if err != nil {
		s.logCancelled(g, err)
		return
	}
	s.writeJSON(w, http.StatusOK, chatCompletion{
		ID:      g.id,
		Object:  "chat.completion",
		Created: g.start.Unix(),
		Model:   s.cfg.ModelName,
		Choices: []chatChoice{{
			Message:      assistantMessage{Role: "assistant", Content: text},
			FinishReason: g.finish,
		}},
		Usage: g.usage(),
	})
	s.done(g)
}

func (s *Server) handleCompletions(w http.ResponseWriter, r *http.Request) {
	var req completionRequest
	if !s.decode(w, r, &req) || !s.checkModel(w, req.Model) {
		return
	}
	prompts, err := promptTexts(req.Prompt)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error(), "prompt", "")
		return
	}
	n, finish, ok := s.outputTokens(w, req.MaxTokens)
	if !ok {
		return
	}

	g := generation{
		endpoint:     "completions",
		id:           s.newID("cmpl"),
		start:        s.now(),
		promptTokens: countWords(prompts...),
		tokens:       n,
		finish:       finish,
		stream:       req.Stream,
		includeUsage: req.StreamOptions != nil && req.StreamOptions.IncludeUsage,
	}
	release, ok := s.admit(w, r, g)
	if !ok {
		return
	}
	defer release()

	if g.stream {
		s.streamCompletion(w, r, g)
		return
	}
	text, err := s.generate(r.Context(), g, nil)
	if err != nil {
		s.logCancelled(g, err)
		return
	}
	u := g.usage()
	s.writeJSON(w, http.StatusOK, completion{
		ID:      g.id,
		Object:  "text_completion",
		Created: g.start.Unix(),
		Model:   s.cfg.ModelName,
		Choices: []completionChoice{{Text: text, FinishReason: &g.finish}},
		Usage:   &u,
	})
	s.done(g)
}

func (s *Server) streamChat(w http.ResponseWriter, r *http.Request, g generation) {
	sse := newSSEWriter(w)
	chunk := func(delta chatDelta, finish *string) chatCompletionChunk {
		return chatCompletionChunk{
			ID:      g.id,
			Object:  "chat.completion.chunk",
			Created: g.start.Unix(),
			Model:   s.cfg.ModelName,
			Choices: []chatChunkChoice{{Delta: delta, FinishReason: finish}},
		}
	}

	// vLLM sends the role in its own first chunk before any content.
	if err := sse.send(chunk(chatDelta{Role: "assistant"}, nil)); err != nil {
		s.logCancelled(g, err)
		return
	}
	_, err := s.generate(r.Context(), g, func(token string) error {
		return sse.send(chunk(chatDelta{Content: token}, nil))
	})
	if err == nil {
		err = sse.send(chunk(chatDelta{}, &g.finish))
	}
	if err == nil && g.includeUsage {
		u := g.usage()
		final := chunk(chatDelta{}, nil)
		final.Choices = []chatChunkChoice{}
		final.Usage = &u
		err = sse.send(final)
	}
	if err == nil {
		err = sse.done()
	}
	if err != nil {
		s.logCancelled(g, err)
		return
	}
	s.done(g)
}

func (s *Server) streamCompletion(w http.ResponseWriter, r *http.Request, g generation) {
	sse := newSSEWriter(w)
	chunk := func(text string, finish *string) completion {
		return completion{
			ID:      g.id,
			Object:  "text_completion",
			Created: g.start.Unix(),
			Model:   s.cfg.ModelName,
			Choices: []completionChoice{{Text: text, FinishReason: finish}},
		}
	}

	_, err := s.generate(r.Context(), g, func(token string) error {
		return sse.send(chunk(token, nil))
	})
	if err == nil {
		err = sse.send(chunk("", &g.finish))
	}
	if err == nil && g.includeUsage {
		u := g.usage()
		final := chunk("", nil)
		final.Choices = []completionChoice{}
		final.Usage = &u
		err = sse.send(final)
	}
	if err == nil {
		err = sse.done()
	}
	if err != nil {
		s.logCancelled(g, err)
		return
	}
	s.done(g)
}

// admit applies the injected error rate and the concurrency limit. On
// success the caller must call the returned release func when done.
func (s *Server) admit(w http.ResponseWriter, r *http.Request, g generation) (func(), bool) {
	if s.injectError() {
		s.metrics.errors.Inc()
		s.writeError(w, http.StatusInternalServerError, "injected failure, see MOCK_ERROR_RATE", "", "")
		s.log.Info("request failed on purpose", "endpoint", g.endpoint, "id", g.id, "errorRate", s.cfg.ErrorRate)
		return nil, false
	}
	if err := s.limiter.acquire(r.Context()); err != nil {
		s.logCancelled(g, err)
		return nil, false
	}
	return s.limiter.release, true
}

func (s *Server) injectError() bool {
	if s.cfg.ErrorRate <= 0 {
		return false
	}
	s.randMu.Lock()
	defer s.randMu.Unlock()
	return s.rand.Float64() < s.cfg.ErrorRate
}

// generate produces g.tokens tokens, calling emit for each one as it is
// produced, and returns the full text. The tokens are the words of
// Config.ResponseText in order, repeating, when it is set, and filler
// tokens otherwise. The first token arrives after Config.TTFT when set,
// the rest at Config.TokensPerSecond. It stops early when ctx is done.
func (s *Server) generate(ctx context.Context, g generation, emit func(token string) error) (string, error) {
	var interval time.Duration
	if s.cfg.TokensPerSecond > 0 {
		interval = time.Duration(float64(time.Second) / s.cfg.TokensPerSecond)
	}

	words := strings.Fields(s.cfg.ResponseText)

	var b strings.Builder
	for i := range g.tokens {
		delay := interval
		if i == 0 && s.cfg.TTFT > 0 {
			delay = s.cfg.TTFT
		}
		if err := sleep(ctx, delay); err != nil {
			return "", err
		}
		token := "token" + strconv.Itoa(i)
		if len(words) > 0 {
			token = words[i%len(words)]
		}
		if i > 0 {
			token = " " + token
		}
		b.WriteString(token)
		s.metrics.tokens.Inc()
		if emit != nil {
			if err := emit(token); err != nil {
				return "", err
			}
		}
		if i == 0 {
			s.metrics.ttft.Observe(s.now().Sub(g.start).Seconds())
		}
	}
	return b.String(), nil
}

// sleep waits for d or until ctx is done, whichever comes first.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// decode reads a JSON request body into v and writes a 400 on failure.
func (s *Server) decode(w http.ResponseWriter, r *http.Request, v any) bool {
	body := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if err := json.NewDecoder(body).Decode(v); err != nil {
		if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
			s.writeError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("request body exceeds %d bytes", tooLarge.Limit), "", "")
			return false
		}
		s.writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error(), "", "")
		return false
	}
	return true
}

// checkModel writes an error unless model names the served model.
func (s *Server) checkModel(w http.ResponseWriter, model string) bool {
	switch model {
	case "":
		s.writeError(w, http.StatusBadRequest, "model is required", "model", "")
		return false
	case s.cfg.ModelName:
		return true
	default:
		s.writeError(w, http.StatusNotFound,
			fmt.Sprintf("the model %q does not exist", model), "model", "model_not_found")
		return false
	}
}

// outputTokens returns how many tokens to generate and the finish reason,
// capping Config.OutputTokens at the request's max_tokens like a real engine.
func (s *Server) outputTokens(w http.ResponseWriter, maxTokens *int) (int, string, bool) {
	if maxTokens == nil || *maxTokens >= s.cfg.OutputTokens {
		return s.cfg.OutputTokens, finishStop, true
	}
	if *maxTokens < 1 {
		s.writeError(w, http.StatusBadRequest, "max_tokens must be at least 1", "max_tokens", "")
		return 0, "", false
	}
	return *maxTokens, finishLength, true
}

func (s *Server) newID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, s.nextID.Add(1))
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.log.Warn("write response", "err", err)
	}
}

func (s *Server) writeError(w http.ResponseWriter, status int, msg, param, code string) {
	e := apiError{Message: msg, Type: errTypeInvalidRequest}
	if status >= http.StatusInternalServerError {
		e.Type = errTypeServer
	}
	if param != "" {
		e.Param = &param
	}
	if code != "" {
		e.Code = &code
	}
	s.writeJSON(w, status, errorResponse{Error: e})
}

func (s *Server) done(g generation) {
	s.metrics.success.WithLabelValues(g.finish).Inc()
	s.log.Info("request completed",
		"endpoint", g.endpoint, "id", g.id, "stream", g.stream,
		"promptTokens", g.promptTokens, "completionTokens", g.tokens)
}

func (s *Server) logCancelled(g generation, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		s.log.Info("request cancelled by client", "endpoint", g.endpoint, "id", g.id, "stream", g.stream)
		return
	}
	s.log.Warn("request aborted", "endpoint", g.endpoint, "id", g.id, "stream", g.stream, "err", err)
}

// generation holds the per-request values shared by the streaming and
// non-streaming paths of both completion endpoints.
type generation struct {
	endpoint     string
	id           string
	start        time.Time
	promptTokens int
	tokens       int
	finish       string
	stream       bool
	includeUsage bool
}

func (g generation) usage() usage {
	return usage{
		PromptTokens:     g.promptTokens,
		CompletionTokens: g.tokens,
		TotalTokens:      g.promptTokens + g.tokens,
	}
}

// sseWriter writes Server-Sent Events in the format OpenAI clients expect.
type sseWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func newSSEWriter(w http.ResponseWriter) sseWriter {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	return sseWriter{w: w, rc: http.NewResponseController(w)}
}

func (s sseWriter) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal chunk: %w", err)
	}
	return s.write("data: " + string(b) + "\n\n")
}

func (s sseWriter) done() error {
	return s.write("data: [DONE]\n\n")
}

func (s sseWriter) write(data string) error {
	if _, err := s.w.Write([]byte(data)); err != nil {
		return fmt.Errorf("write event: %w", err)
	}
	if err := s.rc.Flush(); err != nil {
		return fmt.Errorf("flush event: %w", err)
	}
	return nil
}
