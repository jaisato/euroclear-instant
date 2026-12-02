// Package bankclient implements workflow.PSPClient over HTTP using ISO 20022
// XML messages (pacs.008, pacs.002, pacs.028, pacs.004) and camt.053 statements.
package bankclient

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/banksim"
	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/telemetry"
	"github.com/jaisato/euroclear-instant/services/payments/internal/workflow"
)

const (
	defaultTimeout   = 8 * time.Second
	maxResponseBytes = 4 << 20 // 4 MiB
	maxErrDetailLen  = 256
)

// Client calls the receiving-PSP bank simulator via ISO 20022 XML endpoints.
// It performs ZERO internal retries and refuses HTTP redirects so Temporal
// workflow policies remain the single source of truth (never blindly retrying pacs.008).
type Client struct {
	baseURL string
	timeout time.Duration
	http    *http.Client
	now     func() time.Time
}

// New constructs a Client targeting baseURL with a dedicated pooled transport
// and disabled HTTP redirects.
func New(baseURL string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   3 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	return &Client{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		timeout: timeout,
		http: &http.Client{
			Transport: telemetry.WrapTransport(transport),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		now: func() time.Time { return time.Now().UTC() },
	}
}

// SendPacs008 marshals an ISO 20022 pacs.008.001.08 credit transfer and posts
// it to /iso20022/pacs008. Any 5xx or transport failure maps to uncertain
// outcome without retrying.
func (c *Client) SendPacs008(ctx context.Context, req workflow.Pacs008Dispatch) (workflow.PSPDispatchResult, error) {
	now := c.now()
	txID := compactID(req.PaymentID)
	msgID := "P8-" + txID
	ccy := req.Currency
	if ccy == "" {
		ccy = iso20022.CurrencyEUR
	}
	tx := iso20022.CreditTransferTx{
		PmtID: iso20022.PaymentID{
			EndToEndID: req.EndToEndID,
			TxID:       txID,
			UETR:       req.UETR.String(),
		},
		PmtTpInf: iso20022.PaymentTypeInfo{
			SvcLvl:    iso20022.ReasonCode{Code: "SEPA"},
			LclInstrm: iso20022.ReasonCode{Code: "INST"},
		},
		IntrBkSttlmAmt: iso20022.Amount{Currency: ccy, Minor: req.AmountMinor},
		IntrBkSttlmDt:  now.Format("2006-01-02"),
		ChrgBr:         "SLEV",
		Dbtr:           iso20022.Party{Name: req.DebtorName},
		DbtrAcct:       iso20022.Account{ID: iso20022.AccountID{IBAN: req.DebtorIBAN}},
		DbtrAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: req.DebtorBIC}},
		CdtrAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: req.CreditorBIC}},
		Cdtr:           iso20022.Party{Name: req.CreditorName},
		CdtrAcct:       iso20022.Account{ID: iso20022.AccountID{IBAN: req.CreditorIBAN}},
	}
	if req.RemittanceInfo != "" {
		tx.RmtInf = &iso20022.RemittanceInfo{Ustrd: req.RemittanceInfo}
	}

	doc := &iso20022.Pacs008Document{
		Body: iso20022.FIToFICdtTrfV8{
			GrpHdr: iso20022.Pacs008GroupHeader{
				MsgID:    msgID,
				CreDtTm:  now.Format(time.RFC3339),
				NbOfTxs:  "1",
				SttlmInf: iso20022.SettlementInfo{SttlmMtd: "CLRG"},
			},
			CdtTrfTxInf: []iso20022.CreditTransferTx{tx},
		},
	}

	return c.postForPacs002(ctx, "/iso20022/pacs008", doc, req.UETR, req.TraceParent, true)
}

// InquirePacs028 sends a read-only ISO 20022 pacs.028.001.03 status inquiry
// to /iso20022/pacs028.
func (c *Client) InquirePacs028(ctx context.Context, req workflow.Pacs028Inquiry) (workflow.PSPDispatchResult, error) {
	now := c.now()
	txID := compactID(req.PaymentID)
	msgID := fmt.Sprintf("P28-%d-%s", req.Attempt, txID)
	if len(msgID) > 35 {
		msgID = msgID[:35]
	}
	doc := &iso20022.Pacs028Document{
		Body: iso20022.FIToFIPmtStsReq3{
			GrpHdr: iso20022.SimpleGroupHeader{
				MsgID:   msgID,
				CreDtTm: now.Format(time.RFC3339),
			},
			TxInf: []iso20022.StatusReqTxInfo{{
				StsReqID:        msgID,
				OrgnlEndToEndID: req.EndToEndID,
				OrgnlTxID:       txID,
				OrgnlUETR:       req.UETR.String(),
				InstgAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: req.DebtorBIC}},
				InstdAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: req.CreditorBIC}},
			}},
		},
	}
	return c.postForPacs002(ctx, "/iso20022/pacs028", doc, req.UETR, req.TraceParent, false)
}

// SendPacs004Return submits an ISO 20022 pacs.004.001.09 return request to
// /iso20022/pacs004.
func (c *Client) SendPacs004Return(ctx context.Context, req workflow.Pacs004Return) error {
	now := c.now()
	txID := compactID(req.PaymentID)
	ccy := req.Currency
	if ccy == "" {
		ccy = iso20022.CurrencyEUR
	}
	reason := req.ReasonCode
	if reason == "" {
		reason = workflow.ReasonTimeoutInquiry
	}
	doc := &iso20022.Pacs004Document{
		Body: iso20022.PaymentReturnV9{
			GrpHdr: iso20022.ReturnGroupHeader{
				MsgID:    "P4-" + txID,
				CreDtTm:  now.Format(time.RFC3339),
				NbOfTxs:  "1",
				SttlmInf: iso20022.SettlementInfo{SttlmMtd: "CLRG"},
			},
			TxInf: []iso20022.ReturnTxInfo{{
				RtrID:              "R-" + txID,
				OrgnlEndToEndID:    req.EndToEndID,
				OrgnlTxID:          txID,
				OrgnlUETR:          req.UETR.String(),
				RtrdIntrBkSttlmAmt: iso20022.Amount{Currency: ccy, Minor: req.AmountMinor},
				RtrRsnInf:          iso20022.ReasonInfo{Reason: iso20022.ReasonCode{Code: reason}},
			}},
		},
	}
	payload, err := iso20022.MarshalDocument(doc)
	if err != nil {
		return fmt.Errorf("bankclient: marshal pacs.004: %w", err)
	}
	status, body, err := c.doXML(ctx, "/iso20022/pacs004", payload, req.TraceParent)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("bankclient: pacs.004 returned HTTP %d: %s", status, truncateDetail(body))
	}
	return nil
}

// FetchStatement retrieves the receiving PSP's camt.053 settlement statement.
func (c *Client) FetchStatement(ctx context.Context) (banksim.Camt053Statement, error) {
	reqCtx, cancel := c.withDefaultTimeout(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, c.baseURL+"/iso20022/camt053", nil)
	if err != nil {
		return banksim.Camt053Statement{}, fmt.Errorf("bankclient: build camt.053 request: %w", err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return banksim.Camt053Statement{}, fmt.Errorf("bankclient: fetch camt.053: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := readBoundedResponse(resp.Body)
	if err != nil {
		return banksim.Camt053Statement{}, fmt.Errorf("bankclient: read camt.053: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return banksim.Camt053Statement{}, fmt.Errorf("bankclient: camt.053 returned HTTP %d", resp.StatusCode)
	}
	var stmt banksim.Camt053Statement
	if err := json.Unmarshal(body, &stmt); err != nil {
		return banksim.Camt053Statement{}, fmt.Errorf("bankclient: decode camt.053: %w", err)
	}
	return stmt, nil
}

func (c *Client) postForPacs002(
	ctx context.Context,
	path string,
	doc any,
	expectedUETR uuid.UUID,
	traceParent string,
	mapServerErrToUncertain bool,
) (workflow.PSPDispatchResult, error) {
	payload, err := iso20022.MarshalDocument(doc)
	if err != nil {
		return workflow.PSPDispatchResult{}, fmt.Errorf("bankclient: marshal %s: %w", path, err)
	}
	status, body, err := c.doXML(ctx, path, payload, traceParent)
	if err != nil {
		return workflow.PSPDispatchResult{}, err
	}
	if status >= 500 && mapServerErrToUncertain {
		return workflow.PSPDispatchResult{Outcome: workflow.StatusUncertain, ReasonCode: "PSP_5XX"}, nil
	}
	if status != http.StatusOK {
		return workflow.PSPDispatchResult{}, fmt.Errorf("bankclient: %s returned HTTP %d: %s", path, status, truncateDetail(body))
	}
	var p2 iso20022.Pacs002Document
	if err := iso20022.UnmarshalDocument(body, iso20022.NamespacePacs002, &p2); err != nil {
		return workflow.PSPDispatchResult{}, fmt.Errorf("bankclient: decode pacs.002: %w", err)
	}
	if err := iso20022.ValidatePacs002(&p2); err != nil {
		return workflow.PSPDispatchResult{}, fmt.Errorf("bankclient: invalid pacs.002: %w", err)
	}
	if len(p2.Body.TxInfAndSts) != 1 {
		return workflow.PSPDispatchResult{}, fmt.Errorf("bankclient: pacs.002 must contain 1 status entry (got %d)", len(p2.Body.TxInfAndSts))
	}
	tx := p2.Body.TxInfAndSts[0]
	if tx.OrgnlUETR != expectedUETR.String() {
		return workflow.PSPDispatchResult{}, fmt.Errorf("bankclient: pacs.002 UETR mismatch: got %s want %s", tx.OrgnlUETR, expectedUETR)
	}
	reason := ""
	if tx.StsRsnInf != nil {
		reason = tx.StsRsnInf.Reason.Code
	}
	switch tx.TxSts {
	case "ACCP", "ACSC":
		return workflow.PSPDispatchResult{Outcome: workflow.StatusACCP, ReasonCode: reason}, nil
	case "RJCT":
		return workflow.PSPDispatchResult{Outcome: workflow.StatusRJCT, ReasonCode: reason}, nil
	default:
		return workflow.PSPDispatchResult{Outcome: workflow.StatusPending, ReasonCode: reason}, nil
	}
}

func (c *Client) doXML(ctx context.Context, path string, payload []byte, traceParent string) (int, []byte, error) {
	reqCtx, cancel := c.withDefaultTimeout(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.baseURL+path, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, fmt.Errorf("bankclient: build %s request: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	req.Header.Set("Accept", "application/xml")
	if traceParent != "" {
		req.Header.Set("traceparent", traceParent)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("bankclient: post %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := readBoundedResponse(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("bankclient: read %s response: %w", path, err)
	}
	return resp.StatusCode, body, nil
}

func (c *Client) withDefaultTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.timeout)
}

func readBoundedResponse(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("response exceeded %d bytes", maxResponseBytes)
	}
	return body, nil
}

func truncateDetail(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > maxErrDetailLen {
		return s[:maxErrDetailLen] + "..."
	}
	return s
}

func compactID(id uuid.UUID) string {
	return hex.EncodeToString(id[:])
}
