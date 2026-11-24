package iso20022_test

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jaisato/euroclear-instant/services/payments/internal/iso20022"
)

func TestXSDContractValidation(t *testing.T) {
	xmllint, err := exec.LookPath("xmllint")
	if err != nil {
		t.Fatalf("xmllint is required for ISO 20022 XSD contract tests (install libxml2-utils): %v", err)
	}

	xsdDir := filepath.Join("..", "..", "..", "..", "contracts", "iso20022", "xsd")
	cases := []struct {
		name string
		xsd  string
		doc  any
	}{
		{name: "pacs.008", xsd: "pacs.008.001.08.xsd", doc: samplePacs008()},
		{name: "pacs.002", xsd: "pacs.002.001.10.xsd", doc: samplePacs002()},
		{name: "pacs.004", xsd: "pacs.004.001.09.xsd", doc: samplePacs004()},
		{name: "pacs.028", xsd: "pacs.028.001.03.xsd", doc: samplePacs028()},
		{name: "camt.056", xsd: "camt.056.001.08.xsd", doc: sampleCamt056()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			xmlBytes := mustMarshal(t, tc.doc)
			schema := filepath.Join(xsdDir, tc.xsd)

			cmd := exec.Command(xmllint, "--noout", "--schema", schema, "-")
			cmd.Stdin = bytes.NewReader(xmlBytes)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("xmllint rejected valid %s:\n%s\nXML:\n%s", tc.name, out, xmlBytes)
			}
		})
	}

	// Negative test: schema rejects invalid ChrgBr in pacs.008.
	bad := samplePacs008()
	bad.Body.CdtTrfTxInf[0].ChrgBr = "DEBT"
	cmd := exec.Command(xmllint, "--noout", "--schema", filepath.Join(xsdDir, "pacs.008.001.08.xsd"), "-")
	cmd.Stdin = bytes.NewReader(mustMarshal(t, bad))
	if out, err := cmd.CombinedOutput(); err == nil {
		t.Fatalf("xmllint should reject invalid ChrgBr, output: %s", out)
	}

	// Sanity check: MarshalDocument includes the XML declaration.
	if !bytes.HasPrefix(mustMarshal(t, iso20022.Pacs008Document{}), []byte("<?xml ")) {
		t.Fatal("missing XML declaration")
	}
}
