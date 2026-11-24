// Package iso20022 models, marshals and validates the ISO 20022 XML messages
// used by the SEPA Instant Credit Transfer (SCT Inst) 2025 Rulebook v1.2:
// pacs.008 (credit transfer), pacs.002 (status report), pacs.004 (return),
// pacs.028 (status inquiry) and camt.056 (cancellation/recall request).
package iso20022

import (
	"encoding/xml"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// CurrencyEUR is the only currency permitted by SEPA Instant.
const CurrencyEUR = "EUR"

// ErrInvalidAmount is returned when an XML monetary amount cannot be parsed
// into an exact integer number of minor units (cents).
var ErrInvalidAmount = errors.New("iso20022: invalid monetary amount")

// Amount represents an ISO 20022 ActiveCurrencyAndAmount (e.g. <Amt Ccy="EUR">125.50</Amt>)
// using signed integer minor units (cents) to avoid floating-point rounding.
type Amount struct {
	Currency string
	Minor    int64
}

// NewEUR builds an Amount denominated in EUR from minor units (cents).
func NewEUR(minor int64) Amount {
	return Amount{Currency: CurrencyEUR, Minor: minor}
}

// FormatDecimal formats Minor as a decimal string with 2 fractional digits
// (e.g. 12505 -> "125.05").
func (a Amount) FormatDecimal() string {
	sign := ""
	v := a.Minor
	if v < 0 {
		sign = "-"
		if v == math.MinInt64 {
			return "-92233720368547758.08"
		}
		v = -v
	}
	return fmt.Sprintf("%s%d.%02d", sign, v/100, v%100)
}

// ParseMinor parses a positive decimal string with at most 2 decimal places
// (e.g. "100", "100.5", "100.50") into integer minor units.
func ParseMinor(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "+") || strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("%w: %q must be a positive unsigned decimal", ErrInvalidAmount, s)
	}
	wholeStr, fracStr, hasDot := strings.Cut(s, ".")
	if wholeStr == "" || (hasDot && (fracStr == "" || len(fracStr) > 2)) {
		return 0, fmt.Errorf("%w: %q must have 0 to 2 decimal places", ErrInvalidAmount, s)
	}
	if !isAllDigits(wholeStr) || !isAllDigits(fracStr) {
		return 0, fmt.Errorf("%w: %q contains non-digits", ErrInvalidAmount, s)
	}
	whole, err := strconv.ParseInt(wholeStr, 10, 64)
	if err != nil || whole > math.MaxInt64/100 {
		return 0, fmt.Errorf("%w: %q overflows int64", ErrInvalidAmount, s)
	}
	var frac int64
	switch len(fracStr) {
	case 1:
		frac = int64(fracStr[0]-'0') * 10
	case 2:
		frac = int64(fracStr[0]-'0')*10 + int64(fracStr[1]-'0')
	}
	if whole == math.MaxInt64/100 && frac > math.MaxInt64%100 {
		return 0, fmt.Errorf("%w: %q overflows int64", ErrInvalidAmount, s)
	}
	minor := whole*100 + frac
	if minor <= 0 {
		return 0, fmt.Errorf("%w: %q must be greater than zero", ErrInvalidAmount, s)
	}
	return minor, nil
}

// MarshalXML serialises Amount as <name Ccy="EUR">12.34</name>.
func (a Amount) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	if !isCurrencyCode(a.Currency) {
		return fmt.Errorf("%w: invalid currency %q", ErrInvalidAmount, a.Currency)
	}
	if a.Minor <= 0 {
		return fmt.Errorf("%w: amount must be positive (got %d)", ErrInvalidAmount, a.Minor)
	}
	start.Attr = append(start.Attr, xml.Attr{Name: xml.Name{Local: "Ccy"}, Value: a.Currency})
	return e.EncodeElement(a.FormatDecimal(), start)
}

// UnmarshalXML parses <name Ccy="EUR">12.34</name> into Amount.
func (a *Amount) UnmarshalXML(d *xml.Decoder, start xml.StartElement) error {
	var ccy string
	for _, attr := range start.Attr {
		if attr.Name.Local == "Ccy" {
			ccy = attr.Value
		}
	}
	if !isCurrencyCode(ccy) {
		return fmt.Errorf("%w: missing or invalid Ccy attribute %q", ErrInvalidAmount, ccy)
	}
	var raw string
	if err := d.DecodeElement(&raw, &start); err != nil {
		return err
	}
	minor, err := ParseMinor(raw)
	if err != nil {
		return err
	}
	a.Currency = ccy
	a.Minor = minor
	return nil
}

func isCurrencyCode(s string) bool {
	if len(s) != 3 {
		return false
	}
	for i := range 3 {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

func isAllDigits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
