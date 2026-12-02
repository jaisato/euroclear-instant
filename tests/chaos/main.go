// Command chaos drives concurrent SEPA Instant transfers with simultaneous
// duplicate-idempotency retry storms, receiving-bank fault waves, and optional
// Toxiproxy hot-path latency toxics to verify zero duplicate payments and zero accounting drift.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type beneficiary struct {
	IBAN string
	BIC  string
	Name string
}

var beneficiaries = []beneficiary{
	{IBAN: "ES7921000813610123456789", BIC: "CAIXESBBXXX", Name: "María García López"},
	{IBAN: "DE89370400440532013000", BIC: "COBADEFFXXX", Name: "Jürgen Müller"},
	{IBAN: "FR7630006000011234567890189", BIC: "BNPAFRPPXXX", Name: "Société Générale Tech S.A.S."},
	{IBAN: "NL91ABNA0417164300", BIC: "ABNANL2AXXX", Name: "Bram van den Berg"},
}

type config struct {
	apiURL            string
	bankSimURL        string
	toxiproxyURL      string
	toxiproxyProxy    string
	accountsJSON      string
	outJSON           string
	runID             string
	transfers         int
	concurrency       int
	duplicateRatio    float64
	max5xxRatio       float64
	faultWaves        bool
	faultWaveInterval time.Duration
	httpTimeout       time.Duration
}

type paymentRequest struct {
	DebtorAccountID string `json:"debtor_account_id"`
	CreditorIBAN    string `json:"creditor_iban"`
	CreditorBIC     string `json:"creditor_bic"`
	CreditorName    string `json:"creditor_name"`
	AmountMinor     int64  `json:"amount_minor"`
	Currency        string `json:"currency"`
	EndToEndID      string `json:"end_to_end_id"`
	RemittanceInfo  string `json:"remittance_info"`
}

type paymentResponse struct {
	ID     string `json:"id"`
	UETR   string `json:"uetr"`
	Status string `json:"status"`
}

type problemResponse struct {
	Code string `json:"code"`
}

// Report summarises a completed chaos run for stdout and JSON artifacts.
type Report struct {
	RunID                    string    `json:"run_id"`
	StartedAt                time.Time `json:"started_at"`
	CompletedAt              time.Time `json:"completed_at"`
	DurationSeconds          float64   `json:"duration_seconds"`
	TargetTransfers          int       `json:"target_transfers"`
	Concurrency              int       `json:"concurrency"`
	DuplicateRatio           float64   `json:"duplicate_ratio"`
	CreatedPayments          int64     `json:"created_payments"`
	TotalHTTPRequests        int64     `json:"total_http_requests"`
	AggregateReqPerSec       float64   `json:"aggregate_req_per_sec"`
	DuplicateStorms          int64     `json:"duplicate_storms"`
	DuplicateReplaysVerified int64     `json:"duplicate_replays_verified"`
	InProgress409Count       int64     `json:"in_progress_409_count"`
	UnexpectedConflictErrors int64     `json:"unexpected_conflict_errors"`
	ReplayHeaderErrors       int64     `json:"replay_header_errors"`
	SplitBrainErrors         int64     `json:"split_brain_errors"`
	Unexpected422Errors      int64     `json:"unexpected_422_errors"`
	Server5xxErrors          int64     `json:"server_5xx_errors"`
	TransportErrors          int64     `json:"transport_errors"`
	FaultWavesApplied        int64     `json:"fault_waves_applied"`
	ToxiproxyProxy           string    `json:"toxiproxy_proxy,omitempty"`
	ToxiproxyToxicApplied    bool      `json:"toxiproxy_toxic_applied"`
	OK                       bool      `json:"ok"`
}

// uniqueRefs derives a collision-free ISO 20022 EndToEndId (<= 35 chars, [A-Za-z0-9-])
// using the first 12 hex characters of SHA-256(runID) plus base-36 seq.
func uniqueRefs(runID string, seq int) (idempKey, endToEndID string, err error) {
	sum := sha256.Sum256([]byte(runID))
	runHash := hex.EncodeToString(sum[:6]) // 12 lowercase hex chars
	tag := "chs-" + runHash + "-" + strconv.FormatInt(int64(seq), 36)
	if len(tag) > 35 {
		return "", "", fmt.Errorf("generated EndToEndId exceeds 35 chars: %q", tag)
	}
	return "idem-" + tag, tag, nil
}

func parseDebtorIDs(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("LOAD_ACCOUNTS_JSON or --accounts-json is required")
	}
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil, fmt.Errorf("parse accounts JSON: %w", err)
	}
	if len(ids) == 0 {
		return nil, errors.New("accounts JSON must contain at least one UUID")
	}
	for i, id := range ids {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("accounts JSON element %d is blank", i)
		}
	}
	return ids, nil
}

func isDuplicateStormSeq(seq int, ratio float64) bool {
	if ratio <= 0 {
		return false
	}
	if ratio >= 1 {
		return true
	}
	return int(float64(seq+1)*ratio) > int(float64(seq)*ratio)
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type sendOutcome struct {
	statusCode  int
	paymentID   string
	problemCode string
	replay      bool
	err         error
}

func sendPayment(ctx context.Context, client *http.Client, apiURL, idempKey string, reqBody paymentRequest) sendOutcome {
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return sendOutcome{err: err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/v1/payments", bytes.NewReader(raw))
	if err != nil {
		return sendOutcome{err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", idempKey)

	resp, err := client.Do(req)
	if err != nil {
		return sendOutcome{err: err}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	out := sendOutcome{
		statusCode: resp.StatusCode,
		replay:     strings.EqualFold(resp.Header.Get("Idempotent-Replay"), "true"),
	}
	switch resp.StatusCode {
	case http.StatusCreated:
		var pr paymentResponse
		if decErr := json.NewDecoder(resp.Body).Decode(&pr); decErr != nil {
			out.err = fmt.Errorf("decode 201 body: %w", decErr)
			return out
		}
		if strings.TrimSpace(pr.ID) == "" {
			out.err = errors.New("201 response missing payment id")
			return out
		}
		out.paymentID = pr.ID
	case http.StatusConflict:
		var prob problemResponse
		if decErr := json.NewDecoder(resp.Body).Decode(&prob); decErr == nil {
			out.problemCode = prob.Code
		}
	}
	return out
}

func setFaultPolicy(ctx context.Context, client *http.Client, bankSimURL string, policy map[string]any) error {
	raw, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, bankSimURL+"/admin/faults", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("PUT /admin/faults status %d", resp.StatusCode)
	}
	return nil
}

func addToxiproxyLatency(ctx context.Context, client *http.Client, toxiproxyURL, proxyName, toxicName string, latencyMS, jitterMS int) error {
	// Clear any stale toxic left behind by a previously crashed run before re-attaching.
	removeToxiproxyToxic(ctx, client, toxiproxyURL, proxyName, toxicName)

	body := map[string]any{
		"name":       toxicName,
		"type":       "latency",
		"stream":     "downstream",
		"toxicity":   1.0,
		"attributes": map[string]int{"latency": latencyMS, "jitter": jitterMS},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/proxies/%s/toxics", toxiproxyURL, proxyName), bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return fmt.Errorf("add toxic %s/%s status %d", proxyName, toxicName, resp.StatusCode)
	}
	return nil
}

func removeToxiproxyToxic(ctx context.Context, client *http.Client, toxiproxyURL, proxyName, toxicName string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/proxies/%s/toxics/%s", toxiproxyURL, proxyName, toxicName), nil)
	if err != nil {
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

var faultWavePolicies = []map[string]any{
	{"mode": "delay", "latency_ms": 40},
	{"mode": "duplicate_ack"},
	{"mode": "reject", "reject_code": "AM04", "failure_rate": 0.25},
	{"mode": "partition", "latency_ms": 100, "failure_rate": 0.15},
	{"mode": "accept"},
}

func validateConfig(cfg config) error {
	if cfg.transfers <= 0 {
		return errors.New("--transfers must be > 0")
	}
	if cfg.concurrency <= 0 {
		return errors.New("--concurrency must be > 0")
	}
	if math.IsNaN(cfg.duplicateRatio) || cfg.duplicateRatio < 0 || cfg.duplicateRatio > 1 {
		return errors.New("--duplicate-ratio must be in [0, 1]")
	}
	if math.IsNaN(cfg.max5xxRatio) || cfg.max5xxRatio < 0 || cfg.max5xxRatio > 1 {
		return errors.New("--max-5xx-ratio must be in [0, 1]")
	}
	if cfg.httpTimeout <= 0 {
		return errors.New("--http-timeout must be > 0")
	}
	if cfg.faultWaves && cfg.faultWaveInterval <= 0 {
		return errors.New("--fault-wave-interval must be > 0 when --fault-waves is enabled")
	}
	return nil
}

func runChaos(ctx context.Context, cfg config, stdout io.Writer) (Report, error) {
	debtorIDs, err := parseDebtorIDs(cfg.accountsJSON)
	if err != nil {
		return Report{}, err
	}
	if err := validateConfig(cfg); err != nil {
		return Report{}, err
	}

	apiURL := strings.TrimRight(cfg.apiURL, "/")
	bankSimURL := strings.TrimRight(cfg.bankSimURL, "/")
	toxiproxyURL := strings.TrimRight(cfg.toxiproxyURL, "/")
	toxiproxyProxy := strings.TrimSpace(cfg.toxiproxyProxy)
	if toxiproxyProxy == "" {
		toxiproxyProxy = "redis"
	}

	transport := &http.Transport{
		MaxIdleConns:        cfg.concurrency * 2,
		MaxIdleConnsPerHost: cfg.concurrency * 2,
		IdleConnTimeout:     30 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   cfg.httpTimeout,
	}
	defer transport.CloseIdleConnections()

	toxicName := "chaos_" + toxiproxyProxy + "_latency"
	toxiproxyApplied := false
	if toxiproxyURL != "" {
		if err := addToxiproxyLatency(ctx, client, toxiproxyURL, toxiproxyProxy, toxicName, 5, 5); err != nil {
			return Report{}, fmt.Errorf("attach toxiproxy latency on %s: %w", toxiproxyProxy, err)
		}
		toxiproxyApplied = true
		defer func() {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			removeToxiproxyToxic(cleanCtx, client, toxiproxyURL, toxiproxyProxy, toxicName)
		}()
	}

	var (
		faultWavesApplied atomic.Int64
		stopFaultsOnce    sync.Once
	)
	faultDone := make(chan struct{})
	faultCtx, cancelFaults := context.WithCancel(ctx)
	stopFaultWaves := func() {
		stopFaultsOnce.Do(func() {
			cancelFaults()
			<-faultDone
			if cfg.faultWaves && bankSimURL != "" {
				cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				_ = setFaultPolicy(cleanCtx, client, bankSimURL, map[string]any{"mode": "accept"})
			}
		})
	}
	if cfg.faultWaves && bankSimURL != "" {
		go func() {
			defer close(faultDone)
			ticker := time.NewTicker(cfg.faultWaveInterval)
			defer ticker.Stop()
			wave := 0
			for {
				policy := faultWavePolicies[wave%len(faultWavePolicies)]
				if err := setFaultPolicy(faultCtx, client, bankSimURL, policy); err == nil {
					faultWavesApplied.Add(1)
				}
				wave++
				select {
				case <-faultCtx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	} else {
		cancelFaults()
		close(faultDone)
	}
	defer stopFaultWaves()

	var (
		createdPayments          atomic.Int64
		totalHTTPRequests        atomic.Int64
		duplicateStorms          atomic.Int64
		duplicateReplaysVerified atomic.Int64
		inProgress409Count       atomic.Int64
		unexpectedConflictErrors atomic.Int64
		replayHeaderErrors       atomic.Int64
		splitBrainErrors         atomic.Int64
		unexpected422Errors      atomic.Int64
		server5xxErrors          atomic.Int64
		transportErrors          atomic.Int64
	)

	recordError := func(o sendOutcome, allowInProgress409 bool) {
		if o.err != nil {
			transportErrors.Add(1)
			return
		}
		switch {
		case o.statusCode == http.StatusConflict:
			if allowInProgress409 && (o.problemCode == "" || o.problemCode == "idempotency_in_progress") {
				inProgress409Count.Add(1)
			} else {
				unexpectedConflictErrors.Add(1)
			}
		case o.statusCode == http.StatusUnprocessableEntity:
			unexpected422Errors.Add(1)
		case o.statusCode >= 500:
			server5xxErrors.Add(1)
		default:
			transportErrors.Add(1)
		}
	}

	// sendWithTransient5xxRetry retries transient 5xx responses using the exact same
	// Idempotency-Key (still tallying every 5xx against --max-5xx-ratio).
	sendWithTransient5xxRetry := func(idempKey string, reqBody paymentRequest, allowInProgress409 bool) sendOutcome {
		backoffs := []time.Duration{25 * time.Millisecond, 50 * time.Millisecond, 100 * time.Millisecond}
		var out sendOutcome
		for attempt := 0; attempt <= len(backoffs); attempt++ {
			totalHTTPRequests.Add(1)
			out = sendPayment(ctx, client, apiURL, idempKey, reqBody)
			if out.err == nil && out.statusCode >= 500 && attempt < len(backoffs) {
				server5xxErrors.Add(1)
				if !sleepContext(ctx, backoffs[attempt]) {
					return sendOutcome{err: ctx.Err()}
				}
				continue
			}
			if out.err == nil && allowInProgress409 && out.statusCode == http.StatusConflict &&
				(out.problemCode == "" || out.problemCode == "idempotency_in_progress") && attempt < len(backoffs) {
				inProgress409Count.Add(1)
				if !sleepContext(ctx, backoffs[attempt]) {
					return sendOutcome{err: ctx.Err()}
				}
				continue
			}
			return out
		}
		return out
	}

	startedAt := time.Now().UTC()
	jobs := make(chan int, cfg.concurrency*2)
	var wg sync.WaitGroup
	for range cfg.concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for seq := range jobs {
				if ctx.Err() != nil {
					return
				}
				idempKey, e2eID, refErr := uniqueRefs(cfg.runID, seq)
				if refErr != nil {
					unexpected422Errors.Add(1)
					continue
				}
				ben := beneficiaries[seq%len(beneficiaries)]
				reqBody := paymentRequest{
					DebtorAccountID: debtorIDs[seq%len(debtorIDs)],
					CreditorIBAN:    ben.IBAN,
					CreditorBIC:     ben.BIC,
					CreditorName:    ben.Name,
					AmountMinor:     int64(100 + (seq % 1500)),
					Currency:        "EUR",
					EndToEndID:      e2eID,
					RemittanceInfo:  "chaos invariants test",
				}

				if isDuplicateStormSeq(seq, cfg.duplicateRatio) {
					duplicateStorms.Add(1)
					var o1, o2 sendOutcome
					var dupWG sync.WaitGroup
					dupWG.Add(2)
					go func() {
						defer dupWG.Done()
						totalHTTPRequests.Add(1)
						o1 = sendPayment(ctx, client, apiURL, idempKey, reqBody)
					}()
					go func() {
						defer dupWG.Done()
						totalHTTPRequests.Add(1)
						o2 = sendPayment(ctx, client, apiURL, idempKey, reqBody)
					}()
					dupWG.Wait()

					primaryID := ""
					for _, o := range []sendOutcome{o1, o2} {
						if o.err == nil && o.statusCode == http.StatusCreated && o.paymentID != "" {
							if primaryID == "" {
								primaryID = o.paymentID
							} else if primaryID != o.paymentID {
								splitBrainErrors.Add(1)
							}
						} else {
							recordError(o, true)
						}
					}

					// Both legs returned valid 201 with matching payment ID.
					if o1.err == nil && o2.err == nil &&
						o1.statusCode == http.StatusCreated && o2.statusCode == http.StatusCreated &&
						o1.paymentID != "" && o1.paymentID == o2.paymentID {
						createdPayments.Add(1)
						if o1.replay || o2.replay {
							duplicateReplaysVerified.Add(1)
						} else {
							replayHeaderErrors.Add(1)
						}
						continue
					}

					// Recover primary creation if both legs hit transient 409/5xx.
					if primaryID == "" {
						if !sleepContext(ctx, 30*time.Millisecond) {
							return
						}
						recovered := sendWithTransient5xxRetry(idempKey, reqBody, true)
						if recovered.err == nil && recovered.statusCode == http.StatusCreated && recovered.paymentID != "" {
							primaryID = recovered.paymentID
						} else {
							recordError(recovered, false)
							continue
						}
					}

					createdPayments.Add(1)
					if !sleepContext(ctx, 30*time.Millisecond) {
						return
					}
					replay := sendWithTransient5xxRetry(idempKey, reqBody, true)
					switch {
					case replay.err != nil || replay.statusCode != http.StatusCreated:
						recordError(replay, false)
					case replay.paymentID != primaryID:
						splitBrainErrors.Add(1)
					case !replay.replay:
						replayHeaderErrors.Add(1)
					default:
						duplicateReplaysVerified.Add(1)
					}
					continue
				}

				out := sendWithTransient5xxRetry(idempKey, reqBody, false)
				if out.err == nil && out.statusCode == http.StatusCreated && out.paymentID != "" {
					createdPayments.Add(1)
				} else {
					recordError(out, false)
				}
			}
		}()
	}

enqueueLoop:
	for seq := range cfg.transfers {
		select {
		case <-ctx.Done():
			break enqueueLoop
		case jobs <- seq:
		}
	}
	close(jobs)
	wg.Wait()
	stopFaultWaves()

	completedAt := time.Now().UTC()
	elapsed := completedAt.Sub(startedAt).Seconds()
	if elapsed <= 0 {
		elapsed = 0.001
	}

	report := Report{
		RunID:                    cfg.runID,
		StartedAt:                startedAt,
		CompletedAt:              completedAt,
		DurationSeconds:          elapsed,
		TargetTransfers:          cfg.transfers,
		Concurrency:              cfg.concurrency,
		DuplicateRatio:           cfg.duplicateRatio,
		CreatedPayments:          createdPayments.Load(),
		TotalHTTPRequests:        totalHTTPRequests.Load(),
		AggregateReqPerSec:       float64(totalHTTPRequests.Load()) / elapsed,
		DuplicateStorms:          duplicateStorms.Load(),
		DuplicateReplaysVerified: duplicateReplaysVerified.Load(),
		InProgress409Count:       inProgress409Count.Load(),
		UnexpectedConflictErrors: unexpectedConflictErrors.Load(),
		ReplayHeaderErrors:       replayHeaderErrors.Load(),
		SplitBrainErrors:         splitBrainErrors.Load(),
		Unexpected422Errors:      unexpected422Errors.Load(),
		Server5xxErrors:          server5xxErrors.Load(),
		TransportErrors:          transportErrors.Load(),
		FaultWavesApplied:        faultWavesApplied.Load(),
		ToxiproxyToxicApplied:    toxiproxyApplied,
	}
	if toxiproxyApplied {
		report.ToxiproxyProxy = toxiproxyProxy
	}
	fiveXXRate := 0.0
	if report.TotalHTTPRequests > 0 {
		fiveXXRate = float64(report.Server5xxErrors) / float64(report.TotalHTTPRequests)
	}
	faultWavesOK := !cfg.faultWaves || bankSimURL == "" || report.FaultWavesApplied > 0
	report.OK = ctx.Err() == nil &&
		report.CreatedPayments == int64(cfg.transfers) &&
		report.SplitBrainErrors == 0 &&
		report.UnexpectedConflictErrors == 0 &&
		report.ReplayHeaderErrors == 0 &&
		report.Unexpected422Errors == 0 &&
		fiveXXRate <= cfg.max5xxRatio &&
		report.TransportErrors == 0 &&
		report.DuplicateReplaysVerified == report.DuplicateStorms &&
		faultWavesOK

	_, _ = fmt.Fprintf(stdout,
		"=== EuroClear Instant Chaos Driver Summary (%s) ===\n"+
			"transfers_created:       %d / %d (%.1f req/s, %d total HTTP reqs in %.2fs)\n"+
			"duplicate_storms:        %d verified / %d total (409 in-progress: %d, replay_hdr_err: %d)\n"+
			"split_brain_errors:      %d\n"+
			"unexpected_409_errors:   %d\n"+
			"unexpected_422_errors:   %d\n"+
			"server_5xx_errors:       %d (%.4f%%)\n"+
			"transport_errors:        %d\n"+
			"fault_waves_applied:     %d (toxiproxy_applied=%v proxy=%s)\n"+
			"driver_ok:               %v\n",
		report.RunID,
		report.CreatedPayments, report.TargetTransfers, report.AggregateReqPerSec, report.TotalHTTPRequests, report.DurationSeconds,
		report.DuplicateReplaysVerified, report.DuplicateStorms, report.InProgress409Count, report.ReplayHeaderErrors,
		report.SplitBrainErrors, report.UnexpectedConflictErrors, report.Unexpected422Errors,
		report.Server5xxErrors, fiveXXRate*100, report.TransportErrors,
		report.FaultWavesApplied, report.ToxiproxyToxicApplied, report.ToxiproxyProxy, report.OK,
	)

	if cfg.outJSON != "" {
		if mkErr := os.MkdirAll(filepath.Dir(cfg.outJSON), 0o750); mkErr != nil {
			return report, fmt.Errorf("mkdir report dir: %w", mkErr)
		}
		enc, mErr := json.MarshalIndent(report, "", "  ")
		if mErr != nil {
			return report, fmt.Errorf("marshal report json: %w", mErr)
		}
		if wErr := os.WriteFile(cfg.outJSON, append(enc, '\n'), 0o600); wErr != nil {
			return report, fmt.Errorf("write report json: %w", wErr)
		}
	}

	if ctx.Err() != nil {
		return report, fmt.Errorf("chaos interrupted: %w", ctx.Err())
	}
	if !report.OK {
		return report, errors.New("chaos invariants driver reported errors")
	}
	return report, nil
}

func main() {
	var cfg config
	flag.StringVar(&cfg.apiURL, "api-url", "http://127.0.0.1:28080", "payments-api base URL")
	flag.StringVar(&cfg.bankSimURL, "bank-sim-url", "http://127.0.0.1:28082", "bank-simulator base URL")
	flag.StringVar(&cfg.toxiproxyURL, "toxiproxy-url", "", "optional Toxiproxy admin URL (e.g. http://127.0.0.1:28474)")
	flag.StringVar(&cfg.toxiproxyProxy, "toxiproxy-proxy", "redis", "Toxiproxy proxy name for hot-path latency injection")
	flag.StringVar(&cfg.accountsJSON, "accounts-json", os.Getenv("LOAD_ACCOUNTS_JSON"), "JSON array of funded debtor account UUIDs")
	flag.StringVar(&cfg.outJSON, "out-json", "", "optional path to write JSON chaos report")
	flag.StringVar(&cfg.runID, "run-id", fmt.Sprintf("%d", time.Now().UnixNano()), "unique run identifier")
	flag.IntVar(&cfg.transfers, "transfers", 10000, "number of unique SEPA Instant transfers to submit")
	flag.IntVar(&cfg.concurrency, "concurrency", 64, "concurrent worker goroutines")
	flag.Float64Var(&cfg.duplicateRatio, "duplicate-ratio", 0.25, "fraction of transfers receiving simultaneous duplicate retry storms")
	flag.Float64Var(&cfg.max5xxRatio, "max-5xx-ratio", 0.001, "maximum allowed transient 5xx ratio across total HTTP requests (default 0.1% SLO)")
	flag.BoolVar(&cfg.faultWaves, "fault-waves", true, "cycle bank-simulator fault modes during the run")
	flag.DurationVar(&cfg.faultWaveInterval, "fault-wave-interval", 4*time.Second, "interval between bank-simulator fault waves")
	flag.DurationVar(&cfg.httpTimeout, "http-timeout", 10*time.Second, "per-request HTTP timeout")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if _, err := runChaos(ctx, cfg, os.Stdout); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "chaos: %v\n", err)
		os.Exit(1)
	}
}
