package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/api"
	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/config"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNewHandlerServesInfoAndHealth(t *testing.T) {
	h := api.NewHandler(config.Config{ServiceName: api.ServiceName, Environment: "test"}, nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("info status = %d", rec.Code)
	}
	var info api.Info
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if info.Service != api.ServiceName || info.Environment != "test" || info.Version == "" || info.Commit == "" {
		t.Fatalf("info = %+v", info)
	}

	for _, path := range []string{"/livez", "/readyz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, rec.Code)
		}
	}
}

func TestRunServesUntilContextCancelled(t *testing.T) {
	var logs syncBuffer
	addrCh := make(chan string, 1)
	listen := func(network, _ string) (net.Listener, error) {
		ln, err := net.Listen(network, "127.0.0.1:0")
		if err == nil {
			addrCh <- ln.Addr().String()
		}
		return ln, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- api.Run(ctx, func(string) string { return "" }, &logs, listen)
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("run exited before listening: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for listener")
	}
	var resp *http.Response
	var err error
	for range 100 {
		if resp, err = http.Get("http://" + addr + "/livez"); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("livez: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("livez status = %d", resp.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, msg := range []string{"http server listening", "http server stopped"} {
		if !strings.Contains(logs.String(), msg) {
			t.Errorf("logs missing %q: %s", msg, logs.String())
		}
	}
}

func TestRunFailsOnInvalidConfig(t *testing.T) {
	getenv := func(key string) string {
		if key == "LOG_LEVEL" {
			return "loud"
		}
		return ""
	}
	err := api.Run(context.Background(), getenv, &syncBuffer{}, net.Listen)
	if err == nil || !strings.Contains(err.Error(), "LOG_LEVEL") {
		t.Fatalf("got %v", err)
	}
}

func TestRunFailsWhenListenFails(t *testing.T) {
	boom := errors.New("address in use")
	listen := func(string, string) (net.Listener, error) { return nil, boom }

	err := api.Run(context.Background(), func(string) string { return "" }, &syncBuffer{}, listen)
	if !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
}
