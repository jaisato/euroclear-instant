package recon

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/health"
	"github.com/jaisato/euroclear-instant/services/payments/internal/version"
)

// NewHandler mounts the reconciliation report & trigger API alongside
// /livez, /readyz, and /v1/info.
func NewHandler(engine *Engine, env string, logger *slog.Logger, checkers ...health.Checker) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)

	healthMux := http.NewServeMux()
	health.NewHandler(2*time.Second, logger, checkers...).Register(healthMux)
	r.Handle("/livez", healthMux)
	r.Handle("/readyz", healthMux)

	r.Get("/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"service":     "reconciliation",
			"environment": env,
			"version":     version.Version,
			"commit":      version.Commit,
		})
	})

	r.Get("/v1/reconciliation/report", func(w http.ResponseWriter, req *http.Request) {
		rep, err := engine.LatestReport(req.Context())
		if err != nil {
			handleError(w, req, logger, err)
			return
		}
		writeJSON(w, http.StatusOK, rep)
	})

	r.Post("/v1/reconciliation/run", func(w http.ResponseWriter, req *http.Request) {
		rep, err := engine.RunOnce(req.Context())
		if err != nil {
			handleError(w, req, logger, err)
			return
		}
		writeJSON(w, http.StatusOK, rep)
	})

	return r
}

func handleError(w http.ResponseWriter, req *http.Request, logger *slog.Logger, err error) {
	if errors.Is(err, context.Canceled) {
		logger.DebugContext(req.Context(), "reconciliation request cancelled", "path", req.URL.Path)
		return
	}
	logger.ErrorContext(req.Context(), "reconciliation request failed", "path", req.URL.Path, "error", err)
	if errors.Is(err, ErrStatementFetch) {
		writeProblem(w, http.StatusBadGateway, "upstream camt.053 statement unavailable")
		return
	}
	writeProblem(w, http.StatusInternalServerError, "reconciliation operation failed")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeProblem(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":   "about:blank",
		"title":  http.StatusText(status),
		"status": status,
		"detail": detail,
	})
}
