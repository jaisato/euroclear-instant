// Command banksim runs the ISO 20022 receiving-PSP bank simulator.
package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/banksim"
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
	return banksim.Run(ctx, os.Getenv, os.Stdout, net.Listen)
}
