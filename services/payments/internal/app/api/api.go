// Package api wires the payments HTTP API using chi. It is kept separate from
// cmd/api/main.go so the full routing, idempotency and shutdown paths are tested.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/interceptor"
	tlog "go.temporal.io/sdk/log"

	"github.com/jaisato/euroclear-instant/services/payments/internal/fraud"
	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/health"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/httpserver"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
	"github.com/jaisato/euroclear-instant/services/payments/internal/sanctions"
	"github.com/jaisato/euroclear-instant/services/payments/internal/version"
	"github.com/jaisato/euroclear-instant/services/payments/internal/vopclient"
	"github.com/jaisato/euroclear-instant/services/payments/internal/workflow"
	"github.com/jaisato/euroclear-instant/services/payments/migrations"
)

// ServiceName identifies this binary in logs, traces and metrics.
const ServiceName = "payments-api"

const maxRequestBodyBytes = 64 << 10 // 64 KiB

// ListenFunc matches net.Listen and allows tests to inject listeners.
type ListenFunc func(network, address string) (net.Listener, error)

// Info is returned by GET /v1/info.
type Info struct {
	Service     string `json:"service"`
	Version     string `json:"version"`
	Commit      string `json:"commit"`
	Environment string `json:"environment"`
}

// Problem implements RFC 9457 Problem Details for HTTP APIs.
type Problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

// WorkflowStarter launches SCTInstPayment workflows when Temporal is wired.
type WorkflowStarter interface {
	StartPayment(ctx context.Context, in workflow.PaymentInput) (string, error)
}

// Dependencies holds optional runtime dependencies for NewHandler.
type Dependencies struct {
	Payments            *payments.Service
	Fraud               *fraud.Store
	VoP                 vopclient.Verifier
	Starter             WorkflowStarter
	SettlementAccountID uuid.UUID
	Checkers            []health.Checker
}

// Run loads configuration, connects to PostgreSQL when DATABASE_URL is set,
// runs pending migrations, starts the HTTP server and blocks until ctx is
// cancelled and the server has shut down.
func Run(ctx context.Context, getenv config.Getenv, stdout io.Writer, listen ListenFunc) error {
	cfg, err := config.Load(ServiceName, getenv)
	if err != nil {
		return err
	}
	logger := logging.New(stdout, cfg.LogLevel, cfg.ServiceName, version.Version)
	defer telemetry.Setup(ctx, telemetry.Config{
		ServiceName:    cfg.ServiceName,
		ServiceVersion: version.Version,
		Environment:    cfg.Environment,
		OTLPEndpoint:   cfg.OTLPEndpoint,
	}, logger)()

	var deps Dependencies
	if cfg.VOPServiceURL != "" {
		deps.VoP = vopclient.New(cfg.VOPServiceURL, cfg.VOPTimeout)
	}
	var sanctionsDir *sanctions.Directory
	if cfg.RedisURL != "" {
		dir, err := sanctions.NewDirectoryFromURL(cfg.RedisURL, sanctions.Options{})
		if err != nil {
			return fmt.Errorf("api: connect redis: %w", err)
		}
		defer func() { _ = dir.Close() }()
		sanctionsDir = dir
		deps.Checkers = append(deps.Checkers, health.NewChecker("redis", dir.Ping))
	}
	if cfg.DatabaseURL != "" {
		if sanctionsDir == nil {
			if strings.EqualFold(cfg.Environment, "production") {
				return errors.New("api: REDIS_URL is required in production when DATABASE_URL is set (sanctions pre-screening cannot be disabled)")
			}
			logger.WarnContext(ctx, "REDIS_URL not set; EU sanctions pre-screening is disabled in non-production mode", "environment", cfg.Environment)
		}
		pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
		if err != nil {
			return fmt.Errorf("api: connect postgres: %w", err)
		}
		defer pool.Close()

		if err := migrations.Up(ctx, pool); err != nil {
			return fmt.Errorf("api: migrate postgres: %w", err)
		}
		svc := payments.NewService(pool, ledger.NewStore(pool), idempotency.NewStore(pool), iso20022.DefaultRules())
		if sanctionsDir != nil {
			svc.WithSanctions(sanctionsDir)
		}
		deps.Payments = svc
		deps.Fraud = fraud.NewStore(pool)
		deps.Checkers = append(deps.Checkers, health.NewChecker("postgres", pool.Ping))

		if cfg.TemporalAddress != "" {
			tClient, settlementID, err := dialTemporal(ctx, cfg, svc, logger)
			if err != nil {
				return err
			}
			defer tClient.Close()
			deps.Starter = workflow.NewStarter(tClient, cfg.TemporalTaskQueue)
			deps.SettlementAccountID = settlementID
			deps.Checkers = append(deps.Checkers, health.NewChecker("temporal", func(hctx context.Context) error {
				_, hErr := tClient.CheckHealth(hctx, &client.CheckHealthRequest{})
				return hErr
			}))
		}
	}

	ln, err := listen("tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("api: listen on %s: %w", cfg.HTTPAddr, err)
	}

	logger.InfoContext(ctx, "http server listening", "addr", ln.Addr().String(), "environment", cfg.Environment)
	err = httpserver.Serve(ctx, httpserver.New(NewHandler(cfg, logger, deps)), ln, cfg.ShutdownTimeout)
	logger.InfoContext(context.WithoutCancel(ctx), "http server stopped")
	return err
}

var dialTemporalClient = client.Dial

func dialTemporal(ctx context.Context, cfg config.Config, svc *payments.Service, logger *slog.Logger) (client.Client, uuid.UUID, error) {
	settlementID, err := svc.EnsureSettlementAccount(ctx)
	if err != nil {
		return nil, uuid.Nil, fmt.Errorf("api: ensure settlement account: %w", err)
	}
	opts := client.Options{
		HostPort:  cfg.TemporalAddress,
		Namespace: cfg.TemporalNamespace,
		Logger:    tlog.NewStructuredLogger(logger),
	}
	if ic, icErr := telemetry.TemporalInterceptor(); icErr == nil && ic != nil {
		opts.Interceptors = []interceptor.ClientInterceptor{ic}
	}
	tClient, err := dialTemporalClient(opts)
	if err != nil {
		return nil, uuid.Nil, fmt.Errorf("api: dial temporal: %w", err)
	}
	return tClient, settlementID, nil
}

// NewHandler builds the chi HTTP router exposed by payments-api.
func NewHandler(cfg config.Config, logger *slog.Logger, deps Dependencies) http.Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(telemetry.HTTPMiddleware(cfg.ServiceName))
	r.Use(middleware.Recoverer)

	healthMux := http.NewServeMux()
	health.NewHandler(2*time.Second, logger, deps.Checkers...).Register(healthMux)
	r.Get("/livez", healthMux.ServeHTTP)
	r.Get("/readyz", healthMux.ServeHTTP)

	info := Info{
		Service:     cfg.ServiceName,
		Version:     version.Version,
		Commit:      version.Commit,
		Environment: cfg.Environment,
	}
	r.Get("/v1/info", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, info)
	})

	if deps.VoP != nil {
		vh := &vopHandlers{vop: deps.VoP, logger: logger}
		r.Post("/v1/vop", vh.verifyPayee)
	}

	if deps.Payments != nil {
		h := &paymentHandlers{
			svc:                 deps.Payments,
			starter:             deps.Starter,
			settlementAccountID: deps.SettlementAccountID,
			logger:              logger,
		}
		r.Post("/v1/accounts", h.createAccount)
		r.Post("/v1/payments", h.createPayment)
		r.Get("/v1/payments/{id}", h.getPayment)
		r.Get("/v1/accounts/{id}/ledger", h.getAccountLedger)
		r.Get("/v1/audit/ledger", h.getLedgerAudit)
	}
	if deps.Fraud != nil {
		fh := &fraudHandlers{store: deps.Fraud, logger: logger}
		r.Get("/v1/fraud/alerts", fh.listAlerts)
	}
	return r
}

type vopHandlers struct {
	vop    vopclient.Verifier
	logger *slog.Logger
}

func (h *vopHandlers) verifyPayee(w http.ResponseWriter, r *http.Request) {
	var req vopclient.VerifyRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if err := iso20022.ValidateIBAN(req.IBAN); err != nil {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_iban", sanitizeDetail(err))
		return
	}
	req.IBAN = iso20022.NormalizeIBAN(req.IBAN)
	req.PartyName = strings.TrimSpace(req.PartyName)
	if req.PartyName == "" || utf8.RuneCountInString(req.PartyName) > 140 {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_party_name", "party_name must be 1..140 characters")
		return
	}
	if req.PartyType == "" {
		req.PartyType = vopclient.PartyNaturalPerson
	}
	if req.PartyType != vopclient.PartyNaturalPerson && req.PartyType != vopclient.PartyLegalEntity {
		writeProblem(w, http.StatusUnprocessableEntity, "invalid_party_type", "party_type must be natural_person or legal_entity")
		return
	}
	req.BIC = strings.TrimSpace(req.BIC)
	if req.BIC != "" {
		if err := iso20022.ValidateBIC(req.BIC); err != nil {
			writeProblem(w, http.StatusUnprocessableEntity, "invalid_bic", sanitizeDetail(err))
			return
		}
		req.BIC = strings.ToUpper(req.BIC)
	}

	started := time.Now()
	res, err := h.vop.Verify(r.Context(), req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			h.logger.DebugContext(r.Context(), "vop verification cancelled by client")
			return
		}
		var valErr *vopclient.ValidationError
		if errors.As(err, &valErr) {
			writeProblem(w, http.StatusUnprocessableEntity, "validation_error", valErr.Detail)
			return
		}
		if errors.Is(err, vopclient.ErrValidation) {
			writeProblem(w, http.StatusUnprocessableEntity, "validation_error", strings.TrimPrefix(err.Error(), "vopclient: validation error: "))
			return
		}
		h.logger.ErrorContext(r.Context(), "vop verification failed", "error", err)
		writeProblem(w, http.StatusInternalServerError, "internal_error", "an unexpected error occurred")
		return
	}
	telemetry.RecordVoPOutcome(r.Context(), string(res.Outcome), res.Degraded, time.Since(started))
	writeJSON(w, http.StatusOK, res)
}

type paymentHandlers struct {
	svc                 *payments.Service
	starter             WorkflowStarter
	settlementAccountID uuid.UUID
	logger              *slog.Logger
}

type createAccountRequest struct {
	IBAN       string `json:"iban"`
	BIC        string `json:"bic"`
	HolderName string `json:"holder_name"`
}

func (h *paymentHandlers) createAccount(w http.ResponseWriter, r *http.Request) {
	var req createAccountRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	// Public account creation only creates non-overdraft customer accounts;
	// settlement/omnibus accounts are provisioned out-of-band.
	acc, err := h.svc.CreateAccount(r.Context(), ledger.CreateAccountParams{
		IBAN:       req.IBAN,
		BIC:        req.BIC,
		HolderName: req.HolderName,
		Kind:       ledger.AccountKindCustomer,
	})
	if err != nil {
		h.writeError(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusCreated, payments.AccountView{
		ID:            acc.ID,
		IBAN:          acc.IBAN,
		BIC:           acc.BIC,
		HolderName:    acc.HolderName,
		Currency:      acc.Currency,
		Kind:          acc.Kind,
		AllowNegative: acc.AllowNegative,
		CreatedAt:     acc.CreatedAt,
	})
}

func (h *paymentHandlers) createPayment(w http.ResponseWriter, r *http.Request) {
	var req payments.CreateRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	traceParent := telemetry.TraceParentFromContext(r.Context())

	res, err := h.svc.Initiate(r.Context(), r.Header.Get("Idempotency-Key"), traceParent, req)
	if err != nil {
		h.writeError(r.Context(), w, err)
		return
	}
	if !res.Replay {
		telemetry.RecordPaymentOutcome(r.Context(), string(payments.StatusReserved), -1)
		if h.starter != nil && res.Payment != nil && res.Debtor != nil {
			wfIn := workflow.PaymentInput{
				PaymentID:           res.Payment.ID,
				UETR:                res.Payment.UETR,
				EndToEndID:          res.Payment.EndToEndID,
				DebtorAccountID:     res.Payment.DebtorAccountID,
				DebtorIBAN:          res.Debtor.IBAN,
				DebtorBIC:           res.Debtor.BIC,
				DebtorName:          res.Debtor.HolderName,
				CreditorIBAN:        res.Payment.CreditorIBAN,
				CreditorBIC:         res.Payment.CreditorBIC,
				CreditorName:        res.Payment.CreditorName,
				SettlementAccountID: h.settlementAccountID,
				AmountMinor:         res.Payment.AmountMinor,
				Currency:            res.Payment.Currency,
				RemittanceInfo:      res.Payment.RemittanceInfo,
				TraceParent:         traceParent,
			}
			startCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			if _, startErr := h.starter.StartPayment(startCtx, wfIn); startErr != nil {
				h.logger.ErrorContext(r.Context(), "failed to launch payment workflow",
					"payment_id", res.Payment.ID, "error", startErr)
			}
		}
	}
	if res.Replay {
		w.Header().Set("Idempotent-Replay", "true")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(res.StatusCode)
	_, _ = w.Write(res.Body)
}

func (h *paymentHandlers) getPayment(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid_id", "invalid payment UUID")
		return
	}
	pay, err := h.svc.GetPayment(r.Context(), id)
	if err != nil {
		h.writeError(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusOK, pay)
}

func (h *paymentHandlers) getAccountLedger(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		writeProblem(w, http.StatusBadRequest, "invalid_id", "invalid account UUID")
		return
	}
	limit, ok := parseOptionalInt(w, r, "limit", 1, 500)
	if !ok {
		return
	}
	offset, ok := parseOptionalInt(w, r, "offset", 0, 1_000_000)
	if !ok {
		return
	}

	view, err := h.svc.GetAccountLedger(r.Context(), id, limit, offset)
	if err != nil {
		h.writeError(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (h *paymentHandlers) getLedgerAudit(w http.ResponseWriter, r *http.Request) {
	limit, ok := parseOptionalInt(w, r, "limit", 1, 100)
	if !ok {
		return
	}
	view, err := h.svc.GetLedgerAudit(r.Context(), limit)
	if err != nil {
		h.writeError(r.Context(), w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

type fraudHandlers struct {
	store  *fraud.Store
	logger *slog.Logger
}

func (h *fraudHandlers) listAlerts(w http.ResponseWriter, r *http.Request) {
	limit, ok := parseOptionalInt(w, r, "limit", 1, 100)
	if !ok {
		return
	}
	if limit == 0 {
		limit = 50
	}
	alerts, err := h.store.ListRecent(r.Context(), limit)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			h.logger.DebugContext(r.Context(), "fraud alerts request cancelled by client")
			return
		}
		h.logger.ErrorContext(r.Context(), "list fraud alerts failed", "error", err)
		writeProblem(w, http.StatusInternalServerError, "internal_error", "an unexpected error occurred")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"alerts": alerts})
}

func (h *paymentHandlers) writeError(ctx context.Context, w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, context.Canceled):
		h.logger.DebugContext(ctx, "payment request cancelled by client")
		return
	case errors.Is(err, payments.ErrValidation), errors.Is(err, ledger.ErrInvalidInput), errors.Is(err, idempotency.ErrInvalidInput):
		writeProblem(w, http.StatusUnprocessableEntity, "validation_error", sanitizeDetail(err))
	case errors.Is(err, idempotency.ErrKeyConflict):
		writeProblem(w, http.StatusUnprocessableEntity, "idempotency_key_conflict", "Idempotency-Key was already used with a different request payload")
	case errors.Is(err, idempotency.ErrDuplicateEndToEndID):
		writeProblem(w, http.StatusConflict, "duplicate_end_to_end_id", "EndToEndId was already submitted for this account")
	case errors.Is(err, idempotency.ErrInProgress):
		writeProblem(w, http.StatusConflict, "idempotency_in_progress", "a request with this Idempotency-Key is currently being processed")
	case errors.Is(err, ledger.ErrDuplicateIBAN):
		writeProblem(w, http.StatusConflict, "duplicate_iban", "an account with this IBAN already exists")
	case errors.Is(err, ledger.ErrInsufficientFunds):
		writeProblem(w, http.StatusUnprocessableEntity, "insufficient_funds", "debtor account has insufficient available liquidity")
	case errors.Is(err, payments.ErrSanctionsBlocked):
		h.logger.WarnContext(ctx, "payment blocked by EU sanctions pre-screening", "reason", err.Error())
		writeProblem(w, http.StatusForbidden, "sanctions_blocked", "payment blocked by EU sanctions pre-screening")
	case errors.Is(err, payments.ErrSanctionsUnavailable):
		h.logger.WarnContext(ctx, "sanctions directory unavailable during payment initiation", "error", err)
		writeProblem(w, http.StatusServiceUnavailable, "sanctions_unavailable", "sanctions screening directory is temporarily unavailable; please retry")
	case errors.Is(err, ledger.ErrConcurrencyConflict):
		writeProblem(w, http.StatusServiceUnavailable, "concurrency_conflict", "ledger contention detected; please retry")
	case errors.Is(err, ledger.ErrAccountNotFound), errors.Is(err, payments.ErrPaymentNotFound):
		writeProblem(w, http.StatusNotFound, "not_found", "requested resource does not exist")
	default:
		h.logger.ErrorContext(ctx, "unhandled api error", "error", err)
		writeProblem(w, http.StatusInternalServerError, "internal_error", "an unexpected error occurred")
	}
}

func sanitizeDetail(err error) string {
	msg := err.Error()
	for _, prefix := range []string{"payments: validation error: ", "iso20022: ", "ledger: invalid input: ", "idempotency: invalid input: "} {
		msg = strings.TrimPrefix(msg, prefix)
	}
	return msg
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	body := http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeProblem(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size")
			return false
		}
		writeProblem(w, http.StatusBadRequest, "invalid_json", "malformed or unknown JSON field in request body")
		return false
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeProblem(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size")
			return false
		}
		writeProblem(w, http.StatusBadRequest, "invalid_json", "request body must contain a single JSON object")
		return false
	}
	return true
}

func parseOptionalInt(w http.ResponseWriter, r *http.Request, name string, minVal, maxVal int) (int, bool) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return 0, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minVal || v > maxVal {
		writeProblem(w, http.StatusBadRequest, "invalid_query", fmt.Sprintf("query parameter %q must be an integer in %d..%d", name, minVal, maxVal))
		return 0, false
	}
	return v, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeProblem(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(Problem{
		Type:   "https://euroclear-instant.jasato.com/problems/" + code,
		Title:  http.StatusText(status),
		Status: status,
		Code:   code,
		Detail: detail,
	})
}
