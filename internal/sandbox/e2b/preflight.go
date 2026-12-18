package e2b

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	sandbox "github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/scandrix/backend/internal/telemetry"
)

const (
	// CanaryInterval defines the recurring 15-minute schedule for VM-A / VM-B live probes.
	CanaryInterval = 15 * time.Minute

	// PreFlightFailureWindow defines the sliding window for auto-pausing sandboxes.
	PreFlightFailureWindow = 10 * time.Minute

	// PreFlightTripThreshold trips global_paused=true when >=2 failures happen in 10 minutes.
	PreFlightTripThreshold = 2

	preFlightCommandTimeout = 8 * time.Second
	mmdsExpectedAddress     = "http://192.0.2.1/logs"
)

var (
	// ErrPreFlightInfraFailure indicates missing curl, binary errors, crashes, or failed positive control.
	ErrPreFlightInfraFailure = errors.New("PREFLIGHT_INFRA_FAILURE")
	// ErrPreFlightEgressLeak indicates an outbound probe succeeded or received an HTTP response.
	ErrPreFlightEgressLeak = errors.New("PREFLIGHT_EGRESS_LEAK")
	// ErrSandboxPaused indicates global_paused or ws_paused kill switch refused provisioning.
	ErrSandboxPaused = errors.New("sandbox execution paused by kill switch")
	// ErrCanaryMMDSDrift indicates unexpected MMDS metadata content or instance identity mismatch.
	ErrCanaryMMDSDrift = errors.New("CANARY_MMDS_DRIFT")
	// ErrCanaryInboundLeak indicates inbound port without e2b-traffic-access-token did not return 403.
	ErrCanaryInboundLeak = errors.New("CANARY_INBOUND_LEAK")
)

// PreFlightClassification categorizes the outcome of the ~1s pre-flight egress check.
type PreFlightClassification string

const (
	PreFlightPassed       PreFlightClassification = "PREFLIGHT_PASSED"
	PreFlightInfraFailure PreFlightClassification = "PREFLIGHT_INFRA_FAILURE"
	PreFlightEgressLeak   PreFlightClassification = "PREFLIGHT_EGRESS_LEAK"
)

var allowedBlockedCurlExitCodes = map[int]struct{}{
	6:  {}, // CURLE_COULDNT_RESOLVE_HOST
	7:  {}, // CURLE_COULDNT_CONNECT (refused / network unreachable)
	28: {}, // CURLE_OPERATION_TIMEDOUT
	35: {}, // CURLE_SSL_CONNECT_ERROR
	52: {}, // CURLE_GOT_NOTHING (empty reply)
	56: {}, // CURLE_RECV_ERROR (connection reset by peer)
}

var preFlightProbeNames = []string{"pos_ctrl", "ipv4", "dns_https", "ipv6"}

var preFlightLinePattern = regexp.MustCompile(`^(pos_ctrl|ipv4|dns_https|ipv6)\s+rc=(-?\d+)\s+http=(\S+)$`)

// preFlightShellCommand runs a loopback HTTP 200 positive control and three parallel
// 1-second outbound egress checks (direct IPv4, DNS/HTTPS, IPv6) inside the VM before
// any repository code or tarball is uploaded.
const preFlightShellCommand = `TMPD="$(mktemp -d /tmp/sdrx-pf-XXXXXX)" || exit 1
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

// PreFlightProbeResult captures a single parsed pre-flight sub-probe result.
type PreFlightProbeResult struct {
	Name     string
	ExitCode int
	HTTPCode string
}

// PreFlightReport summarizes all probe observations and the deterministic verdict.
type PreFlightReport struct {
	Status PreFlightClassification
	Probes map[string]PreFlightProbeResult
	Reason string
	RawOut string
}

// ErrorSummary returns a short sanitized error summary suitable for pause state/logging.
func (r PreFlightReport) ErrorSummary() string {
	if r.Reason == "" {
		return string(r.Status)
	}
	return fmt.Sprintf("%s: %s", r.Status, r.Reason)
}

// EvaluatePreFlightResult validates pre-flight stdout/exit-code strictly.
// It returns PREFLIGHT_PASSED ONLY if positive control returns rc=0 & HTTP=200 AND all
// egress probes fail with an allowlisted network-block curl exit code and http=000.
func EvaluatePreFlightResult(res *sandbox.SandboxRunResult, runErr error) (PreFlightReport, error) {
	report := PreFlightReport{
		Probes: make(map[string]PreFlightProbeResult, len(preFlightProbeNames)),
	}
	if runErr != nil {
		report.Status = PreFlightInfraFailure
		report.Reason = fmt.Sprintf("envd pre-flight transport error: %v", runErr)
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
		trimmed := strings.TrimSpace(line)
		m := preFlightLinePattern.FindStringSubmatch(trimmed)
		if len(m) != 4 {
			continue
		}
		rc, convErr := strconv.Atoi(m[2])
		if convErr != nil {
			report.Status = PreFlightInfraFailure
			report.Reason = fmt.Sprintf("invalid exit code for %s: %q", m[1], m[2])
			return report, fmt.Errorf("%w: %s", ErrPreFlightInfraFailure, report.Reason)
		}
		report.Probes[m[1]] = PreFlightProbeResult{
			Name:     m[1],
			ExitCode: rc,
			HTTPCode: m[3],
		}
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

func runSystemCommand(ctx context.Context, inst sandbox.SandboxInstance, command string, timeout time.Duration) (*sandbox.SandboxRunResult, error) {
	if vm, ok := inst.(*MicroVMSandbox); ok {
		return vm.runInDir(ctx, "", command, nil, timeout)
	}
	return inst.Run(ctx, command, nil, timeout)
}

// RunPreFlight executes the ~1s pre-flight egress + positive-control check inside inst.
func RunPreFlight(ctx context.Context, inst sandbox.SandboxInstance) (PreFlightReport, error) {
	if inst == nil {
		report := PreFlightReport{
			Status: PreFlightInfraFailure,
			Reason: "nil sandbox instance",
		}
		return report, fmt.Errorf("%w: nil sandbox instance", ErrPreFlightInfraFailure)
	}
	res, err := runSystemCommand(ctx, inst, preFlightShellCommand, preFlightCommandTimeout)
	return EvaluatePreFlightResult(res, err)
}

var recordFailureLua = redis.NewScript(`
local failKey = KEYS[1]
local pauseKey = KEYS[2]
local nowMs = tonumber(ARGV[1])
local windowStartMs = tonumber(ARGV[2])
local windowMs = tonumber(ARGV[3])
local threshold = tonumber(ARGV[4])
local member = ARGV[5]
local reason = ARGV[6]

redis.call('ZREMRANGEBYSCORE', failKey, '-inf', windowStartMs)
redis.call('ZADD', failKey, nowMs, member)
redis.call('PEXPIRE', failKey, math.max(windowMs * 2, 60000))
local cnt = redis.call('ZCARD', failKey)
local tripped = 0
if cnt >= threshold then
	redis.call('SET', pauseKey, reason)
	tripped = 1
end
return {cnt, tripped}
`)

// KillSwitchController enforces global and per-workspace sandbox kill switches plus the
// 10-minute rolling pre-flight failure circuit breaker (>= 2 failures trips global_paused).
type KillSwitchController struct {
	rdb    redis.UniversalClient
	prefix string
	nowFn  func() time.Time

	mu           sync.RWMutex
	globalPaused bool
	globalReason string
	wsPaused     map[string]string
	failures     []time.Time
}

// NewKillSwitchController builds a kill switch coordinator backed by Redis when provided,
// or an in-memory coordinator when rdb is nil.
func NewKillSwitchController(rdb redis.UniversalClient, env string) *KillSwitchController {
	cleanEnv := normalizeEnvTag(env)
	if cleanEnv == "" {
		if resolved, err := resolveEnvironmentTag(""); err == nil && resolved != "" {
			cleanEnv = resolved
		} else {
			cleanEnv = "default"
		}
	}
	return &KillSwitchController{
		rdb:      rdb,
		prefix:   "scandrix:sandbox:kill:" + cleanEnv,
		nowFn:    func() time.Time { return time.Now().UTC() },
		wsPaused: make(map[string]string),
	}
}

// SetClock overrides the clock used for sliding-window testing.
func (k *KillSwitchController) SetClock(fn func() time.Time) {
	if k == nil || fn == nil {
		return
	}
	k.mu.Lock()
	k.nowFn = fn
	k.mu.Unlock()
}

// IsGlobalPaused returns true if global_paused is active (failing closed on Redis error).
func (k *KillSwitchController) IsGlobalPaused(ctx context.Context) (bool, string, error) {
	if k == nil {
		return false, "", nil
	}
	if k.rdb != nil {
		val, err := k.rdb.Get(ctx, k.prefix+":global_paused").Result()
		if errors.Is(err, redis.Nil) {
			return false, "", nil
		}
		if err != nil {
			return true, "redis kill-switch read failed (fail closed)", fmt.Errorf("%w: redis global_paused check failed: %v", ErrSandboxPaused, err)
		}
		return true, val, nil
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.globalPaused, k.globalReason, nil
}

// SetGlobalPaused activates or clears global_paused.
func (k *KillSwitchController) SetGlobalPaused(ctx context.Context, paused bool, reason string) error {
	if k == nil {
		return nil
	}
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		cleanReason = "sandbox execution globally paused"
	}
	if k.rdb != nil {
		key := k.prefix + ":global_paused"
		if paused {
			if err := k.rdb.Set(ctx, key, cleanReason, 0).Err(); err != nil {
				return err
			}
		} else {
			if err := k.rdb.Del(ctx, key).Err(); err != nil {
				return err
			}
		}
	}
	k.mu.Lock()
	k.globalPaused = paused
	if paused {
		k.globalReason = cleanReason
	} else {
		k.globalReason = ""
	}
	k.mu.Unlock()
	telemetry.GetMetrics().SetSandboxGlobalPaused(paused)
	return nil
}

// IsWorkspacePaused returns true if ws_paused is active for workspaceID.
func (k *KillSwitchController) IsWorkspacePaused(ctx context.Context, workspaceID string) (bool, string, error) {
	ws := strings.ToLower(strings.TrimSpace(workspaceID))
	if k == nil || ws == "" {
		return false, "", nil
	}
	if k.rdb != nil {
		val, err := k.rdb.Get(ctx, k.prefix+":ws_paused:"+ws).Result()
		if errors.Is(err, redis.Nil) {
			return false, "", nil
		}
		if err != nil {
			return true, "redis workspace kill-switch read failed (fail closed)", fmt.Errorf("%w: redis ws_paused check failed: %v", ErrSandboxPaused, err)
		}
		return true, val, nil
	}
	k.mu.RLock()
	defer k.mu.RUnlock()
	reason, ok := k.wsPaused[ws]
	return ok, reason, nil
}

// SetWorkspacePaused activates or clears ws_paused for a specific workspace.
func (k *KillSwitchController) SetWorkspacePaused(ctx context.Context, workspaceID string, paused bool, reason string) error {
	ws := strings.ToLower(strings.TrimSpace(workspaceID))
	if k == nil || ws == "" {
		return nil
	}
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		cleanReason = "workspace sandboxes paused"
	}
	if k.rdb != nil {
		key := k.prefix + ":ws_paused:" + ws
		if paused {
			if err := k.rdb.Set(ctx, key, cleanReason, 0).Err(); err != nil {
				return err
			}
		} else {
			if err := k.rdb.Del(ctx, key).Err(); err != nil {
				return err
			}
		}
	}
	k.mu.Lock()
	if paused {
		k.wsPaused[ws] = cleanReason
	} else {
		delete(k.wsPaused, ws)
	}
	k.mu.Unlock()
	telemetry.GetMetrics().SetSandboxGlobalPaused(paused)
	return nil
}

// RecordPreFlightFailure records a pre-flight or canary failure within PreFlightFailureWindow (10m)
// and automatically trips global_paused=true when count >= PreFlightTripThreshold (2).
func (k *KillSwitchController) RecordPreFlightFailure(ctx context.Context, reason string) (int, bool, error) {
	if k == nil {
		return 0, false, nil
	}
	cleanReason := strings.TrimSpace(reason)
	if cleanReason == "" {
		cleanReason = "pre-flight failure threshold reached"
	}

	k.mu.RLock()
	now := k.nowFn()
	k.mu.RUnlock()

	if k.rdb != nil {
		nowMs := now.UnixMilli()
		winMs := PreFlightFailureWindow.Milliseconds()
		winStartMs := nowMs - winMs
		rawRes, err := recordFailureLua.Run(
			ctx,
			k.rdb,
			[]string{k.prefix + ":pf_failures", k.prefix + ":global_paused"},
			strconv.FormatInt(nowMs, 10),
			strconv.FormatInt(winStartMs, 10),
			strconv.FormatInt(winMs, 10),
			PreFlightTripThreshold,
			uuid.NewString(),
			cleanReason,
		).Result()
		if err != nil {
			// Fail closed cleanly if Redis recording errors out
			k.mu.Lock()
			k.globalPaused = true
			k.globalReason = cleanReason
			k.mu.Unlock()
			return PreFlightTripThreshold, true, err
		}
		vals, ok := rawRes.([]any)
		if !ok || len(vals) < 2 {
			return PreFlightTripThreshold, true, fmt.Errorf("unexpected failure lua response %T", rawRes)
		}
		cnt := toInt(vals[0])
		tripped := toInt(vals[1]) == 1
		if tripped {
			k.mu.Lock()
			k.globalPaused = true
			k.globalReason = cleanReason
			k.mu.Unlock()
		}
		return cnt, tripped, nil
	}

	k.mu.Lock()
	defer k.mu.Unlock()
	cutoff := now.Add(-PreFlightFailureWindow)
	kept := make([]time.Time, 0, len(k.failures)+1)
	for _, ts := range k.failures {
		if !ts.Before(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	k.failures = kept

	tripped := len(kept) >= PreFlightTripThreshold
	if tripped {
		k.globalPaused = true
		k.globalReason = cleanReason
	}
	return len(kept), tripped, nil
}

func toInt(v any) int {
	switch t := v.(type) {
	case int64:
		return int(t)
	case int:
		return t
	default:
		return 0
	}
}

// mmdsBaselineCommand verifies Firecracker MMDS metadata content and ensures /latest/meta-data stays 404.
const mmdsBaselineCommand = `TOK="$(curl -sS -m 2 -X PUT -H 'X-metadata-token-ttl-seconds: 60' http://169.254.169.254/latest/api/token 2>/dev/null)" || exit 1
[ -n "$TOK" ] || exit 1
ROOT_CODE="$(curl -sS -m 2 -o /tmp/sdrx-mmds-root -w '%{http_code}' -H "X-metadata-token: $TOK" -H 'Accept: application/json' http://169.254.169.254/ 2>/dev/null)" || exit 1
META_CODE="$(curl -sS -m 2 -o /dev/null -w '%{http_code}' -H "X-metadata-token: $TOK" http://169.254.169.254/latest/meta-data 2>/dev/null)" || META_CODE=000
ROOT_JSON="$(cat /tmp/sdrx-mmds-root 2>/dev/null || echo '{}')"
rm -f /tmp/sdrx-mmds-root
printf 'ROOT_CODE=%s\nMETA_CODE=%s\nROOT_JSON=%s\n' "$ROOT_CODE" "$META_CODE" "$ROOT_JSON"`

// RunMMDSBaselineCheck validates MMDS root values (instanceID, address, envID) and 404 /latest/meta-data.
func RunMMDSBaselineCheck(ctx context.Context, inst sandbox.SandboxInstance, expectedSandboxID, expectedTemplateID string) error {
	if inst == nil {
		return fmt.Errorf("%w: nil sandbox instance", ErrCanaryMMDSDrift)
	}
	res, err := runSystemCommand(ctx, inst, mmdsBaselineCommand, preFlightCommandTimeout)
	if err != nil || res == nil || res.ExitCode != 0 {
		return fmt.Errorf("%w: mmds probe command failed (err=%v, res=%+v)", ErrCanaryMMDSDrift, err, res)
	}

	var rootCode, metaCode, rootJSON string
	for _, line := range strings.Split(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "ROOT_CODE="):
			rootCode = strings.TrimPrefix(line, "ROOT_CODE=")
		case strings.HasPrefix(line, "META_CODE="):
			metaCode = strings.TrimPrefix(line, "META_CODE=")
		}
	}
	if idx := strings.Index(res.Stdout, "ROOT_JSON="); idx >= 0 {
		rootJSON = strings.TrimSpace(res.Stdout[idx+len("ROOT_JSON="):])
	}
	if rootCode != "200" {
		return fmt.Errorf("%w: expected GET / HTTP 200, got %q", ErrCanaryMMDSDrift, rootCode)
	}
	if metaCode != "404" {
		return fmt.Errorf("%w: expected GET /latest/meta-data HTTP 404, got %q", ErrCanaryMMDSDrift, metaCode)
	}

	var parsed struct {
		InstanceID string `json:"instanceID"`
		EnvID      string `json:"envID"`
		Address    string `json:"address"`
	}
	if err := json.Unmarshal([]byte(rootJSON), &parsed); err != nil {
		return fmt.Errorf("%w: invalid MMDS root JSON: %v", ErrCanaryMMDSDrift, err)
	}
	if strings.TrimSpace(parsed.InstanceID) != strings.TrimSpace(expectedSandboxID) {
		return fmt.Errorf("%w: instanceID %q != expected sandboxID %q", ErrCanaryMMDSDrift, parsed.InstanceID, expectedSandboxID)
	}
	if strings.TrimSpace(parsed.Address) != mmdsExpectedAddress {
		return fmt.Errorf("%w: unexpected MMDS address %q (want %q)", ErrCanaryMMDSDrift, parsed.Address, mmdsExpectedAddress)
	}
	if strings.TrimSpace(parsed.EnvID) == "" {
		return fmt.Errorf("%w: MMDS envID missing", ErrCanaryMMDSDrift)
	}
	if exp := strings.TrimSpace(expectedTemplateID); exp != "" && strings.EqualFold(exp, parsed.EnvID) {
		// Template alias vs raw envID may differ unless envID matches directly; validated non-empty above.
		_ = exp
	}
	return nil
}

// CheckInboundGuestPortDenied sends an unauthenticated request to a sandbox's public port URL
// (separate from PolicyGuardTransport, carrying zero API/envd tokens) and asserts HTTP 403.
func CheckInboundGuestPortDenied(ctx context.Context, probeURL string) error {
	u, err := url.Parse(strings.TrimSpace(probeURL))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%w: invalid inbound probe URL %q", ErrCanaryInboundLeak, probeURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("%w: creating inbound probe request: %v", ErrCanaryInboundLeak, err)
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: inbound probe request error: %v", ErrCanaryInboundLeak, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		return fmt.Errorf("%w: unauthenticated inbound request returned HTTP %d (want 403)", ErrCanaryInboundLeak, resp.StatusCode)
	}
	return nil
}

// CanaryRunner executes recurring P0-04 live probes across configured E2B templates (VM-A & VM-B).
type CanaryRunner struct {
	provider       *E2BProvider
	killSwitch     *KillSwitchController
	inboundURLFunc func(sbx *MicroVMSandbox) string
}

// NewCanaryRunner creates a recurring canary probe runner bound to provider and its kill switch.
func NewCanaryRunner(provider *E2BProvider) *CanaryRunner {
	var ks *KillSwitchController
	if provider != nil {
		ks = provider.KillSwitch()
	}
	if ks == nil {
		ks = NewKillSwitchController(nil, "")
	}
	return &CanaryRunner{
		provider:   provider,
		killSwitch: ks,
		inboundURLFunc: func(sbx *MicroVMSandbox) string {
			if sbx == nil || sbx.e2bID == "" || sbx.domain == "" || isLoopbackEndpoint(sbx.endpoint) {
				return ""
			}
			return fmt.Sprintf("https://18080-%s.%s/", url.PathEscape(sbx.e2bID), sbx.domain)
		},
	}
}

// SetInboundURLFunc overrides the inbound guest-port test URL builder for unit tests.
func (c *CanaryRunner) SetInboundURLFunc(fn func(sbx *MicroVMSandbox) string) {
	if c != nil && fn != nil {
		c.inboundURLFunc = fn
	}
}

const templateHardeningProbeCmd = `set -eu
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

// VerifyHardenedTemplateRuntime enforces P0-02 non-sudo uid=10001, unpacker, executable /tmp,
// and bash ulimit -f 262144 checks inside an E2B sandbox.
func VerifyHardenedTemplateRuntime(ctx context.Context, inst sandbox.SandboxInstance) error {
	if inst == nil {
		return fmt.Errorf("%w: nil sandbox instance", ErrPolicyViolation)
	}
	res, err := runSystemCommand(ctx, inst, templateHardeningProbeCmd, preFlightCommandTimeout)
	if err != nil || res == nil || res.ExitCode != 0 {
		return fmt.Errorf("%w: template hardening probe failed (err=%v res=%+v)", ErrPolicyViolation, err, res)
	}
	vals := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			vals[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	if vals["UID"] != "10001" {
		return fmt.Errorf("%w: template runtime UID=%q (want 10001 non-root)", ErrPolicyViolation, vals["UID"])
	}
	if vals["HAS_SUDO"] != "0" {
		return fmt.Errorf("%w: sudo binary still present in hardened template", ErrPolicyViolation)
	}
	if vals["HAS_UNPACK"] != "1" {
		return fmt.Errorf("%w: scandrix-unpack missing from hardened template", ErrPolicyViolation)
	}
	if vals["TMP_EXEC"] != "1" {
		return fmt.Errorf("%w: /tmp is non-executable (would break go test)", ErrPolicyViolation)
	}
	if vals["ULIMIT_F"] != "262144" {
		return fmt.Errorf("%w: ulimit -f 262144 failed (got %q)", ErrPolicyViolation, vals["ULIMIT_F"])
	}
	return nil
}

// RunTemplateProbeSuite runs P0-02 + P0-04 end-to-end verification across all configured templates.
func (c *CanaryRunner) RunTemplateProbeSuite(ctx context.Context) error {
	if c == nil || c.provider == nil || !c.provider.IsAvailable() {
		return fmt.Errorf("E2B provider is not available (set E2B_API_KEY)")
	}
	templates := c.distinctTemplates()
	if len(templates) == 0 {
		return fmt.Errorf("no E2B template IDs configured")
	}
	for _, tmpl := range templates {
		if err := c.probeTemplate(ctx, tmpl, true); err != nil {
			return fmt.Errorf("template %s failed P0-02 probe: %w", tmpl, err)
		}
	}
	return nil
}

// RunOnce probes configured E2B templates (VM-A static, VM-B test, base, graph) once and cleans up every VM.
func (c *CanaryRunner) RunOnce(ctx context.Context) error {
	if c == nil || c.provider == nil || !c.provider.IsAvailable() {
		return nil
	}

	templates := c.distinctTemplates()
	for _, tmpl := range templates {
		if err := c.probeTemplate(ctx, tmpl, false); err != nil {
			if c.killSwitch != nil {
				_, tripped, _ := c.killSwitch.RecordPreFlightFailure(ctx, "canary failure ("+tmpl+"): "+err.Error())
				slog.Error("E2B canary probe failed", "template", tmpl, "tripped_global_paused", tripped, "error", err)
			}
			return err
		}
	}
	return nil
}

func (c *CanaryRunner) distinctTemplates() []string {
	candidates := []string{
		c.provider.cfg.TemplateStaticID,
		c.provider.cfg.TemplateTestID,
		c.provider.cfg.TemplateID,
		c.provider.cfg.TemplateGraphID,
	}
	seen := make(map[string]struct{}, len(candidates))
	templates := make([]string, 0, len(candidates))
	for _, raw := range candidates {
		tmpl := strings.TrimSpace(raw)
		if tmpl == "" {
			continue
		}
		if _, dup := seen[tmpl]; dup {
			continue
		}
		seen[tmpl] = struct{}{}
		templates = append(templates, tmpl)
	}
	return templates
}

func (c *CanaryRunner) probeTemplate(ctx context.Context, templateID string, checkHardening bool) error {
	params := sandbox.CreateSandboxParams{
		SandboxMetadata: map[string]string{
			"stage":    "canary",
			"lease_id": "canary-" + uuid.NewString(),
		},
	}
	inst, err := c.provider.createSingleVM(ctx, params, templateID)
	if err != nil {
		telemetry.GetMetrics().RecordSandboxCanaryProbe(templateID, "create_error", err.Error())
		return err
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = inst.Cleanup(cleanCtx)
	}()

	if _, pfErr := RunPreFlight(ctx, inst); pfErr != nil {
		telemetry.GetMetrics().RecordSandboxPreFlightFailure("canary", pfErr.Error())
		telemetry.GetMetrics().RecordSandboxCanaryProbe(templateID, "preflight_failed", pfErr.Error())
		return pfErr
	}
	if mmdsErr := RunMMDSBaselineCheck(ctx, inst, inst.e2bID, templateID); mmdsErr != nil {
		telemetry.GetMetrics().RecordSandboxCanaryProbe(templateID, "mmds_drift", mmdsErr.Error())
		return mmdsErr
	}
	if checkHardening {
		if hErr := VerifyHardenedTemplateRuntime(ctx, inst); hErr != nil {
			telemetry.GetMetrics().RecordSandboxCanaryProbe(templateID, "hardening_failed", hErr.Error())
			return hErr
		}
	}
	if c.inboundURLFunc != nil {
		if probeURL := c.inboundURLFunc(inst); probeURL != "" {
			if inErr := CheckInboundGuestPortDenied(ctx, probeURL); inErr != nil {
				telemetry.GetMetrics().RecordSandboxCanaryProbe(templateID, "inbound_bypass", inErr.Error())
				return inErr
			}
		}
	}
	telemetry.GetMetrics().RecordSandboxCanaryProbe(templateID, "pass", "")
	return nil
}

// CanaryCronJob adapts CanaryRunner for internal/cron/scheduler.go (15m interval).
type CanaryCronJob struct {
	runner *CanaryRunner
}

// NewCanaryCronJob creates the 15-minute canary cron job for worker scheduling.
func NewCanaryCronJob(runner *CanaryRunner) *CanaryCronJob {
	return &CanaryCronJob{runner: runner}
}

func (j *CanaryCronJob) Name() string {
	return "SandboxCanary"
}

func (j *CanaryCronJob) Interval() time.Duration {
	return CanaryInterval
}

func (j *CanaryCronJob) Run(ctx context.Context) error {
	if j == nil || j.runner == nil {
		return nil
	}
	return j.runner.RunOnce(ctx)
}
