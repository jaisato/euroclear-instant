package ledgerctl_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/ledgerctl"
	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	os.Exit(code)
}

func noEnv(string) string { return "" }

func TestMigrateAndVerifyCleanAndDrift(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Shared(t).NewDatabase(t, false)
	dsn := pool.Config().ConnString()

	// 1. Migrate via CLI using DATABASE_URL.
	var stdout, stderr bytes.Buffer
	env := func(key string) string {
		if key == "DATABASE_URL" {
			return dsn
		}
		return ""
	}
	if code := ledgerctl.Run(ctx, []string{"migrate"}, env, &stdout, &stderr); code != ledgerctl.ExitOK {
		t.Fatalf("migrate exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "OK") {
		t.Fatalf("unexpected migrate output: %q", stdout.String())
	}

	// Create a balanced transfer so the ledger is non-empty.
	store := ledger.NewStore(pool)
	omni, err := store.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES9121000418450200051332", BIC: "CAIXESBBXXX", HolderName: "Omni",
		Kind: ledger.AccountKindSettlement, AllowNegative: true,
	})
	if err != nil {
		t.Fatalf("create omni: %v", err)
	}
	alice, err := store.CreateAccount(ctx, ledger.CreateAccountParams{
		IBAN: "ES7921000813610123456789", BIC: "CAIXESBBXXX", HolderName: "Alice", Kind: ledger.AccountKindCustomer,
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	if _, err := store.PostJournal(ctx, ledger.JournalInput{
		Reference: "fund:1", Description: "seed",
		Postings: []ledger.PostingInput{
			{AccountID: omni.ID, AmountMinor: -10_000, Bucket: ledger.BucketAvailable},
			{AccountID: alice.ID, AmountMinor: 10_000, Bucket: ledger.BucketAvailable},
		},
	}); err != nil {
		t.Fatalf("fund: %v", err)
	}

	// 2. Verify in text mode -> ExitOK.
	stdout.Reset()
	stderr.Reset()
	if code := ledgerctl.Run(ctx, []string{"verify", "--dsn=" + dsn}, noEnv, &stdout, &stderr); code != ledgerctl.ExitOK {
		t.Fatalf("verify text exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "OK") {
		t.Fatalf("unexpected verify output: %q", stdout.String())
	}

	// 3. Verify in JSON mode -> ExitOK.
	stdout.Reset()
	if code := ledgerctl.Run(ctx, []string{"verify", "--dsn=" + dsn, "--json"}, noEnv, &stdout, &stderr); code != ledgerctl.ExitOK {
		t.Fatalf("verify json exit=%d stderr=%q", code, stderr.String())
	}
	var report ledgerctl.ReportOutput
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || !report.OK {
		t.Fatalf("report = %+v err=%v", report, err)
	}

	// 4. Tamper with account_heads -> ExitDrift (2) in both text and JSON modes.
	if _, err := pool.Exec(ctx, `UPDATE account_heads SET available_minor = available_minor + 42 WHERE account_id = $1`, alice.ID); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	stdout.Reset()
	if code := ledgerctl.Run(ctx, []string{"verify", "--dsn=" + dsn}, noEnv, &stdout, &stderr); code != ledgerctl.ExitDrift {
		t.Fatalf("expected ExitDrift (2), got %d stdout=%q", code, stdout.String())
	}
	if !strings.Contains(stdout.String(), "DRIFT") {
		t.Fatalf("expected DRIFT in output: %q", stdout.String())
	}
	stdout.Reset()
	if code := ledgerctl.Run(ctx, []string{"verify", "--dsn=" + dsn, "--json"}, noEnv, &stdout, &stderr); code != ledgerctl.ExitDrift {
		t.Fatalf("expected ExitDrift (2) in JSON mode, got %d", code)
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || report.OK || report.MismatchedAccountHeads != 1 {
		t.Fatalf("drift report = %+v err=%v", report, err)
	}
}

func TestUsageAndConnectionErrors(t *testing.T) {
	ctx := context.Background()
	cases := [][]string{
		nil,
		{"unknown"},
		{"verify", "--unknown-flag"},
		{"verify", "extra-arg"},
		{"migrate", "--unknown-flag"},
		{"migrate", "extra-arg"},
		{"verify"},
		{"migrate"},
		{"verify", "--dsn=postgres://user:s3cr3t@host:badport/db"},
		{"verify", "--dsn=postgres://postgres:postgres@127.0.0.1:1/ledger?connect_timeout=1"},
		{"migrate", "--dsn=postgres://postgres:postgres@127.0.0.1:1/ledger?connect_timeout=1"},
	}
	for i, args := range cases {
		var stdout, stderr bytes.Buffer
		if code := ledgerctl.Run(ctx, args, noEnv, &stdout, &stderr); code != ledgerctl.ExitError {
			t.Errorf("case[%d] args=%v: exit=%d, want %d", i, args, code, ledgerctl.ExitError)
		}
		if strings.Contains(stderr.String(), "s3cr3t") {
			t.Errorf("case[%d] leaked DSN secret in stderr: %s", i, stderr.String())
		}
	}

	// Verify against unmigrated DB fails cleanly with ExitError.
	unmigrated := pgtest.Shared(t).NewDatabase(t, false)
	var stdout, stderr bytes.Buffer
	if code := ledgerctl.Run(ctx, []string{"verify", "--dsn=" + unmigrated.Config().ConnString()}, noEnv, &stdout, &stderr); code != ledgerctl.ExitError {
		t.Fatalf("unmigrated verify exit=%d, want ExitError", code)
	}
}
