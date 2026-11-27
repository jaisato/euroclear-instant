package banksim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/health"
	"github.com/jaisato/euroclear-instant/services/payments/internal/version"
)

const maxBodyBytes = 1 << 20 // 1 MiB

// NewHandler mounts the ISO 20022 endpoints, runtime fault-injection admin API,
// and /livez /readyz /v1/info routes on a chi router.
func NewHandler(sim *Simulator, env string, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)

	healthMux := http.NewServeMux()
	health.NewHandler(2*time.Second, logger).Register(healthMux)
	r.Handle("/livez", healthMux)
	r.Handle("/readyz", healthMux)

	r.Get("/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{
			"service":     "bank-simulator",
			"environment": env,
			"version":     version.Version,
			"commit":      version.Commit,
		})
	})

	// ISO 20022 receiving-PSP endpoints.
	r.Post("/iso20022/pacs008", func(w http.ResponseWriter, req *http.Request) {
		var doc iso20022.Pacs008Document
		if !decodeXMLBody(w, req, iso20022.NamespacePacs008, &doc) {
			return
		}
		out, err := sim.HandlePacs008(req.Context(), &doc)
		if err != nil {
			switch {
			case errors.Is(err, ErrSimulatedDrop), errors.Is(err, ErrSimulatedPartition):
				writeProblem(w, http.StatusServiceUnavailable, err.Error())
			case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
				writeProblem(w, http.StatusGatewayTimeout, err.Error())
			default:
				writeProblem(w, http.StatusBadRequest, err.Error())
			}
			return
		}
		if out.DuplicateAck {
			w.Header().Set("X-BankSim-Duplicate-Ack", "2")
		}
		writeXML(w, http.StatusOK, out.StatusReport)
	})

	r.Post("/iso20022/pacs028", func(w http.ResponseWriter, req *http.Request) {
		var doc iso20022.Pacs028Document
		if !decodeXMLBody(w, req, iso20022.NamespacePacs028, &doc) {
			return
		}
		respDoc, err := sim.HandlePacs028(&doc)
		if err != nil {
			writeProblem(w, http.StatusBadRequest, err.Error())
			return
		}
		writeXML(w, http.StatusOK, respDoc)
	})

	r.Post("/iso20022/pacs004", func(w http.ResponseWriter, req *http.Request) {
		var doc iso20022.Pacs004Document
		if !decodeXMLBody(w, req, iso20022.NamespacePacs004, &doc) {
			return
		}
		if err := sim.HandlePacs004(&doc); err != nil {
			writeProblem(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "return_accepted"})
	})

	r.Post("/iso20022/camt056", func(w http.ResponseWriter, req *http.Request) {
		var doc iso20022.Camt056Document
		if !decodeXMLBody(w, req, iso20022.NamespaceCamt056, &doc) {
			return
		}
		if err := sim.HandleCamt056(&doc); err != nil {
			writeProblem(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]string{"status": "recall_accepted"})
	})

	r.Get("/iso20022/camt053", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, sim.Statement())
	})

	// Runtime fault-injection control API.
	r.Get("/admin/faults", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, sim.GetPolicy())
	})

	r.Put("/admin/faults", func(w http.ResponseWriter, req *http.Request) {
		body, ok := readBoundedBody(w, req)
		if !ok {
			return
		}
		var policy FaultPolicy
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&policy); err != nil {
			writeProblem(w, http.StatusBadRequest, "invalid fault policy JSON: "+err.Error())
			return
		}
		if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			writeProblem(w, http.StatusBadRequest, "invalid fault policy JSON: trailing data")
			return
		}
		if err := sim.SetPolicy(policy); err != nil {
			writeProblem(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, sim.GetPolicy())
	})

	r.Post("/admin/reset", func(w http.ResponseWriter, _ *http.Request) {
		sim.Reset()
		writeJSON(w, http.StatusOK, sim.GetPolicy())
	})

	return r
}

func decodeXMLBody(w http.ResponseWriter, req *http.Request, ns string, dst any) bool {
	body, ok := readBoundedBody(w, req)
	if !ok {
		return false
	}
	if err := iso20022.UnmarshalDocument(body, ns, dst); err != nil {
		writeProblem(w, http.StatusBadRequest, err.Error())
		return false
	}
	return true
}

func readBoundedBody(w http.ResponseWriter, req *http.Request) ([]byte, bool) {
	req.Body = http.MaxBytesReader(w, req.Body, maxBodyBytes)
	defer func() { _ = req.Body.Close() }()
	body, err := io.ReadAll(req.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeProblem(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			writeProblem(w, http.StatusBadRequest, "failed to read request body")
		}
		return nil, false
	}
	return body, true
}

func writeXML(w http.ResponseWriter, status int, doc any) {
	payload, err := iso20022.MarshalDocument(doc)
	if err != nil {
		writeProblem(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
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
