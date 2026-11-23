// Command api runs the payments HTTP API.
//
// This file only wires process-level concerns (signals, exit codes); all
// behaviour lives in internal/app/api and is covered by tests.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/api"
)

func main() {
	os.Exit(run())
}

func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := api.Run(ctx, os.Getenv, os.Stdout, net.Listen); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
