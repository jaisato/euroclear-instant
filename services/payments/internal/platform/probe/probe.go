// Package probe performs HTTP health probes for container healthchecks.
//
// Runtime images are distroless (no shell, no curl), so each Go image ships
// a tiny `healthcheck` binary built from this package.
package probe

import (
	"context"
	"fmt"
	"io"
	"net/http"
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

// Run implements the healthcheck command and returns the process exit code.
// The URL comes from the first argument, then HEALTHCHECK_URL, then DefaultURL.
func Run(args []string, getenv func(string) string, stderr io.Writer) int {
	url := DefaultURL
	if v := getenv("HEALTHCHECK_URL"); v != "" {
		url = v
	}
	if len(args) > 0 && args[0] != "" {
		url = args[0]
	}

	ctx, cancel := context.WithTimeout(context.Background(), DefaultTimeout)
	defer cancel()
	if err := Check(ctx, &http.Client{}, url); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
