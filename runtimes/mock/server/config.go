package server

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Environment variables read by ConfigFromEnv.
const (
	EnvPort            = "MOCK_PORT"
	EnvModelName       = "MOCK_MODEL_NAME"
	EnvOutputTokens    = "MOCK_OUTPUT_TOKENS"
	EnvTokensPerSecond = "MOCK_TOKENS_PER_SECOND"
)

// Defaults used when an environment variable is unset or empty.
const (
	DefaultPort         = 8000
	DefaultModelName    = "mock-model"
	DefaultOutputTokens = 16
)

// Config controls how the mock server behaves.
type Config struct {
	// Port is the TCP port the server listens on.
	Port int
	// ModelName is the only model id the server reports and accepts.
	ModelName string
	// OutputTokens is the number of tokens generated per response.
	OutputTokens int
	// TokensPerSecond paces token generation. Zero means no delay.
	TokensPerSecond float64
}

// DefaultConfig returns the configuration used when no environment variables are set.
func DefaultConfig() Config {
	return Config{
		Port:         DefaultPort,
		ModelName:    DefaultModelName,
		OutputTokens: DefaultOutputTokens,
	}
}

// ConfigFromEnv builds a Config from environment variables, looked up through getenv
// so tests do not have to mutate the process environment.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	cfg := DefaultConfig()
	var errs []error

	if v := strings.TrimSpace(getenv(EnvPort)); v != "" {
		port, err := strconv.Atoi(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s=%q: not an integer", EnvPort, v))
		} else {
			cfg.Port = port
		}
	}
	if v := strings.TrimSpace(getenv(EnvModelName)); v != "" {
		cfg.ModelName = v
	}
	if v := strings.TrimSpace(getenv(EnvOutputTokens)); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s=%q: not an integer", EnvOutputTokens, v))
		} else {
			cfg.OutputTokens = n
		}
	}
	if v := strings.TrimSpace(getenv(EnvTokensPerSecond)); v != "" {
		tps, err := strconv.ParseFloat(v, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s=%q: not a number", EnvTokensPerSecond, v))
		} else {
			cfg.TokensPerSecond = tps
		}
	}
	if len(errs) > 0 {
		return Config{}, errors.Join(errs...)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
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
	if c.TokensPerSecond < 0 || math.IsNaN(c.TokensPerSecond) || math.IsInf(c.TokensPerSecond, 0) {
		errs = append(errs, fmt.Errorf("tokens per second %v: must be a finite number, zero or positive", c.TokensPerSecond))
	}
	return errors.Join(errs...)
}
