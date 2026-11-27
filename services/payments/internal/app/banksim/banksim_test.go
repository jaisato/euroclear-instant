package banksim_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/banksim"
)

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunServesHealthAndFaultsAndShutsDown(t *testing.T) {
	addrCh := make(chan string, 1)
	listen := func(network, _ string) (net.Listener, error) {
		ln, err := net.Listen(network, "127.0.0.1:0")
		if err == nil {
			addrCh <- ln.Addr().String()
		}
		return ln, err
	}

	var logs syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- banksim.Run(ctx, func(string) string { return "" }, &logs, listen)
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for listener")
	}

	resp, err := http.Get("http://" + addr + "/admin/faults")
	if err != nil {
		t.Fatalf("GET /admin/faults: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(logs.String(), "bank-simulator started") {
		t.Fatalf("missing startup log: %s", logs.String())
	}
}

func TestRunErrors(t *testing.T) {
	err := banksim.Run(context.Background(), func(k string) string {
		if k == "LOG_LEVEL" {
			return "loud"
		}
		return ""
	}, &syncBuf{}, nil)
	if err == nil || !strings.Contains(err.Error(), "LOG_LEVEL") {
		t.Fatalf("got %v", err)
	}

	err = banksim.Run(context.Background(), func(k string) string {
		if k == "APP_ENV" {
			return "production"
		}
		return ""
	}, &syncBuf{}, nil)
	if err == nil || !strings.Contains(err.Error(), "production") {
		t.Fatalf("expected production refusal, got %v", err)
	}

	err = banksim.Run(context.Background(), func(string) string { return "" }, &syncBuf{}, func(string, string) (net.Listener, error) {
		return nil, errors.New("port in use")
	})
	if err == nil || !strings.Contains(err.Error(), "listen") {
		t.Fatalf("got %v", err)
	}
}
