package fraud_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	appfraud "github.com/jaisato/euroclear-instant/services/payments/internal/app/fraud"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/pgtest"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/redistest"
	"github.com/jaisato/euroclear-instant/services/payments/internal/testutil/redpandatest"
)

func TestMain(m *testing.M) {
	code := m.Run()
	pgtest.CleanupShared()
	redistest.CleanupShared()
	redpandatest.CleanupShared()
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

func TestRunStartsServesHealthAndShutsDown(t *testing.T) {
	pool := pgtest.Shared(t).NewDatabase(t, false)
	dsn := pool.Config().ConnString()
	redisURL := redistest.Shared(t).URL
	brokers := strings.Join(redpandatest.Shared(t).Brokers, ",")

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
		done <- appfraud.Run(ctx, func(k string) string {
			switch k {
			case "DATABASE_URL":
				return dsn
			case "REDIS_URL":
				return redisURL
			case "KAFKA_BROKERS":
				return brokers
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
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for health listener")
	}

	resp, err := http.Get("http://" + addr + "/readyz")
	if err != nil {
		t.Fatalf("readyz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("readyz = %d", resp.StatusCode)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(logs.String(), "fraud detector started") || !strings.Contains(logs.String(), "fraud detector stopped") {
		t.Fatalf("unexpected logs: %s", logs.String())
	}
}

func TestRunValidationErrors(t *testing.T) {
	pool := pgtest.Shared(t).NewDatabase(t, false)
	dsn := pool.Config().ConnString()
	redisURL := redistest.Shared(t).URL
	brokers := strings.Join(redpandatest.Shared(t).Brokers, ",")

	cases := []struct {
		name    string
		env     map[string]string
		listen  appfraud.ListenFunc
		wantErr string
	}{
		{"invalid log level", map[string]string{"LOG_LEVEL": "loud"}, nil, "LOG_LEVEL"},
		{"missing database url", map[string]string{"REDIS_URL": redisURL, "KAFKA_BROKERS": brokers}, nil, "DATABASE_URL is required"},
		{"missing redis url", map[string]string{"DATABASE_URL": dsn, "KAFKA_BROKERS": brokers}, nil, "REDIS_URL is required"},
		{"missing kafka brokers", map[string]string{"DATABASE_URL": dsn, "REDIS_URL": redisURL}, nil, "KAFKA_BROKERS is required"},
		{"invalid database url", map[string]string{"DATABASE_URL": "postgres://u:pw@bad:port/db", "REDIS_URL": redisURL, "KAFKA_BROKERS": brokers}, nil, "invalid DATABASE_URL"},
		{"unreachable database", map[string]string{"DATABASE_URL": "postgres://postgres:postgres@127.0.0.1:1/ledger?connect_timeout=1", "REDIS_URL": redisURL, "KAFKA_BROKERS": brokers}, nil, "migrate postgres"},
		{"unreachable kafka", map[string]string{"DATABASE_URL": dsn, "REDIS_URL": redisURL, "KAFKA_BROKERS": "127.0.0.1:1"}, nil, "ensure topic"},
		{"listen error", map[string]string{"DATABASE_URL": dsn, "REDIS_URL": redisURL, "KAFKA_BROKERS": brokers}, func(string, string) (net.Listener, error) { return nil, errors.New("busy") }, "listen"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			err := appfraud.Run(ctx, func(k string) string { return tc.env[k] }, &syncBuf{}, tc.listen)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
		})
	}
}
