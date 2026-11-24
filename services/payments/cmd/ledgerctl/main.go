// Command ledgerctl verifies double-entry accounting invariants and applies
// database migrations. All behaviour lives in internal/app/ledgerctl.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/ledgerctl"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return ledgerctl.Run(ctx, os.Args[1:], os.Getenv, os.Stdout, os.Stderr)
}
