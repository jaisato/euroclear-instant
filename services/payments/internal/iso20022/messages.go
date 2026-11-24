package iso20022

import (
	"bytes"
	"encoding/xml"
	"fmt"
)

// ISO 20022 XML namespaces used by the 2025 SCT Inst Rulebook.
const (
	NamespacePacs008 = "urn:iso:std:iso:20022:tech:xsd:pacs.008.001.08"
	NamespacePacs002 = "urn:iso:std:iso:20022:tech:xsd:pacs.002.001.10"
	NamespacePacs004 = "urn:iso:std:iso:20022:tech:xsd:pacs.004.001.09"
	NamespacePacs028 = "urn:iso:std:iso:20022:tech:xsd:pacs.028.001.03"
	NamespaceCamt056 = "urn:iso:std:iso:20022:tech:xsd:camt.056.001.08"
)

// Party identifies a debtor or creditor by name.
type Party struct {
	Name string `xml:"Nm"`
}

// Account wraps an IBAN cash account identifier.
type Account struct {
	ID AccountID `xml:"Id"`
}

// AccountID carries an IBAN.
type AccountID struct {
	IBAN string `xml:"IBAN"`
}

// Agent identifies a participating PSP by BIC.
type Agent struct {
	FinInstnID FinancialInstitutionID `xml:"FinInstnId"`
}

// FinancialInstitutionID carries an ISO 9362 BICFI code.
type FinancialInstitutionID struct {
	BICFI string `xml:"BICFI"`
}

// ReasonCode holds an ISO 20022 external code (e.g. SEPA, INST, AB05, FRAD).
type ReasonCode struct {
	Code string `xml:"Cd"`
}

// ReasonInfo pairs a 4-character reason code with optional free text.
type ReasonInfo struct {
	Reason         ReasonCode `xml:"Rsn"`
	AdditionalInfo string     `xml:"AddtlInf,omitempty"`
}

// ------------------------------------------------------------ pacs.008.001.08

// Pacs008Document wraps a FIToFI Customer Credit Transfer.
type Pacs008Document struct {
	XMLName xml.Name       `xml:"urn:iso:std:iso:20022:tech:xsd:pacs.008.001.08 Document"`
	Body    FIToFICdtTrfV8 `xml:"FIToFICstmrCdtTrf"`
}

// FIToFICdtTrfV8 is the payload of pacs.008.001.08.
type FIToFICdtTrfV8 struct {
	GrpHdr      Pacs008GroupHeader `xml:"GrpHdr"`
	CdtTrfTxInf []CreditTransferTx `xml:"CdtTrfTxInf"`
}

// Pacs008GroupHeader identifies the pacs.008 batch.
type Pacs008GroupHeader struct {
	MsgID    string         `xml:"MsgId"`
	CreDtTm  string         `xml:"CreDtTm"`
	NbOfTxs  string         `xml:"NbOfTxs"`
	SttlmInf SettlementInfo `xml:"SttlmInf"`
}

// SettlementInfo specifies the interbank settlement method (CLRG for SCT Inst).
type SettlementInfo struct {
	SttlmMtd string `xml:"SttlmMtd"`
}

// CreditTransferTx models one SEPA Instant credit transfer leg.
type CreditTransferTx struct {
	PmtID          PaymentID       `xml:"PmtId"`
	PmtTpInf       PaymentTypeInfo `xml:"PmtTpInf"`
	IntrBkSttlmAmt Amount          `xml:"IntrBkSttlmAmt"`
	IntrBkSttlmDt  string          `xml:"IntrBkSttlmDt"`
	ChrgBr         string          `xml:"ChrgBr"`
	Dbtr           Party           `xml:"Dbtr"`
	DbtrAcct       Account         `xml:"DbtrAcct"`
	DbtrAgt        Agent           `xml:"DbtrAgt"`
	CdtrAgt        Agent           `xml:"CdtrAgt"`
	Cdtr           Party           `xml:"Cdtr"`
	CdtrAcct       Account         `xml:"CdtrAcct"`
	RmtInf         *RemittanceInfo `xml:"RmtInf,omitempty"`
}

// PaymentID carries the end-to-end, transaction and UETR identifiers.
type PaymentID struct {
	InstrID    string `xml:"InstrId,omitempty"`
	EndToEndID string `xml:"EndToEndId"`
	TxID       string `xml:"TxId"`
	UETR       string `xml:"UETR"`
}

// PaymentTypeInfo declares the SEPA Instant service level and local instrument.
type PaymentTypeInfo struct {
	SvcLvl    ReasonCode `xml:"SvcLvl"`
	LclInstrm ReasonCode `xml:"LclInstrm"`
}

// RemittanceInfo holds optional unstructured remittance text.
type RemittanceInfo struct {
	Ustrd string `xml:"Ustrd,omitempty"`
}

// ------------------------------------------------------------ pacs.002.001.10

// Pacs002Document wraps a FIToFI Payment Status Report.
type Pacs002Document struct {
	XMLName xml.Name          `xml:"urn:iso:std:iso:20022:tech:xsd:pacs.002.001.10 Document"`
	Body    FIToFIPmtStsRpt10 `xml:"FIToFIPmtStsRpt"`
}

// FIToFIPmtStsRpt10 is the payload of pacs.002.001.10.
type FIToFIPmtStsRpt10 struct {
	GrpHdr      SimpleGroupHeader `xml:"GrpHdr"`
	TxInfAndSts []TxStatusInfo    `xml:"TxInfAndSts"`
}

// SimpleGroupHeader is shared by pacs.002 and pacs.028.
type SimpleGroupHeader struct {
	MsgID   string `xml:"MsgId"`
	CreDtTm string `xml:"CreDtTm"`
}

// TxStatusInfo reports acceptance or rejection of an original SCT Inst transfer.
type TxStatusInfo struct {
	StsID           string      `xml:"StsId,omitempty"`
	OrgnlEndToEndID string      `xml:"OrgnlEndToEndId"`
	OrgnlTxID       string      `xml:"OrgnlTxId"`
	OrgnlUETR       string      `xml:"OrgnlUETR"`
	TxSts           string      `xml:"TxSts"`
	StsRsnInf       *ReasonInfo `xml:"StsRsnInf,omitempty"`
	AccptncDtTm     string      `xml:"AccptncDtTm,omitempty"`
}

// ------------------------------------------------------------ pacs.004.001.09

// Pacs004Document wraps a Payment Return / Reversal message.
type Pacs004Document struct {
	XMLName xml.Name        `xml:"urn:iso:std:iso:20022:tech:xsd:pacs.004.001.09 Document"`
	Body    PaymentReturnV9 `xml:"PmtRtr"`
}

// PaymentReturnV9 is the payload of pacs.004.001.09.
type PaymentReturnV9 struct {
	GrpHdr ReturnGroupHeader `xml:"GrpHdr"`
	TxInf  []ReturnTxInfo    `xml:"TxInf"`
}

// ReturnGroupHeader identifies a pacs.004 return batch.
type ReturnGroupHeader struct {
	MsgID    string         `xml:"MsgId"`
	CreDtTm  string         `xml:"CreDtTm"`
	NbOfTxs  string         `xml:"NbOfTxs"`
	SttlmInf SettlementInfo `xml:"SttlmInf"`
}

// ReturnTxInfo models a single returned/reverted transfer.
type ReturnTxInfo struct {
	RtrID              string     `xml:"RtrId"`
	OrgnlEndToEndID    string     `xml:"OrgnlEndToEndId"`
	OrgnlTxID          string     `xml:"OrgnlTxId"`
	OrgnlUETR          string     `xml:"OrgnlUETR"`
	RtrdIntrBkSttlmAmt Amount     `xml:"RtrdIntrBkSttlmAmt"`
	RtrRsnInf          ReasonInfo `xml:"RtrRsnInf"`
}

// ------------------------------------------------------------ pacs.028.001.03

// Pacs028Document wraps a FIToFI Payment Status Request used to reconcile
// uncertain outcomes without issuing blind retries.
type Pacs028Document struct {
	XMLName xml.Name         `xml:"urn:iso:std:iso:20022:tech:xsd:pacs.028.001.03 Document"`
	Body    FIToFIPmtStsReq3 `xml:"FIToFIPmtStsReq"`
}

// FIToFIPmtStsReq3 is the payload of pacs.028.001.03.
type FIToFIPmtStsReq3 struct {
	GrpHdr SimpleGroupHeader `xml:"GrpHdr"`
	TxInf  []StatusReqTxInfo `xml:"TxInf"`
}

// StatusReqTxInfo identifies the original transaction being queried.
type StatusReqTxInfo struct {
	StsReqID        string `xml:"StsReqId"`
	OrgnlEndToEndID string `xml:"OrgnlEndToEndId"`
	OrgnlTxID       string `xml:"OrgnlTxId"`
	OrgnlUETR       string `xml:"OrgnlUETR"`
	InstgAgt        Agent  `xml:"InstgAgt"`
	InstdAgt        Agent  `xml:"InstdAgt"`
}

// ------------------------------------------------------------ camt.056.001.08

// Camt056Document wraps a FIToFI Payment Cancellation / Recall Request.
type Camt056Document struct {
	XMLName xml.Name         `xml:"urn:iso:std:iso:20022:tech:xsd:camt.056.001.08 Document"`
	Body    FIToFIPmtCxlReq8 `xml:"FIToFIPmtCxlReq"`
}

// FIToFIPmtCxlReq8 is the payload of camt.056.001.08.
type FIToFIPmtCxlReq8 struct {
	Assgnmt CaseAssignment        `xml:"Assgnmt"`
	Undrlyg UnderlyingTransaction `xml:"Undrlyg"`
}

// CaseAssignment identifies the recall sender and recipient PSPs.
type CaseAssignment struct {
	ID      string        `xml:"Id"`
	Assgnr  Party40Choice `xml:"Assgnr"`
	Assgne  Party40Choice `xml:"Assgne"`
	CreDtTm string        `xml:"CreDtTm"`
}

// Party40Choice wraps a financial institution agent in camt.056.
type Party40Choice struct {
	Agt Agent `xml:"Agt"`
}

// UnderlyingTransaction holds the transactions being recalled.
type UnderlyingTransaction struct {
	TxInf []CancelTxInfo `xml:"TxInf"`
}

// CancelTxInfo identifies a single transaction subject to recall.
type CancelTxInfo struct {
	CxlID               string     `xml:"CxlId"`
	OrgnlEndToEndID     string     `xml:"OrgnlEndToEndId"`
	OrgnlTxID           string     `xml:"OrgnlTxId"`
	OrgnlUETR           string     `xml:"OrgnlUETR"`
	OrgnlIntrBkSttlmAmt Amount     `xml:"OrgnlIntrBkSttlmAmt"`
	CxlRsnInf           ReasonInfo `xml:"CxlRsnInf"`
}

// ------------------------------------------------------------- XML marshaling

// MarshalDocument encodes any ISO 20022 Document struct with an XML declaration.
func MarshalDocument(doc any) ([]byte, error) {
	body, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("iso20022: marshal xml: %w", err)
	}
	var buf bytes.Buffer
	buf.WriteString(xml.Header)
	buf.Write(body)
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

// UnmarshalDocument decodes an XML document into dst in a single pass,
// rejecting XML directives (such as DTD/DOCTYPE) and verifying its root
// namespace matches expectedNS.
func UnmarshalDocument(data []byte, expectedNS string, dst any) error {
	dec := xml.NewDecoder(bytes.NewReader(data))
	tok, err := nextStartElement(dec)
	if err != nil {
		return fmt.Errorf("iso20022: read root element: %w", err)
	}
	if tok.Name.Local != "Document" || tok.Name.Space != expectedNS {
		return fmt.Errorf("%w: got {%s}%s, want {%s}Document", ErrInvalidNamespace, tok.Name.Space, tok.Name.Local, expectedNS)
	}
	if err := dec.DecodeElement(dst, &tok); err != nil {
		return fmt.Errorf("iso20022: unmarshal xml: %w", err)
	}
	return nil
}

func nextStartElement(dec *xml.Decoder) (xml.StartElement, error) {
	for {
		tok, err := dec.Token()
		if err != nil {
			return xml.StartElement{}, err
		}
		switch t := tok.(type) {
		case xml.Directive:
			return xml.StartElement{}, fmt.Errorf("%w: XML directives/DTDs are forbidden", ErrRuleViolation)
		case xml.StartElement:
			return t, nil
		}
	}
}
