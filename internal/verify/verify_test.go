package verify

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestSecretRedactionMinimum8CharsAndPatterns(t *testing.T) {
	secrets := []string{"short1", "super_secret_api_key_9988"}
	input := "Short stays: short1, Secret redacted: super_secret_api_key_9988, Stripe: sk_live_1234567890abcdef, Header: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.abcdef123456.sig123456"
	out := RedactSecrets(input, secrets)

	if !strings.Contains(out, "short1") {
		t.Fatalf("expected <8 char token not to trigger overly broad replacement")
	}
	if strings.Contains(out, "super_secret_api_key_9988") || strings.Contains(out, "sk_live_1234567890abcdef") || strings.Contains(out, "eyJhbGciOiJIUzI1NiIs") {
		t.Fatalf("expected >=8 char secret & bearer/JWT patterns redacted, got: %s", out)
	}

	traces := RedactHTTPTraces([]HTTPTraceEntry{
		{Method: "POST", URL: "https://api.example.com/auth?key=super_secret_api_key_9988", Status: 200},
	}, secrets)
	if strings.Contains(traces[0].URL, "super_secret_api_key_9988") {
		t.Fatalf("HTTP trace URL failed secret redaction: %s", traces[0].URL)
	}
}

func TestAdversarialJudgeOutcomesAndAggregation(t *testing.T) {
	if got := JudgeScenarioOutcome(5, 50, false, false, 0, false, false); got != OutcomePassed {
		t.Fatalf("expected passed, got %s", got)
	}
	if got := JudgeScenarioOutcome(5, 50, false, true, 0, false, false); got != OutcomeBugs {
		t.Fatalf("expected bugs on failed assertion, got %s", got)
	}
	if got := JudgeScenarioOutcome(5, 50, false, false, 1, false, false); got != OutcomeBugs {
		t.Fatalf("expected bugs on HTTP 5xx, got %s", got)
	}
	if got := JudgeScenarioOutcome(51, 50, false, false, 0, false, false); got != OutcomeInconclusive {
		t.Fatalf("expected inconclusive when QA Action Budget exceeded, got %s", got)
	}
	if got := JudgeScenarioOutcome(1, 50, true, false, 0, false, false); got != OutcomeBlockers {
		t.Fatalf("expected blockers on environment failure, got %s", got)
	}
	if got := JudgeScenarioOutcome(0, 50, false, false, 0, true, false); got != OutcomeUnsupported {
		t.Fatalf("expected unsupported, got %s", got)
	}
	if got := JudgeScenarioOutcome(0, 50, false, false, 0, false, true); got != OutcomeSuperseded {
		t.Fatalf("expected superseded on cancellation, got %s", got)
	}
	if got := JudgeScenarioOutcome(0, 50, false, false, 0, false, false); got != OutcomeGeneratedNotRun {
		t.Fatalf("expected generated_not_run, got %s", got)
	}

	agg := AggregateRunOutcome([]VerifyOutcome{OutcomePassed, OutcomeInconclusive, OutcomeBugs})
	if agg != OutcomeBugs {
		t.Fatalf("expected aggregate outcome bugs, got %s", agg)
	}
}

func TestNextCronRunAfter(t *testing.T) {
	base := time.Date(2026, 12, 13, 10, 15, 0, 0, time.UTC)
	next, err := NextCronRunAfter("30 10 * * *", "UTC", base)
	if err != nil {
		t.Fatalf("NextCronRunAfter failed: %v", err)
	}
	expected := time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC)
	if !next.Equal(expected) {
		t.Fatalf("expected %v, got %v", expected, next)
	}
	if _, err := NextCronRunAfter("invalid cron", "UTC", base); err == nil {
		t.Fatalf("expected error on invalid 2-field cron")
	}
}

func TestExecuteLocalPlaywright_BlockedWithoutTargetURL(t *testing.T) {
	out := ExecuteScenarioLocalPlaywright(
		context.Background(),
		PlaywrightExecutionConfig{},
		uuid.New(), uuid.New(), uuid.New(),
		VerifyScenario{Title: "Login flow"},
	)
	if out.Outcome != OutcomeBlocked {
		t.Fatalf("expected blocked when target URL missing, got %s", out.Outcome)
	}
}
