package telemetry

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestFanoutSlogHandler_ScrubsStdoutAndAttachedAttrsBeforeEmit(t *testing.T) {
	var stdoutBuf bytes.Buffer
	primary := slog.NewJSONHandler(&stdoutBuf, &slog.HandlerOptions{Level: slog.LevelDebug})

	h := &fanoutSlogHandler{
		primary: primary,
		level:   slog.LevelDebug,
	}
	logger := slog.New(h).With(
		slog.String("authorization", "Bearer ghp_123456789012345678901234567890123456"),
		slog.String("context_note", "upstream key sk-abcdefghijklmnopqrstuvwxyz1234 failed"),
	)

	logger.InfoContext(
		context.Background(),
		"failed calling provider with token ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa and key sk-1234567890123456789012345",
		slog.String("secret_value", "super-secret-value"),
		slog.String("raw_payload", "Bearer abcdefghijklmnopqrstuvwxyz123456"),
	)

	out := stdoutBuf.String()
	for _, forbidden := range []string{
		"ghp_123456789012345678901234567890123456",
		"ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"sk-abcdefghijklmnopqrstuvwxyz1234",
		"sk-1234567890123456789012345",
		"super-secret-value",
		"abcdefghijklmnopqrstuvwxyz123456",
	} {
		if strings.Contains(out, forbidden) {
			t.Fatalf("stdout JSON log leaked unredacted secret %q in output:\n%s", forbidden, out)
		}
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected stdout JSON log to contain [REDACTED], got:\n%s", out)
	}
}
