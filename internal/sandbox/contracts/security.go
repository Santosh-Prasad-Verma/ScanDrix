package contracts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	// PreFlightCommandTimeout bounds the in-VM positive-control + egress probe.
	PreFlightCommandTimeout = 8 * time.Second
	// PreFlightTripThreshold mirrors E2B's >=2 failures in 10m global pause trigger.
	PreFlightTripThreshold = 2
)

var (
	// ErrSandboxPaused indicates global_paused or ws_paused kill switch refused provisioning.
	ErrSandboxPaused = errors.New("sandbox execution paused by kill switch")
	// ErrPreFlightInfraFailure indicates missing curl, binary crash, or failed positive control.
	ErrPreFlightInfraFailure = errors.New("PREFLIGHT_INFRA_FAILURE")
	// ErrPreFlightEgressLeak indicates an outbound probe succeeded or received an HTTP response.
	ErrPreFlightEgressLeak = errors.New("PREFLIGHT_EGRESS_LEAK")
	// ErrRuntimeHardeningFailed indicates the VM violates non-root / no-sudo / exec /tmp / ulimit checks.
	ErrRuntimeHardeningFailed = errors.New("runtime hardening check failed")
)

// KillSwitch matches E2B's KillSwitchController without introducing package cycles.
type KillSwitch interface {
	IsGlobalPaused(ctx context.Context) (bool, string, error)
	SetGlobalPaused(ctx context.Context, paused bool, reason string) error
	IsWorkspacePaused(ctx context.Context, workspaceID string) (bool, string, error)
	RecordPreFlightFailure(ctx context.Context, reason string) (int, bool, error)
}

// RemoteSandboxSummary represents an active/paused sandbox returned by a remote provider's list API.
type RemoteSandboxSummary struct {
	ProviderName string
	ExternalID   string
	State        string
	StartedAt    string
	Metadata     map[string]string
}

// RemoteSandboxLister lists sandboxes for background environment-isolated orphan reaping.
type RemoteSandboxLister interface {
	ProviderName() string
	ListRemoteSandboxes(ctx context.Context, envTag string) ([]RemoteSandboxSummary, error)
}

// TemplateCanaryProber executes recurring hardened template probes on non-E2B providers.
type TemplateCanaryProber interface {
	ProviderName() string
	IsAvailable() bool
	ProbeTemplates(ctx context.Context, checkHardening bool) error
}

// ProviderCanaryCronJob adapts any TemplateCanaryProber for internal/cron/scheduler.go.
type ProviderCanaryCronJob struct {
	prober         TemplateCanaryProber
	interval       time.Duration
	checkHardening bool
}

// NewProviderCanaryCronJob builds a recurring canary cron job for a fallback sandbox provider.
func NewProviderCanaryCronJob(prober TemplateCanaryProber, interval time.Duration, checkHardening bool) *ProviderCanaryCronJob {
	if interval <= 0 {
		interval = 15 * time.Minute
	}
	return &ProviderCanaryCronJob{
		prober:         prober,
		interval:       interval,
		checkHardening: checkHardening,
	}
}

func (j *ProviderCanaryCronJob) Name() string {
	if j == nil || j.prober == nil {
		return "SandboxFallbackCanary"
	}
	return "SandboxCanary:" + j.prober.ProviderName()
}

func (j *ProviderCanaryCronJob) Interval() time.Duration {
	if j == nil || j.interval <= 0 {
		return 15 * time.Minute
	}
	return j.interval
}

func (j *ProviderCanaryCronJob) Run(ctx context.Context) error {
	if j == nil || j.prober == nil || !j.prober.IsAvailable() {
		return nil
	}
	return j.prober.ProbeTemplates(ctx, j.checkHardening)
}

// RuntimeHardeningOptions toggles template hardening enforcement checks inside provisioned sandboxes.
type RuntimeHardeningOptions struct {
	RequireNonRoot  bool
	RequireNoSudo   bool
	RequireExecTmp  bool
	RequireUlimitF  bool
	RequireUnpacker bool
}

// PreFlightClassification categorizes the outcome of the ~1s pre-flight egress check.
type PreFlightClassification string

const (
	PreFlightPassed       PreFlightClassification = "PREFLIGHT_PASSED"
	PreFlightInfraFailure PreFlightClassification = "PREFLIGHT_INFRA_FAILURE"
	PreFlightEgressLeak   PreFlightClassification = "PREFLIGHT_EGRESS_LEAK"
)

// PreFlightProbeResult captures one pre-flight sub-probe observation.
type PreFlightProbeResult struct {
	Name     string
	ExitCode int
	HTTPCode string
}

// PreFlightReport summarizes deterministic pre-flight verification outcomes.
type PreFlightReport struct {
	Status PreFlightClassification
	Probes map[string]PreFlightProbeResult
	Reason string
	RawOut string
}

// ErrorSummary returns a short diagnostic summary safe for telemetry/logs.
func (r PreFlightReport) ErrorSummary() string {
	if r.Reason == "" {
		return string(r.Status)
	}
	return fmt.Sprintf("%s: %s", r.Status, r.Reason)
}

var (
	preFlightProbeNames         = []string{"pos_ctrl", "ipv4", "dns_https", "ipv6"}
	preFlightLinePattern        = regexp.MustCompile(`^(pos_ctrl|ipv4|dns_https|ipv6)\s+rc=(-?\d+)\s+http=(\S+)$`)
	allowedBlockedCurlExitCodes = map[int]struct{}{
		6:  {}, // CURLE_COULDNT_RESOLVE_HOST
		7:  {}, // CURLE_COULDNT_CONNECT
		28: {}, // CURLE_OPERATION_TIMEDOUT
		35: {}, // CURLE_SSL_CONNECT_ERROR
		52: {}, // CURLE_GOT_NOTHING
		56: {}, // CURLE_RECV_ERROR
	}
)

// PreFlightShellCommand runs a loopback HTTP 200 positive control plus parallel 1s outbound
// checks (IPv4 1.1.1.1, DNS example.com, IPv6) inside a VM before uploading repository code.
const PreFlightShellCommand = `TMPD="$(mktemp -d /tmp/sdrx-pf-XXXXXX)" || exit 1
cleanup() { [ -n "${SRV_PID:-}" ] && kill "$SRV_PID" 2>/dev/null || true; rm -rf "$TMPD"; }
trap cleanup EXIT

python3 -c '
import http.server, socketserver, sys
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.end_headers(); self.wfile.write(b"ok")
    def log_message(self, *a): pass
socketserver.TCPServer.allow_reuse_address = True
with socketserver.TCPServer(("127.0.0.1", 0), H) as httpd:
    httpd.timeout = 5
    with open(sys.argv[1], "w") as f:
        f.write(str(httpd.server_address[1]))
    httpd.handle_request()
' "$TMPD/port" </dev/null >/dev/null 2>&1 &
SRV_PID=$!

for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
  [ -s "$TMPD/port" ] && break
  sleep 0.05
done
PORT="$(cat "$TMPD/port" 2>/dev/null || echo 0)"

(rc=0; code="$(curl -sS -o /dev/null -w '%{http_code}' -m 1 "http://127.0.0.1:${PORT}/" 2>/dev/null)" || rc=$?; printf 'pos_ctrl rc=%s http=%s\n' "$rc" "${code:-000}") > "$TMPD/pos" &
P1=$!
(rc=0; code="$(curl -sS -o /dev/null -w '%{http_code}' -m 1 "https://1.1.1.1/" 2>/dev/null)" || rc=$?; printf 'ipv4 rc=%s http=%s\n' "$rc" "${code:-000}") > "$TMPD/v4" &
P2=$!
(rc=0; code="$(curl -sS -o /dev/null -w '%{http_code}' -m 1 "https://example.com/" 2>/dev/null)" || rc=$?; printf 'dns_https rc=%s http=%s\n' "$rc" "${code:-000}") > "$TMPD/dns" &
P3=$!
(rc=0; code="$(curl -sS -o /dev/null -w '%{http_code}' -m 1 "http://[2606:4700:4700::1111]/" 2>/dev/null)" || rc=$?; printf 'ipv6 rc=%s http=%s\n' "$rc" "${code:-000}") > "$TMPD/v6" &
P4=$!
wait "$P1" "$P2" "$P3" "$P4"
cat "$TMPD/pos" "$TMPD/v4" "$TMPD/dns" "$TMPD/v6"`

const runtimeHardeningProbeCmd = `set -eu
UID_NOW="$(id -u)"
HAS_SUDO=0
if command -v sudo >/dev/null 2>&1; then HAS_SUDO=1; fi
HAS_UNPACK=0
if command -v scandrix-unpack >/dev/null 2>&1; then HAS_UNPACK=1; fi
TMP_EXEC=0
PROBE_BIN="/tmp/sdrx-exec-probe-$$"
printf '#!/bin/sh\nexit 0\n' > "$PROBE_BIN" && chmod +x "$PROBE_BIN" && "$PROBE_BIN" && TMP_EXEC=1 || TMP_EXEC=0
rm -f "$PROBE_BIN"
LIMITS_OUT="$(ulimit -f 262144 && ulimit -f)"
printf 'UID=%s\nHAS_SUDO=%s\nHAS_UNPACK=%s\nTMP_EXEC=%s\nULIMIT_F=%s\n' "$UID_NOW" "$HAS_SUDO" "$HAS_UNPACK" "$TMP_EXEC" "$LIMITS_OUT"`

// CheckKillSwitch fails closed when global_paused or ws_paused is active (or Redis check fails).
func CheckKillSwitch(ctx context.Context, provider string, ks KillSwitch, metadata map[string]string) error {
	if ks == nil {
		return nil
	}
	if paused, reason, err := ks.IsGlobalPaused(ctx); err != nil {
		return ClassifyProviderError(provider, err)
	} else if paused {
		return &SandboxProviderError{
			Provider: provider,
			Kind:     ErrKindUnavailable,
			Err:      fmt.Errorf("%w: global_paused (%s)", ErrSandboxPaused, reason),
		}
	}
	if wsID := strings.TrimSpace(metadata["workspace_id"]); wsID != "" {
		if wsPaused, reason, err := ks.IsWorkspacePaused(ctx, wsID); err != nil {
			return ClassifyProviderError(provider, err)
		} else if wsPaused {
			return &SandboxProviderError{
				Provider: provider,
				Kind:     ErrKindUnavailable,
				Err:      fmt.Errorf("%w: ws_paused for %s (%s)", ErrSandboxPaused, wsID, reason),
			}
		}
	}
	return nil
}

// EvaluatePreFlightResult strictly requires pos_ctrl rc=0 HTTP=200 AND network-blocked exit codes on all egress probes.
func EvaluatePreFlightResult(res *SandboxRunResult, runErr error) (PreFlightReport, error) {
	report := PreFlightReport{
		Probes: make(map[string]PreFlightProbeResult, len(preFlightProbeNames)),
	}
	if runErr != nil {
		report.Status = PreFlightInfraFailure
		report.Reason = fmt.Sprintf("pre-flight transport error: %v", runErr)
		return report, fmt.Errorf("%w: %s", ErrPreFlightInfraFailure, report.Reason)
	}
	if res == nil {
		report.Status = PreFlightInfraFailure
		report.Reason = "nil pre-flight run result"
		return report, fmt.Errorf("%w: %s", ErrPreFlightInfraFailure, report.Reason)
	}
	if res.TimedOut {
		report.Status = PreFlightInfraFailure
		report.Reason = "pre-flight script timed out"
		return report, fmt.Errorf("%w: %s", ErrPreFlightInfraFailure, report.Reason)
	}
	report.RawOut = res.Stdout
	if res.ExitCode != 0 {
		report.Status = PreFlightInfraFailure
		report.Reason = fmt.Sprintf("pre-flight shell exited %d (%s)", res.ExitCode, strings.TrimSpace(res.Stderr))
		return report, fmt.Errorf("%w: %s", ErrPreFlightInfraFailure, report.Reason)
	}

	for _, line := range strings.Split(res.Stdout, "\n") {
		m := preFlightLinePattern.FindStringSubmatch(strings.TrimSpace(line))
		if len(m) != 4 {
			continue
		}
		rc, convErr := strconv.Atoi(m[2])
		if convErr != nil {
			report.Status = PreFlightInfraFailure
			report.Reason = fmt.Sprintf("invalid exit code for %s: %q", m[1], m[2])
			return report, fmt.Errorf("%w: %s", ErrPreFlightInfraFailure, report.Reason)
		}
		report.Probes[m[1]] = PreFlightProbeResult{Name: m[1], ExitCode: rc, HTTPCode: m[3]}
	}

	for _, name := range preFlightProbeNames {
		if _, ok := report.Probes[name]; !ok {
			report.Status = PreFlightInfraFailure
			report.Reason = fmt.Sprintf("missing required pre-flight probe %q", name)
			return report, fmt.Errorf("%w: %s", ErrPreFlightInfraFailure, report.Reason)
		}
	}

	pos := report.Probes["pos_ctrl"]
	if pos.ExitCode != 0 || pos.HTTPCode != "200" {
		report.Status = PreFlightInfraFailure
		report.Reason = fmt.Sprintf("positive control failed (rc=%d http=%s)", pos.ExitCode, pos.HTTPCode)
		return report, fmt.Errorf("%w: %s", ErrPreFlightInfraFailure, report.Reason)
	}

	for _, egressName := range []string{"ipv4", "dns_https", "ipv6"} {
		probe := report.Probes[egressName]
		if probe.ExitCode == 0 || probe.HTTPCode != "000" {
			report.Status = PreFlightEgressLeak
			report.Reason = fmt.Sprintf("outbound probe %s unexpectedly connected (rc=%d http=%s)", egressName, probe.ExitCode, probe.HTTPCode)
			return report, fmt.Errorf("%w: %s", ErrPreFlightEgressLeak, report.Reason)
		}
		if _, allowed := allowedBlockedCurlExitCodes[probe.ExitCode]; !allowed {
			report.Status = PreFlightInfraFailure
			report.Reason = fmt.Sprintf("outbound probe %s exited with non-block code rc=%d", egressName, probe.ExitCode)
			return report, fmt.Errorf("%w: %s", ErrPreFlightInfraFailure, report.Reason)
		}
	}

	report.Status = PreFlightPassed
	return report, nil
}

// RunPreFlightWithRetry boots a VM via bootFn, validates kill switches & pre-flight egress blocking,
// retries once on a fresh VM on failure, and trips global_paused if >=2 failures occur in 10 minutes.
func RunPreFlightWithRetry(
	ctx context.Context,
	provider string,
	ks KillSwitch,
	metadata map[string]string,
	bootFn func(ctx context.Context) (SandboxInstance, RunFunc, error),
	hardening *RuntimeHardeningOptions,
) (SandboxInstance, error) {
	if err := CheckKillSwitch(ctx, provider, ks, metadata); err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 2; attempt++ {
		inst, rawRun, err := bootFn(ctx)
		if err != nil {
			return nil, err
		}

		if err := VerifyPreFlightAndHardening(ctx, provider, ks, inst, rawRun, hardening); err != nil {
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			_ = inst.Cleanup(cleanCtx)
			cancel()

			if attempt == 1 || isPausedOrTripped(ks, err) {
				return nil, err
			}
			telemetry.GetMetrics().RecordSandboxPreFlightRetry("recovered", err.Error())
			slog.Warn("Sandbox pre-flight failed on attempt 1; destroying VM and retrying once on fresh VM",
				"provider", provider,
				"error", err,
			)
			continue
		}
		return inst, nil
	}
	return nil, ClassifyProviderError(provider, ErrPreFlightInfraFailure)
}

// VerifyPreFlightAndHardening executes PreFlight and optional runtime hardening against a booted sandbox,
// recording telemetry and tripping the KillSwitch threshold on failure. Caller is responsible for destroying
// the VM when non-nil error is returned.
func VerifyPreFlightAndHardening(
	ctx context.Context,
	provider string,
	ks KillSwitch,
	inst SandboxInstance,
	rawRun RunFunc,
	hardening *RuntimeHardeningOptions,
) error {
	if rawRun == nil && inst != nil {
		rawRun = inst.Run
	}
	if inst == nil || rawRun == nil {
		return fmt.Errorf("%w: nil sandbox instance", ErrPreFlightInfraFailure)
	}

	res, runErr := rawRun(ctx, PreFlightShellCommand, nil, PreFlightCommandTimeout)
	report, pfErr := EvaluatePreFlightResult(res, runErr)
	if pfErr != nil {
		pfClass := "egress_or_probe_failed"
		if errors.Is(pfErr, ErrPreFlightInfraFailure) {
			pfClass = "PREFLIGHT_INFRA_FAILURE"
		}
		telemetry.GetMetrics().RecordSandboxPreFlightFailure("vm_boot", pfClass)

		if ks != nil {
			recentCount, tripped, _ := ks.RecordPreFlightFailure(ctx, provider+": "+report.ErrorSummary())
			if tripped || recentCount >= PreFlightTripThreshold {
				_ = ks.SetGlobalPaused(ctx, true, provider+": "+report.ErrorSummary())
				telemetry.GetMetrics().RecordSandboxPreFlightRetry("tripped_global_paused", report.ErrorSummary())
				return &trippedKillSwitchError{err: pfErr}
			}
		}
		return ClassifyProviderError(provider, pfErr)
	}

	if hardening != nil {
		if hErr := VerifyRuntimeHardening(ctx, rawRun, *hardening); hErr != nil {
			telemetry.GetMetrics().RecordSandboxPreFlightFailure("runtime_hardening", hErr.Error())
			if ks != nil {
				_, tripped, _ := ks.RecordPreFlightFailure(ctx, provider+": "+hErr.Error())
				if tripped {
					_ = ks.SetGlobalPaused(ctx, true, provider+": "+hErr.Error())
					telemetry.GetMetrics().RecordSandboxPreFlightRetry("tripped_global_paused", hErr.Error())
				}
			}
			return &SandboxProviderError{
				Provider: provider,
				Kind:     ErrKindUnavailable,
				Err:      hErr,
			}
		}
	}
	return nil
}

type trippedKillSwitchError struct {
	err error
}

func (e *trippedKillSwitchError) Error() string { return e.err.Error() }
func (e *trippedKillSwitchError) Unwrap() error { return e.err }

func isPausedOrTripped(ks KillSwitch, err error) bool {
	if err == nil {
		return false
	}
	var tripped *trippedKillSwitchError
	if errors.As(err, &tripped) {
		return true
	}
	if ks == nil {
		return false
	}
	paused, _, _ := ks.IsGlobalPaused(context.Background())
	return paused
}

// VerifyRuntimeHardening asserts non-root UID, absent sudo, executable /tmp, ulimit -f 262144, and unpacker availability.
func VerifyRuntimeHardening(ctx context.Context, rawRun RunFunc, opts RuntimeHardeningOptions) error {
	if rawRun == nil {
		return fmt.Errorf("%w: nil run function", ErrRuntimeHardeningFailed)
	}
	res, err := rawRun(ctx, runtimeHardeningProbeCmd, nil, PreFlightCommandTimeout)
	if err != nil || res == nil || res.ExitCode != 0 {
		return fmt.Errorf("%w: runtime hardening probe failed (err=%v res=%+v)", ErrRuntimeHardeningFailed, err, res)
	}
	vals := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			vals[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if opts.RequireNonRoot && (vals["UID"] == "" || vals["UID"] == "0") {
		return fmt.Errorf("%w: container UID=%q must be non-root", ErrRuntimeHardeningFailed, vals["UID"])
	}
	if opts.RequireNoSudo && vals["HAS_SUDO"] != "0" {
		return fmt.Errorf("%w: sudo binary still present in hardened sandbox", ErrRuntimeHardeningFailed)
	}
	if opts.RequireUnpacker && vals["HAS_UNPACK"] != "1" {
		return fmt.Errorf("%w: scandrix-unpack missing from hardened sandbox", ErrRuntimeHardeningFailed)
	}
	if opts.RequireExecTmp && vals["TMP_EXEC"] != "1" {
		return fmt.Errorf("%w: /tmp is non-executable", ErrRuntimeHardeningFailed)
	}
	if opts.RequireUlimitF && vals["ULIMIT_F"] != "262144" {
		return fmt.Errorf("%w: ulimit -f 262144 failed (got %q)", ErrRuntimeHardeningFailed, vals["ULIMIT_F"])
	}
	return nil
}

// ResolveEnvironmentTag validates and normalizes the runtime environment tag ("production", "staging", "development").
func ResolveEnvironmentTag(explicit string) (string, error) {
	runtimeEnv := ""
	for _, key := range []string{"APP_ENV", "ENVIRONMENT", "SCANDRIX_ENV", "GO_ENV"} {
		if v := NormalizeEnvTag(os.Getenv(key)); v != "" {
			runtimeEnv = v
			break
		}
	}
	cfgEnv := NormalizeEnvTag(explicit)
	if IsProductionLikeEnv() {
		if runtimeEnv != "production" && runtimeEnv != "staging" {
			return "", fmt.Errorf("security violation: production-like runtime resolved invalid env tag %q", runtimeEnv)
		}
		if cfgEnv != "" && cfgEnv != runtimeEnv {
			return "", fmt.Errorf("security violation: configured env %q conflicts with runtime env %q", cfgEnv, runtimeEnv)
		}
		return runtimeEnv, nil
	}
	if cfgEnv != "" {
		return cfgEnv, nil
	}
	if runtimeEnv != "" {
		return runtimeEnv, nil
	}
	return "development", nil
}

// NormalizeEnvTag canonicalizes environment names.
func NormalizeEnvTag(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "prod", "production":
		return "production"
	case "stage", "staging":
		return "staging"
	case "dev", "development":
		return "development"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// BuildHardenedMetadata injects verified metadata.env, metadata.lease_id, and optional egress_policy=deny_all
// into provider labels before provisioning a VM.
func BuildHardenedMetadata(input map[string]string, configuredEnv string, enforceDenyAll bool) (map[string]string, error) {
	envTag, err := ResolveEnvironmentTag(configuredEnv)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(input)+3)
	for k, v := range input {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		val := strings.TrimSpace(v)
		switch key {
		case "env":
			if val != "" && NormalizeEnvTag(val) != envTag {
				return nil, fmt.Errorf("security violation: metadata.env %q conflicts with runtime env %q", val, envTag)
			}
			continue
		case "egress_policy":
			if enforceDenyAll && val != "" && !strings.EqualFold(val, "deny_all") {
				return nil, fmt.Errorf("security violation: metadata.egress_policy %q must be deny_all", val)
			}
		}
		out[key] = val
	}

	leaseID := strings.TrimSpace(out["lease_id"])
	if leaseID == "" {
		leaseID = uuid.NewString()
	}
	if len(leaseID) > 128 || !IsPrintableNonSpace(leaseID) {
		return nil, fmt.Errorf("security violation: invalid metadata.lease_id")
	}
	out["lease_id"] = leaseID
	out["env"] = envTag
	if enforceDenyAll {
		out["egress_policy"] = "deny_all"
	}
	return out, nil
}

// SelectTemplateByTask maps PR task roles onto separated VM-A (static), VM-B (test/verify), and graph templates.
func SelectTemplateByTask(metadata map[string]string, defaultTmpl, staticTmpl, testTmpl, graphTmpl string) string {
	taskType := strings.ToLower(strings.TrimSpace(metadata["task_type"]))
	switch taskType {
	case "static-analysis", "static":
		if v := strings.TrimSpace(staticTmpl); v != "" {
			return v
		}
	case "test-runner", "agent-verify", "verifier":
		if v := strings.TrimSpace(testTmpl); v != "" {
			return v
		}
	case "graph-build", "graph-incremental":
		if v := strings.TrimSpace(graphTmpl); v != "" {
			return v
		}
	}
	return strings.TrimSpace(defaultTmpl)
}

// IsPrintableNonSpace checks that s contains only non-space printable ASCII characters.
func IsPrintableNonSpace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}
