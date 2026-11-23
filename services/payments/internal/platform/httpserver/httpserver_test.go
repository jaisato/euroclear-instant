package httpserver_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/httpserver"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return ln
}

func TestNewSetsTimeouts(t *testing.T) {
	srv := httpserver.New(http.NotFoundHandler())
	if srv.ReadHeaderTimeout == 0 || srv.ReadTimeout == 0 || srv.WriteTimeout == 0 || srv.IdleTimeout == 0 {
		t.Fatalf("all timeouts must be set: %+v", srv)
	}
}

func TestServeHandlesRequestsAndShutsDownGracefully(t *testing.T) {
	ln := listen(t)
	srv := httpserver.New(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "pong")
	}))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- httpserver.Serve(ctx, srv, ln, time.Second) }()

	resp, err := http.Get("http://" + ln.Addr().String())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "pong" {
		t.Fatalf("body = %q", body)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("serve returned %v", err)
	}
}

func TestServeReturnsNilWhenServerClosedExternally(t *testing.T) {
	ln := listen(t)
	srv := httpserver.New(http.NotFoundHandler())

	done := make(chan error, 1)
	go func() { done <- httpserver.Serve(context.Background(), srv, ln, time.Second) }()

	// Wait until the server accepts connections, then close it.
	waitUntilServing(t, ln.Addr().String())
	_ = srv.Close()

	if err := <-done; err != nil {
		t.Fatalf("serve returned %v", err)
	}
}

func TestServeReportsListenerFailure(t *testing.T) {
	ln := listen(t)
	_ = ln.Close()

	err := httpserver.Serve(context.Background(), httpserver.New(http.NotFoundHandler()), ln, time.Second)
	if err == nil || !strings.Contains(err.Error(), "httpserver: serve") {
		t.Fatalf("got %v", err)
	}
}

func TestServeReportsShutdownTimeout(t *testing.T) {
	ln := listen(t)
	release := make(chan struct{})
	entered := make(chan struct{})
	srv := httpserver.New(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	}))
	t.Cleanup(func() { close(release) })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- httpserver.Serve(ctx, srv, ln, 20*time.Millisecond) }()

	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-entered
	cancel()

	err := <-done
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
	// Remaining connections were force-closed: new dials must fail.
	if conn, dialErr := net.Dial("tcp", ln.Addr().String()); dialErr == nil {
		_ = conn.Close()
		t.Fatal("server still accepting connections after failed shutdown")
	}
}

func waitUntilServing(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("server at %s never became reachable", addr)
}
