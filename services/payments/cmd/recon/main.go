// Command recon runs the 24/7 liquidity and ledger-vs-bank reconciliation service.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	apprecon "github.com/jaisato/euroclear-instant/services/payments/internal/app/recon"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return apprecon.Run(ctx, os.Getenv, os.Stdout, net.Listen)
}
