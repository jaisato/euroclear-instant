// Package httpserver runs net/http servers with production timeouts and
// graceful shutdown driven by context cancellation (SIGTERM in Kubernetes).
package httpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// New returns an http.Server with conservative timeouts that protect the
// service against slow-loris style clients.
func New(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// Serve runs srv on ln until ctx is cancelled and then shuts it down,
// waiting up to timeout for in-flight requests to finish.
func Serve(ctx context.Context, srv *http.Server, ln net.Listener, timeout time.Duration) error {
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("httpserver: serve: %w", err)
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		// Deadline exceeded: force-close remaining connections so handler
		// goroutines do not outlive the server.
		_ = srv.Close()
		return fmt.Errorf("httpserver: graceful shutdown: %w", err)
	}
	return nil
}
