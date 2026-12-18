package environments

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/sandbox/contracts"
)

// PortProbe describes a TCP or HTTP port readiness probe inside a restored sandbox environment.
type PortProbe struct {
	Name     string `json:"name"`
	Host     string `json:"host"`
	Port     int    `json:"port"`
	HTTPPath string `json:"http_path,omitempty"`
}

// EnvironmentSpec defines two-phase (Setup snapshot vs Startup restore) lifecycle parameters.
type EnvironmentSpec struct {
	ID                  uuid.UUID       `json:"id"`
	WorkspaceID         uuid.UUID       `json:"workspace_id"`
	RepositoryID        *uuid.UUID      `json:"repository_id,omitempty"`
	Name                string          `json:"name"`
	Provider            string          `json:"provider"`
	BaseBranch          string          `json:"base_branch"`
	SetupCommands       []string        `json:"setup_commands"`
	StartupCommands     []string        `json:"startup_commands"`
	SnapshotID          string          `json:"snapshot_id"`
	SnapshotHash        string          `json:"snapshot_hash"`
	SnapshotStatus      string          `json:"snapshot_status"`
	Ports               []PortProbe     `json:"ports"`
	ReadinessTimeoutSec int             `json:"readiness_timeout_sec"`
	StartupInstructions string          `json:"startup_instructions,omitempty"`
	HealthChecksJSON    json.RawMessage `json:"health_checks_json,omitempty"`
	EnvVarsPlainJSON    json.RawMessage `json:"env_vars_plain_json,omitempty"`
	EnvSecretsEnc       []byte          `json:"-"`
	LastErrorSummary    string          `json:"last_error_summary,omitempty"`
	UpdatedBy           *uuid.UUID      `json:"updated_by,omitempty"`
}

// NeedsSetupSnapshot returns true when no up-to-date ready snapshot exists for SetupCommands + BaseBranch.
func (s EnvironmentSpec) NeedsSetupSnapshot() bool {
	return strings.TrimSpace(s.SnapshotID) == "" ||
		s.SnapshotStatus != "ready" ||
		s.SnapshotHash != ComputeSetupHash(s.BaseBranch, s.SetupCommands)
}

// ComputeSetupHash computes a deterministic hash over BaseBranch and SetupCommands to trigger snapshot rebuilds on change.
func ComputeSetupHash(baseBranch string, setupCommands []string) string {
	raw, _ := json.Marshal(struct {
		BaseBranch string   `json:"base_branch"`
		Commands   []string `json:"commands"`
	}{BaseBranch: baseBranch, Commands: setupCommands})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// EnsureEnvironmentResult summarizes setup/startup execution and port readiness verification.
type EnsureEnvironmentResult struct {
	SnapshotID           string `json:"snapshot_id"`
	RestoredFromSnapshot bool   `json:"restored_from_snapshot"`
	SetupRan             bool   `json:"setup_ran"`
	StartupRan           bool   `json:"startup_ran"`
	ReadyPorts           int    `json:"ready_ports"`
}

// LifecycleExecutor abstracts sandbox snapshot restore, command execution, and snapshot capture.
type LifecycleExecutor interface {
	RestoreSnapshot(ctx context.Context, snapshotID string) error
	RunCommand(ctx context.Context, command string, env map[string]string) error
	CaptureSnapshot(ctx context.Context) (string, error)
}

// PortProber is optionally implemented by LifecycleExecutor to execute TCP/HTTP
// readiness probes inside the target sandbox rather than on the worker host.
type PortProber interface {
	ProbePortsInSandbox(ctx context.Context, ports []PortProbe, timeout time.Duration) error
}

// Store persists environment definitions and built snapshot metadata.
type Store interface {
	SaveSnapshotState(ctx context.Context, spec EnvironmentSpec) error
}

// Manager orchestrates two-phase Setup snapshot builds, 1-2s Startup snapshot restores, and multi-port probes.
type Manager struct {
	store Store
}

// NewManager creates a coding environment lifecycle manager.
func NewManager(store Store) *Manager {
	return &Manager{store: store}
}

// EnsureReady executes Setup once when missing/stale or fast-restores from SnapshotID, runs Startup commands, and probes ports.
func (m *Manager) EnsureReady(
	ctx context.Context,
	spec EnvironmentSpec,
	exec LifecycleExecutor,
	sandboxEnv map[string]string,
) (EnsureEnvironmentResult, error) {
	if exec == nil {
		return EnsureEnvironmentResult{}, errors.New("lifecycle executor is required")
	}

	var out EnsureEnvironmentResult
	expectedHash := ComputeSetupHash(spec.BaseBranch, spec.SetupCommands)
	runSetup := spec.NeedsSetupSnapshot()

	if !runSetup {
		if err := exec.RestoreSnapshot(ctx, spec.SnapshotID); err != nil {
			if errors.Is(err, contracts.ErrSnapshotNotFound) || errors.Is(err, contracts.ErrSnapshotUnsupported) {
				runSetup = true
			} else {
				return out, fmt.Errorf("restore snapshot %q failed: %w", spec.SnapshotID, err)
			}
		} else {
			out.RestoredFromSnapshot = true
			out.SnapshotID = spec.SnapshotID
		}
	}

	if runSetup {
		for _, cmd := range spec.SetupCommands {
			if strings.TrimSpace(cmd) == "" {
				continue
			}
			if err := exec.RunCommand(ctx, cmd, sandboxEnv); err != nil {
				spec.SnapshotStatus = "failed"
				if m.store != nil {
					_ = m.store.SaveSnapshotState(ctx, spec)
				}
				return out, fmt.Errorf("setup command %q failed: %w", cmd, err)
			}
		}
		snapID, err := exec.CaptureSnapshot(ctx)
		if errors.Is(err, contracts.ErrSnapshotUnsupported) {
			// Clean setup-cache fallback when provider/executor does not support pause/snapshot.
			spec.SnapshotID = ""
			spec.SnapshotHash = ""
			spec.SnapshotStatus = "pending"
			out.SetupRan = true
			out.SnapshotID = ""
			if m.store != nil {
				_ = m.store.SaveSnapshotState(ctx, spec)
			}
		} else if err != nil {
			spec.SnapshotStatus = "failed"
			if m.store != nil {
				_ = m.store.SaveSnapshotState(ctx, spec)
			}
			return out, fmt.Errorf("capture snapshot failed: %w", err)
		} else {
			spec.SnapshotID = snapID
			spec.SnapshotHash = expectedHash
			spec.SnapshotStatus = "ready"
			out.SetupRan = true
			out.SnapshotID = snapID
			if m.store != nil {
				if err := m.store.SaveSnapshotState(ctx, spec); err != nil {
					return out, fmt.Errorf("persist snapshot state: %w", err)
				}
			}
		}
	}

	for _, cmd := range spec.StartupCommands {
		if strings.TrimSpace(cmd) == "" {
			continue
		}
		if err := exec.RunCommand(ctx, cmd, sandboxEnv); err != nil {
			return out, fmt.Errorf("startup command %q failed: %w", cmd, err)
		}
		out.StartupRan = true
	}

	timeout := time.Duration(spec.ReadinessTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if prober, ok := exec.(PortProber); ok {
		if err := prober.ProbePortsInSandbox(ctx, spec.Ports, timeout); err != nil {
			return out, err
		}
	} else {
		if err := WaitForPortsReady(ctx, spec.Ports, timeout); err != nil {
			return out, err
		}
	}
	out.ReadyPorts = len(spec.Ports)
	return out, nil
}

var validProbeHostRE = regexp.MustCompile(`^[a-zA-Z0-9._:-]+$`)

func validateAndNormalizeProbe(p PortProbe) (PortProbe, error) {
	if p.Port < 1 || p.Port > 65535 {
		return PortProbe{}, fmt.Errorf("invalid probe port %d: must be between 1 and 65535", p.Port)
	}
	host := strings.TrimSpace(p.Host)
	if host == "" {
		host = "127.0.0.1"
	}
	if strings.HasPrefix(host, "-") || !validProbeHostRE.MatchString(host) {
		return PortProbe{}, fmt.Errorf("invalid probe host %q", p.Host)
	}
	p.Host = host

	rawPath := strings.TrimSpace(p.HTTPPath)
	if rawPath != "" {
		for i := 0; i < len(rawPath); i++ {
			b := rawPath[i]
			if b <= 0x20 || b >= 0x7f || strings.ContainsRune("'\"`$;\\&|<>(){}", rune(b)) {
				return PortProbe{}, fmt.Errorf("invalid probe http_path %q", p.HTTPPath)
			}
		}
		p.HTTPPath = "/" + strings.TrimLeft(rawPath, "/")
	} else {
		p.HTTPPath = ""
	}
	return p, nil
}

// WaitForPortsInSandbox validates PortProbe targets and polls TCP/HTTP readiness inside the sandbox
// via runCmd so remote E2B microVM localhost ports are probed in-VM rather than on the worker host.
func WaitForPortsInSandbox(
	ctx context.Context,
	runCmd func(ctx context.Context, cmd string, env map[string]string) error,
	ports []PortProbe,
	timeout time.Duration,
) error {
	if len(ports) == 0 {
		return nil
	}
	if runCmd == nil {
		return errors.New("sandbox command runner is required for in-sandbox port probing")
	}

	normalized := make([]PortProbe, 0, len(ports))
	for _, p := range ports {
		np, err := validateAndNormalizeProbe(p)
		if err != nil {
			return err
		}
		normalized = append(normalized, np)
	}

	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	deadlineSec := int(timeout.Seconds())
	if deadlineSec < 1 {
		deadlineSec = 1
	}

	var checks strings.Builder
	for _, p := range normalized {
		label := p.Name
		if strings.TrimSpace(label) == "" {
			label = fmt.Sprintf("%s:%d", p.Host, p.Port)
		}
		desc := contracts.ShSingleQuote(fmt.Sprintf("%s (%s:%d)", label, p.Host, p.Port))
		if p.HTTPPath != "" {
			hostPart := p.Host
			if strings.Contains(hostPart, ":") {
				hostPart = "[" + hostPart + "]"
			}
			probeURL := contracts.ShSingleQuote(fmt.Sprintf("http://%s:%d%s", hostPart, p.Port, p.HTTPPath))
			fmt.Fprintf(&checks,
				"  code=$(curl -sS -o /dev/null -w '%%{http_code}' --max-time 2 %s || true)\n"+
					"  if [ -z \"$code\" ] || [ \"$code\" -lt 200 ] || [ \"$code\" -ge 400 ]; then failed=%s; fi\n",
				probeURL, desc,
			)
		} else {
			fmt.Fprintf(&checks,
				"  if ! timeout 1 bash -c 'exec 3<>/dev/tcp/%s/%d' >/dev/null 2>&1; then failed=%s; fi\n",
				p.Host, p.Port, desc,
			)
		}
	}

	script := fmt.Sprintf(
		"deadline=$((SECONDS + %d))\n"+
			"while true; do\n"+
			"  failed=\"\"\n"+
			"%s"+
			"  if [ -z \"$failed\" ]; then exit 0; fi\n"+
			"  if [ \"$SECONDS\" -ge \"$deadline\" ]; then\n"+
			"    echo \"port readiness timed out: $failed\" >&2\n"+
			"    exit 1\n"+
			"  fi\n"+
			"  sleep 0.25\n"+
			"done",
		deadlineSec, checks.String(),
	)

	probeCtx, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
	defer cancel()
	return runCmd(probeCtx, script, nil)
}

// WaitForPortsReady polls every configured TCP / HTTP port concurrently until all succeed or timeout expires.
func WaitForPortsReady(ctx context.Context, ports []PortProbe, timeout time.Duration) error {
	if len(ports) == 0 {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, len(ports))
	httpClient := &http.Client{Timeout: 2 * time.Second}

	for _, p := range ports {
		probe := p
		if probe.Host == "" {
			probe.Host = "127.0.0.1"
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(40 * time.Millisecond)
			defer ticker.Stop()

			addr := fmt.Sprintf("%s:%d", probe.Host, probe.Port)
			for {
				if checkSingleProbe(probeCtx, httpClient, addr, probe) {
					return
				}
				select {
				case <-probeCtx.Done():
					errs <- fmt.Errorf("port %s (%s) readiness timed out: %w", addr, probe.Name, probeCtx.Err())
					return
				case <-ticker.C:
				}
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func checkSingleProbe(ctx context.Context, client *http.Client, addr string, probe PortProbe) bool {
	dialer := &net.Dialer{Timeout: 500 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()

	if strings.TrimSpace(probe.HTTPPath) == "" {
		return true
	}
	path := "/" + strings.TrimLeft(strings.TrimSpace(probe.HTTPPath), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 400
}

// PostgresEnvironmentStore persists coding environment configs and snapshots under FORCE RLS.
type PostgresEnvironmentStore struct {
	db *database.Client
}

// NewPostgresEnvironmentStore creates a Postgres store for `public.coding_environments`.
func NewPostgresEnvironmentStore(db *database.Client) *PostgresEnvironmentStore {
	return &PostgresEnvironmentStore{db: db}
}

// SaveSnapshotState upserts snapshot build metadata in `public.coding_environments`.
func (p *PostgresEnvironmentStore) SaveSnapshotState(ctx context.Context, spec EnvironmentSpec) error {
	if p == nil || p.db == nil || spec.WorkspaceID == uuid.Nil {
		return nil
	}
	setupJSON, _ := json.Marshal(spec.SetupCommands)
	startupJSON, _ := json.Marshal(spec.StartupCommands)
	portsJSON, _ := json.Marshal(spec.Ports)

	var startupInstr *string
	if strings.TrimSpace(spec.StartupInstructions) != "" {
		s := spec.StartupInstructions
		startupInstr = &s
	}
	var healthChecksStr *string
	if len(spec.HealthChecksJSON) > 0 {
		s := string(spec.HealthChecksJSON)
		healthChecksStr = &s
	}
	var envVarsPlainStr *string
	if len(spec.EnvVarsPlainJSON) > 0 {
		s := string(spec.EnvVarsPlainJSON)
		envVarsPlainStr = &s
	}
	var envSecrets []byte
	if len(spec.EnvSecretsEnc) > 0 {
		envSecrets = spec.EnvSecretsEnc
	}
	var lastErr *string
	if strings.TrimSpace(spec.LastErrorSummary) != "" {
		s := spec.LastErrorSummary
		lastErr = &s
	}

	return p.db.ExecWithTenant(ctx, spec.WorkspaceID, func(tx pgx.Tx) error {
		var hasExtendedCols bool
		if qErr := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = 'public' AND table_name = 'coding_environments' AND column_name = 'startup_instructions'
			)
		`).Scan(&hasExtendedCols); qErr != nil {
			return qErr
		}

		if hasExtendedCols {
			_, err := tx.Exec(ctx, `
				INSERT INTO public.coding_environments (
					workspace_id, repository_id, name, provider, base_branch,
					setup_commands, startup_commands, snapshot_id, snapshot_hash,
					snapshot_status, snapshot_built_at, ports, readiness_timeout_sec,
					startup_instructions, health_checks_json, env_vars_plain_json,
					env_secrets_enc, last_error_summary, updated_by, updated_at
				) VALUES (
					$1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8, $9, $10,
					CASE WHEN $10 = 'ready' THEN now() ELSE NULL END, $11::jsonb, $12,
					$13, COALESCE($14::jsonb, '[]'::jsonb), COALESCE($15::jsonb, '{}'::jsonb),
					$16, $17, $18, now()
				)
				ON CONFLICT (workspace_id, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid), name)
				DO UPDATE SET
					setup_commands = EXCLUDED.setup_commands,
					startup_commands = EXCLUDED.startup_commands,
					snapshot_id = EXCLUDED.snapshot_id,
					snapshot_hash = EXCLUDED.snapshot_hash,
					snapshot_status = EXCLUDED.snapshot_status,
					snapshot_built_at = COALESCE(EXCLUDED.snapshot_built_at, public.coding_environments.snapshot_built_at),
					ports = EXCLUDED.ports,
					readiness_timeout_sec = EXCLUDED.readiness_timeout_sec,
					startup_instructions = COALESCE($13, public.coding_environments.startup_instructions),
					health_checks_json = COALESCE($14::jsonb, public.coding_environments.health_checks_json),
					env_vars_plain_json = COALESCE($15::jsonb, public.coding_environments.env_vars_plain_json),
					env_secrets_enc = COALESCE(EXCLUDED.env_secrets_enc, public.coding_environments.env_secrets_enc),
					last_error_summary = COALESCE($17, public.coding_environments.last_error_summary),
					updated_by = COALESCE(EXCLUDED.updated_by, public.coding_environments.updated_by),
					updated_at = now()
			`, spec.WorkspaceID, spec.RepositoryID, spec.Name, spec.Provider, spec.BaseBranch,
				string(setupJSON), string(startupJSON), spec.SnapshotID, spec.SnapshotHash,
				spec.SnapshotStatus, string(portsJSON), maxInt(spec.ReadinessTimeoutSec, 60),
				startupInstr, healthChecksStr, envVarsPlainStr, envSecrets, lastErr, spec.UpdatedBy)
			return err
		}

		_, err := tx.Exec(ctx, `
			INSERT INTO public.coding_environments (
				workspace_id, repository_id, name, provider, base_branch,
				setup_commands, startup_commands, snapshot_id, snapshot_hash,
				snapshot_status, snapshot_built_at, ports, readiness_timeout_sec, updated_at
			) VALUES (
				$1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, $8, $9, $10,
				CASE WHEN $10 = 'ready' THEN now() ELSE NULL END, $11::jsonb, $12, now()
			)
			ON CONFLICT (workspace_id, COALESCE(repository_id, '00000000-0000-0000-0000-000000000000'::uuid), name)
			DO UPDATE SET
				setup_commands = EXCLUDED.setup_commands,
				startup_commands = EXCLUDED.startup_commands,
				snapshot_id = EXCLUDED.snapshot_id,
				snapshot_hash = EXCLUDED.snapshot_hash,
				snapshot_status = EXCLUDED.snapshot_status,
				snapshot_built_at = COALESCE(EXCLUDED.snapshot_built_at, public.coding_environments.snapshot_built_at),
				ports = EXCLUDED.ports,
				readiness_timeout_sec = EXCLUDED.readiness_timeout_sec,
				updated_at = now()
		`, spec.WorkspaceID, spec.RepositoryID, spec.Name, spec.Provider, spec.BaseBranch,
			string(setupJSON), string(startupJSON), spec.SnapshotID, spec.SnapshotHash,
			spec.SnapshotStatus, string(portsJSON), maxInt(spec.ReadinessTimeoutSec, 60))
		return err
	})
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
