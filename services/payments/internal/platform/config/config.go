// Package config loads runtime configuration for payments binaries from
// environment variables, applying safe defaults for local development.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Default values used when the corresponding environment variable is unset.
const (
	DefaultEnvironment       = "local"
	DefaultHTTPAddr          = ":8080"
	DefaultShutdownTimeout   = 15 * time.Second
	DefaultVOPTimeout        = 800 * time.Millisecond
	DefaultTemporalNamespace = "payments"
	DefaultTemporalTaskQueue = "sepa-instant-payments"
)

// Getenv abstracts os.Getenv so configuration loading is deterministic in tests.
type Getenv func(key string) string

// Config holds the settings shared by every payments binary.
type Config struct {
	ServiceName       string
	Environment       string
	HTTPAddr          string
	DatabaseURL       string
	RedisURL          string
	VOPServiceURL     string
	VOPTimeout        time.Duration
	BankSimulatorURL  string
	KafkaBrokers      []string
	TemporalAddress   string
	TemporalNamespace string
	TemporalTaskQueue string
	OTLPEndpoint      string
	ShutdownTimeout   time.Duration
	LogLevel          slog.Level
}

// Load builds the configuration for the named service.
//
// Recognised variables: APP_ENV, HTTP_ADDR, DATABASE_URL, REDIS_URL,
// VOP_SERVICE_URL, VOP_TIMEOUT, BANK_SIMULATOR_URL, KAFKA_BROKERS,
// TEMPORAL_ADDRESS, TEMPORAL_NAMESPACE, TEMPORAL_TASK_QUEUE,
// OTEL_EXPORTER_OTLP_ENDPOINT, SHUTDOWN_TIMEOUT (Go durations) and
// LOG_LEVEL (debug, info, warn, error).
func Load(service string, getenv Getenv) (Config, error) {
	if strings.TrimSpace(service) == "" {
		return Config{}, errors.New("config: service name is required")
	}

	cfg := Config{
		ServiceName:       service,
		Environment:       valueOr(getenv("APP_ENV"), DefaultEnvironment),
		HTTPAddr:          valueOr(getenv("HTTP_ADDR"), DefaultHTTPAddr),
		DatabaseURL:       strings.TrimSpace(getenv("DATABASE_URL")),
		RedisURL:          strings.TrimSpace(getenv("REDIS_URL")),
		VOPServiceURL:     strings.TrimSpace(getenv("VOP_SERVICE_URL")),
		VOPTimeout:        DefaultVOPTimeout,
		BankSimulatorURL:  strings.TrimSpace(getenv("BANK_SIMULATOR_URL")),
		KafkaBrokers:      splitCSV(getenv("KAFKA_BROKERS")),
		TemporalAddress:   strings.TrimSpace(getenv("TEMPORAL_ADDRESS")),
		TemporalNamespace: valueOr(getenv("TEMPORAL_NAMESPACE"), DefaultTemporalNamespace),
		TemporalTaskQueue: valueOr(getenv("TEMPORAL_TASK_QUEUE"), DefaultTemporalTaskQueue),
		OTLPEndpoint:      strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_ENDPOINT")),
		ShutdownTimeout:   DefaultShutdownTimeout,
		LogLevel:          slog.LevelInfo,
	}

	if cfg.RedisURL != "" {
		u, err := url.Parse(cfg.RedisURL)
		if err != nil || (u.Scheme != "redis" && u.Scheme != "rediss") || u.Host == "" {
			return Config{}, errors.New("config: invalid REDIS_URL: must be a redis(s) URL with host")
		}
	}

	if cfg.VOPServiceURL != "" {
		u, err := url.Parse(cfg.VOPServiceURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, errors.New("config: invalid VOP_SERVICE_URL: must be an http(s) URL with host")
		}
	}

	if cfg.BankSimulatorURL != "" {
		u, err := url.Parse(cfg.BankSimulatorURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, errors.New("config: invalid BANK_SIMULATOR_URL: must be an http(s) URL with host")
		}
	}

	if cfg.OTLPEndpoint != "" {
		u, err := url.Parse(cfg.OTLPEndpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, errors.New("config: invalid OTEL_EXPORTER_OTLP_ENDPOINT: must be an http(s) URL with host")
		}
	}

	for _, b := range cfg.KafkaBrokers {
		host, portStr, err := net.SplitHostPort(b)
		port, portErr := strconv.Atoi(portStr)
		if err != nil || strings.TrimSpace(host) == "" || portErr != nil || port <= 0 || port > 65535 {
			return Config{}, fmt.Errorf("config: invalid KAFKA_BROKERS entry %q: must be host:port", b)
		}
	}

	if raw := strings.TrimSpace(getenv("VOP_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("config: invalid VOP_TIMEOUT %q: must be a positive duration", raw)
		}
		cfg.VOPTimeout = d
	}

	if raw := strings.TrimSpace(getenv("SHUTDOWN_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("config: invalid SHUTDOWN_TIMEOUT %q: must be a positive duration", raw)
		}
		cfg.ShutdownTimeout = d
	}

	if raw := strings.TrimSpace(getenv("LOG_LEVEL")); raw != "" {
		if err := cfg.LogLevel.UnmarshalText([]byte(raw)); err != nil {
			return Config{}, fmt.Errorf("config: invalid LOG_LEVEL %q: %w", raw, err)
		}
	}

	return cfg, nil
}

func valueOr(value, fallback string) string {
	if v := strings.TrimSpace(value); v != "" {
		return v
	}
	return fallback
}

func splitCSV(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
