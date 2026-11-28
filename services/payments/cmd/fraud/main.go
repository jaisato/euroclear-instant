// Command fraud runs the real-time SEPA Instant fraud-detector consumer.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	appfraud "github.com/jaisato/euroclear-instant/services/payments/internal/app/fraud"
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
	return appfraud.Run(ctx, os.Getenv, os.Stdout, net.Listen)
}
