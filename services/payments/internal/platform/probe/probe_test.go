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

func TestRunURLPrecedence(t *testing.T) {
	ok := server(t, http.StatusOK)
	failing := server(t, http.StatusInternalServerError)
	envURL := func(key string) string {
		if key == "HEALTHCHECK_URL" {
			return failing.URL
		}
		return ""
	}

	var stderr bytes.Buffer
	if code := probe.Run([]string{ok.URL}, envURL, &stderr); code != 0 {
		t.Fatalf("argument must win over env: exit %d, stderr %q", code, stderr.String())
	}
	if code := probe.Run(nil, envURL, &stderr); code != 1 || !strings.Contains(stderr.String(), "HTTP 500") {
		t.Fatalf("env URL must be used: exit %d, stderr %q", code, stderr.String())
	}
}

func TestRunDefaultsToLocalLivez(t *testing.T) {
	var stderr bytes.Buffer
	// Nothing listens on the default port in tests, so the probe must fail
	// and mention the default URL.
	code := probe.Run([]string{""}, noEnv, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "127.0.0.1:8080") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}
