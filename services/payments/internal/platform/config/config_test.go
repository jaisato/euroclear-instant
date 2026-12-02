package config_test

import (
	"log/slog"
	"reflect"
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
		ServiceName:       "payments-api",
		Environment:       config.DefaultEnvironment,
		HTTPAddr:          config.DefaultHTTPAddr,
		VOPTimeout:        config.DefaultVOPTimeout,
		TemporalNamespace: config.DefaultTemporalNamespace,
		TemporalTaskQueue: config.DefaultTemporalTaskQueue,
		ShutdownTimeout:   config.DefaultShutdownTimeout,
		LogLevel:          slog.LevelInfo,
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}
}

func TestLoadOverrides(t *testing.T) {
	cfg, err := config.Load("payments-api", env(map[string]string{
		"APP_ENV":                     "production",
		"HTTP_ADDR":                   " 127.0.0.1:9000 ",
		"DATABASE_URL":                " postgres://ledger:pw@db:5432/ledger ",
		"REDIS_URL":                   " redis://redis:6379/0 ",
		"VOP_SERVICE_URL":             " http://vop-service:8081 ",
		"VOP_TIMEOUT":                 "450ms",
		"BANK_SIMULATOR_URL":          " http://bank-simulator:8080 ",
		"KAFKA_BROKERS":               " redpanda:9092, redpanda-2:9092 ",
		"TEMPORAL_ADDRESS":            " temporal:7233 ",
		"TEMPORAL_NAMESPACE":          " sctinst ",
		"TEMPORAL_TASK_QUEUE":         " custom-q ",
		"OTEL_EXPORTER_OTLP_ENDPOINT": " http://otel-lgtm:4318 ",
		"SHUTDOWN_TIMEOUT":            "3s",
		"LOG_LEVEL":                   "debug",
	}))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if cfg.Environment != "production" || cfg.HTTPAddr != "127.0.0.1:9000" || cfg.DatabaseURL != "postgres://ledger:pw@db:5432/ledger" || cfg.RedisURL != "redis://redis:6379/0" || cfg.VOPServiceURL != "http://vop-service:8081" || cfg.BankSimulatorURL != "http://bank-simulator:8080" || !reflect.DeepEqual(cfg.KafkaBrokers, []string{"redpanda:9092", "redpanda-2:9092"}) || cfg.TemporalAddress != "temporal:7233" || cfg.TemporalNamespace != "sctinst" || cfg.TemporalTaskQueue != "custom-q" || cfg.OTLPEndpoint != "http://otel-lgtm:4318" {
		t.Fatalf("unexpected overrides: %+v", cfg)
	}
	if cfg.VOPTimeout != 450*time.Millisecond {
		t.Fatalf("vop timeout = %v", cfg.VOPTimeout)
	}
	if cfg.ShutdownTimeout != 3*time.Second {
		t.Fatalf("shutdown timeout = %v", cfg.ShutdownTimeout)
	}
	if cfg.LogLevel != slog.LevelDebug {
		t.Fatalf("log level = %v", cfg.LogLevel)
	}
	if blank, err := config.Load("svc", env(map[string]string{"KAFKA_BROKERS": " , "})); err != nil || blank.KafkaBrokers != nil {
		t.Fatalf("blank csv brokers = %+v %v", blank.KafkaBrokers, err)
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
		"invalid vop timeout":       {service: "svc", vars: map[string]string{"VOP_TIMEOUT": "0ms"}, wantErr: "invalid VOP_TIMEOUT"},
		"invalid vop url scheme":    {service: "svc", vars: map[string]string{"VOP_SERVICE_URL": "vop-service:8081"}, wantErr: "invalid VOP_SERVICE_URL"},
		"invalid bank sim url":      {service: "svc", vars: map[string]string{"BANK_SIMULATOR_URL": "ftp://bank:8080"}, wantErr: "invalid BANK_SIMULATOR_URL"},
		"invalid otlp endpoint":     {service: "svc", vars: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "grpc://otel:4317"}, wantErr: "invalid OTEL_EXPORTER_OTLP_ENDPOINT"},
		"invalid kafka broker":      {service: "svc", vars: map[string]string{"KAFKA_BROKERS": "http://redpanda:9092"}, wantErr: "invalid KAFKA_BROKERS"},
		"malformed vop url":         {service: "svc", vars: map[string]string{"VOP_SERVICE_URL": "://bad"}, wantErr: "invalid VOP_SERVICE_URL"},
		"invalid redis url scheme":  {service: "svc", vars: map[string]string{"REDIS_URL": "http://redis:6379"}, wantErr: "invalid REDIS_URL"},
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
