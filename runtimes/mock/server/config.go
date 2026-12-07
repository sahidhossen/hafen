package server

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Environment variables read by ConfigFromEnv.
const (
	EnvPort      = "MOCK_PORT"
	EnvModelName = "MOCK_MODEL_NAME"
	// EnvServedModelName is the name Hafen gives every custom runtime. It is
	// used when MOCK_MODEL_NAME is unset, so the mock runs under Hafen as is.
	EnvServedModelName   = "SERVED_MODEL_NAME"
	EnvOutputTokens      = "MOCK_OUTPUT_TOKENS"
	EnvResponseText      = "MOCK_RESPONSE_TEXT"
	EnvTokensPerSecond   = "MOCK_TOKENS_PER_SECOND"
	EnvTTFT              = "MOCK_TTFT"
	EnvErrorRate         = "MOCK_ERROR_RATE"
	EnvMaxConcurrency    = "MOCK_MAX_CONCURRENCY"
	EnvKVCachePerRequest = "MOCK_KV_CACHE_PER_REQUEST"
	EnvStartupDelay      = "MOCK_STARTUP_DELAY"
	// EnvFaultRevision limits MOCK_ERROR_RATE and MOCK_TTFT to one model
	// revision. Stable and canary share one engine image and differ only in
	// MODEL_REVISION, so this is how a test makes just the canary unhealthy.
	EnvFaultRevision = "MOCK_FAULT_REVISION"
	// EnvModelRevision is the model revision Hafen gives every custom runtime.
	EnvModelRevision = "MODEL_REVISION"
)

// Defaults used when an environment variable is unset or empty.
const (
	DefaultPort         = 8000
	DefaultModelName    = "mock-model"
	DefaultOutputTokens = 16
	// DefaultKVCachePerRequest makes ten running requests fill the cache,
	// so cache pressure shows up at modest test load.
	DefaultKVCachePerRequest = 0.1
)

// Config controls how the mock server behaves.
type Config struct {
	// Port is the TCP port the server listens on.
	Port int
	// ModelName is the only model id the server reports and accepts.
	ModelName string
	// OutputTokens is the number of tokens generated per response.
	OutputTokens int
	// ResponseText, when set, is streamed word by word instead of filler
	// tokens, repeating from the start when a response needs more tokens
	// than it has words. Empty keeps the filler tokens.
	ResponseText string
	// TokensPerSecond paces token generation. Zero means no delay.
	TokensPerSecond float64
	// TTFT is an extra delay before the first token of every response.
	TTFT time.Duration
	// ErrorRate is the fraction of requests, 0 to 1, answered with a 500.
	ErrorRate float64
	// MaxConcurrency caps running requests; the rest wait in a FIFO queue.
	// Zero means unlimited.
	MaxConcurrency int
	// KVCachePerRequest is the KV cache fraction each running request uses.
	KVCachePerRequest float64
	// StartupDelay keeps /health failing for this long after start, like a
	// model loading.
	StartupDelay time.Duration
}

// DefaultConfig returns the configuration used when no environment variables are set.
func DefaultConfig() Config {
	return Config{
		Port:              DefaultPort,
		ModelName:         DefaultModelName,
		OutputTokens:      DefaultOutputTokens,
		KVCachePerRequest: DefaultKVCachePerRequest,
	}
}

// ConfigFromEnv builds a Config from environment variables, looked up through getenv
// so tests do not have to mutate the process environment.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := DefaultConfig()
	p := envParser{getenv: getenv}

	p.int(EnvPort, &cfg.Port)
	for _, key := range []string{EnvModelName, EnvServedModelName} {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			cfg.ModelName = v
			break
		}
	}
	p.int(EnvOutputTokens, &cfg.OutputTokens)
	cfg.ResponseText = getenv(EnvResponseText)
	p.float(EnvTokensPerSecond, &cfg.TokensPerSecond)
	p.duration(EnvTTFT, &cfg.TTFT)
	p.float(EnvErrorRate, &cfg.ErrorRate)
	p.int(EnvMaxConcurrency, &cfg.MaxConcurrency)
	p.float(EnvKVCachePerRequest, &cfg.KVCachePerRequest)
	p.duration(EnvStartupDelay, &cfg.StartupDelay)

	if len(p.errs) > 0 {
		return Config{}, errors.Join(p.errs...)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	if rev := strings.TrimSpace(getenv(EnvFaultRevision)); rev != "" && strings.TrimSpace(getenv(EnvModelRevision)) != rev {
		cfg.ErrorRate, cfg.TTFT = 0, 0
	}
	return cfg, nil
}

// Validate reports every invalid field in cfg.
func (c Config) Validate() error {
	var errs []error
	if c.Port < 1 || c.Port > 65535 {
		errs = append(errs, fmt.Errorf("port %d: must be between 1 and 65535", c.Port))
	}
	if strings.TrimSpace(c.ModelName) == "" {
		errs = append(errs, errors.New("model name: must not be empty"))
	}
	if c.OutputTokens < 1 {
		errs = append(errs, fmt.Errorf("output tokens %d: must be at least 1", c.OutputTokens))
	}
	if c.TokensPerSecond < 0 || !isFinite(c.TokensPerSecond) {
		errs = append(errs, fmt.Errorf("tokens per second %v: must be a finite number, zero or positive", c.TokensPerSecond))
	}
	if c.TTFT < 0 {
		errs = append(errs, fmt.Errorf("ttft %v: must not be negative", c.TTFT))
	}
	if c.ErrorRate < 0 || c.ErrorRate > 1 || !isFinite(c.ErrorRate) {
		errs = append(errs, fmt.Errorf("error rate %v: must be between 0 and 1", c.ErrorRate))
	}
	if c.MaxConcurrency < 0 {
		errs = append(errs, fmt.Errorf("max concurrency %d: must be zero (unlimited) or positive", c.MaxConcurrency))
	}
	if c.KVCachePerRequest < 0 || c.KVCachePerRequest > 1 || !isFinite(c.KVCachePerRequest) {
		errs = append(errs, fmt.Errorf("kv cache per request %v: must be between 0 and 1", c.KVCachePerRequest))
	}
	if c.StartupDelay < 0 {
		errs = append(errs, fmt.Errorf("startup delay %v: must not be negative", c.StartupDelay))
	}
	return errors.Join(errs...)
}

func isFinite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}

// envParser parses optional environment variables, collecting every error so
// a misconfigured pod reports all problems at once.
type envParser struct {
	getenv func(string) string
	errs   []error
}

func (p *envParser) lookup(key string) (string, bool) {
	v := strings.TrimSpace(p.getenv(key))
	return v, v != ""
}

func (p *envParser) int(key string, dst *int) {
	if v, ok := p.lookup(key); ok {
		n, err := strconv.Atoi(v)
		if err != nil {
			p.errs = append(p.errs, fmt.Errorf("%s=%q: not an integer", key, v))
			return
		}
		*dst = n
	}
}

func (p *envParser) float(key string, dst *float64) {
	if v, ok := p.lookup(key); ok {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			p.errs = append(p.errs, fmt.Errorf("%s=%q: not a number", key, v))
			return
		}
		*dst = f
	}
}

func (p *envParser) duration(key string, dst *time.Duration) {
	if v, ok := p.lookup(key); ok {
		d, err := time.ParseDuration(v)
		if err != nil {
			p.errs = append(p.errs, fmt.Errorf("%s=%q: not a duration such as 500ms or 2s", key, v))
			return
		}
		*dst = d
	}
}
