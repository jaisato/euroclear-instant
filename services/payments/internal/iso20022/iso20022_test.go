package iso20022_test

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
)

const (
	validUETR = "97ed4827-7b6f-4491-a06f-b548d5a7512d"
	validIBAN = "ES9121000418450200051332"
	deIBAN    = "DE89370400440532013000"
	esBIC     = "CAIXESBBXXX"
	deBIC     = "COBADEFFXXX"
	ts        = "2026-11-24T16:00:00Z"
)

func samplePacs008() *iso20022.Pacs008Document {
	return &iso20022.Pacs008Document{
		Body: iso20022.FIToFICdtTrfV8{
			GrpHdr: iso20022.Pacs008GroupHeader{
				MsgID:    "MSG-20261124-0001",
				CreDtTm:  ts,
				NbOfTxs:  "1",
				SttlmInf: iso20022.SettlementInfo{SttlmMtd: "CLRG"},
			},
			CdtTrfTxInf: []iso20022.CreditTransferTx{{
				PmtID: iso20022.PaymentID{
					InstrID:    "INSTR-001",
					EndToEndID: "E2E-2026-0001",
					TxID:       "TX-2026-0001",
					UETR:       validUETR,
				},
				PmtTpInf: iso20022.PaymentTypeInfo{
					SvcLvl:    iso20022.ReasonCode{Code: "SEPA"},
					LclInstrm: iso20022.ReasonCode{Code: "INST"},
				},
				IntrBkSttlmAmt: iso20022.NewEUR(125_50),
				IntrBkSttlmDt:  "2026-11-24",
				ChrgBr:         "SLEV",
				Dbtr:           iso20022.Party{Name: "Alice Garcia"},
				DbtrAcct:       iso20022.Account{ID: iso20022.AccountID{IBAN: validIBAN}},
				DbtrAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: esBIC}},
				CdtrAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: deBIC}},
				Cdtr:           iso20022.Party{Name: "Bob Weber GmbH"},
				CdtrAcct:       iso20022.Account{ID: iso20022.AccountID{IBAN: deIBAN}},
				RmtInf:         &iso20022.RemittanceInfo{Ustrd: "Invoice 2026-42"},
			}},
		},
	}
}

func samplePacs002() *iso20022.Pacs002Document {
	return &iso20022.Pacs002Document{
		Body: iso20022.FIToFIPmtStsRpt10{
			GrpHdr: iso20022.SimpleGroupHeader{MsgID: "STS-001", CreDtTm: ts},
			TxInfAndSts: []iso20022.TxStatusInfo{{
				StsID:           "S-1",
				OrgnlEndToEndID: "E2E-2026-0001",
				OrgnlTxID:       "TX-2026-0001",
				OrgnlUETR:       validUETR,
				TxSts:           "RJCT",
				StsRsnInf: &iso20022.ReasonInfo{
					Reason:         iso20022.ReasonCode{Code: "AB05"},
					AdditionalInfo: "Timeout at creditor agent",
				},
				AccptncDtTm: ts,
			}},
		},
	}
}

func samplePacs004() *iso20022.Pacs004Document {
	return &iso20022.Pacs004Document{
		Body: iso20022.PaymentReturnV9{
			GrpHdr: iso20022.ReturnGroupHeader{
				MsgID:    "RTR-001",
				CreDtTm:  ts,
				NbOfTxs:  "1",
				SttlmInf: iso20022.SettlementInfo{SttlmMtd: "CLRG"},
			},
			TxInf: []iso20022.ReturnTxInfo{{
				RtrID:              "R-1",
				OrgnlEndToEndID:    "E2E-2026-0001",
				OrgnlTxID:          "TX-2026-0001",
				OrgnlUETR:          validUETR,
				RtrdIntrBkSttlmAmt: iso20022.NewEUR(125_50),
				RtrRsnInf: iso20022.ReasonInfo{
					Reason:         iso20022.ReasonCode{Code: "AB05"},
					AdditionalInfo: "Deadline exceeded",
				},
			}},
		},
	}
}

func samplePacs028() *iso20022.Pacs028Document {
	return &iso20022.Pacs028Document{
		Body: iso20022.FIToFIPmtStsReq3{
			GrpHdr: iso20022.SimpleGroupHeader{MsgID: "REQ-001", CreDtTm: ts},
			TxInf: []iso20022.StatusReqTxInfo{{
				StsReqID:        "SR-1",
				OrgnlEndToEndID: "E2E-2026-0001",
				OrgnlTxID:       "TX-2026-0001",
				OrgnlUETR:       validUETR,
				InstgAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: esBIC}},
				InstdAgt:        iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: deBIC}},
			}},
		},
	}
}

func sampleCamt056() *iso20022.Camt056Document {
	return &iso20022.Camt056Document{
		Body: iso20022.FIToFIPmtCxlReq8{
			Assgnmt: iso20022.CaseAssignment{
				ID:      "CASE-001",
				Assgnr:  iso20022.Party40Choice{Agt: iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: esBIC}}},
				Assgne:  iso20022.Party40Choice{Agt: iso20022.Agent{FinInstnID: iso20022.FinancialInstitutionID{BICFI: deBIC}}},
				CreDtTm: ts,
			},
			Undrlyg: iso20022.UnderlyingTransaction{
				TxInf: []iso20022.CancelTxInfo{{
					CxlID:               "CXL-1",
					OrgnlEndToEndID:     "E2E-2026-0001",
					OrgnlTxID:           "TX-2026-0001",
					OrgnlUETR:           validUETR,
					OrgnlIntrBkSttlmAmt: iso20022.NewEUR(125_50),
					CxlRsnInf: iso20022.ReasonInfo{
						Reason:         iso20022.ReasonCode{Code: "FRAD"},
						AdditionalInfo: "Suspected APP fraud",
					},
				}},
			},
		},
	}
}

func TestAmountFormatAndParse(t *testing.T) {
	if got := iso20022.NewEUR(125_05).FormatDecimal(); got != "125.05" {
		t.Fatalf("got %q", got)
	}
	if got := (iso20022.Amount{Currency: "EUR", Minor: -42}).FormatDecimal(); got != "-0.42" {
		t.Fatalf("got %q", got)
	}
	if got := (iso20022.Amount{Currency: "EUR", Minor: math.MinInt64}).FormatDecimal(); !strings.HasPrefix(got, "-92233720368547758.08") {
		t.Fatalf("got %q", got)
	}

	validCases := map[string]int64{
		"0.01":      1,
		"10":        1000,
		"10.5":      1050,
		"100000.00": 100_000_00,
	}
	for raw, want := range validCases {
		got, err := iso20022.ParseMinor(raw)
		if err != nil || got != want {
			t.Errorf("ParseMinor(%q) = %d, %v; want %d", raw, got, err, want)
		}
	}

	invalidCases := []string{
		"", "-1.00", "+1.00", "0", "0.00", "1.", ".50", "1.234", "12a.00", "12.a0",
		"9999999999999999999.00", "92233720368547758.08",
	}
	for _, raw := range invalidCases {
		if _, err := iso20022.ParseMinor(raw); !errors.Is(err, iso20022.ErrInvalidAmount) {
			t.Errorf("ParseMinor(%q) = %v, want ErrInvalidAmount", raw, err)
		}
	}
}

func TestPrimitiveValidators(t *testing.T) {
	for _, ok := range []string{validIBAN, "es91 2100 0418 4502 0005 1332", deIBAN, "FR1420041010050500013M02606", "NL91ABNA0417164300"} {
		if err := iso20022.ValidateIBAN(ok); err != nil {
			t.Errorf("ValidateIBAN(%q) failed: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"ES91", "ES912100041845020005133", "119121000418450200051332",
		"ESAA21000418450200051332", "ES912100041845020005133!", "ES9121000418450200051333",
		"ES0021000418450200051332", "ES0121000418450200051332", "ES9921000418450200051332",
	} {
		if err := iso20022.ValidateIBAN(bad); !errors.Is(err, iso20022.ErrInvalidIBAN) {
			t.Errorf("ValidateIBAN(%q) = %v, want ErrInvalidIBAN", bad, err)
		}
	}

	if err := iso20022.ValidateBIC("CAIXESBB"); err != nil {
		t.Fatalf("8-char BIC failed: %v", err)
	}
	if err := iso20022.ValidateBIC("BAD!"); !errors.Is(err, iso20022.ErrInvalidBIC) {
		t.Fatalf("expected ErrInvalidBIC, got %v", err)
	}
	for _, badE2E := range []string{"/leading", "trailing/", "a//b", "   "} {
		if err := iso20022.ValidateEndToEndID(badE2E); !errors.Is(err, iso20022.ErrInvalidEndToEndID) {
			t.Fatalf("ValidateEndToEndID(%q) = %v, want ErrInvalidEndToEndID", badE2E, err)
		}
	}
	if err := iso20022.ValidateUETR("not-a-uuid"); !errors.Is(err, iso20022.ErrInvalidUETR) {
		t.Fatalf("expected ErrInvalidUETR, got %v", err)
	}
}

func TestMarshalUnmarshalRoundTripAllFiveMessages(t *testing.T) {
	rules := iso20022.DefaultRules()

	t.Run("pacs.008", func(t *testing.T) {
		orig := samplePacs008()
		if err := iso20022.ValidatePacs008(orig, rules); err != nil {
			t.Fatalf("validate: %v", err)
		}
		raw, err := iso20022.MarshalDocument(orig)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var back iso20022.Pacs008Document
		if err := iso20022.UnmarshalDocument(raw, iso20022.NamespacePacs008, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if back.Body.CdtTrfTxInf[0].IntrBkSttlmAmt != iso20022.NewEUR(125_50) {
			t.Fatalf("amount mismatch: %+v", back.Body.CdtTrfTxInf[0].IntrBkSttlmAmt)
		}
		// Wrong namespace rejected.
		if err := iso20022.UnmarshalDocument(raw, iso20022.NamespacePacs002, &back); !errors.Is(err, iso20022.ErrInvalidNamespace) {
			t.Fatalf("expected ErrInvalidNamespace, got %v", err)
		}
	})

	t.Run("pacs.002", func(t *testing.T) {
		orig := samplePacs002()
		if err := iso20022.ValidatePacs002(orig); err != nil {
			t.Fatalf("validate: %v", err)
		}
		raw := mustMarshal(t, orig)
		var back iso20022.Pacs002Document
		if err := iso20022.UnmarshalDocument(raw, iso20022.NamespacePacs002, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
	})

	t.Run("pacs.004", func(t *testing.T) {
		orig := samplePacs004()
		if err := iso20022.ValidatePacs004(orig, rules); err != nil {
			t.Fatalf("validate: %v", err)
		}
		raw := mustMarshal(t, orig)
		var back iso20022.Pacs004Document
		if err := iso20022.UnmarshalDocument(raw, iso20022.NamespacePacs004, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
	})

	t.Run("pacs.028", func(t *testing.T) {
		orig := samplePacs028()
		if err := iso20022.ValidatePacs028(orig); err != nil {
			t.Fatalf("validate: %v", err)
		}
		raw := mustMarshal(t, orig)
		var back iso20022.Pacs028Document
		if err := iso20022.UnmarshalDocument(raw, iso20022.NamespacePacs028, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
	})

	t.Run("camt.056", func(t *testing.T) {
		orig := sampleCamt056()
		if err := iso20022.ValidateCamt056(orig, rules); err != nil {
			t.Fatalf("validate: %v", err)
		}
		raw := mustMarshal(t, orig)
		var back iso20022.Camt056Document
		if err := iso20022.UnmarshalDocument(raw, iso20022.NamespaceCamt056, &back); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
	})

	// Malformed XML, DOCTYPE/DTD, missing Ccy and invalid marshal amounts.
	var dummy iso20022.Pacs008Document
	if err := iso20022.UnmarshalDocument([]byte("not xml"), iso20022.NamespacePacs008, &dummy); err == nil {
		t.Fatal("expected error on non-XML")
	}
	dtdXML := `<?xml version="1.0"?><!DOCTYPE foo [<!ENTITY x "y">]><Document xmlns="urn:iso:std:iso:20022:tech:xsd:pacs.008.001.08"/>`
	if err := iso20022.UnmarshalDocument([]byte(dtdXML), iso20022.NamespacePacs008, &dummy); !errors.Is(err, iso20022.ErrRuleViolation) {
		t.Fatalf("expected ErrRuleViolation on DOCTYPE, got %v", err)
	}
	validXML := string(mustMarshal(t, samplePacs008()))
	if err := iso20022.UnmarshalDocument([]byte(strings.Replace(validXML, "125.50", "bad", 1)), iso20022.NamespacePacs008, &dummy); err == nil {
		t.Fatal("expected error on bad amount")
	}
	if err := iso20022.UnmarshalDocument([]byte(strings.Replace(validXML, ` Ccy="EUR"`, "", 1)), iso20022.NamespacePacs008, &dummy); !errors.Is(err, iso20022.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount on missing Ccy, got %v", err)
	}
	if _, err := iso20022.MarshalDocument(func() {}); err == nil {
		t.Fatal("expected marshal error on func")
	}
	badCcyDoc := samplePacs008()
	badCcyDoc.Body.CdtTrfTxInf[0].IntrBkSttlmAmt = iso20022.Amount{Currency: "eur", Minor: 100}
	if _, err := iso20022.MarshalDocument(badCcyDoc); !errors.Is(err, iso20022.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount marshaling lowercase currency, got %v", err)
	}
	zeroAmtDoc := samplePacs008()
	zeroAmtDoc.Body.CdtTrfTxInf[0].IntrBkSttlmAmt = iso20022.NewEUR(0)
	if _, err := iso20022.MarshalDocument(zeroAmtDoc); !errors.Is(err, iso20022.ErrInvalidAmount) {
		t.Fatalf("expected ErrInvalidAmount marshaling zero amount, got %v", err)
	}
}

func TestValidationRuleViolations(t *testing.T) {
	rules := iso20022.DefaultRules()

	// Nil documents.
	if err := iso20022.ValidatePacs008(nil, rules); err == nil {
		t.Fatal("nil pacs.008")
	}
	if err := iso20022.ValidatePacs002(nil); err == nil {
		t.Fatal("nil pacs.002")
	}
	if err := iso20022.ValidatePacs004(nil, rules); err == nil {
		t.Fatal("nil pacs.004")
	}
	if err := iso20022.ValidatePacs028(nil); err == nil {
		t.Fatal("nil pacs.028")
	}
	if err := iso20022.ValidateCamt056(nil, rules); err == nil {
		t.Fatal("nil camt.056")
	}

	// pacs.008 rule violations.
	p8Mutations := []func(*iso20022.Pacs008Document){
		func(d *iso20022.Pacs008Document) { d.Body.GrpHdr.MsgID = "" },
		func(d *iso20022.Pacs008Document) { d.Body.GrpHdr.CreDtTm = "bad" },
		func(d *iso20022.Pacs008Document) { d.Body.GrpHdr.SttlmInf.SttlmMtd = "INDA" },
		func(d *iso20022.Pacs008Document) { d.Body.GrpHdr.NbOfTxs = "2" },
		func(d *iso20022.Pacs008Document) { d.Body.GrpHdr.NbOfTxs = "+1" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].PmtID.InstrID = strings.Repeat("a", 36) },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].PmtID.EndToEndID = "" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].PmtID.TxID = "" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].PmtID.UETR = "bad" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].PmtTpInf.LclInstrm.Code = "SCT" },
		func(d *iso20022.Pacs008Document) {
			d.Body.CdtTrfTxInf[0].IntrBkSttlmAmt = iso20022.Amount{Currency: "USD", Minor: 100}
		},
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].IntrBkSttlmAmt = iso20022.NewEUR(0) },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].IntrBkSttlmAmt = iso20022.NewEUR(200_000_00) },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].IntrBkSttlmDt = "24-11-2026" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].ChrgBr = "SHAR" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].Dbtr.Name = "" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].Cdtr.Name = "" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].DbtrAcct.ID.IBAN = "ES00" },
		func(d *iso20022.Pacs008Document) {
			d.Body.CdtTrfTxInf[0].DbtrAcct.ID.IBAN = "es91 2100 0418 4502 0005 1332"
		},
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].CdtrAcct.ID.IBAN = "DE00" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].CdtrAcct.ID.IBAN = validIBAN },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].DbtrAgt.FinInstnID.BICFI = "caixesbbxxx" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].CdtrAgt.FinInstnID.BICFI = "BAD" },
		func(d *iso20022.Pacs008Document) { d.Body.CdtTrfTxInf[0].RmtInf.Ustrd = strings.Repeat("x", 141) },
	}
	for i, mutate := range p8Mutations {
		d := samplePacs008()
		mutate(d)
		if err := iso20022.ValidatePacs008(d, rules); err == nil {
			t.Errorf("pacs.008 mutation %d should have failed", i)
		}
	}
	// 140-rune Spanish name with multibyte UTF-8 characters (280 bytes) is valid.
	utf8Doc := samplePacs008()
	utf8Doc.Body.CdtTrfTxInf[0].Dbtr.Name = strings.Repeat("ñ", 140)
	utf8Doc.Body.CdtTrfTxInf[0].RmtInf.Ustrd = strings.Repeat("á", 140)
	if err := iso20022.ValidatePacs008(utf8Doc, rules); err != nil {
		t.Fatalf("140-rune Spanish UTF-8 fields should be valid: %v", err)
	}
	// Custom rules with no ceiling allow >100k EUR (IPR 2024/886).
	big := samplePacs008()
	big.Body.CdtTrfTxInf[0].IntrBkSttlmAmt = iso20022.NewEUR(500_000_00)
	if err := iso20022.ValidatePacs008(big, iso20022.Rules{}); err != nil {
		t.Fatalf("uncapped rules should allow 500k EUR: %v", err)
	}

	// pacs.002 violations.
	p2Mutations := []func(*iso20022.Pacs002Document){
		func(d *iso20022.Pacs002Document) { d.Body.GrpHdr.MsgID = "" },
		func(d *iso20022.Pacs002Document) { d.Body.TxInfAndSts = nil },
		func(d *iso20022.Pacs002Document) { d.Body.TxInfAndSts[0].StsID = strings.Repeat("s", 36) },
		func(d *iso20022.Pacs002Document) { d.Body.TxInfAndSts[0].OrgnlEndToEndID = "" },
		func(d *iso20022.Pacs002Document) { d.Body.TxInfAndSts[0].OrgnlTxID = "" },
		func(d *iso20022.Pacs002Document) { d.Body.TxInfAndSts[0].OrgnlUETR = "bad" },
		func(d *iso20022.Pacs002Document) { d.Body.TxInfAndSts[0].TxSts = "XXXX" },
		func(d *iso20022.Pacs002Document) { d.Body.TxInfAndSts[0].StsRsnInf = nil },
		func(d *iso20022.Pacs002Document) {
			d.Body.TxInfAndSts[0].StsRsnInf.AdditionalInfo = strings.Repeat("a", 106)
		},
		func(d *iso20022.Pacs002Document) { d.Body.TxInfAndSts[0].AccptncDtTm = "not-a-ts" },
	}
	for i, mutate := range p2Mutations {
		d := samplePacs002()
		mutate(d)
		if err := iso20022.ValidatePacs002(d); err == nil {
			t.Errorf("pacs.002 mutation %d should have failed", i)
		}
	}
	accp := samplePacs002()
	accp.Body.TxInfAndSts[0].TxSts = "ACCP"
	accp.Body.TxInfAndSts[0].StsRsnInf = nil
	if err := iso20022.ValidatePacs002(accp); err != nil {
		t.Fatalf("ACCP pacs.002 failed: %v", err)
	}

	// pacs.004 violations.
	p4Mutations := []func(*iso20022.Pacs004Document){
		func(d *iso20022.Pacs004Document) { d.Body.GrpHdr.MsgID = "" },
		func(d *iso20022.Pacs004Document) { d.Body.GrpHdr.CreDtTm = "bad" },
		func(d *iso20022.Pacs004Document) { d.Body.GrpHdr.SttlmInf.SttlmMtd = "INDA" },
		func(d *iso20022.Pacs004Document) { d.Body.GrpHdr.NbOfTxs = "0" },
		func(d *iso20022.Pacs004Document) { d.Body.TxInf[0].RtrID = "" },
		func(d *iso20022.Pacs004Document) { d.Body.TxInf[0].OrgnlEndToEndID = "" },
		func(d *iso20022.Pacs004Document) { d.Body.TxInf[0].OrgnlTxID = "" },
		func(d *iso20022.Pacs004Document) { d.Body.TxInf[0].OrgnlUETR = "bad" },
		func(d *iso20022.Pacs004Document) { d.Body.TxInf[0].RtrdIntrBkSttlmAmt = iso20022.NewEUR(0) },
		func(d *iso20022.Pacs004Document) { d.Body.TxInf[0].RtrRsnInf.Reason.Code = "BAD" },
		func(d *iso20022.Pacs004Document) { d.Body.TxInf[0].RtrRsnInf.AdditionalInfo = strings.Repeat("a", 106) },
	}
	for i, mutate := range p4Mutations {
		d := samplePacs004()
		mutate(d)
		if err := iso20022.ValidatePacs004(d, rules); err == nil {
			t.Errorf("pacs.004 mutation %d should have failed", i)
		}
	}

	// pacs.028 violations.
	p28Mutations := []func(*iso20022.Pacs028Document){
		func(d *iso20022.Pacs028Document) { d.Body.GrpHdr.CreDtTm = "bad" },
		func(d *iso20022.Pacs028Document) { d.Body.TxInf = nil },
		func(d *iso20022.Pacs028Document) { d.Body.TxInf[0].StsReqID = "" },
		func(d *iso20022.Pacs028Document) { d.Body.TxInf[0].OrgnlEndToEndID = "" },
		func(d *iso20022.Pacs028Document) { d.Body.TxInf[0].OrgnlTxID = "" },
		func(d *iso20022.Pacs028Document) { d.Body.TxInf[0].OrgnlUETR = "bad" },
		func(d *iso20022.Pacs028Document) { d.Body.TxInf[0].InstgAgt.FinInstnID.BICFI = "BAD" },
		func(d *iso20022.Pacs028Document) { d.Body.TxInf[0].InstdAgt.FinInstnID.BICFI = "BAD" },
	}
	for i, mutate := range p28Mutations {
		d := samplePacs028()
		mutate(d)
		if err := iso20022.ValidatePacs028(d); err == nil {
			t.Errorf("pacs.028 mutation %d should have failed", i)
		}
	}

	// camt.056 violations.
	c56Mutations := []func(*iso20022.Camt056Document){
		func(d *iso20022.Camt056Document) { d.Body.Assgnmt.ID = "" },
		func(d *iso20022.Camt056Document) { d.Body.Assgnmt.CreDtTm = "bad" },
		func(d *iso20022.Camt056Document) { d.Body.Assgnmt.Assgnr.Agt.FinInstnID.BICFI = "BAD" },
		func(d *iso20022.Camt056Document) { d.Body.Assgnmt.Assgne.Agt.FinInstnID.BICFI = "BAD" },
		func(d *iso20022.Camt056Document) { d.Body.Undrlyg.TxInf = nil },
		func(d *iso20022.Camt056Document) { d.Body.Undrlyg.TxInf[0].CxlID = "" },
		func(d *iso20022.Camt056Document) { d.Body.Undrlyg.TxInf[0].OrgnlEndToEndID = "" },
		func(d *iso20022.Camt056Document) { d.Body.Undrlyg.TxInf[0].OrgnlTxID = "" },
		func(d *iso20022.Camt056Document) { d.Body.Undrlyg.TxInf[0].OrgnlUETR = "bad" },
		func(d *iso20022.Camt056Document) { d.Body.Undrlyg.TxInf[0].OrgnlIntrBkSttlmAmt = iso20022.NewEUR(0) },
		func(d *iso20022.Camt056Document) { d.Body.Undrlyg.TxInf[0].CxlRsnInf.Reason.Code = "BAD" },
		func(d *iso20022.Camt056Document) {
			d.Body.Undrlyg.TxInf[0].CxlRsnInf.AdditionalInfo = strings.Repeat("a", 106)
		},
	}
	for i, mutate := range c56Mutations {
		d := sampleCamt056()
		mutate(d)
		if err := iso20022.ValidateCamt056(d, rules); err == nil {
			t.Errorf("camt.056 mutation %d should have failed", i)
		}
	}
}

func mustMarshal(t *testing.T, doc any) []byte {
	t.Helper()
	b, err := iso20022.MarshalDocument(doc)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
