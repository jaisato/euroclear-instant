package api

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

type stubTemporalClient struct {
	client.Client
	closed bool
}

func (s *stubTemporalClient) Close() {
	s.closed = true
}

func TestRunWiresTemporalClientAndClosesOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	pool := pgtest.Shared(t).NewDatabase(t, true)
	dsn := pool.Config().ConnString()

	stub := &stubTemporalClient{}
	prevDial := dialTemporalClient
	dialTemporalClient = func(opts client.Options) (client.Client, error) {
		if len(opts.Interceptors) == 0 {
			t.Error("expected OpenTelemetry Temporal interceptor on client options")
		}
		return stub, nil
	}
	defer func() { dialTemporalClient = prevDial }()

	addrCh := make(chan string, 1)
	done := make(chan error, 1)
	var logBuf bytes.Buffer
	go func() {
		done <- Run(ctx, func(key string) string {
			switch key {
			case "DATABASE_URL":
				return dsn
			case "TEMPORAL_ADDRESS":
				return "temporal:7233"
			default:
				return ""
			}
		}, &logBuf, func(network, _ string) (net.Listener, error) {
			ln, err := net.Listen(network, "127.0.0.1:0")
			if err == nil {
				addrCh <- ln.Addr().String()
			}
			return ln, err
		})
	}()

	select {
	case <-addrCh:
	case err := <-done:
		t.Fatalf("Run exited before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for listener")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !stub.closed {
		t.Fatal("expected Temporal client Close() on shutdown")
	}
}
