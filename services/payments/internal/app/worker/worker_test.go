package worker_test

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

	"go.temporal.io/sdk/client"

	"github.com/jaisato/euroclear-instant/services/payments/internal/app/worker"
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

type fakeClient struct {
	client.Client
	closed    bool
	healthErr error
}

func (f *fakeClient) Close() { f.closed = true }

func (f *fakeClient) CheckHealth(context.Context, *client.CheckHealthRequest) (*client.CheckHealthResponse, error) {
	if f.healthErr != nil {
		return nil, f.healthErr
	}
	return &client.CheckHealthResponse{}, nil
}

type fakeRunner struct {
	wfRegistered  int
	actRegistered int
	stopTimeout   time.Duration
	runErr        error
	started       chan struct{}
}

func (f *fakeRunner) RegisterWorkflow(any) { f.wfRegistered++ }
func (f *fakeRunner) RegisterActivity(any) { f.actRegistered++ }
func (f *fakeRunner) Run(interruptCh <-chan any) error {
	if f.started != nil {
		close(f.started)
	}
	if f.runErr != nil {
		return f.runErr
	}
	<-interruptCh
	return nil
}

func TestRunRegistersWorkflowActivitiesServesHealthAndShutsDown(t *testing.T) {
	pool := pgtest.Shared(t).NewDatabase(t, false)
	dsn := pool.Config().ConnString()

	fc := &fakeClient{}
	fr := &fakeRunner{started: make(chan struct{})}
	var gotOpts client.Options
	dial := func(opts client.Options) (client.Client, worker.RunnerFactory, error) {
		gotOpts = opts
		return fc, func(_ client.Client, _ string, stopTimeout time.Duration) worker.Runner {
			fr.stopTimeout = stopTimeout
			return fr
		}, nil
	}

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
		done <- worker.Run(ctx, func(key string) string {
			switch key {
			case "DATABASE_URL":
				return dsn
			case "TEMPORAL_ADDRESS":
				return "passthrough:///temporal:7233"
			case "BANK_SIMULATOR_URL":
				return "http://bank-simulator:8080"
			case "SHUTDOWN_TIMEOUT":
				return "12s"
			default:
				return ""
			}
		}, &logs, listen, dial, nil)
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("worker exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for health listener")
	}
	<-fr.started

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
		t.Fatalf("worker Run: %v", err)
	}
	if fr.wfRegistered != 1 || fr.actRegistered != 1 || !fc.closed || fr.stopTimeout != 12*time.Second || gotOpts.Logger == nil {
		t.Fatalf("registration/close state invalid: wf=%d act=%d closed=%v stop=%s logger=%v",
			fr.wfRegistered, fr.actRegistered, fc.closed, fr.stopTimeout, gotOpts.Logger != nil)
	}
	if !strings.Contains(logs.String(), "temporal worker started") || !strings.Contains(logs.String(), "temporal worker stopped") {
		t.Fatalf("unexpected logs: %s", logs.String())
	}
}

func TestRunValidationAndStartupErrors(t *testing.T) {
	pool := pgtest.Shared(t).NewDatabase(t, false)
	dsn := pool.Config().ConnString()

	cases := []struct {
		name      string
		env       map[string]string
		dial      worker.TemporalDialer
		listen    worker.ListenFunc
		wantErr   string
		forbidErr string
	}{
		{
			name:    "invalid log level",
			env:     map[string]string{"LOG_LEVEL": "loud"},
			wantErr: "LOG_LEVEL",
		},
		{
			name:    "missing database url",
			env:     map[string]string{"TEMPORAL_ADDRESS": "temporal:7233"},
			wantErr: "DATABASE_URL is required",
		},
		{
			name:    "missing temporal address",
			env:     map[string]string{"DATABASE_URL": dsn},
			wantErr: "TEMPORAL_ADDRESS is required",
		},
		{
			name:      "bad database url does not leak credentials",
			env:       map[string]string{"DATABASE_URL": "postgres://user:supersecret@bad:port/db", "TEMPORAL_ADDRESS": "temporal:7233"},
			wantErr:   "invalid DATABASE_URL",
			forbidErr: "supersecret",
		},
		{
			name:    "unreachable database",
			env:     map[string]string{"DATABASE_URL": "postgres://postgres:postgres@127.0.0.1:1/ledger?connect_timeout=1", "TEMPORAL_ADDRESS": "temporal:7233"},
			wantErr: "migrate postgres",
		},
		{
			name: "temporal dial failure",
			env:  map[string]string{"DATABASE_URL": dsn, "TEMPORAL_ADDRESS": "temporal:7233"},
			dial: func(client.Options) (client.Client, worker.RunnerFactory, error) {
				return nil, nil, errors.New("dial refused")
			},
			wantErr: "dial temporal",
		},
		{
			name: "listen error",
			env:  map[string]string{"DATABASE_URL": dsn, "TEMPORAL_ADDRESS": "temporal:7233"},
			dial: func(client.Options) (client.Client, worker.RunnerFactory, error) {
				return &fakeClient{}, func(client.Client, string, time.Duration) worker.Runner { return &fakeRunner{} }, nil
			},
			listen:  func(string, string) (net.Listener, error) { return nil, errors.New("port busy") },
			wantErr: "listen",
		},
		{
			name: "worker run error",
			env:  map[string]string{"DATABASE_URL": dsn, "TEMPORAL_ADDRESS": "temporal:7233"},
			dial: func(client.Options) (client.Client, worker.RunnerFactory, error) {
				return &fakeClient{}, func(client.Client, string, time.Duration) worker.Runner {
					return &fakeRunner{runErr: errors.New("worker crashed")}
				}, nil
			},
			listen: func(network, _ string) (net.Listener, error) {
				return net.Listen(network, "127.0.0.1:0")
			},
			wantErr: "worker crashed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := tc.listen
			if l == nil {
				l = net.Listen
			}
			err := worker.Run(context.Background(), func(k string) string { return tc.env[k] }, &syncBuf{}, l, tc.dial, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got %v, want %q", err, tc.wantErr)
			}
			if tc.forbidErr != "" && strings.Contains(err.Error(), tc.forbidErr) {
				t.Fatalf("error leaked secret %q: %v", tc.forbidErr, err)
			}
		})
	}
}
