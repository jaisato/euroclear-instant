package probe_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/probe"
)

func server(t *testing.T, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func noEnv(string) string { return "" }

func TestCheck(t *testing.T) {
	ok := server(t, http.StatusOK)
	failing := server(t, http.StatusServiceUnavailable)

	tests := map[string]struct {
		url     string
		wantErr string
	}{
		"2xx succeeds":        {url: ok.URL},
		"non-2xx fails":       {url: failing.URL, wantErr: "returned HTTP 503"},
		"malformed URL fails": {url: "http://[::1", wantErr: "build request"},
		"unreachable fails":   {url: "http://127.0.0.1:1/livez", wantErr: "probe:"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			err := probe.Check(context.Background(), http.DefaultClient, tc.url)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("got %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestURLFromListenAddr(t *testing.T) {
	tests := map[string]struct {
		addr string
		want string
	}{
		"empty uses default":      {addr: "", want: probe.DefaultURL},
		"invalid uses default":    {addr: "not-an-addr", want: probe.DefaultURL},
		"port only":               {addr: ":9090", want: "http://127.0.0.1:9090/livez"},
		"wildcard ipv4":           {addr: "0.0.0.0:9090", want: "http://127.0.0.1:9090/livez"},
		"wildcard ipv6":           {addr: "[::]:9090", want: "http://[::1]:9090/livez"},
		"explicit bind preserved": {addr: "127.0.0.2:9090", want: "http://127.0.0.2:9090/livez"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := probe.URLFromListenAddr(tc.addr); got != tc.want {
				t.Fatalf("URLFromListenAddr(%q) = %q, want %q", tc.addr, got, tc.want)
			}
		})
	}
}

func TestRunURLPrecedence(t *testing.T) {
	ok := server(t, http.StatusOK)
	failing := server(t, http.StatusInternalServerError)
	envURL := func(key string) string {
		switch key {
		case "HEALTHCHECK_URL":
			return failing.URL
		case "HTTP_ADDR":
			return ok.Listener.Addr().String()
		default:
			return ""
		}
	}

	var stderr bytes.Buffer
	if code := probe.Run([]string{ok.URL}, envURL, &stderr); code != 0 {
		t.Fatalf("argument must win over env: exit %d, stderr %q", code, stderr.String())
	}
	if code := probe.Run(nil, envURL, &stderr); code != 1 || !strings.Contains(stderr.String(), "HTTP 500") {
		t.Fatalf("HEALTHCHECK_URL must win over HTTP_ADDR: exit %d, stderr %q", code, stderr.String())
	}
	httpAddrOnly := func(key string) string {
		if key == "HTTP_ADDR" {
			return ok.Listener.Addr().String()
		}
		return ""
	}
	if code := probe.Run(nil, httpAddrOnly, &stderr); code != 0 {
		t.Fatalf("HTTP_ADDR must be used when HEALTHCHECK_URL is unset: exit %d, stderr %q", code, stderr.String())
	}
}

func TestRunDefaultsToLocalLivez(t *testing.T) {
	var stderr bytes.Buffer
	code := probe.Run([]string{""}, noEnv, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "127.0.0.1:8080") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}
