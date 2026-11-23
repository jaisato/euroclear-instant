package logging_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/jaisato/euroclear-instant/services/payments/internal/platform/logging"
)

func TestNewEmitsJSONWithServiceAttributes(t *testing.T) {
	var buf bytes.Buffer
	logger := logging.New(&buf, slog.LevelInfo, "payments-api", "1.2.3")

	logger.Debug("hidden")
	logger.Info("hello", "k", "v")

	var record map[string]any
	if err := json.Unmarshal(buf.Bytes(), &record); err != nil {
		t.Fatalf("expected a single JSON record, got %q: %v", buf.String(), err)
	}
	for key, want := range map[string]string{"msg": "hello", "service": "payments-api", "version": "1.2.3", "k": "v"} {
		if record[key] != want {
			t.Errorf("%s = %v, want %q", key, record[key], want)
		}
	}
}
