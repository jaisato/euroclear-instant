package recon_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	apprecon "github.com/jaisato/euroclear-instant/services/payments/internal/app/recon"
	"github.com/jaisato/euroclear-instant/services/payments/internal/banksim"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	os.Exit(code)
}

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

func TestRunServesReconciliationEndpointsAndShutsDown(t *testing.T) {
	pool := pgtest.Shared(t).NewDatabase(t, false)
	dsn := pool.Config().ConnString()

	sim := banksim.New()
	defer sim.Close()
	simSrv := httptest.NewServer(banksim.NewHandler(sim, "test", nil))
	defer simSrv.Close()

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
		done <- apprecon.Run(ctx, func(k string) string {
			switch k {
			case "DATABASE_URL":
				return dsn
			case "BANK_SIMULATOR_URL":
				return simSrv.URL
			default:
				return ""
			}
		}, &logs, listen)
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for listener")
	}

	resp, err := http.Post("http://"+addr+"/v1/reconciliation/run", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /v1/reconciliation/run: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("run status = %d", resp.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(logs.String(), "reconciliation service started") {
		t.Fatalf("missing log: %s", logs.String())
	}
}

func TestRunValidationErrors(t *testing.T) {
	pool := pgtest.Shared(t).NewDatabase(t, false)
	dsn := pool.Config().ConnString()

	cases := []struct {
		name    string
		env     map[string]string
		listen  apprecon.ListenFunc
		wantErr string
	}{
		{"invalid log level", map[string]string{"LOG_LEVEL": "loud"}, nil, "LOG_LEVEL"},
		{"missing database url", map[string]string{"BANK_SIMULATOR_URL": "http://bank:8080"}, nil, "DATABASE_URL is required"},
		{"missing bank url", map[string]string{"DATABASE_URL": dsn}, nil, "BANK_SIMULATOR_URL is required"},
		{"invalid database url", map[string]string{"DATABASE_URL": "postgres://u:pw@bad:port/db", "BANK_SIMULATOR_URL": "http://bank:8080"}, nil, "invalid DATABASE_URL"},
		{"unreachable database", map[string]string{"DATABASE_URL": "postgres://postgres:postgres@127.0.0.1:1/ledger?connect_timeout=1", "BANK_SIMULATOR_URL": "http://bank:8080"}, nil, "migrate postgres"},
		{"listen error", map[string]string{"DATABASE_URL": dsn, "BANK_SIMULATOR_URL": "http://bank:8080"}, func(string, string) (net.Listener, error) { return nil, errors.New("busy") }, "listen"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := apprecon.Run(context.Background(), func(k string) string { return tc.env[k] }, &syncBuf{}, tc.listen)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
		})
	}
}
