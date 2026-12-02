package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/api"
	"github.com/jaisato/euroclear-instant/services/payments/internal/idempotency"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
	"github.com/jaisato/euroclear-instant/services/payments/internal/sanctions"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/redistest"
	"github.com/jaisato/euroclear-instant/services/payments/internal/vopclient"
	"github.com/jaisato/euroclear-instant/services/payments/internal/workflow"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	redistest.CleanupShared()
	os.Exit(code)
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNewHandlerServesInfoAndHealth(t *testing.T) {
	h := api.NewHandler(config.Config{ServiceName: api.ServiceName, Environment: "test"}, nil, api.Dependencies{})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("info status = %d", rec.Code)
	}
	var info api.Info
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if info.Service != api.ServiceName || info.Environment != "test" || info.Version == "" || info.Commit == "" {
		t.Fatalf("info = %+v", info)
	}

	for _, path := range []string{"/livez", "/readyz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, rec.Code)
		}
	}
}

func TestPaymentEndpointsAndIdempotencyHTTP(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	ls := ledger.NewStore(pool)
	is := idempotency.NewStore(pool)
	svc := payments.NewService(pool, ls, is, iso20022.DefaultRules())
	handler := api.NewHandler(
		config.Config{ServiceName: api.ServiceName, Environment: "test"},
		nil,
		api.Dependencies{Payments: svc},
	)

	doJSON := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. Provision omnibus via ledger store (privileged); create customer via POST /v1/accounts.
	omnibus, err := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES9121000418450200051332", BIC: "CAIXESBBXXX", HolderName: "Omnibus",
		Kind: ledger.AccountKindSettlement, AllowNegative: true,
	})
	if err != nil {
		t.Fatalf("create omnibus: %v", err)
	}
	// Public POST /v1/accounts rejects privileged fields (allow_negative / kind).
	rec := doJSON(http.MethodPost, "/v1/accounts", `{"iban":"ES7921000813610123456789","bic":"CAIXESBBXXX","holder_name":"Bad","allow_negative":true}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("privileged field should return 400, got %d %s", rec.Code, rec.Body.String())
	}

	rec = doJSON(http.MethodPost, "/v1/accounts", `{"iban":"ES7921000813610123456789","bic":"CAIXESBBXXX","holder_name":"Alice Garcia"}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create debtor = %d %s", rec.Code, rec.Body.String())
	}
	var debtor payments.AccountView
	_ = json.Unmarshal(rec.Body.Bytes(), &debtor)

	// Duplicate IBAN -> 409 Conflict.
	rec = doJSON(http.MethodPost, "/v1/accounts", `{"iban":"ES7921000813610123456789","bic":"CAIXESBBXXX","holder_name":"Dup"}`, nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("dup iban = %d %s", rec.Code, rec.Body.String())
	}

	// Fund debtor with 500.00 EUR.
	if _, err := ls.PostJournal(ctx, ledger.JournalInput{
		Reference: "fund:http-test", Description: "seed",
		Postings: []ledger.PostingInput{
			{AccountID: omnibus.ID, AmountMinor: -50_000, Bucket: ledger.BucketAvailable},
			{AccountID: debtor.ID, AmountMinor: 50_000, Bucket: ledger.BucketAvailable},
		},
	}); err != nil {
		t.Fatalf("fund debtor: %v", err)
	}

	// 2. POST /v1/payments with Idempotency-Key -> 201 Created.
	payBody := `{"debtor_account_id":"` + debtor.ID.String() + `","creditor_iban":"DE89370400440532013000","creditor_bic":"COBADEFFXXX","creditor_name":"Bob Weber","amount_minor":10000,"currency":"EUR","end_to_end_id":"E2E-HTTP-1","remittance_info":"Rent"}`
	rec = doJSON(http.MethodPost, "/v1/payments", payBody, map[string]string{"Idempotency-Key": "http-idem-1"})
	if rec.Code != http.StatusCreated || rec.Header().Get("Idempotent-Replay") != "" {
		t.Fatalf("create payment = %d replay=%q body=%s", rec.Code, rec.Header().Get("Idempotent-Replay"), rec.Body.String())
	}
	var created payments.Payment
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode payment: %v", err)
	}

	// 3. Exact replay (even with currency omitted -> canonical EUR) -> 201 + Idempotent-Replay: true.
	canonBody := strings.Replace(payBody, `,"currency":"EUR"`, "", 1)
	replay := doJSON(http.MethodPost, "/v1/payments", canonBody, map[string]string{"Idempotency-Key": "http-idem-1"})
	if replay.Code != http.StatusCreated || replay.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("replay = %d hdr=%q body=%s", replay.Code, replay.Header().Get("Idempotent-Replay"), replay.Body.String())
	}
	var replayed payments.Payment
	if err := json.Unmarshal(replay.Body.Bytes(), &replayed); err != nil || replayed != created {
		t.Fatalf("replayed = %+v (err=%v), want %+v", replayed, err, created)
	}

	// 4. Same Idempotency-Key with different payload -> 422.
	diffBody := strings.Replace(payBody, `"amount_minor":10000`, `"amount_minor":20000`, 1)
	rec = doJSON(http.MethodPost, "/v1/payments", diffBody, map[string]string{"Idempotency-Key": "http-idem-1"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("hash mismatch = %d %s", rec.Code, rec.Body.String())
	}

	// 5. Different Idempotency-Key with same EndToEndId -> 409.
	rec = doJSON(http.MethodPost, "/v1/payments", payBody, map[string]string{"Idempotency-Key": "http-idem-2"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate E2E = %d %s", rec.Code, rec.Body.String())
	}

	// 6. Insufficient funds -> 422.
	overBody := strings.Replace(strings.Replace(payBody, `"amount_minor":10000`, `"amount_minor":99999`, 1), "E2E-HTTP-1", "E2E-OVER", 1)
	rec = doJSON(http.MethodPost, "/v1/payments", overBody, map[string]string{"Idempotency-Key": "http-over"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("overdraft = %d %s", rec.Code, rec.Body.String())
	}

	// 7. In-progress idempotency key -> 409.
	_, _ = is.Claim(ctx, idempotency.ClaimParams{
		Scope:       "payment:" + debtor.ID.String(),
		Key:         "in-flight",
		EndToEndID:  "E2E-INFLIGHT",
		RequestHash: idempotency.HashRequest([]byte(`{"debtor_account_id":"` + debtor.ID.String() + `","creditor_iban":"DE89370400440532013000","creditor_bic":"COBADEFFXXX","creditor_name":"Bob Weber","amount_minor":1000,"currency":"EUR","end_to_end_id":"E2E-INFLIGHT"}`)),
	})
	inflightBody := `{"debtor_account_id":"` + debtor.ID.String() + `","creditor_iban":"DE89370400440532013000","creditor_bic":"COBADEFFXXX","creditor_name":"Bob Weber","amount_minor":1000,"currency":"EUR","end_to_end_id":"E2E-INFLIGHT"}`
	rec = doJSON(http.MethodPost, "/v1/payments", inflightBody, map[string]string{"Idempotency-Key": "in-flight"})
	if rec.Code != http.StatusConflict {
		t.Fatalf("in-progress = %d %s", rec.Code, rec.Body.String())
	}

	// 8. GET /v1/payments/{id} and GET /v1/accounts/{id}/ledger.
	rec = doJSON(http.MethodGet, "/v1/payments/"+created.ID.String(), "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get payment = %d %s", rec.Code, rec.Body.String())
	}
	rec = doJSON(http.MethodGet, "/v1/accounts/"+debtor.ID.String()+"/ledger?limit=10&offset=0", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get ledger = %d %s", rec.Code, rec.Body.String())
	}
	var ledgerView payments.AccountLedgerView
	if err := json.Unmarshal(rec.Body.Bytes(), &ledgerView); err != nil || ledgerView.Balance.AvailableMinor != 40_000 || ledgerView.Balance.HeldMinor != 10_000 {
		t.Fatalf("ledger view = %+v %v", ledgerView, err)
	}

	// 9. Bad requests, oversized body (413), unknown fields, trailing JSON, invalid UUIDs, 404s, invalid query params.
	huge := `{"iban":"` + strings.Repeat("A", 70<<10) + `"}`
	badCases := []struct {
		method, path, body string
		wantStatus         int
	}{
		{http.MethodPost, "/v1/accounts", huge, http.StatusRequestEntityTooLarge},
		{http.MethodPost, "/v1/accounts", `{bad json`, http.StatusBadRequest},
		{http.MethodPost, "/v1/accounts", `{"iban":"DE89370400440532013000","unknown":1}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/payments", `{}{}`, http.StatusBadRequest},
		{http.MethodPost, "/v1/payments", payBody, http.StatusUnprocessableEntity}, // missing Idempotency-Key
		{http.MethodGet, "/v1/payments/not-a-uuid", "", http.StatusBadRequest},
		{http.MethodGet, "/v1/payments/" + uuid.NewString(), "", http.StatusNotFound},
		{http.MethodGet, "/v1/accounts/not-a-uuid/ledger", "", http.StatusBadRequest},
		{http.MethodGet, "/v1/accounts/" + uuid.NewString() + "/ledger", "", http.StatusNotFound},
		{http.MethodGet, "/v1/accounts/" + debtor.ID.String() + "/ledger?limit=0", "", http.StatusBadRequest},
		{http.MethodGet, "/v1/accounts/" + debtor.ID.String() + "/ledger?limit=501", "", http.StatusBadRequest},
		{http.MethodGet, "/v1/accounts/" + debtor.ID.String() + "/ledger?offset=abc", "", http.StatusBadRequest},
	}
	for i, tc := range badCases {
		rec := doJSON(tc.method, tc.path, tc.body, nil)
		if rec.Code != tc.wantStatus {
			t.Errorf("badCase[%d] %s %s = %d, want %d (body=%s)", i, tc.method, tc.path, rec.Code, tc.wantStatus, rec.Body.String())
		}
	}

	// 10. Internal error (closed pool) returns 500 without leaking stack/DSN.
	pool.Close()
	rec = doJSON(http.MethodGet, "/v1/payments/"+created.ID.String(), "", nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("closed pool = %d %s", rec.Code, rec.Body.String())
	}
}

func TestRunServesUntilContextCancelled(t *testing.T) {
	var logs syncBuffer
	addrCh := make(chan string, 1)
	listen := func(network, _ string) (net.Listener, error) {
		ln, err := net.Listen(network, "127.0.0.1:0")
		if err == nil {
			addrCh <- ln.Addr().String()
		}
		return ln, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- api.Run(ctx, func(string) string { return "" }, &logs, listen)
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("run exited before listening: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for listener")
	}
	var resp *http.Response
	var err error
	for range 100 {
		if resp, err = http.Get("http://" + addr + "/livez"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("livez: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("livez status = %d", resp.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, msg := range []string{"http server listening", "http server stopped"} {
		if !strings.Contains(logs.String(), msg) {
			t.Errorf("logs missing %q: %s", msg, logs.String())
		}
	}
}

func TestRunWithDatabaseURLConnectsMigratesAndExposesReadyz(t *testing.T) {
	pool := pgtest.Shared(t).NewDatabase(t, false)
	dsn := pool.Config().ConnString()

	var logs syncBuffer
	addrCh := make(chan string, 1)
	listen := func(network, _ string) (net.Listener, error) {
		ln, err := net.Listen(network, "127.0.0.1:0")
		if err == nil {
			addrCh <- ln.Addr().String()
		}
		return ln, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- api.Run(ctx, func(key string) string {
			if key == "DATABASE_URL" {
				return dsn
			}
			return ""
		}, &logs, listen)
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for listener")
	}

	resp, err := http.Get("http://" + addr + "/readyz")
	if err != nil {
		t.Fatalf("readyz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("readyz status = %d", resp.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
}

func TestRunErrors(t *testing.T) {
	// Invalid config.
	if err := api.Run(context.Background(), func(key string) string {
		if key == "LOG_LEVEL" {
			return "loud"
		}
		return ""
	}, &syncBuffer{}, net.Listen); err == nil || !strings.Contains(err.Error(), "LOG_LEVEL") {
		t.Fatalf("got %v", err)
	}

	// Invalid DATABASE_URL.
	if err := api.Run(context.Background(), func(key string) string {
		if key == "DATABASE_URL" {
			return "://bad-url"
		}
		return ""
	}, &syncBuffer{}, net.Listen); err == nil || !strings.Contains(err.Error(), "connect postgres") {
		t.Fatalf("got %v", err)
	}

	// Unreachable DATABASE_URL fails migrations.
	if err := api.Run(context.Background(), func(key string) string {
		if key == "DATABASE_URL" {
			return "postgres://postgres:postgres@127.0.0.1:1/ledger?connect_timeout=1"
		}
		return ""
	}, &syncBuffer{}, net.Listen); err == nil || !strings.Contains(err.Error(), "migrate postgres") {
		t.Fatalf("got %v", err)
	}

	// Listen error.
	boom := errors.New("address in use")
	if err := api.Run(context.Background(), func(string) string { return "" }, &syncBuffer{}, func(string, string) (net.Listener, error) {
		return nil, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}

type stubVerifier struct {
	fn func(ctx context.Context, req vopclient.VerifyRequest) (vopclient.VerifyResponse, error)
}

func (s stubVerifier) Verify(ctx context.Context, req vopclient.VerifyRequest) (vopclient.VerifyResponse, error) {
	return s.fn(ctx, req)
}

func TestVoPEndpointAndRunWiring(t *testing.T) {
	vopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/vop/verify" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(vopclient.VerifyResponse{
			Outcome:      vopclient.OutcomeMatch,
			ReasonCode:   "MATCH",
			CircuitState: "closed",
			RulesVersion: "2.0.0-sim",
		})
	}))
	defer vopSrv.Close()

	h := api.NewHandler(
		config.Config{ServiceName: api.ServiceName, Environment: "test"},
		nil,
		api.Dependencies{VoP: vopclient.New(vopSrv.URL, time.Second)},
	)

	postVoP := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/vop", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := postVoP(`{"iban":"es79 2100 0813 6101 2345 6789","party_name":"Maria Garcia Lopez","bic":"caixesbbxxx"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("vop happy = %d %s", rec.Code, rec.Body.String())
	}
	var out vopclient.VerifyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.Outcome != vopclient.OutcomeMatch {
		t.Fatalf("vop response = %+v (err=%v)", out, err)
	}

	// Input validation cases.
	for i, tc := range []struct {
		body       string
		wantStatus int
	}{
		{`{bad json`, http.StatusBadRequest},
		{`{"iban":"BAD","party_name":"Maria"}`, http.StatusUnprocessableEntity},
		{`{"iban":"ES7921000813610123456789","party_name":"   "}`, http.StatusUnprocessableEntity},
		{`{"iban":"ES7921000813610123456789","party_name":"Maria","party_type":"robot"}`, http.StatusUnprocessableEntity},
		{`{"iban":"ES7921000813610123456789","party_name":"Maria","bic":"BAD!"}`, http.StatusUnprocessableEntity},
	} {
		r := postVoP(tc.body)
		if r.Code != tc.wantStatus {
			t.Errorf("vop bad[%d] = %d, want %d (body=%s)", i, r.Code, tc.wantStatus, r.Body.String())
		}
	}

	// Verifier returning validation error, client cancellation, and unexpected error.
	errHandler := api.NewHandler(config.Config{ServiceName: api.ServiceName}, nil, api.Dependencies{
		VoP: stubVerifier{fn: func(_ context.Context, req vopclient.VerifyRequest) (vopclient.VerifyResponse, error) {
			switch req.PartyName {
			case "TypedValErr":
				return vopclient.VerifyResponse{}, &vopclient.ValidationError{Detail: "bad name"}
			case "SentinelValErr":
				return vopclient.VerifyResponse{}, errors.Join(vopclient.ErrValidation, errors.New("bad input"))
			case "Cancelled":
				return vopclient.VerifyResponse{}, context.Canceled
			default:
				return vopclient.VerifyResponse{}, errors.New("unexpected")
			}
		}},
	})
	for _, tc := range []struct {
		name       string
		wantStatus int
	}{
		{"TypedValErr", http.StatusUnprocessableEntity},
		{"SentinelValErr", http.StatusUnprocessableEntity},
		{"Boom", http.StatusInternalServerError},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/vop", strings.NewReader(`{"iban":"ES7921000813610123456789","party_name":"`+tc.name+`"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		errHandler.ServeHTTP(rec, req)
		if rec.Code != tc.wantStatus {
			t.Fatalf("%s status = %d, want %d", tc.name, rec.Code, tc.wantStatus)
		}
	}
	// Client disconnect (context.Canceled) returns cleanly without writing a 500 problem body.
	cancelRec := httptest.NewRecorder()
	cancelReq := httptest.NewRequest(http.MethodPost, "/v1/vop", strings.NewReader(`{"iban":"ES7921000813610123456789","party_name":"Cancelled"}`))
	cancelReq.Header.Set("Content-Type", "application/json")
	errHandler.ServeHTTP(cancelRec, cancelReq)
	if cancelRec.Body.Len() != 0 {
		t.Fatalf("cancelled request should not write 500 body, got %s", cancelRec.Body.String())
	}

	// Exercise Run() wiring with VOP_SERVICE_URL.
	addrCh := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- api.Run(ctx, func(key string) string {
			if key == "VOP_SERVICE_URL" {
				return vopSrv.URL
			}
			return ""
		}, &syncBuffer{}, func(network, _ string) (net.Listener, error) {
			ln, err := net.Listen(network, "127.0.0.1:0")
			if err == nil {
				addrCh <- ln.Addr().String()
			}
			return ln, err
		})
	}()
	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("run exited before listening: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for listener")
	}
	resp, err := http.Post("http://"+addr+"/v1/vop", "application/json", strings.NewReader(`{"iban":"ES7921000813610123456789","party_name":"Maria Garcia"}`))
	if err != nil {
		t.Fatalf("POST /v1/vop: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/vop status = %d", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
}

type stubSanctions struct {
	fn func(ctx context.Context, iban string) (sanctions.Result, error)
}

func (s stubSanctions) CheckIBAN(ctx context.Context, iban string) (sanctions.Result, error) {
	return s.fn(ctx, iban)
}

func TestPaymentSanctionsHTTPResponsesAndRedisRunWiring(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	ls := ledger.NewStore(pool)
	is := idempotency.NewStore(pool)

	omnibus, _ := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES9121000418450200051332", BIC: "CAIXESBBXXX", HolderName: "Omnibus",
		Kind: ledger.AccountKindSettlement, AllowNegative: true,
	})
	debtor, _ := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES7921000813610123456789", BIC: "CAIXESBBXXX", HolderName: "Alice",
		Kind: ledger.AccountKindCustomer,
	})
	_, _ = ls.PostJournal(ctx, ledger.JournalInput{
		Reference: "fund:sanc", Description: "seed",
		Postings: []ledger.PostingInput{
			{AccountID: omnibus.ID, AmountMinor: -50_000, Bucket: ledger.BucketAvailable},
			{AccountID: debtor.ID, AmountMinor: 50_000, Bucket: ledger.BucketAvailable},
		},
	})

	svc := payments.NewService(pool, ls, is, iso20022.DefaultRules()).WithSanctions(stubSanctions{
		fn: func(_ context.Context, iban string) (sanctions.Result, error) {
			if iban == debtor.IBAN {
				return sanctions.Result{Decision: sanctions.DecisionClear, Hit: true}, nil
			}
			if iban == "DE89370400440532013000" {
				return sanctions.Result{Decision: sanctions.DecisionBlocked, MatchedEntryID: "EU.9003.42", Hit: true}, nil
			}
			if iban == "NL91ABNA0417164300" {
				return sanctions.Result{}, sanctions.ErrUnavailable
			}
			return sanctions.Result{Decision: sanctions.DecisionClear}, nil
		},
	})
	h := api.NewHandler(config.Config{ServiceName: api.ServiceName}, nil, api.Dependencies{Payments: svc})

	postPay := func(credIBAN, credBIC, e2e, key string) *httptest.ResponseRecorder {
		body := `{"debtor_account_id":"` + debtor.ID.String() + `","creditor_iban":"` + credIBAN + `","creditor_bic":"` + credBIC + `","creditor_name":"Hans","amount_minor":5000,"end_to_end_id":"` + e2e + `"}`
		req := httptest.NewRequest(http.MethodPost, "/v1/payments", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Blocked creditor -> 403 Forbidden, zero liquidity held.
	rec := postPay("DE89370400440532013000", "COBADEFFXXX", "E2E-SANC-BLK", "key-blk")
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "sanctions_blocked") {
		t.Fatalf("blocked = %d %s", rec.Code, rec.Body.String())
	}

	// Sanctions directory down -> 503 Service Unavailable.
	rec = postPay("NL91ABNA0417164300", "ABNANL2AXXX", "E2E-SANC-ERR", "key-err")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "sanctions_unavailable") {
		t.Fatalf("unavailable = %d %s", rec.Code, rec.Body.String())
	}

	// Confirm zero holds were created on debtor.
	_, head, _ := ls.GetAccount(ctx, debtor.ID)
	if head.HeldMinor != 0 || head.AvailableMinor != 50_000 {
		t.Fatalf("expected untouched balance after blocked/unavailable, got %+v", head)
	}

	// Production mode refuses to start with DATABASE_URL and no REDIS_URL.
	if err := api.Run(ctx, func(key string) string {
		switch key {
		case "APP_ENV":
			return "production"
		case "DATABASE_URL":
			return "postgres://postgres:postgres@127.0.0.1:5432/ledger"
		default:
			return ""
		}
	}, &syncBuffer{}, net.Listen); err == nil || !strings.Contains(err.Error(), "REDIS_URL is required in production") {
		t.Fatalf("expected production REDIS_URL guard, got %v", err)
	}

	// Exercise Run() wiring with both DATABASE_URL and REDIS_URL (/readyz checks both).
	rInst := redistest.Shared(t)
	pgPool := pgtest.Shared(t).NewDatabase(t, false)
	dsn := pgPool.Config().ConnString()

	addrCh := make(chan string, 1)
	runCtx, runCancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- api.Run(runCtx, func(key string) string {
			switch key {
			case "DATABASE_URL":
				return dsn
			case "REDIS_URL":
				return rInst.URL
			default:
				return ""
			}
		}, &syncBuffer{}, func(network, _ string) (net.Listener, error) {
			ln, err := net.Listen(network, "127.0.0.1:0")
			if err == nil {
				addrCh <- ln.Addr().String()
			}
			return ln, err
		})
	}()
	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for listener")
	}
	resp, err := http.Get("http://" + addr + "/readyz")
	if err != nil {
		t.Fatalf("readyz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("readyz status = %d", resp.StatusCode)
	}
	runCancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
}

type stubWorkflowStarter struct {
	mu      sync.Mutex
	started []workflow.PaymentInput
	err     error
}

func (s *stubWorkflowStarter) StartPayment(_ context.Context, in workflow.PaymentInput) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started = append(s.started, in)
	if s.err != nil {
		return "", s.err
	}
	return workflow.ID(in.DebtorBIC, in.DebtorAccountID, in.EndToEndID), nil
}

func TestCreatePaymentLaunchesWorkflowWithTraceParent(t *testing.T) {
	ctx := context.Background()
	shutdown, err := telemetry.Init(ctx, telemetry.Config{ServiceName: api.ServiceName})
	if err != nil {
		t.Fatalf("telemetry init: %v", err)
	}
	defer func() { _ = shutdown(ctx) }()
	pool := pgtest.Shared(t).NewDatabase(t, true)
	ls := ledger.NewStore(pool)
	is := idempotency.NewStore(pool)
	svc := payments.NewService(pool, ls, is, iso20022.DefaultRules())

	settlementID, err := svc.EnsureSettlementAccount(ctx)
	if err != nil {
		t.Fatalf("settlement: %v", err)
	}
	debtor, err := ls.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES7921000813610123456789", BIC: "CAIXESBBXXX", HolderName: "Alice",
		Kind: ledger.AccountKindCustomer,
	})
	if err != nil {
		t.Fatalf("debtor: %v", err)
	}
	_, err = ls.PostJournal(ctx, ledger.JournalInput{
		Reference: "seed:wf", Description: "seed",
		Postings: []ledger.PostingInput{
			{AccountID: settlementID, AmountMinor: -100_000, Bucket: ledger.BucketAvailable},
			{AccountID: debtor.ID, AmountMinor: 100_000, Bucket: ledger.BucketAvailable},
		},
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	starter := &stubWorkflowStarter{}
	h := api.NewHandler(config.Config{ServiceName: api.ServiceName}, nil, api.Dependencies{
		Payments:            svc,
		Starter:             starter,
		SettlementAccountID: settlementID,
	})

	body := `{"debtor_account_id":"` + debtor.ID.String() + `","creditor_iban":"DE89370400440532013000","creditor_bic":"COBADEFFXXX","creditor_name":"Hans","amount_minor":5000,"end_to_end_id":"E2E-WF-01"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/payments", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "key-wf-01")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d %s", rec.Code, rec.Body.String())
	}
	if len(starter.started) != 1 || starter.started[0].SettlementAccountID != settlementID || !strings.HasPrefix(starter.started[0].TraceParent, "00-") {
		t.Fatalf("unexpected started workflows: %+v", starter.started)
	}

	// Idempotent replay must not re-start workflow.
	replayReq := httptest.NewRequest(http.MethodPost, "/v1/payments", strings.NewReader(body))
	replayReq.Header.Set("Content-Type", "application/json")
	replayReq.Header.Set("Idempotency-Key", "key-wf-01")
	replayRec := httptest.NewRecorder()
	h.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusCreated || len(starter.started) != 1 {
		t.Fatalf("replay should not restart workflow: code=%d started=%d", replayRec.Code, len(starter.started))
	}

	// Starter failure is logged without rolling back durable payment creation.
	starter.err = errors.New("temporal unavailable")
	body2 := `{"debtor_account_id":"` + debtor.ID.String() + `","creditor_iban":"DE89370400440532013000","creditor_bic":"COBADEFFXXX","creditor_name":"Hans","amount_minor":1000,"end_to_end_id":"E2E-WF-02"}`
	req2 := httptest.NewRequest(http.MethodPost, "/v1/payments", strings.NewReader(body2))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Idempotency-Key", "key-wf-02")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusCreated || len(starter.started) != 2 {
		t.Fatalf("starter failure should still return 201: code=%d started=%d", rec2.Code, len(starter.started))
	}

	// Exercise Run() Temporal dial path with an unreachable local address.
	dsn := pool.Config().ConnString()
	err = api.Run(ctx, func(key string) string {
		switch key {
		case "DATABASE_URL":
			return dsn
		case "TEMPORAL_ADDRESS":
			return "127.0.0.1:1"
		default:
			return ""
		}
	}, &syncBuffer{}, net.Listen)
	if err == nil || !strings.Contains(err.Error(), "api: dial temporal") {
		t.Fatalf("expected temporal dial error, got %v", err)
	}
}
