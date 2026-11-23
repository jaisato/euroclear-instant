// Package health exposes Kubernetes-style liveness and readiness endpoints.
//
// /livez reports that the process is running; /readyz runs every registered
// dependency check (PostgreSQL, Redis, Temporal...) concurrently and returns
// 503 when any of them fails so the pod is removed from load balancing.
// Failure details are logged, never returned: the endpoints are
// unauthenticated and errors may contain hostnames or DSNs.
package health

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// Status values reported in the JSON body.
const (
	StatusOK          = "ok"
	StatusUnavailable = "unavailable"
)

// Checker verifies a single runtime dependency.
type Checker interface {
	Name() string
	Check(ctx context.Context) error
}

type funcChecker struct {
	name string
	fn   func(context.Context) error
}

func (c funcChecker) Name() string                    { return c.name }
func (c funcChecker) Check(ctx context.Context) error { return c.fn(ctx) }

// NewChecker adapts a function into a Checker.
func NewChecker(name string, fn func(ctx context.Context) error) Checker {
	return funcChecker{name: name, fn: fn}
}

// Report is the JSON document returned by both endpoints.
type Report struct {
	Status string            `json:"status"`
	Checks map[string]string `json:"checks,omitempty"`
}

// Handler serves /livez and /readyz.
type Handler struct {
	timeout  time.Duration
	logger   *slog.Logger
	checkers []Checker
}

// NewHandler creates a Handler whose readiness checks share the given
// timeout. A nil logger discards failure details.
func NewHandler(timeout time.Duration, logger *slog.Logger, checkers ...Checker) *Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Handler{timeout: timeout, logger: logger, checkers: checkers}
}

// Register mounts the endpoints on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /livez", h.live)
	mux.HandleFunc("GET /readyz", h.ready)
}

func (h *Handler) live(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, Report{Status: StatusOK})
}

func (h *Handler) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	// Run checks concurrently so one slow dependency cannot consume the
	// whole budget and cause false failures for the others.
	errs := make([]error, len(h.checkers))
	var wg sync.WaitGroup
	for i, c := range h.checkers {
		wg.Go(func() { errs[i] = c.Check(ctx) })
	}
	wg.Wait()

	report := Report{Status: StatusOK, Checks: make(map[string]string, len(h.checkers))}
	code := http.StatusOK
	for i, c := range h.checkers {
		if errs[i] != nil {
			h.logger.WarnContext(ctx, "readiness check failed", "check", c.Name(), "error", errs[i])
			report.Checks[c.Name()] = StatusUnavailable
			report.Status = StatusUnavailable
			code = http.StatusServiceUnavailable
			continue
		}
		report.Checks[c.Name()] = StatusOK
	}
	writeJSON(w, code, report)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
