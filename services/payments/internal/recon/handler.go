package recon

import (
	"encoding/json"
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
			writeProblem(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, rep)
	})

	r.Post("/v1/reconciliation/run", func(w http.ResponseWriter, req *http.Request) {
		rep, err := engine.RunOnce(req.Context())
		if err != nil {
			writeProblem(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, rep)
	})

	return r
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
