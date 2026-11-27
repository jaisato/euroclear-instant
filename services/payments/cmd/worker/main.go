// Command worker runs the Temporal payments-worker process executing the
// SCTInstPayment workflow and ledger/PSP activities.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/worker"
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
	return worker.Run(ctx, os.Getenv, os.Stdout, net.Listen, worker.DefaultDialer, nil)
}
