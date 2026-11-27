package banksim_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/banksim"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
)

func samplePacs008(uetr, e2e, creditorBIC string, amountMinor int64) *iso20022.Pacs008Document {
	return &iso20022.Pacs008Document{
		Body: iso20022.FIToFICdtTrfV8{
			GrpHdr: iso20022.Pacs008GroupHeader{
				MsgID:    "MSG-001",
				CreDtTm:  "2026-11-28T10:00:00Z",
				NbOfTxs:  "1",
				SttlmInf: iso20022.SettlementInfo{SttlmMtd: "CLRG"},
			},
			CdtTrfTxInf: []iso20022.CreditTransferTx{{
				PmtID: iso20022.PaymentID{
					EndToEndID: e2e,
					TxID:       "TX-001",
					UETR:       uetr,
				},
				PmtTpInf: iso20022.PaymentTypeInfo{
					SvcLvl:    iso20022.ReasonCode{Code: "SEPA"},
					LclInstrm: iso20022.ReasonCode{Code: "INST"},
				},
				IntrBkSttlmAmt: iso20022.NewEUR(amountMinor),
				IntrBkSttlmDt:  "2026-11-28",
				ChrgBr:         "SLEV",
				Dbtr:           iso20022.Party{Name: "Alice Garcia"},
				DbtrAcct:       iso20022.Account{ID: iso20022.AccountID{IBAN: "ES7921000813610123456789"}},
				DbtrAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: "CAIXESBBXXX"}},
				CdtrAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: creditorBIC}},
				Cdtr:           iso20022.Party{Name: "Bob Mueller"},
				CdtrAcct:       iso20022.Account{ID: iso20022.AccountID{IBAN: "DE89370400440532013000"}},
			}},
		},
	}
}

func samplePacs028(uetr, e2e string) *iso20022.Pacs028Document {
	return &iso20022.Pacs028Document{
		Body: iso20022.FIToFIPmtStsReq3{
			GrpHdr: iso20022.SimpleGroupHeader{MsgID: "Q-1", CreDtTm: "2026-11-28T10:00:10Z"},
			TxInf: []iso20022.StatusReqTxInfo{{
				StsReqID:        "SR-1",
				OrgnlEndToEndID: e2e,
				OrgnlTxID:       "TX-001",
				OrgnlUETR:       uetr,
				InstgAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: "CAIXESBBXXX"}},
				InstdAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: "COBADEFFXXX"}},
			}},
		},
	}
}

func samplePacs004(uetr, e2e string, amount int64) *iso20022.Pacs004Document {
	return &iso20022.Pacs004Document{
		Body: iso20022.PaymentReturnV9{
			GrpHdr: iso20022.ReturnGroupHeader{
				MsgID:    "R-1",
				CreDtTm:  "2026-11-28T10:00:12Z",
				NbOfTxs:  "1",
				SttlmInf: iso20022.SettlementInfo{SttlmMtd: "CLRG"},
			},
			TxInf: []iso20022.ReturnTxInfo{{
				RtrID:              "RTR-1",
				OrgnlEndToEndID:    e2e,
				OrgnlTxID:          "TX-001",
				OrgnlUETR:          uetr,
				RtrdIntrBkSttlmAmt: iso20022.NewEUR(amount),
				RtrRsnInf:          iso20022.ReasonInfo{Reason: iso20022.ReasonCode{Code: "TM01"}},
			}},
		},
	}
}

func sampleCamt056(uetr, e2e string, amount int64) *iso20022.Camt056Document {
	return &iso20022.Camt056Document{
		Body: iso20022.FIToFIPmtCxlReq8{
			Assgnmt: iso20022.CaseAssignment{
				ID:      "CXL-CASE-1",
				Assgnr:  iso20022.Party40Choice{Agt: iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: "CAIXESBBXXX"}}},
				Assgne:  iso20022.Party40Choice{Agt: iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: "COBADEFFXXX"}}},
				CreDtTm: "2026-11-28T10:00:15Z",
			},
			Undrlyg: iso20022.UnderlyingTransaction{
				TxInf: []iso20022.CancelTxInfo{{
					CxlID:               "CXL-1",
					OrgnlEndToEndID:     e2e,
					OrgnlTxID:           "TX-001",
					OrgnlUETR:           uetr,
					OrgnlIntrBkSttlmAmt: iso20022.NewEUR(amount),
					CxlRsnInf:           iso20022.ReasonInfo{Reason: iso20022.ReasonCode{Code: "FRAD"}},
				}},
			},
		},
	}
}

func TestSimulatorModesIdempotencyAndStatement(t *testing.T) {
	ctx := context.Background()
	var slept time.Duration
	now := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	sim := banksim.New(
		banksim.WithClock(func() time.Time { now = now.Add(time.Second); return now }),
		banksim.WithSleep(func(_ context.Context, d time.Duration) error { slept = d; return nil }),
	)

	// 1. Default accept + idempotency on duplicate UETR.
	u1 := uuid.NewString()
	out, err := sim.HandlePacs008(ctx, samplePacs008(u1, "E2E-1", "COBADEFFXXX", 12_500))
	if err != nil || out.StatusReport.Body.TxInfAndSts[0].TxSts != "ACCP" || out.DuplicateAck {
		t.Fatalf("accept = %+v %v", out, err)
	}
	// Duplicate delivery returns stored status and increments DeliveryCount.
	outDup, err := sim.HandlePacs008(ctx, samplePacs008(u1, "E2E-1", "COBADEFFXXX", 12_500))
	if err != nil || outDup.StatusReport.Body.TxInfAndSts[0].TxSts != "ACCP" {
		t.Fatalf("dup = %+v %v", outDup, err)
	}
	if rec, ok := sim.GetTransfer(u1); !ok || rec.DeliveryCount != 2 {
		t.Fatalf("rec = %+v ok=%v", rec, ok)
	}
	if _, ok := sim.GetTransfer(uuid.NewString()); ok {
		t.Fatal("unexpected transfer found")
	}

	// 2. Reject mode + pacs.028 confirms RJCT.
	u2 := uuid.NewString()
	if err := sim.SetPolicy(banksim.FaultPolicy{
		FaultRule: banksim.FaultRule{Mode: banksim.ModeReject, RejectCode: "AM04"},
	}); err != nil {
		t.Fatalf("SetPolicy reject: %v", err)
	}
	out2, err := sim.HandlePacs008(ctx, samplePacs008(u2, "E2E-2", "COBADEFFXXX", 5_000))
	if err != nil || out2.StatusReport.Body.TxInfAndSts[0].TxSts != "RJCT" || out2.StatusReport.Body.TxInfAndSts[0].StsRsnInf.Reason.Code != "AM04" {
		t.Fatalf("reject = %+v %v", out2, err)
	}
	q2, err := sim.HandlePacs028(samplePacs028(u2, "E2E-2"))
	if err != nil || q2.Body.TxInfAndSts[0].TxSts != "RJCT" {
		t.Fatalf("pacs028 reject = %+v %v", q2, err)
	}

	// 3. Drop mode commits ACCP locally, returns ErrSimulatedDrop; pacs.028 reveals ACCP.
	u3 := uuid.NewString()
	_ = sim.SetPolicy(banksim.FaultPolicy{FaultRule: banksim.FaultRule{Mode: banksim.ModeDrop}})
	if _, err := sim.HandlePacs008(ctx, samplePacs008(u3, "E2E-3", "COBADEFFXXX", 7_500)); !errors.Is(err, banksim.ErrSimulatedDrop) {
		t.Fatalf("drop err = %v", err)
	}
	q3, err := sim.HandlePacs028(samplePacs028(u3, "E2E-3"))
	if err != nil || q3.Body.TxInfAndSts[0].TxSts != "ACCP" {
		t.Fatalf("pacs028 after drop = %+v %v", q3, err)
	}

	// 4. Partition drops BEFORE persisting; pacs.028 returns RJCT/NOOR.
	u4 := uuid.NewString()
	_ = sim.SetPolicy(banksim.FaultPolicy{FaultRule: banksim.FaultRule{Mode: banksim.ModePartition, LatencyMS: 10}})
	if _, err := sim.HandlePacs008(ctx, samplePacs008(u4, "E2E-4", "COBADEFFXXX", 1_000)); !errors.Is(err, banksim.ErrSimulatedPartition) {
		t.Fatalf("partition err = %v", err)
	}
	q4, err := sim.HandlePacs028(samplePacs028(u4, "E2E-4"))
	if err != nil || q4.Body.TxInfAndSts[0].TxSts != "RJCT" || q4.Body.TxInfAndSts[0].StsRsnInf.Reason.Code != "NOOR" {
		t.Fatalf("pacs028 after partition = %+v %v", q4, err)
	}

	// 5. Timeout 12s & delay + duplicate_ack + per-BIC override.
	u5 := uuid.NewString()
	_ = sim.SetPolicy(banksim.FaultPolicy{
		FaultRule: banksim.FaultRule{Mode: banksim.ModeTimeout12s},
		ByBIC: map[string]banksim.FaultRule{
			"BNPAFRPPXXX": {Mode: banksim.ModeDuplicateAck},
		},
	})
	if _, err := sim.HandlePacs008(ctx, samplePacs008(u5, "E2E-5", "COBADEFFXXX", 3_000)); err != nil || slept != 12*time.Second {
		t.Fatalf("timeout_12s err=%v slept=%s", err, slept)
	}
	u6 := uuid.NewString()
	out6, err := sim.HandlePacs008(ctx, samplePacs008(u6, "E2E-6", "BNPAFRPPXXX", 2_000))
	if err != nil || !out6.DuplicateAck {
		t.Fatalf("duplicate_ack = %+v %v", out6, err)
	}

	// 6. pacs.004 return & camt.056 recall recorded on transfer.
	if err := sim.HandlePacs004(samplePacs004(u1, "E2E-1", 12_500)); err != nil {
		t.Fatalf("pacs.004: %v", err)
	}
	if err := sim.HandleCamt056(sampleCamt056(u1, "E2E-1", 12_500)); err != nil {
		t.Fatalf("camt.056: %v", err)
	}
	if rec, _ := sim.GetTransfer(u1); !rec.ReturnRequested || !rec.RecallRequested {
		t.Fatalf("return/recall flags not set: %+v", rec)
	}

	// 7. camt.053 statement includes only ACCP transfers (u1 + u3 + u5 + u6 = 25,000).
	stmt := sim.Statement()
	if stmt.EntryCount != 4 || stmt.TotalMinor != 25_000 {
		t.Fatalf("statement = %+v", stmt)
	}

	// 8. Reset clears transfers and restores default policy.
	sim.Reset()
	if stmt := sim.Statement(); stmt.EntryCount != 0 || sim.GetPolicy().Mode != banksim.ModeAccept {
		t.Fatalf("reset failed: stmt=%+v policy=%+v", stmt, sim.GetPolicy())
	}
}

func TestTimeout12sCallerCancelPersistsOnlyAfterRemainingDelay(t *testing.T) {
	sim := banksim.New()
	defer sim.Close()
	_ = sim.SetPolicy(banksim.FaultPolicy{FaultRule: banksim.FaultRule{Mode: banksim.ModeTimeout12s, LatencyMS: 120}})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()

	u := uuid.NewString()
	if _, err := sim.HandlePacs008(ctx, samplePacs008(u, "E2E-LATE", "COBADEFFXXX", 9_000)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	// Immediately after caller cancel, remaining delay has NOT elapsed yet -> NOOR.
	qEarly, err := sim.HandlePacs028(samplePacs028(u, "E2E-LATE"))
	if err != nil || qEarly.Body.TxInfAndSts[0].TxSts != "RJCT" {
		t.Fatalf("early pacs.028 should not see ACCP yet: %+v %v", qEarly, err)
	}
	// After remaining delay elapses, pacs.028 observes late ACCP.
	time.Sleep(140 * time.Millisecond)
	qLate, err := sim.HandlePacs028(samplePacs028(u, "E2E-LATE"))
	if err != nil || qLate.Body.TxInfAndSts[0].TxSts != "ACCP" {
		t.Fatalf("late pacs.028 should observe ACCP: %+v %v", qLate, err)
	}
}

func TestConcurrentDuplicatePacs008Coalesces(t *testing.T) {
	sim := banksim.New()
	defer sim.Close()
	_ = sim.SetPolicy(banksim.FaultPolicy{FaultRule: banksim.FaultRule{Mode: banksim.ModeDelay, LatencyMS: 30}})

	u := uuid.NewString()
	doc := samplePacs008(u, "E2E-CONC", "COBADEFFXXX", 3_300)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			out, err := sim.HandlePacs008(context.Background(), doc)
			if err == nil && out.StatusReport.Body.TxInfAndSts[0].TxSts != "ACCP" {
				err = errors.New("unexpected status")
			}
			errs <- err
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent HandlePacs008: %v", err)
		}
	}
	if rec, ok := sim.GetTransfer(u); !ok || rec.DeliveryCount != 2 {
		t.Fatalf("expected coalesced DeliveryCount=2, got %+v ok=%v", rec, ok)
	}
}

func TestMultiTxRejectedAndResetCancelsDelayedCommit(t *testing.T) {
	fixed := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	sim := banksim.New(banksim.WithClock(func() time.Time { return fixed }))
	defer sim.Close()

	// Multi-tx batches rejected on all 4 ISO endpoints.
	p8 := samplePacs008(uuid.NewString(), "E2E-M1", "COBADEFFXXX", 100)
	p8.Body.GrpHdr.NbOfTxs = "2"
	p8.Body.CdtTrfTxInf = append(p8.Body.CdtTrfTxInf, p8.Body.CdtTrfTxInf[0])
	if _, err := sim.HandlePacs008(context.Background(), p8); err == nil {
		t.Fatal("expected multi-tx pacs008 error")
	}
	p28 := samplePacs028(uuid.NewString(), "E2E-M1")
	p28.Body.TxInf = append(p28.Body.TxInf, p28.Body.TxInf[0])
	if _, err := sim.HandlePacs028(p28); err == nil {
		t.Fatal("expected multi-tx pacs028 error")
	}
	p4 := samplePacs004(uuid.NewString(), "E2E-M1", 100)
	p4.Body.GrpHdr.NbOfTxs = "2"
	p4.Body.TxInf = append(p4.Body.TxInf, p4.Body.TxInf[0])
	if err := sim.HandlePacs004(p4); err == nil {
		t.Fatal("expected multi-tx pacs004 error")
	}
	c56 := sampleCamt056(uuid.NewString(), "E2E-M1", 100)
	c56.Body.Undrlyg.TxInf = append(c56.Body.Undrlyg.TxInf, c56.Body.Undrlyg.TxInf[0])
	if err := sim.HandleCamt056(c56); err == nil {
		t.Fatal("expected multi-tx camt056 error")
	}

	// Equal-timestamp statement sorting tie-breaks by UETR.
	_, _ = sim.HandlePacs008(context.Background(), samplePacs008(uuid.NewString(), "E2E-T1", "COBADEFFXXX", 100))
	_, _ = sim.HandlePacs008(context.Background(), samplePacs008(uuid.NewString(), "E2E-T2", "COBADEFFXXX", 200))
	if stmt := sim.Statement(); stmt.EntryCount != 2 || stmt.Entries[0].UETR >= stmt.Entries[1].UETR {
		t.Fatalf("statement not sorted by UETR tie-break: %+v", stmt)
	}

	// Reset cancels pending background timeout_12s commit cleanly.
	_ = sim.SetPolicy(banksim.FaultPolicy{FaultRule: banksim.FaultRule{Mode: banksim.ModeTimeout12s, LatencyMS: 200}})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	u := uuid.NewString()
	_, _ = sim.HandlePacs008(ctx, samplePacs008(u, "E2E-RST", "COBADEFFXXX", 500))
	sim.Reset()
	time.Sleep(30 * time.Millisecond)
	if _, ok := sim.GetTransfer(u); ok {
		t.Fatal("reset should have cancelled background commit")
	}
}

func TestPolicyValidationErrors(t *testing.T) {
	sim := banksim.New()
	badPolicies := []banksim.FaultPolicy{
		{FaultRule: banksim.FaultRule{Mode: "bogus"}},
		{FaultRule: banksim.FaultRule{Mode: banksim.ModeDelay, LatencyMS: -1}},
		{FaultRule: banksim.FaultRule{Mode: banksim.ModeDelay, LatencyMS: 99_999}},
		{FaultRule: banksim.FaultRule{Mode: banksim.ModeReject, FailureRate: 1.5}},
		{FaultRule: banksim.FaultRule{Mode: banksim.ModeReject, RejectCode: "BAD!"}},
		{FaultRule: banksim.FaultRule{Mode: banksim.ModeAccept}, ByBIC: map[string]banksim.FaultRule{"SHORT": {Mode: banksim.ModeReject}}},
		{FaultRule: banksim.FaultRule{Mode: banksim.ModeAccept}, ByBIC: map[string]banksim.FaultRule{"COBADEFFXXX": {Mode: "nope"}}},
	}
	for i, p := range badPolicies {
		if err := sim.SetPolicy(p); !errors.Is(err, banksim.ErrInvalidPolicy) {
			t.Fatalf("case %d: got %v, want ErrInvalidPolicy", i, err)
		}
	}
}

func TestHTTPHandlerEndToEnd(t *testing.T) {
	sim := banksim.New(banksim.WithSleep(func(context.Context, time.Duration) error { return nil }))
	h := banksim.NewHandler(sim, "test", nil)

	// Health & info.
	for _, path := range []string{"/livez", "/readyz", "/v1/info", "/admin/faults", "/iso20022/camt053"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
	}

	// PUT /admin/faults (valid + invalid JSON + invalid policy).
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/faults", strings.NewReader(`{"mode":"duplicate_ack","seed":7}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /admin/faults = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/faults", strings.NewReader(`{"unknown":true}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/faults", strings.NewReader(`{"mode":"bad"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad mode = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/faults", strings.NewReader(`{"mode":"accept"} trailing`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing json = %d", rec.Code)
	}

	// POST pacs.008 -> XML pacs.002 + X-BankSim-Duplicate-Ack.
	u := uuid.NewString()
	xml008, _ := iso20022.MarshalDocument(samplePacs008(u, "E2E-HTTP", "COBADEFFXXX", 4_200))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/pacs008", bytes.NewReader(xml008)))
	if rec.Code != http.StatusOK || rec.Header().Get("X-BankSim-Duplicate-Ack") != "2" {
		t.Fatalf("pacs008 = %d hdr=%q body=%s", rec.Code, rec.Header().Get("X-BankSim-Duplicate-Ack"), rec.Body.String())
	}
	var p2 iso20022.Pacs002Document
	if err := iso20022.UnmarshalDocument(rec.Body.Bytes(), iso20022.NamespacePacs002, &p2); err != nil || p2.Body.TxInfAndSts[0].TxSts != "ACCP" {
		t.Fatalf("decode pacs002 = %+v %v", p2, err)
	}

	// POST pacs.028, pacs.004, camt.056.
	xml028, _ := iso20022.MarshalDocument(samplePacs028(u, "E2E-HTTP"))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/pacs028", bytes.NewReader(xml028)))
	if rec.Code != http.StatusOK {
		t.Fatalf("pacs028 = %d", rec.Code)
	}

	xml004, _ := iso20022.MarshalDocument(samplePacs004(u, "E2E-HTTP", 4_200))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/pacs004", bytes.NewReader(xml004)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("pacs004 = %d", rec.Code)
	}

	xml056, _ := iso20022.MarshalDocument(sampleCamt056(u, "E2E-HTTP", 4_200))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/camt056", bytes.NewReader(xml056)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("camt056 = %d", rec.Code)
	}

	// GET camt.053 reflects the settled entry.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/iso20022/camt053", nil))
	var stmt banksim.Camt053Statement
	if err := json.Unmarshal(rec.Body.Bytes(), &stmt); err != nil || stmt.EntryCount != 1 || stmt.TotalMinor != 4_200 {
		t.Fatalf("stmt = %+v %v", stmt, err)
	}

	// Drop mode returns 503.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/faults", strings.NewReader(`{"mode":"drop"}`)))
	xmlDrop, _ := iso20022.MarshalDocument(samplePacs008(uuid.NewString(), "E2E-DROP", "COBADEFFXXX", 1_000))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/pacs008", bytes.NewReader(xmlDrop)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("drop status = %d", rec.Code)
	}

	// Invalid XML returns 400 on every ISO endpoint, oversized body returns 413.
	for _, ep := range []string{"/iso20022/pacs008", "/iso20022/pacs028", "/iso20022/pacs004", "/iso20022/camt056"} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, ep, strings.NewReader("<bad/>")))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s invalid xml = %d", ep, rec.Code)
		}
	}
	huge := strings.Repeat("a", (1<<20)+64)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/pacs008", strings.NewReader(huge)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized xml = %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/admin/faults", strings.NewReader(huge)))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized faults = %d", rec.Code)
	}

	// Rule-violating ISO XML documents return 400.
	badP8 := samplePacs008(uuid.NewString(), "E2E-BAD", "COBADEFFXXX", 100)
	badP8.Body.CdtTrfTxInf[0].ChrgBr = "DEBT"
	b8, _ := iso20022.MarshalDocument(badP8)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/pacs008", bytes.NewReader(b8)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad pacs008 = %d", rec.Code)
	}
	badP28 := samplePacs028("not-a-uuid", "E2E-BAD")
	b28, _ := iso20022.MarshalDocument(badP28)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/pacs028", bytes.NewReader(b28)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad pacs028 = %d", rec.Code)
	}
	badP4 := samplePacs004("not-a-uuid", "E2E-BAD", 100)
	b4, _ := iso20022.MarshalDocument(badP4)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/pacs004", bytes.NewReader(b4)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad pacs004 = %d", rec.Code)
	}
	badC56 := sampleCamt056("not-a-uuid", "E2E-BAD", 100)
	b56, _ := iso20022.MarshalDocument(badC56)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/camt056", bytes.NewReader(b56)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad camt056 = %d", rec.Code)
	}

	// Cancelled request under timeout_12s returns 504.
	realSim := banksim.New()
	_ = realSim.SetPolicy(banksim.FaultPolicy{FaultRule: banksim.FaultRule{Mode: banksim.ModeTimeout12s, LatencyMS: 500}})
	realH := banksim.NewHandler(realSim, "test", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Millisecond)
	defer cancel()
	xmlSlow, _ := iso20022.MarshalDocument(samplePacs008(uuid.NewString(), "E2E-SLOW", "COBADEFFXXX", 1_000))
	rec = httptest.NewRecorder()
	realH.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/iso20022/pacs008", bytes.NewReader(xmlSlow)).WithContext(ctx))
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout_12s status = %d", rec.Code)
	}

	// POST /admin/reset clears state.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/admin/reset", nil))
	if rec.Code != http.StatusOK || sim.Statement().EntryCount != 0 {
		t.Fatalf("reset = %d count=%d", rec.Code, sim.Statement().EntryCount)
	}
}
