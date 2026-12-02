// Package telemetry configures OpenTelemetry distributed tracing, W3C context
// propagation, Base2 exponential-histogram metrics, HTTP middleware/transports,
// and Temporal tracing interceptors across all EuroClear Instant Go services.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"
	"go.opentelemetry.io/otel/trace"
	temporalotel "go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/interceptor"
)

const scopeName = "github.com/jaisato/euroclear-instant/services/payments"

// Config controls OpenTelemetry initialization for a service binary.
type Config struct {
	ServiceName    string
	ServiceVersion string
	Environment    string
	OTLPEndpoint   string
	MetricInterval time.Duration
}

// Init configures the global OpenTelemetry TracerProvider, MeterProvider, and
// W3C TraceContext + Baggage propagator.
//
// When OTLPEndpoint is empty (e.g., unit tests or local dev without LGTM),
// in-process providers are installed with zero network egress so trace IDs,
// W3C propagation, and log correlation still operate deterministically.
func Init(ctx context.Context, cfg Config) (func(context.Context) error, error) {
	if strings.TrimSpace(cfg.ServiceName) == "" {
		return nil, errors.New("telemetry: service name is required")
	}

	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	res := resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceName(cfg.ServiceName),
		semconv.ServiceVersion(cfg.ServiceVersion),
		attribute.String("deployment.environment.name", cfg.Environment),
	)

	traceOpts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
	}
	metricOpts := []sdkmetric.Option{
		sdkmetric.WithResource(res),
		sdkmetric.WithView(exponentialHistogramView()),
	}

	if endpoint := strings.TrimSpace(cfg.OTLPEndpoint); endpoint != "" {
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("telemetry: invalid OTLP endpoint %q", endpoint)
		}

		baseURL := strings.TrimRight(endpoint, "/")
		traceExp, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(baseURL+"/v1/traces"))
		if err != nil {
			return nil, fmt.Errorf("telemetry: init OTLP trace exporter: %w", err)
		}
		metricExp, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(baseURL+"/v1/metrics"))
		if err != nil {
			_ = traceExp.Shutdown(ctx)
			return nil, fmt.Errorf("telemetry: init OTLP metric exporter: %w", err)
		}

		interval := cfg.MetricInterval
		if interval <= 0 {
			interval = 15 * time.Second
		}
		traceOpts = append(traceOpts, sdktrace.WithBatcher(traceExp))
		metricOpts = append(metricOpts, sdkmetric.WithReader(
			sdkmetric.NewPeriodicReader(metricExp, sdkmetric.WithInterval(interval)),
		))
	}

	tp := sdktrace.NewTracerProvider(traceOpts...)
	mp := sdkmetric.NewMeterProvider(metricOpts...)
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)

	shutdown := func(sctx context.Context) error {
		return errors.Join(tp.Shutdown(sctx), mp.Shutdown(sctx))
	}
	return shutdown, nil
}

// Setup initializes OpenTelemetry fail-open: if initialization fails, it logs a
// warning and returns a safe no-op shutdown function so telemetry issues never
// prevent a payment service from starting.
func Setup(ctx context.Context, cfg Config, logger *slog.Logger) func() {
	shutdown, err := Init(ctx, cfg)
	if err != nil {
		if logger != nil {
			logger.WarnContext(ctx, "telemetry init failed; continuing with default providers", "error", err)
		}
		return func() {}
	}
	return func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = shutdown(sctx)
	}
}

// exponentialHistogramView configures Base2 exponential histograms for every
// EuroClear latency histogram so p95/p99/p99.9 quantiles stay accurate without
// hand-tuned static bucket boundaries.
func exponentialHistogramView() sdkmetric.View {
	return sdkmetric.NewView(
		sdkmetric.Instrument{
			Name: "*_duration_seconds",
			Kind: sdkmetric.InstrumentKindHistogram,
		},
		sdkmetric.Stream{
			Aggregation: sdkmetric.AggregationBase2ExponentialHistogram{
				MaxSize:  160,
				MaxScale: 20,
			},
		},
	)
}

// Tracer returns the package-scoped OpenTelemetry tracer.
func Tracer() trace.Tracer {
	return otel.Tracer(scopeName)
}

// TraceParentFromContext serializes the active span in ctx as a W3C traceparent
// header string, or returns "" when ctx carries no valid span context.
func TraceParentFromContext(ctx context.Context) string {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ""
	}
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	return carrier.Get("traceparent")
}

// ContextWithTraceParent extracts a W3C traceparent string into ctx so async
// consumers (e.g., Kafka/Redpanda fraud-detector) continue the originating trace.
func ContextWithTraceParent(ctx context.Context, traceParent string) context.Context {
	tp := strings.TrimSpace(traceParent)
	if tp == "" {
		return ctx
	}
	carrier := propagation.MapCarrier{"traceparent": tp}
	return otel.GetTextMapPropagator().Extract(ctx, carrier)
}

// HTTPMiddleware wraps an http.Handler with OpenTelemetry W3C context
// extraction, span creation (excluding noisy /livez and /readyz probes), and
// HTTP request RED metrics.
func HTTPMiddleware(serviceName string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		instrumented := otelhttp.NewHandler(
			http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start := time.Now()
				rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
				next.ServeHTTP(rec, r)
				if !isProbePath(r.URL.Path) {
					status := rec.status
					if !rec.wroteHeader && r.Context().Err() != nil {
						status = 499
					}
					RecordHTTPRequest(r.Context(), serviceName, r.Method, status, time.Since(start))
				}
			}),
			serviceName,
			otelhttp.WithFilter(func(r *http.Request) bool {
				return !isProbePath(r.URL.Path)
			}),
		)
		return instrumented
	}
}

// WrapTransport instruments an outbound http.RoundTripper so outgoing calls
// create client spans and propagate W3C traceparent headers automatically.
func WrapTransport(base http.RoundTripper) http.RoundTripper {
	return otelhttp.NewTransport(base)
}

// TemporalInterceptor constructs the Temporal OpenTelemetry tracing interceptor
// so workflow starts, signals, and activities share a single distributed trace.
func TemporalInterceptor() (interceptor.Interceptor, error) {
	return temporalotel.NewTracingInterceptor(temporalotel.TracerOptions{})
}

func isProbePath(path string) bool {
	return path == "/livez" || path == "/readyz"
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.wroteHeader = true
	}
	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}
