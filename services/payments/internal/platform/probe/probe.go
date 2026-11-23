// Package probe performs HTTP health probes for container healthchecks.
//
// Runtime images are distroless (no shell, no curl), so each Go image ships
// a tiny `healthcheck` binary built from this package.
package probe

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Defaults used when no URL or timeout is configured.
const (
	DefaultURL     = "http://127.0.0.1:8080/livez"
	DefaultTimeout = 3 * time.Second
)

// Check issues GET url and succeeds only on a 2xx response.
func Check(ctx context.Context, client *http.Client, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("probe: build request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("probe: %s returned HTTP %d", url, resp.StatusCode)
	}
	return nil
}

// URLFromListenAddr builds a local /livez URL from an HTTP_ADDR value
// (e.g. ":9090" -> "http://127.0.0.1:9090/livez", "[::]:9090" -> "http://[::1]:9090/livez").
// Falls back to DefaultURL when addr is empty or cannot be parsed.
func URLFromListenAddr(addr string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil || port == "" {
		return DefaultURL
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/livez"
}

// Run implements the healthcheck command and returns the process exit code.
// Precedence: first CLI argument -> HEALTHCHECK_URL -> HTTP_ADDR -> DefaultURL.
func Run(args []string, getenv func(string) string, stderr io.Writer) int {
	url := URLFromListenAddr(getenv("HTTP_ADDR"))
	if v := strings.TrimSpace(getenv("HEALTHCHECK_URL")); v != "" {
		url = v
	}
	if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
		url = strings.TrimSpace(args[0])
	}

	ctx, cancel := context.WithTimeout(context.Background(), DefaultTimeout)
	defer cancel()
	if err := Check(ctx, &http.Client{}, url); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
