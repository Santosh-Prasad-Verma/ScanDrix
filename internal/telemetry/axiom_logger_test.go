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

func TestResolveLogTargetsFromEnv_RespectsTelemetryLogSink(t *testing.T) {
	t.Setenv("AXIOM_INGEST_TOKEN", "xaat-test-token")
	t.Setenv("AXIOM_LOGS_DATASET", "scandrix-logs")
	t.Setenv("BETTERSTACK_SOURCE_TOKEN", "bs-test-token")

	t.Setenv("TELEMETRY_LOG_SINK", "auto")
	autoTargets := resolveLogTargetsFromEnv()
	if len(autoTargets) != 2 {
		t.Fatalf("expected 2 targets in auto mode, got %d", len(autoTargets))
	}

	t.Setenv("TELEMETRY_LOG_SINK", "betterstack")
	bsTargets := resolveLogTargetsFromEnv()
	if len(bsTargets) != 1 || bsTargets[0].name != "betterstack" {
		t.Fatalf("expected only betterstack target, got %+v", bsTargets)
	}

	t.Setenv("TELEMETRY_LOG_SINK", "axiom")
	axiomTargets := resolveLogTargetsFromEnv()
	if len(axiomTargets) != 1 || axiomTargets[0].name != "axiom" {
		t.Fatalf("expected only axiom target, got %+v", axiomTargets)
	}

	for _, disabledSink := range []string{"grafana", "stdout"} {
		t.Setenv("TELEMETRY_LOG_SINK", disabledSink)
		if got := resolveLogTargetsFromEnv(); len(got) != 0 {
			t.Fatalf("expected 0 HTTP fanout targets for %s mode, got %+v", disabledSink, got)
		}
	}
}
