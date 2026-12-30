package analyzers

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAnalyzerSandbox struct {
	available map[string]bool
	outputs   map[string]string
}

func (s *fakeAnalyzerSandbox) GetID() uuid.UUID                         { return uuid.New() }
func (s *fakeAnalyzerSandbox) GetTier() contracts.SandboxTier           { return contracts.TierMicroVM }
func (s *fakeAnalyzerSandbox) GetRepoDir() string                       { return "/repo" }
func (s *fakeAnalyzerSandbox) GetBaseBranch() string                    { return "main" }
func (s *fakeAnalyzerSandbox) RemoteCommands() contracts.RemoteCommands { return nil }
func (s *fakeAnalyzerSandbox) Cleanup(context.Context) error            { return nil }
func (s *fakeAnalyzerSandbox) Destroy(context.Context) error            { return nil }
func (s *fakeAnalyzerSandbox) ReadFile(string) ([]byte, error)          { return nil, nil }
func (s *fakeAnalyzerSandbox) WriteFile(string, []byte) error           { return nil }
func (s *fakeAnalyzerSandbox) RunCommand(context.Context, contracts.CommandRequest) (*contracts.CommandResult, error) {
	return &contracts.CommandResult{ExitCode: 0}, nil
}
func (s *fakeAnalyzerSandbox) Run(_ context.Context, cmd string, env map[string]string, _ time.Duration) (*contracts.SandboxRunResult, error) {
	// Ensure no host secrets are forwarded.
	for k := range env {
		if strings.Contains(strings.ToUpper(k), "KEY") || strings.Contains(strings.ToUpper(k), "SECRET") || strings.Contains(strings.ToUpper(k), "TOKEN") {
			panic("secret env var forwarded into analyzer sandbox: " + k)
		}
	}
	if strings.HasPrefix(cmd, "command -v ") {
		for bin, ok := range s.available {
			if ok && strings.Contains(cmd, "'"+bin+"'") {
				return &contracts.SandboxRunResult{ExitCode: 0}, nil
			}
		}
		return &contracts.SandboxRunResult{ExitCode: 1}, nil
	}
	for prefix, out := range s.outputs {
		if strings.HasPrefix(cmd, prefix) || strings.Contains(cmd, prefix) {
			return &contracts.SandboxRunResult{ExitCode: 0, Stdout: out}, nil
		}
	}
	return &contracts.SandboxRunResult{ExitCode: 0}, nil
}

func TestRunSandboxAnalyzers_ParsesStructuredAndSkipsMissing(t *testing.T) {
	sb := &fakeAnalyzerSandbox{
		available: map[string]bool{
			"semgrep":  true,
			"gitleaks": true,
			"go":       true,
			// sg, ruff, eslint, tsc absent -> gracefully skipped
		},
		outputs: map[string]string{
			"semgrep":  `{"results":[{"check_id":"go.sql.concat","path":"internal/db.go","start":{"line":12},"end":{"line":12},"extra":{"message":"Possible SQL injection","severity":"ERROR"}}]}`,
			"gitleaks": `[{"RuleID":"generic-api-key","Description":"API key","File":"internal/db.go","StartLine":5,"EndLine":5}]`,
			"go vet":   `internal/db.go:20:2: printf call has arguments but no formatting directives`,
		},
	}

	report := RunSandboxAnalyzers(context.Background(), sb, uuid.New(), uuid.New(), []string{"internal/db.go"})
	require.Len(t, report.Findings, 3)
	assert.Contains(t, report.ToolsExecuted, "semgrep")
	assert.Contains(t, report.ToolsExecuted, "gitleaks")
	assert.Contains(t, report.ToolsExecuted, "go-vet")
	assert.Equal(t, "binary_not_installed", report.ToolsSkipped["ast-grep"])

	for _, f := range report.Findings {
		require.NotNil(t, f.Evidence)
		assert.True(t, strings.HasPrefix(f.Evidence.RuleID, "analyzer:"))
		if strings.HasPrefix(f.Evidence.RuleID, "analyzer:semgrep:") || strings.HasPrefix(f.Evidence.RuleID, "analyzer:ast-grep:") {
			assert.Equal(t, "unverified", f.Evidence.VerifierVerdict)
		} else {
			assert.Equal(t, "verified", f.Evidence.VerifierVerdict)
		}
	}
}
