package config_test

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
)

func env(values map[string]string) config.Getenv {
	return func(key string) string { return values[key] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := config.Load("payments-api", env(nil))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := config.Config{
		ServiceName:     "payments-api",
		Environment:     config.DefaultEnvironment,
		HTTPAddr:        config.DefaultHTTPAddr,
		ShutdownTimeout: config.DefaultShutdownTimeout,
		LogLevel:        slog.LevelInfo,
	}
	if cfg != want {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := config.Load("payments-api", env(map[string]string{
		"APP_ENV":          "production",
		"HTTP_ADDR":        " 127.0.0.1:9000 ",
		"DATABASE_URL":     " postgres://ledger:pw@db:5432/ledger ",
		"SHUTDOWN_TIMEOUT": "3s",
		"LOG_LEVEL":        "debug",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Environment != "production" || cfg.HTTPAddr != "127.0.0.1:9000" || cfg.DatabaseURL != "postgres://ledger:pw@db:5432/ledger" {
		t.Fatalf("unexpected env/addr/db: %+v", cfg)
	}
	if cfg.ShutdownTimeout != 3*time.Second {
		t.Fatalf("shutdown timeout = %v", cfg.ShutdownTimeout)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("log level = %v", cfg.LogLevel)
	}
}

func TestLoadErrors(t *testing.T) {
	tests := map[string]struct {
		service string
		vars    map[string]string
		wantErr string
	}{
		"missing service":           {service: " ", wantErr: "service name is required"},
		"unparseable timeout":       {service: "svc", vars: map[string]string{"SHUTDOWN_TIMEOUT": "soon"}, wantErr: "invalid SHUTDOWN_TIMEOUT"},
		"non-positive timeout":      {service: "svc", vars: map[string]string{"SHUTDOWN_TIMEOUT": "0s"}, wantErr: "invalid SHUTDOWN_TIMEOUT"},
		"unknown log level":         {service: "svc", vars: map[string]string{"LOG_LEVEL": "verbose"}, wantErr: "invalid LOG_LEVEL"},
		"negative timeout rejected": {service: "svc", vars: map[string]string{"SHUTDOWN_TIMEOUT": "-1s"}, wantErr: "positive duration"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := config.Load(tc.service, env(tc.vars))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
