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

type recordingAnalyzerSandbox struct {
	fakeAnalyzerSandbox
	executedCmds []string
}

func (s *recordingAnalyzerSandbox) Run(ctx context.Context, cmd string, env map[string]string, timeout time.Duration) (*contracts.SandboxRunResult, error) {
	s.executedCmds = append(s.executedCmds, cmd)
	return s.fakeAnalyzerSandbox.Run(ctx, cmd, env, timeout)
}

func TestRunSandboxAnalyzers_IgnoresPRHeadConfigsAndRedactsSecrets(t *testing.T) {
	sb := &recordingAnalyzerSandbox{
		fakeAnalyzerSandbox: fakeAnalyzerSandbox{
			available: map[string]bool{
				"semgrep":  true,
				"sg":       true,
				"gitleaks": true,
			},
			outputs: map[string]string{
				"semgrep": `{"results":[{"check_id":"go.sec","path":"main.go","start":{"line":1},"end":{"line":1},"extra":{"message":"Found token glpat-secret1234567890abcd in code","severity":"ERROR"}}]}`,
			},
		},
	}

	report := RunSandboxAnalyzers(context.Background(), sb, uuid.New(), uuid.New(), []string{"main.go"})
	require.Len(t, report.Findings, 1)
	assert.NotContains(t, report.Findings[0].Description, "glpat-secret1234567890abcd")
	assert.Contains(t, report.Findings[0].Description, "[redacted]")

	for _, cmd := range sb.executedCmds {
		if strings.HasPrefix(cmd, "command -v ") {
			continue
		}
		assert.NotContains(t, cmd, "--config=.gitleaks.toml")
		assert.NotContains(t, cmd, "[ -f .gitleaks.toml ]")
		assert.NotContains(t, cmd, "[ -f .semgrep.yml ]")
		assert.NotContains(t, cmd, "[ -f sgconfig.yml ]")
	}
}
