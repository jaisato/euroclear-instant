package bankclient_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/bankclient"
	"github.com/jaisato/euroclear-instant/services/payments/internal/banksim"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/workflow"
)

func sampleDispatch(uetr uuid.UUID) workflow.Pacs008Dispatch {
	return workflow.Pacs008Dispatch{
		PaymentID:      uuid.New(),
		UETR:           uetr,
		EndToEndID:     "E2E-CLIENT-001",
		DebtorIBAN:     "ES7921000813610123456789",
		DebtorBIC:      "CAIXESBBXXX",
		DebtorName:     "Alice Garcia",
		CreditorIBAN:   "DE89370400440532013000",
		CreditorBIC:    "COBADEFFXXX",
		CreditorName:   "Bob Mueller",
		AmountMinor:    15_000,
		Currency:       "EUR",
		RemittanceInfo: "Order 42",
		TraceParent:    "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
	}
}

func TestClientAgainstLiveBankSimulator(t *testing.T) {
	sim := banksim.New(banksim.WithSleep(func(context.Context, time.Duration) error { return nil }))
	srv := httptest.NewServer(banksim.NewHandler(sim, "test", nil))
	defer srv.Close()

	cli := bankclient.New(srv.URL, 0)
	ctx := context.Background()

	// 1. Accept flow + camt.053 statement fetch.
	u1 := uuid.New()
	d1 := sampleDispatch(u1)
	res, err := cli.SendPacs008(ctx, d1)
	if err != nil || res.Outcome != workflow.StatusACCP {
		t.Fatalf("SendPacs008 accept = %+v %v", res, err)
	}
	stmt, err := cli.FetchStatement(ctx)
	if err != nil || stmt.EntryCount != 1 || stmt.TotalMinor != 15_000 {
		t.Fatalf("FetchStatement = %+v %v", stmt, err)
	}

	// 2. Reject flow.
	_ = sim.SetPolicy(banksim.FaultPolicy{FaultRule: banksim.FaultRule{Mode: banksim.ModeReject, RejectCode: "AC04"}})
	u2 := uuid.New()
	d2 := sampleDispatch(u2)
	res2, err := cli.SendPacs008(ctx, d2)
	if err != nil || res2.Outcome != workflow.StatusRJCT || res2.ReasonCode != "AC04" {
		t.Fatalf("SendPacs008 reject = %+v %v", res2, err)
	}

	// 3. Drop flow -> StatusUncertain -> pacs.028 reveals ACCP -> pacs.004 return succeeds.
	_ = sim.SetPolicy(banksim.FaultPolicy{FaultRule: banksim.FaultRule{Mode: banksim.ModeDrop}})
	u3 := uuid.New()
	d3 := sampleDispatch(u3)
	res3, err := cli.SendPacs008(ctx, d3)
	if err != nil || res3.Outcome != workflow.StatusUncertain {
		t.Fatalf("SendPacs008 drop = %+v %v", res3, err)
	}
	inq, err := cli.InquirePacs028(ctx, workflow.Pacs028Inquiry{
		PaymentID:   d3.PaymentID,
		UETR:        u3,
		EndToEndID:  d3.EndToEndID,
		DebtorBIC:   d3.DebtorBIC,
		CreditorBIC: d3.CreditorBIC,
		Attempt:     1,
		TraceParent: d3.TraceParent,
	})
	if err != nil || inq.Outcome != workflow.StatusACCP {
		t.Fatalf("InquirePacs028 = %+v %v", inq, err)
	}
	if err := cli.SendPacs004Return(ctx, workflow.Pacs004Return{
		PaymentID:   d3.PaymentID,
		UETR:        u3,
		EndToEndID:  d3.EndToEndID,
		DebtorBIC:   d3.DebtorBIC,
		CreditorBIC: d3.CreditorBIC,
		AmountMinor: d3.AmountMinor,
		TraceParent: d3.TraceParent,
	}); err != nil {
		t.Fatalf("SendPacs004Return = %v", err)
	}
}

func TestClientErrorHandlingAndUETRMismatch(t *testing.T) {
	ctx := context.Background()
	u := uuid.New()

	// Server returning wrong UETR in pacs.002.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/iso20022/pacs008":
			doc := &iso20022.Pacs002Document{
				Body: iso20022.FIToFIPmtStsRpt10{
					GrpHdr: iso20022.SimpleGroupHeader{MsgID: "M-1", CreDtTm: "2026-11-28T10:00:00Z"},
					TxInfAndSts: []iso20022.TxStatusInfo{{
						OrgnlEndToEndID: "E2E-CLIENT-001",
						OrgnlTxID:       "TX-1",
						OrgnlUETR:       uuid.NewString(), // mismatch!
						TxSts:           "PDNG",
					}},
				},
			}
			b, _ := iso20022.MarshalDocument(doc)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)
		case "/iso20022/pacs028":
			w.WriteHeader(http.StatusBadRequest)
		case "/iso20022/pacs004":
			w.WriteHeader(http.StatusInternalServerError)
		case "/iso20022/camt053":
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()

	cli := bankclient.New(srv.URL, time.Second)
	d := sampleDispatch(u)
	if _, err := cli.SendPacs008(ctx, d); err == nil {
		t.Fatal("expected UETR mismatch error")
	}
	if _, err := cli.InquirePacs028(ctx, workflow.Pacs028Inquiry{
		PaymentID: d.PaymentID, UETR: u, EndToEndID: d.EndToEndID, DebtorBIC: d.DebtorBIC, CreditorBIC: d.CreditorBIC, Attempt: 1,
	}); err == nil {
		t.Fatal("expected HTTP 400 error on pacs.028")
	}
	if err := cli.SendPacs004Return(ctx, workflow.Pacs004Return{
		PaymentID: d.PaymentID, UETR: u, EndToEndID: d.EndToEndID, AmountMinor: 100,
	}); err == nil {
		t.Fatal("expected HTTP 500 error on pacs.004")
	}
	if _, err := cli.FetchStatement(ctx); err == nil {
		t.Fatal("expected HTTP 503 error on camt.053")
	}

	// Bad XML body & PDNG mapping.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/iso20022/pacs028" {
			doc := &iso20022.Pacs002Document{
				Body: iso20022.FIToFIPmtStsRpt10{
					GrpHdr: iso20022.SimpleGroupHeader{MsgID: "M-2", CreDtTm: "2026-11-28T10:00:00Z"},
					TxInfAndSts: []iso20022.TxStatusInfo{{
						OrgnlEndToEndID: "E2E-CLIENT-001",
						OrgnlTxID:       "TX-1",
						OrgnlUETR:       u.String(),
						TxSts:           "PDNG",
					}},
				},
			}
			b, _ := iso20022.MarshalDocument(doc)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(b)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("not xml or json"))
	}))
	defer srv2.Close()

	cli2 := bankclient.New(srv2.URL, time.Second)
	res, err := cli2.InquirePacs028(ctx, workflow.Pacs028Inquiry{
		PaymentID: d.PaymentID, UETR: u, EndToEndID: d.EndToEndID, DebtorBIC: d.DebtorBIC, CreditorBIC: d.CreditorBIC, Attempt: 1,
	})
	if err != nil || res.Outcome != workflow.StatusPending {
		t.Fatalf("PDNG = %+v %v", res, err)
	}
	if _, err := cli2.SendPacs008(ctx, d); err == nil {
		t.Fatal("expected decode error for bad XML")
	}
	if _, err := cli2.FetchStatement(ctx); err == nil {
		t.Fatal("expected decode error for bad JSON")
	}

	// Invalid pacs.002 (fails validation), invalid marshal amount, and unreachable/bad URL errors.
	badP2Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		doc := &iso20022.Pacs002Document{Body: iso20022.FIToFIPmtStsRpt10{}}
		b, _ := iso20022.MarshalDocument(doc)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	}))
	defer badP2Srv.Close()
	badP2Cli := bankclient.New(badP2Srv.URL, time.Second)
	d.Currency = ""
	if _, err := badP2Cli.SendPacs008(ctx, d); err == nil {
		t.Fatal("expected invalid pacs.002 error")
	}

	dZero := sampleDispatch(u)
	dZero.AmountMinor = 0
	if _, err := badP2Cli.SendPacs008(ctx, dZero); err == nil {
		t.Fatal("expected marshal error for zero amount")
	}
	if err := badP2Cli.SendPacs004Return(ctx, workflow.Pacs004Return{PaymentID: d.PaymentID, UETR: u, EndToEndID: d.EndToEndID, AmountMinor: 0}); err == nil {
		t.Fatal("expected pacs.004 marshal error for zero amount")
	}

	badURLCli := bankclient.New("://bad-url", time.Second)
	if _, err := badURLCli.SendPacs008(ctx, sampleDispatch(u)); err == nil {
		t.Fatal("expected build request error")
	}
	if _, err := badURLCli.FetchStatement(ctx); err == nil {
		t.Fatal("expected camt.053 build request error")
	}

	closedSrv := httptest.NewServer(http.NotFoundHandler())
	closedURL := closedSrv.URL
	closedSrv.Close()
	deadCli := bankclient.New(closedURL, time.Second)
	if _, err := deadCli.SendPacs008(ctx, sampleDispatch(u)); err == nil {
		t.Fatal("expected transport error on SendPacs008")
	}
	if err := deadCli.SendPacs004Return(ctx, workflow.Pacs004Return{PaymentID: d.PaymentID, UETR: u, EndToEndID: d.EndToEndID, AmountMinor: 100}); err == nil {
		t.Fatal("expected transport error on SendPacs004Return")
	}
	if _, err := deadCli.FetchStatement(ctx); err == nil {
		t.Fatal("expected transport error on FetchStatement")
	}

	// HTTP redirects (307) must NOT be followed so pacs.008 is never silently replayed.
	var hits int
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "/iso20022/pacs008", http.StatusTemporaryRedirect)
	}))
	defer redirSrv.Close()
	redirCli := bankclient.New(redirSrv.URL, time.Second)
	dCtx, dCancel := context.WithTimeout(ctx, 5*time.Second)
	defer dCancel()
	if _, err := redirCli.SendPacs008(dCtx, sampleDispatch(u)); err == nil || hits != 1 {
		t.Fatalf("redirect must not be followed: hits=%d err=%v", hits, err)
	}

	// Oversized response body (>4 MiB) and long error body truncation.
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/iso20022/pacs004" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(string(make([]byte, 400))))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, (4<<20)+10))
	}))
	defer bigSrv.Close()
	bigCli := bankclient.New(bigSrv.URL, 2*time.Second)
	if _, err := bigCli.FetchStatement(ctx); err == nil {
		t.Fatal("expected oversized response error on camt.053")
	}
	if _, err := bigCli.SendPacs008(ctx, sampleDispatch(u)); err == nil {
		t.Fatal("expected oversized response error on pacs.008")
	}
	if err := bigCli.SendPacs004Return(ctx, workflow.Pacs004Return{PaymentID: d.PaymentID, UETR: u, EndToEndID: d.EndToEndID, AmountMinor: 100}); err == nil {
		t.Fatal("expected truncated error on pacs.004")
	}
}
