package iso20022

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Validation sentinel errors.
var (
	ErrInvalidIBAN       = errors.New("iso20022: invalid IBAN")
	ErrInvalidBIC        = errors.New("iso20022: invalid BIC")
	ErrInvalidEndToEndID = errors.New("iso20022: invalid EndToEndId")
	ErrInvalidUETR       = errors.New("iso20022: invalid UETR")
	ErrInvalidNamespace  = errors.New("iso20022: unexpected XML namespace")
	ErrRuleViolation     = errors.New("iso20022: SCT Inst rule violation")
)

// Rules configures the scheme limits applied during SCT Inst validation.
// Under Regulation (EU) 2024/886 the legacy 100,000 EUR scheme ceiling may be
// raised or lifted per PSP/customer, so MaxAmountMinor is configurable.
type Rules struct {
	MinAmountMinor int64 // default 1 (0.01 EUR)
	MaxAmountMinor int64 // 0 means no upper limit; default 100_000_00 (100,000.00 EUR)
}

// DefaultRules returns the standard SCT Inst scheme defaults (0.01 – 100,000.00 EUR).
func DefaultRules() Rules {
	return Rules{
		MinAmountMinor: 1,
		MaxAmountMinor: 100_000_00,
	}
}

var (
	bicRe    = regexp.MustCompile(`^[A-Z]{4}[A-Z]{2}[A-Z0-9]{2}([A-Z0-9]{3})?$`)
	e2eRe    = regexp.MustCompile(`^[A-Za-z0-9/\-?:().,'+ ]{1,35}$`)
	uetrRe   = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)
	reasonRe = regexp.MustCompile(`^[A-Z0-9]{4}$`)
)

// SEPA country IBAN lengths (ISO 13616).
var ibanLengths = map[string]int{
	"AD": 24, "AT": 20, "BE": 16, "BG": 22, "CH": 21, "CY": 28, "CZ": 24,
	"DE": 22, "DK": 18, "EE": 20, "ES": 24, "FI": 18, "FR": 27, "GB": 22,
	"GI": 23, "GR": 27, "HR": 21, "HU": 28, "IE": 22, "IS": 26, "IT": 27,
	"LI": 21, "LT": 20, "LU": 20, "LV": 21, "MC": 27, "MT": 31, "NL": 18,
	"NO": 15, "PL": 28, "PT": 25, "RO": 24, "SE": 24, "SI": 19, "SK": 24,
	"SM": 27, "VA": 22,
}

// NormalizeIBAN strips whitespace and uppercases an IBAN.
func NormalizeIBAN(iban string) string {
	return strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(iban), " ", ""))
}

// ValidateIBAN checks country length, character set and ISO 7064 Mod-97-10 checksum.
func ValidateIBAN(raw string) error {
	iban := NormalizeIBAN(raw)
	if len(iban) < 15 || len(iban) > 34 {
		return fmt.Errorf("%w: length %d out of range", ErrInvalidIBAN, len(iban))
	}
	cc := iban[:2]
	if expected, ok := ibanLengths[cc]; ok && len(iban) != expected {
		return fmt.Errorf("%w: %s IBAN must be %d chars (got %d)", ErrInvalidIBAN, cc, expected, len(iban))
	}
	if cc[0] < 'A' || cc[0] > 'Z' || cc[1] < 'A' || cc[1] > 'Z' {
		return fmt.Errorf("%w: invalid country code %q", ErrInvalidIBAN, cc)
	}
	if iban[2] < '0' || iban[2] > '9' || iban[3] < '0' || iban[3] > '9' {
		return fmt.Errorf("%w: check digits must be numeric", ErrInvalidIBAN)
	}
	// ISO 13616 forbids check digits 00, 01 and 99 (check = 98 - (n mod 97), so range is 02..98).
	if check := iban[2:4]; check == "00" || check == "01" || check == "99" {
		return fmt.Errorf("%w: check digits %s are forbidden by ISO 13616", ErrInvalidIBAN, check)
	}
	// Rearrange: move first 4 chars to the end and compute mod 97 incrementally.
	rearranged := iban[4:] + iban[:4]
	rem := 0
	for i := range len(rearranged) {
		c := rearranged[i]
		switch {
		case c >= '0' && c <= '9':
			rem = (rem*10 + int(c-'0')) % 97
		case c >= 'A' && c <= 'Z':
			val := int(c-'A') + 10
			rem = (rem*100 + val) % 97
		default:
			return fmt.Errorf("%w: illegal character %q", ErrInvalidIBAN, c)
		}
	}
	if rem != 1 {
		return fmt.Errorf("%w: mod-97 checksum failed", ErrInvalidIBAN)
	}
	return nil
}

// ValidateBIC validates an ISO 9362 8- or 11-character BIC.
func ValidateBIC(raw string) error {
	bic := strings.ToUpper(strings.TrimSpace(raw))
	if !bicRe.MatchString(bic) {
		return fmt.Errorf("%w: %q", ErrInvalidBIC, raw)
	}
	return nil
}

// ValidateEndToEndID validates an EPC SCT Inst EndToEndId (1–35 Latin chars,
// non-blank, no leading/trailing '/' and no '//').
func ValidateEndToEndID(id string) error {
	if strings.TrimSpace(id) == "" || !e2eRe.MatchString(id) || strings.HasPrefix(id, "/") || strings.HasSuffix(id, "/") || strings.Contains(id, "//") {
		return fmt.Errorf("%w: %q", ErrInvalidEndToEndID, id)
	}
	return nil
}

func validateCanonicalIBAN(raw string) error {
	if raw != NormalizeIBAN(raw) {
		return fmt.Errorf("%w: must be canonical uppercase without spaces", ErrInvalidIBAN)
	}
	return ValidateIBAN(raw)
}

func validateCanonicalBIC(raw string) error {
	if raw != strings.ToUpper(strings.TrimSpace(raw)) {
		return fmt.Errorf("%w: must be canonical uppercase without spaces", ErrInvalidBIC)
	}
	return ValidateBIC(raw)
}

// ValidateUETR checks RFC 4122 lowercase UUID v4 format required by ISO 20022.
func ValidateUETR(uetr string) error {
	if !uetrRe.MatchString(uetr) {
		return fmt.Errorf("%w: %q", ErrInvalidUETR, uetr)
	}
	return nil
}

// ValidatePacs008 checks SCT Inst Rulebook v1.2 constraints on a pacs.008 message.
func ValidatePacs008(doc *Pacs008Document, rules Rules) error {
	if doc == nil {
		return fmt.Errorf("%w: nil pacs.008 document", ErrRuleViolation)
	}
	hdr := doc.Body.GrpHdr
	if err := validateMax35("GrpHdr.MsgId", hdr.MsgID); err != nil {
		return err
	}
	if err := validateDateTime("GrpHdr.CreDtTm", hdr.CreDtTm); err != nil {
		return err
	}
	if hdr.SttlmInf.SttlmMtd != "CLRG" {
		return fmt.Errorf("%w: SttlmMtd must be CLRG (got %q)", ErrRuleViolation, hdr.SttlmInf.SttlmMtd)
	}
	if err := validateTxCount(hdr.NbOfTxs, len(doc.Body.CdtTrfTxInf)); err != nil {
		return err
	}
	for i, tx := range doc.Body.CdtTrfTxInf {
		if err := validatePacs008Tx(i, tx, rules); err != nil {
			return err
		}
	}
	return nil
}

func validatePacs008Tx(idx int, tx CreditTransferTx, rules Rules) error {
	if tx.PmtID.InstrID != "" {
		if err := validateMax35("InstrId", tx.PmtID.InstrID); err != nil {
			return fmt.Errorf("tx[%d]: %w", idx, err)
		}
	}
	if err := ValidateEndToEndID(tx.PmtID.EndToEndID); err != nil {
		return fmt.Errorf("tx[%d]: %w", idx, err)
	}
	if err := validateMax35("TxId", tx.PmtID.TxID); err != nil {
		return fmt.Errorf("tx[%d]: %w", idx, err)
	}
	if err := ValidateUETR(tx.PmtID.UETR); err != nil {
		return fmt.Errorf("tx[%d]: %w", idx, err)
	}
	if tx.PmtTpInf.SvcLvl.Code != "SEPA" || tx.PmtTpInf.LclInstrm.Code != "INST" {
		return fmt.Errorf("%w: tx[%d] must declare SvcLvl=SEPA and LclInstrm=INST", ErrRuleViolation, idx)
	}
	if err := validateAmount(tx.IntrBkSttlmAmt, rules); err != nil {
		return fmt.Errorf("tx[%d]: %w", idx, err)
	}
	if _, err := time.Parse("2006-01-02", tx.IntrBkSttlmDt); err != nil {
		return fmt.Errorf("%w: tx[%d] invalid IntrBkSttlmDt %q", ErrRuleViolation, idx, tx.IntrBkSttlmDt)
	}
	if tx.ChrgBr != "SLEV" {
		return fmt.Errorf("%w: tx[%d] ChrgBr must be SLEV (got %q)", ErrRuleViolation, idx, tx.ChrgBr)
	}
	if strings.TrimSpace(tx.Dbtr.Name) == "" || utf8.RuneCountInString(tx.Dbtr.Name) > 140 {
		return fmt.Errorf("%w: tx[%d] invalid debtor name", ErrRuleViolation, idx)
	}
	if strings.TrimSpace(tx.Cdtr.Name) == "" || utf8.RuneCountInString(tx.Cdtr.Name) > 140 {
		return fmt.Errorf("%w: tx[%d] invalid creditor name", ErrRuleViolation, idx)
	}
	if err := validateCanonicalIBAN(tx.DbtrAcct.ID.IBAN); err != nil {
		return fmt.Errorf("tx[%d] debtor: %w", idx, err)
	}
	if err := validateCanonicalIBAN(tx.CdtrAcct.ID.IBAN); err != nil {
		return fmt.Errorf("tx[%d] creditor: %w", idx, err)
	}
	if tx.DbtrAcct.ID.IBAN == tx.CdtrAcct.ID.IBAN {
		return fmt.Errorf("%w: tx[%d] debtor and creditor IBAN must differ", ErrRuleViolation, idx)
	}
	if err := validateCanonicalBIC(tx.DbtrAgt.FinInstnID.BICFI); err != nil {
		return fmt.Errorf("tx[%d] debtor agent: %w", idx, err)
	}
	if err := validateCanonicalBIC(tx.CdtrAgt.FinInstnID.BICFI); err != nil {
		return fmt.Errorf("tx[%d] creditor agent: %w", idx, err)
	}
	if tx.RmtInf != nil && utf8.RuneCountInString(tx.RmtInf.Ustrd) > 140 {
		return fmt.Errorf("%w: tx[%d] remittance exceeds 140 chars", ErrRuleViolation, idx)
	}
	return nil
}

// ValidatePacs002 validates a payment status report.
func ValidatePacs002(doc *Pacs002Document) error {
	if doc == nil {
		return fmt.Errorf("%w: nil pacs.002 document", ErrRuleViolation)
	}
	if err := validateSimpleHeader(doc.Body.GrpHdr); err != nil {
		return err
	}
	if len(doc.Body.TxInfAndSts) == 0 {
		return fmt.Errorf("%w: pacs.002 requires at least one TxInfAndSts", ErrRuleViolation)
	}
	for i, tx := range doc.Body.TxInfAndSts {
		if tx.StsID != "" {
			if err := validateMax35("StsId", tx.StsID); err != nil {
				return fmt.Errorf("tx[%d]: %w", i, err)
			}
		}
		if err := ValidateEndToEndID(tx.OrgnlEndToEndID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := validateMax35("OrgnlTxId", tx.OrgnlTxID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := ValidateUETR(tx.OrgnlUETR); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		switch tx.TxSts {
		case "ACCP", "ACSC", "PDNG":
		case "RJCT":
			if tx.StsRsnInf == nil || !reasonRe.MatchString(tx.StsRsnInf.Reason.Code) {
				return fmt.Errorf("%w: tx[%d] RJCT requires a 4-char reason code", ErrRuleViolation, i)
			}
		default:
			return fmt.Errorf("%w: tx[%d] unknown TxSts %q", ErrRuleViolation, i, tx.TxSts)
		}
		if tx.StsRsnInf != nil {
			if err := validateAddtlInf(tx.StsRsnInf.AdditionalInfo); err != nil {
				return fmt.Errorf("tx[%d]: %w", i, err)
			}
		}
		if tx.AccptncDtTm != "" {
			if err := validateDateTime("AccptncDtTm", tx.AccptncDtTm); err != nil {
				return fmt.Errorf("tx[%d]: %w", i, err)
			}
		}
	}
	return nil
}

// ValidatePacs004 validates a payment return / reversal message.
func ValidatePacs004(doc *Pacs004Document, rules Rules) error {
	if doc == nil {
		return fmt.Errorf("%w: nil pacs.004 document", ErrRuleViolation)
	}
	hdr := doc.Body.GrpHdr
	if err := validateMax35("GrpHdr.MsgId", hdr.MsgID); err != nil {
		return err
	}
	if err := validateDateTime("GrpHdr.CreDtTm", hdr.CreDtTm); err != nil {
		return err
	}
	if hdr.SttlmInf.SttlmMtd != "CLRG" {
		return fmt.Errorf("%w: SttlmMtd must be CLRG (got %q)", ErrRuleViolation, hdr.SttlmInf.SttlmMtd)
	}
	if err := validateTxCount(hdr.NbOfTxs, len(doc.Body.TxInf)); err != nil {
		return err
	}
	for i, tx := range doc.Body.TxInf {
		if err := validateMax35("RtrId", tx.RtrID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := ValidateEndToEndID(tx.OrgnlEndToEndID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := validateMax35("OrgnlTxId", tx.OrgnlTxID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := ValidateUETR(tx.OrgnlUETR); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := validateAmount(tx.RtrdIntrBkSttlmAmt, rules); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if !reasonRe.MatchString(tx.RtrRsnInf.Reason.Code) {
			return fmt.Errorf("%w: tx[%d] invalid return reason %q", ErrRuleViolation, i, tx.RtrRsnInf.Reason.Code)
		}
		if err := validateAddtlInf(tx.RtrRsnInf.AdditionalInfo); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
	}
	return nil
}

// ValidatePacs028 validates a payment status inquiry.
func ValidatePacs028(doc *Pacs028Document) error {
	if doc == nil {
		return fmt.Errorf("%w: nil pacs.028 document", ErrRuleViolation)
	}
	if err := validateSimpleHeader(doc.Body.GrpHdr); err != nil {
		return err
	}
	if len(doc.Body.TxInf) == 0 {
		return fmt.Errorf("%w: pacs.028 requires at least one TxInf", ErrRuleViolation)
	}
	for i, tx := range doc.Body.TxInf {
		if err := validateMax35("StsReqId", tx.StsReqID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := ValidateEndToEndID(tx.OrgnlEndToEndID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := validateMax35("OrgnlTxId", tx.OrgnlTxID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := ValidateUETR(tx.OrgnlUETR); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := validateCanonicalBIC(tx.InstgAgt.FinInstnID.BICFI); err != nil {
			return fmt.Errorf("tx[%d] instg agent: %w", i, err)
		}
		if err := validateCanonicalBIC(tx.InstdAgt.FinInstnID.BICFI); err != nil {
			return fmt.Errorf("tx[%d] instd agent: %w", i, err)
		}
	}
	return nil
}

// ValidateCamt056 validates a payment cancellation / recall request.
func ValidateCamt056(doc *Camt056Document, rules Rules) error {
	if doc == nil {
		return fmt.Errorf("%w: nil camt.056 document", ErrRuleViolation)
	}
	a := doc.Body.Assgnmt
	if err := validateMax35("Assgnmt.Id", a.ID); err != nil {
		return err
	}
	if err := validateDateTime("Assgnmt.CreDtTm", a.CreDtTm); err != nil {
		return err
	}
	if err := validateCanonicalBIC(a.Assgnr.Agt.FinInstnID.BICFI); err != nil {
		return fmt.Errorf("assigner: %w", err)
	}
	if err := validateCanonicalBIC(a.Assgne.Agt.FinInstnID.BICFI); err != nil {
		return fmt.Errorf("assignee: %w", err)
	}
	if len(doc.Body.Undrlyg.TxInf) == 0 {
		return fmt.Errorf("%w: camt.056 requires at least one TxInf", ErrRuleViolation)
	}
	for i, tx := range doc.Body.Undrlyg.TxInf {
		if err := validateMax35("CxlId", tx.CxlID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := ValidateEndToEndID(tx.OrgnlEndToEndID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := validateMax35("OrgnlTxId", tx.OrgnlTxID); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := ValidateUETR(tx.OrgnlUETR); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if err := validateAmount(tx.OrgnlIntrBkSttlmAmt, rules); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
		if !reasonRe.MatchString(tx.CxlRsnInf.Reason.Code) {
			return fmt.Errorf("%w: tx[%d] invalid cancellation reason %q", ErrRuleViolation, i, tx.CxlRsnInf.Reason.Code)
		}
		if err := validateAddtlInf(tx.CxlRsnInf.AdditionalInfo); err != nil {
			return fmt.Errorf("tx[%d]: %w", i, err)
		}
	}
	return nil
}

func validateSimpleHeader(h SimpleGroupHeader) error {
	if err := validateMax35("GrpHdr.MsgId", h.MsgID); err != nil {
		return err
	}
	return validateDateTime("GrpHdr.CreDtTm", h.CreDtTm)
}

func validateMax35(field, value string) error {
	n := utf8.RuneCountInString(value)
	if strings.TrimSpace(value) == "" || n > 35 {
		return fmt.Errorf("%w: %s length must be 1..35 (got %d)", ErrRuleViolation, field, n)
	}
	return nil
}

func validateAddtlInf(value string) error {
	if value != "" && utf8.RuneCountInString(value) > 105 {
		return fmt.Errorf("%w: AddtlInf exceeds 105 characters", ErrRuleViolation)
	}
	return nil
}

func validateDateTime(field, value string) error {
	if _, err := time.Parse(time.RFC3339, value); err != nil {
		return fmt.Errorf("%w: invalid %s %q", ErrRuleViolation, field, value)
	}
	return nil
}

func validateTxCount(nbOfTxs string, actual int) error {
	if nbOfTxs == "" || !isAllDigits(nbOfTxs) {
		return fmt.Errorf("%w: NbOfTxs=%q must be unsigned digits", ErrRuleViolation, nbOfTxs)
	}
	n, err := strconv.Atoi(nbOfTxs)
	if err != nil || n <= 0 || n != actual {
		return fmt.Errorf("%w: NbOfTxs=%q does not match transaction count %d", ErrRuleViolation, nbOfTxs, actual)
	}
	return nil
}

func validateAmount(a Amount, rules Rules) error {
	if a.Currency != CurrencyEUR {
		return fmt.Errorf("%w: currency must be EUR (got %q)", ErrRuleViolation, a.Currency)
	}
	minAmt := rules.MinAmountMinor
	if minAmt <= 0 {
		minAmt = 1
	}
	if a.Minor < minAmt {
		return fmt.Errorf("%w: amount %s below minimum", ErrRuleViolation, a.FormatDecimal())
	}
	if rules.MaxAmountMinor > 0 && a.Minor > rules.MaxAmountMinor {
		return fmt.Errorf("%w: amount %s exceeds configured limit", ErrRuleViolation, a.FormatDecimal())
	}
	return nil
}
