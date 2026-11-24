// Package ledgerctl implements the operational CLI for verifying double-entry
// accounting invariants and applying schema migrations.
package ledgerctl

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/jaisato/euroclear-instant/services/payments/internal/ledger"
	"github.com/jaisato/euroclear-instant/services/payments/migrations"
)

// Exit codes returned by Run.
const (
	ExitOK    = 0
	ExitError = 1
	ExitDrift = 2
)

// ReportOutput is the JSON shape emitted by `ledgerctl verify --json`.
type ReportOutput struct {
	OK                     bool  `json:"ok"`
	TotalPostingsSum       int64 `json:"total_postings_sum"`
	UnbalancedJournals     int64 `json:"unbalanced_journals"`
	MismatchedAccountHeads int64 `json:"mismatched_account_heads"`
	NegativeAccounts       int64 `json:"negative_accounts"`
	MismatchedActiveHolds  int64 `json:"mismatched_active_holds"`
}

// Run dispatches a ledgerctl subcommand (`verify` or `migrate`) and returns a
// process exit code (0 = ok, 1 = usage/DB error, 2 = accounting invariant drift).
func Run(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: ledgerctl <verify|migrate> [--dsn=postgres://...] [--json]")
		return ExitError
	}
	switch args[0] {
	case "verify":
		return runVerify(ctx, args[1:], getenv, stdout, stderr)
	case "migrate":
		return runMigrate(ctx, args[1:], getenv, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "ledgerctl: unknown command %q (expected verify or migrate)\n", args[0])
		return ExitError
	}
}

func runVerify(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dsnFlag := fs.String("dsn", "", "PostgreSQL connection string (defaults to DATABASE_URL)")
	asJSON := fs.Bool("json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return ExitError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "ledgerctl verify: unexpected positional arguments: %v\n", fs.Args())
		return ExitError
	}

	pool, err := connect(ctx, resolveDSN(*dsnFlag, getenv))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return ExitError
	}
	defer pool.Close()

	report, err := ledger.NewStore(pool).VerifyInvariants(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "ledgerctl verify: %v\n", err)
		return ExitError
	}

	out := ReportOutput{
		OK:                     report.OK(),
		TotalPostingsSum:       report.TotalPostingsSum,
		UnbalancedJournals:     report.UnbalancedJournals,
		MismatchedAccountHeads: report.MismatchedAccountHeads,
		NegativeAccounts:       report.NegativeAccounts,
		MismatchedActiveHolds:  report.MismatchedActiveHolds,
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	} else {
		status := "OK"
		if !out.OK {
			status = "DRIFT"
		}
		_, _ = fmt.Fprintf(stdout,
			"ledgerctl verify: %s (sum=%d unbalanced_journals=%d mismatched_heads=%d negative_accounts=%d mismatched_holds=%d)\n",
			status, out.TotalPostingsSum, out.UnbalancedJournals, out.MismatchedAccountHeads,
			out.NegativeAccounts, out.MismatchedActiveHolds,
		)
	}

	if !out.OK {
		return ExitDrift
	}
	return ExitOK
}

func runMigrate(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dsnFlag := fs.String("dsn", "", "PostgreSQL connection string (defaults to DATABASE_URL)")
	if err := fs.Parse(args); err != nil {
		return ExitError
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "ledgerctl migrate: unexpected positional arguments: %v\n", fs.Args())
		return ExitError
	}

	pool, err := connect(ctx, resolveDSN(*dsnFlag, getenv))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return ExitError
	}
	defer pool.Close()

	if err := migrations.Up(ctx, pool); err != nil {
		_, _ = fmt.Fprintf(stderr, "ledgerctl migrate: %v\n", err)
		return ExitError
	}
	_, _ = fmt.Fprintln(stdout, "ledgerctl migrate: OK")
	return ExitOK
}

func resolveDSN(flagValue string, getenv func(string) string) string {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v
	}
	return strings.TrimSpace(getenv("DATABASE_URL"))
}

func connect(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	if dsn == "" {
		return nil, fmt.Errorf("ledgerctl: --dsn or DATABASE_URL is required")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		// Never wrap the raw pgxpool parse error: *url.Error echoes DSN passwords.
		return nil, fmt.Errorf("ledgerctl: invalid PostgreSQL DSN format")
	}
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ledgerctl: ping postgres: %w", err)
	}
	return pool, nil
}
