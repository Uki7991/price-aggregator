package reqid_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/Uki7991/price-aggregator/internal/reqid"
)

func TestHandlerAddsRequestID(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(reqid.Handler{Handler: slog.NewTextHandler(&buf, nil)}).With("component", "test")

	log.InfoContext(reqid.With(context.Background(), "abc-123"), "with id")
	log.InfoContext(context.Background(), "without id")

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d log lines, want 2:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "request_id=abc-123") || !strings.Contains(lines[0], "component=test") {
		t.Errorf("first line lacks request_id or attrs from With: %s", lines[0])
	}
	if strings.Contains(lines[1], "request_id") {
		t.Errorf("second line has a request_id it never got: %s", lines[1])
	}
}
