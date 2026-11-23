// Command healthcheck probes a local HTTP endpoint and exits 0 on 2xx.
// It is the Docker HEALTHCHECK for distroless images.
package main

import (
	"os"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/probe"
)

func main() {
	os.Exit(probe.Run(os.Args[1:], os.Getenv, os.Stderr))
}
