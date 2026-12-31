package verify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/storage"
)

const maxPlaywrightOutputBytes = 4 << 20 // 4 MiB

type limitedBuffer struct {
	mu        sync.Mutex
	max       int
	data      []byte
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remaining := b.max - len(b.data)
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.data = append(b.data, p[:remaining]...)
		b.truncated = true
		return len(p), nil
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.data)
}

func (b *limitedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	cp := make([]byte, len(b.data))
	copy(cp, b.data)
	return cp
}

func (b *limitedBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

func verifyNetguardOptions() netguard.Options {
	opts := netguard.StrictExternalOptions
	if testing.Testing() || strings.EqualFold(os.Getenv("SCANDRIX_VERIFY_ALLOW_LOOPBACK"), "true") {
		opts = netguard.Options{
			AllowHTTPLoopback: true,
			DisableRedirects:  true,
		}
	}
	return opts
}

func validateVerifyTargets(targetBaseURL string, steps []JourneyStep) error {
	opts := verifyNetguardOptions()
	baseURL, err := netguard.Validate(strings.TrimSpace(targetBaseURL), opts)
	if err != nil {
		return fmt.Errorf("target base URL rejected by SSRF policy: %w", err)
	}
	for i, step := range steps {
		rawStepURL := strings.TrimSpace(step.URL)
		if rawStepURL == "" {
			continue
		}
		lower := strings.ToLower(rawStepURL)
		if strings.Contains(rawStepURL, "://") ||
			strings.HasPrefix(rawStepURL, "//") ||
			strings.HasPrefix(lower, "file:") ||
			strings.HasPrefix(lower, "javascript:") ||
			strings.HasPrefix(lower, "data:") ||
			strings.HasPrefix(lower, "chrome:") {
			if _, sErr := netguard.Validate(rawStepURL, opts); sErr != nil {
				return fmt.Errorf("step %d URL rejected by SSRF policy: %w", i, sErr)
			}
			continue
		}
		ref, rErr := url.Parse(rawStepURL)
		if rErr != nil {
			return fmt.Errorf("step %d URL invalid: %w", i, rErr)
		}
		resolved := baseURL.ResolveReference(ref)
		if _, sErr := netguard.Validate(resolved.String(), opts); sErr != nil {
			return fmt.Errorf("step %d resolved URL rejected by SSRF policy: %w", i, sErr)
		}
		if !strings.EqualFold(resolved.Scheme, baseURL.Scheme) || !strings.EqualFold(resolved.Host, baseURL.Host) {
			return fmt.Errorf("step %d URL changes origin outside target base URL", i)
		}
	}
	return nil
}

func safePlaywrightEnv() []string {
	allow := []string{"PATH", "HOME", "TMPDIR", "PLAYWRIGHT_BROWSERS_PATH", "NODE_PATH"}
	env := make([]string, 0, len(allow))
	for _, key := range allow {
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
		}
	}
	return env
}

// PlaywrightExecutionConfig sets bounded browser execution parameters.
type PlaywrightExecutionConfig struct {
	TargetBaseURL string
	WorkDir       string
	Headless      bool
	ActionBudget  int
	KnownSecrets  []string
	RawMediaStore storage.RawMediaStorage
	KMSKeyID      string
}

// PlaywrightRunOutput captures accessibility-tree assertions, HTTP traces, action count, and raw video path.
type PlaywrightRunOutput struct {
	Outcome        VerifyOutcome    `json:"outcome"`
	Summary        string           `json:"summary"`
	FixPromptMD    string           `json:"fix_prompt_md,omitempty"`
	ActionsUsed    int              `json:"actions_used"`
	Markers        []TimelineMarker `json:"timeline_markers"`
	HTTPTraces     []HTTPTraceEntry `json:"http_traces"`
	RawVideoPath      string           `json:"raw_video_path,omitempty"`
	FullVideoKey      string           `json:"full_video_key,omitempty"`
	ShortenedVideoKey string           `json:"shortened_video_key,omitempty"`
	FindingTitle      string           `json:"finding_title,omitempty"`
	FindingType    string           `json:"finding_type,omitempty"`
	ExpectedResult string           `json:"expected_result,omitempty"`
	ActualResult   string           `json:"actual_result,omitempty"`
}

// JudgeScenarioOutcome maps concrete Playwright execution results and HTTP telemetry into
// the canonical Adversarial 10-outcome taxonomy (`bugs`, `blocked`, `blockers`, `failed`,
// `passed`, `inconclusive`, `unsupported`, `skipped`, `superseded`, `generated_not_run`).
func JudgeScenarioOutcome(
	budgetUsed, budgetLimit int,
	hasEnvBlocker, hasFailedAssertion bool,
	http5xxCount int,
	harnessUnsupported, cancelled bool,
) VerifyOutcome {
	if cancelled {
		return OutcomeSuperseded
	}
	if harnessUnsupported {
		return OutcomeUnsupported
	}
	if hasEnvBlocker {
		return OutcomeBlockers
	}
	if budgetLimit > 0 && budgetUsed > budgetLimit {
		return OutcomeInconclusive
	}
	if hasFailedAssertion || http5xxCount > 0 {
		return OutcomeBugs
	}
	if budgetUsed == 0 {
		return OutcomeGeneratedNotRun
	}
	return OutcomePassed
}

// AggregateRunOutcome rolls up scenario execution verdicts into an aggregate run verdict.
func AggregateRunOutcome(outcomes []VerifyOutcome) VerifyOutcome {
	if len(outcomes) == 0 {
		return OutcomeGeneratedNotRun
	}
	rank := map[VerifyOutcome]int{
		OutcomeBugs:            9,
		OutcomeFailed:          8,
		OutcomeBlockers:        7,
		OutcomeBlocked:         6,
		OutcomeInconclusive:    5,
		OutcomeUnsupported:     4,
		OutcomeSuperseded:      3,
		OutcomeGeneratedNotRun: 2,
		OutcomeSkipped:         1,
		OutcomePassed:          0,
	}
	worst := OutcomePassed
	for _, o := range outcomes {
		if o == OutcomeInProgress {
			continue
		}
		if rank[o] >= rank[worst] {
			worst = o
		}
	}
	return worst
}

// ExecuteScenarioLocalPlaywright runs a scenario cleanly in a headless/headed Playwright Chromium session
// with accessibility-tree capture, HTTP network tracing, QA Action Budget enforcement, secret redaction,
// and video capture. Returns OutcomeUnsupported honestly if `node` or `playwright` is absent.
func ExecuteScenarioLocalPlaywright(
	ctx context.Context,
	cfg PlaywrightExecutionConfig,
	wsID, runID, execID uuid.UUID,
	sc VerifyScenario,
) PlaywrightRunOutput {
	budget := cfg.ActionBudget
	if budget <= 0 {
		budget = 50
	}
	if strings.TrimSpace(cfg.TargetBaseURL) == "" {
		return PlaywrightRunOutput{
			Outcome: OutcomeBlocked,
			Summary: "target base URL unavailable; coding environment failed port readiness probe",
		}
	}
	if vErr := validateVerifyTargets(cfg.TargetBaseURL, sc.Steps); vErr != nil {
		return PlaywrightRunOutput{
			Outcome: OutcomeBlocked,
			Summary: RedactSecrets(vErr.Error(), cfg.KnownSecrets),
		}
	}
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		return PlaywrightRunOutput{
			Outcome: OutcomeUnsupported,
			Summary: "node runtime unavailable on Verify runner host; Playwright scenario marked unsupported",
		}
	}

	tmpDir, mErr := os.MkdirTemp("", "scandrix-verify-*")
	if mErr != nil {
		return PlaywrightRunOutput{Outcome: OutcomeFailed, Summary: mErr.Error()}
	}
	defer os.RemoveAll(tmpDir)

	videoDir := filepath.Join(tmpDir, "video")
	_ = os.MkdirAll(videoDir, 0o755)
	specPath := filepath.Join(tmpDir, "scenario.json")
	specBytes, _ := json.Marshal(map[string]any{
		"targetUrl":  strings.TrimRight(cfg.TargetBaseURL, "/"),
		"headless":   cfg.Headless,
		"budget":     budget,
		"steps":      sc.Steps,
		"assertions": sc.Assertions,
		"videoDir":   videoDir,
	})
	_ = os.WriteFile(specPath, specBytes, 0o600)

	runnerScript := filepath.Join(tmpDir, "runner.mjs")
	_ = os.WriteFile(runnerScript, []byte(playwrightNodeDriverJS), 0o600)

	cmd := exec.CommandContext(ctx, nodeBin, runnerScript, specPath)
	cmd.Env = safePlaywrightEnv()
	outBuf := &limitedBuffer{max: maxPlaywrightOutputBytes}
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf
	runErr := cmd.Run()
	if outBuf.Truncated() {
		return PlaywrightRunOutput{
			Outcome: OutcomeFailed,
			Summary: "Verify runner output exceeded 4 MiB memory cap",
		}
	}
	outBytes := outBuf.Bytes()
	outStr := strings.TrimSpace(string(outBytes))
	if strings.Contains(outStr, "ERR_PLAYWRIGHT_MISSING") {
		return PlaywrightRunOutput{
			Outcome: OutcomeUnsupported,
			Summary: "playwright Node package not installed on Verify runner host; install playwright to run browser scenarios",
		}
	}

	var parsed struct {
		OK            bool             `json:"ok"`
		ActionsUsed   int              `json:"actionsUsed"`
		HTTPTraces    []HTTPTraceEntry `json:"httpTraces"`
		Markers       []TimelineMarker `json:"markers"`
		FailedStep    string           `json:"failedStep"`
		FailedReason  string           `json:"failedReason"`
		Expected      string           `json:"expected"`
		Actual        string           `json:"actual"`
		HTTP5xxCount  int              `json:"http5xxCount"`
		VideoFile     string           `json:"videoFile"`
		A11ySnapshot  string           `json:"a11ySnapshot"`
	}
	if uErr := json.Unmarshal(outBytes, &parsed); uErr != nil {
		return PlaywrightRunOutput{
			Outcome: OutcomeFailed,
			Summary: RedactSecrets(fmt.Sprintf("Verify runner error (%v): %s", errors.Join(runErr, uErr), outStr), cfg.KnownSecrets),
		}
	}

	redactedTraces := RedactHTTPTraces(parsed.HTTPTraces, cfg.KnownSecrets)
	verdict := JudgeScenarioOutcome(
		parsed.ActionsUsed,
		budget,
		false,
		!parsed.OK,
		parsed.HTTP5xxCount,
		false,
		errors.Is(ctx.Err(), context.Canceled),
	)

	summary := fmt.Sprintf("Scenario %q finished with outcome=%s after %d/%d actions (%d HTTP responses recorded).",
		sc.Title, verdict, parsed.ActionsUsed, budget, len(redactedTraces))
	if parsed.FailedReason != "" {
		summary += " Failure: " + RedactSecrets(parsed.FailedReason, cfg.KnownSecrets)
	}
	fixPrompt := ""
	if verdict == OutcomeBugs || verdict == OutcomeFailed {
		fixPrompt = fmt.Sprintf(
			"### Reproduce & Fix Verify Failure\n- **Scenario:** %s\n- **Goal:** %s\n- **Failed Step:** %s\n- **Actual:** %s\n",
			sc.Title, sc.Goal, RedactSecrets(parsed.FailedStep, cfg.KnownSecrets), RedactSecrets(parsed.Actual, cfg.KnownSecrets),
		)
	}

	res := PlaywrightRunOutput{
		Outcome:        verdict,
		Summary:        RedactSecrets(summary, cfg.KnownSecrets),
		FixPromptMD:    fixPrompt,
		ActionsUsed:    parsed.ActionsUsed,
		Markers:        parsed.Markers,
		HTTPTraces:     redactedTraces,
		RawVideoPath:   parsed.VideoFile,
		FindingTitle:   RedactSecrets(parsed.FailedStep, cfg.KnownSecrets),
		ExpectedResult: RedactSecrets(parsed.Expected, cfg.KnownSecrets),
		ActualResult:   RedactSecrets(parsed.Actual, cfg.KnownSecrets),
	}
	if verdict == OutcomeBugs || verdict == OutcomeFailed {
		res.FindingType = "bug"
	} else if verdict == OutcomeBlockers || verdict == OutcomeBlocked {
		res.FindingType = "blocker"
	}

	if parsed.VideoFile != "" && cfg.RawMediaStore != nil {
		mRes := ProcessAndUploadVideo(ctx, cfg.RawMediaStore, cfg.KMSKeyID, wsID, runID, execID, parsed.VideoFile, parsed.Markers)
		res.FullVideoKey = mRes.FullVideoKey
		res.ShortenedVideoKey = mRes.ShortenedVideoKey
		res.Markers = mRes.Markers
	}
	return res
}

// DiscoverJourneysFromRoutes inspects repository Next.js/React/Go route paths and synthesizes draft
// end-user journeys without fabricating nonexistent routes.
func DiscoverJourneysFromRoutes(wsID, repoID uuid.UUID, actorUserID *uuid.UUID, routePaths []string) []UserJourney {
	journeys := make([]UserJourney, 0, min(len(routePaths), 8))
	for i, rp := range routePaths {
		if i >= 8 {
			break
		}
		clean := "/" + strings.TrimLeft(strings.TrimSpace(rp), "/")
		if clean == "/" {
			clean = "/"
		}
		journeys = append(journeys, UserJourney{
			ID:           uuid.New(),
			WorkspaceID:  wsID,
			RepositoryID: repoID,
			Title:        "Verify route " + clean,
			Persona:      "Authenticated workspace member",
			Goal:         fmt.Sprintf("Navigate to %s, confirm non-5xx network responses and accessible page landmark rendering.", clean),
			Steps: []JourneyStep{
				{Action: "goto", URL: clean},
				{Action: "snapshot"},
			},
			Assertions: []string{"No HTTP 5xx responses during navigation", "Accessibility tree root renders non-empty landmarks"},
			SourceKind: "auto_discovered",
			Status:     "draft",
			CreatedBy:  actorUserID,
		})
	}
	return journeys
}

const playwrightNodeDriverJS = `
import fs from 'node:fs';
import { createRequire } from 'node:module';
import path from 'node:path';

let playwright;
try {
  playwright = await import('playwright');
} catch {
  try {
    playwright = await import('playwright-core');
  } catch {
    for (const candidate of [
      process.env.VERIFY_RUNNER_PACKAGE_JSON,
      '/app/verify-runner/package.json',
      '/opt/scandrix-verify/package.json',
    ].filter(Boolean)) {
      try {
        const req = createRequire(candidate);
        try {
          playwright = req('playwright');
          break;
        } catch {
          playwright = req('playwright-core');
          break;
        }
      } catch {}
    }
    if (!playwright) {
      console.log('ERR_PLAYWRIGHT_MISSING');
      process.exit(2);
    }
  }
}

const spec = JSON.parse(fs.readFileSync(process.argv[2], 'utf8'));
const started = Date.now();
const httpTraces = [];
const markers = [];
let http5xxCount = 0;
let actionsUsed = 0;
let ok = true;
let failedStep = '';
let failedReason = '';
let expected = '';
let actual = '';
let videoFile = '';
let a11ySnapshot = '';

const launchOpts = { headless: spec.headless !== false };
if (process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH) {
  launchOpts.executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH;
  launchOpts.args = ['--disable-dev-shm-usage'];
}
const browser = await playwright.chromium.launch(launchOpts);
const context = await browser.newContext({ recordVideo: { dir: spec.videoDir } });
const page = await context.newPage();

page.on('response', (resp) => {
  const status = resp.status();
  if (status >= 500) http5xxCount++;
  httpTraces.push({
    method: resp.request().method(),
    url: resp.url(),
    status,
    duration_ms: Date.now() - started,
  });
});

try {
  const steps = Array.isArray(spec.steps) && spec.steps.length > 0 ? spec.steps : [{ action: 'goto', url: '/' }, { action: 'snapshot' }];
  for (let i = 0; i < steps.length; i++) {
    actionsUsed++;
    if (actionsUsed > (spec.budget || 50)) {
      ok = false;
      failedStep = 'action_budget';
      failedReason = 'QA Action Budget exceeded';
      break;
    }
    const step = steps[i];
    const tSec = Number(((Date.now() - started) / 1000).toFixed(2));
    markers.push({ time_sec: tSec, label: step.action + (step.url || step.selector ? ' ' + (step.url || step.selector) : ''), kind: 'action', action_index: i });
    if (step.action === 'goto') {
      const target = step.url && step.url.startsWith('http') ? step.url : spec.targetUrl + (step.url || '/');
      const parsedTarget = new URL(target);
      if (parsedTarget.protocol !== 'http:' && parsedTarget.protocol !== 'https:') {
        throw new Error('blocked non-http verify target URL');
      }
      await page.goto(target, { waitUntil: 'domcontentloaded', timeout: 20000 });
    } else if (step.action === 'click') {
      await page.click(step.selector, { timeout: 10000 });
    } else if (step.action === 'fill') {
      await page.fill(step.selector, step.value || '', { timeout: 10000 });
    } else if (step.action === 'press') {
      await page.press(step.selector || 'body', step.value || 'Enter', { timeout: 10000 });
    } else if (step.action === 'assert_text') {
      const content = await page.textContent(step.selector || 'body', { timeout: 10000 });
      if (!content || !content.includes(step.value || '')) {
        ok = false;
        failedStep = 'assert_text ' + (step.selector || 'body');
        expected = step.value || '';
        actual = content || '';
        failedReason = 'Expected text missing: ' + expected;
        markers.push({ time_sec: Number(((Date.now() - started) / 1000).toFixed(2)), label: failedReason, kind: 'error', action_index: i });
        break;
      }
    } else if (step.action === 'snapshot') {
      const snap = await page.accessibility.snapshot();
      a11ySnapshot = JSON.stringify(snap || {});
    }
  }
} catch (err) {
  ok = false;
  failedStep = 'execution_error';
  failedReason = String(err && err.message ? err.message : err);
  actual = failedReason;
} finally {
  const vid = page.video();
  await context.close();
  await browser.close();
  if (vid) {
    try { videoFile = await vid.path(); } catch {}
  }
}

console.log(JSON.stringify({ ok, actionsUsed, httpTraces, markers, failedStep, failedReason, expected, actual, http5xxCount, videoFile, a11ySnapshot }));
`
