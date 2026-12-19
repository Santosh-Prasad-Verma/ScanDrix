package artifacts_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/artifacts"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/knowledge"
	"github.com/scandrix/backend/internal/sandbox/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockSandbox struct {
	repoDir  string
	written  map[string][]byte
	exitCode int
}

func (m *mockSandbox) GetID() uuid.UUID                         { return uuid.New() }
func (m *mockSandbox) GetTier() contracts.SandboxTier           { return contracts.TierNull }
func (m *mockSandbox) GetRepoDir() string                       { return m.repoDir }
func (m *mockSandbox) GetBaseBranch() string                    { return "main" }
func (m *mockSandbox) RemoteCommands() contracts.RemoteCommands { return nil }
func (m *mockSandbox) Run(_ context.Context, _ string, _ map[string]string, _ time.Duration) (*contracts.SandboxRunResult, error) {
	return &contracts.SandboxRunResult{ExitCode: m.exitCode}, nil
}
func (m *mockSandbox) ReadFile(_ string) ([]byte, error) { return nil, nil }
func (m *mockSandbox) WriteFile(relPath string, data []byte) error {
	if m.written == nil {
		m.written = make(map[string][]byte)
	}
	m.written[relPath] = data
	return nil
}
func (m *mockSandbox) Cleanup(_ context.Context) error { return nil }
func (m *mockSandbox) RunCommand(_ context.Context, _ contracts.CommandRequest) (*contracts.CommandResult, error) {
	return nil, nil
}
func (m *mockSandbox) Destroy(_ context.Context) error { return nil }

func TestSequenceDiagram_BoundedCallGraphAndSanitizedLabels(t *testing.T) {
	idx := knowledge.NewSymbolIndex()
	idx.AddDefinition(knowledge.SymbolDefinition{
		Name:     "CheckoutHandler",
		Location: knowledge.SymbolLocation{FilePath: "api/checkout.go"},
	})
	cg := knowledge.NewCallGraph()
	cg.AddEdge(knowledge.CallGraphEdge{CallerName: "RouterMain", CalleeName: "CheckoutHandler"})
	cg.AddEdge(knowledge.CallGraphEdge{CallerName: "CheckoutHandler", CalleeName: "ChargeStripe"})
	cg.AddEdge(knowledge.CallGraphEdge{CallerName: "ChargeStripe", CalleeName: "RecordLedger"})

	diag, err := artifacts.GenerateSequenceDiagram([]string{"api/checkout.go"}, idx, cg)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(diag, "sequenceDiagram"))
	assert.Contains(t, diag, "RouterMain")
	assert.Contains(t, diag, "CheckoutHandler")
	assert.Contains(t, diag, "ChargeStripe")
	require.NoError(t, artifacts.ValidateMermaidSequenceDiagram(diag))
}

func TestTestGenerator_PathguardSecretBlockingAndSandboxVerify(t *testing.T) {
	sbPass := &mockSandbox{repoDir: t.TempDir(), exitCode: 0}
	sbFail := &mockSandbox{repoDir: t.TempDir(), exitCode: 1}

	// 1. Path traversal rejected
	_, err := artifacts.BuildAndVerifyTestArtifact(context.Background(), sbPass, artifacts.GeneratedTestInput{
		TargetFilePath: "auth/login.go",
		TestFilePath:   "../../etc/cron.d/pwn_test.go",
	})
	require.Error(t, err)

	// 2. Secret literal rejected
	_, err = artifacts.BuildAndVerifyTestArtifact(context.Background(), sbPass, artifacts.GeneratedTestInput{
		TargetFilePath: "auth/login.go",
		TestContent:    "package auth\nconst k = \"sk-1234567890abcdefghijklmno\"",
	})
	require.Error(t, err)

	// 3. Sandbox pass sets SandboxVerified=true
	okRes, err := artifacts.BuildAndVerifyTestArtifact(context.Background(), sbPass, artifacts.GeneratedTestInput{
		TargetFilePath: "auth/login.go",
		SymbolNames:    []string{"AuthenticateUser"},
	})
	require.NoError(t, err)
	assert.True(t, okRes.SandboxVerified)
	assert.Equal(t, 0, okRes.ExitCode)

	// 4. Sandbox fail marks SandboxVerified=false honestly
	failRes, err := artifacts.BuildAndVerifyTestArtifact(context.Background(), sbFail, artifacts.GeneratedTestInput{
		TargetFilePath: "auth/login.go",
		SymbolNames:    []string{"AuthenticateUser"},
	})
	require.NoError(t, err)
	assert.False(t, failRes.SandboxVerified)
	assert.Equal(t, 1, failRes.ExitCode)
}

func TestAnalyzeDocstringsAndHonestScores(t *testing.T) {
	patches := []*diff.FilePatch{
		{
			NewPath: "pkg/service.go",
			Hunks: []diff.Hunk{
				{
					NewStart: 10,
					Lines: []diff.DiffLine{
						{Type: diff.LineAddition, NewLineNo: 10, Content: "// DocumentedFn has a comment."},
						{Type: diff.LineAddition, NewLineNo: 11, Content: "func DocumentedFn() {}"},
						{Type: diff.LineAddition, NewLineNo: 12, Content: "func UndocumentedFn() {}"},
					},
				},
			},
		},
	}
	res := artifacts.AnalyzeDocstrings(patches)
	require.NotNil(t, res.Coverage)
	assert.Equal(t, 1, res.DocumentedCount)
	assert.Equal(t, 2, res.TotalSymbols)
	assert.InDelta(t, 0.5, *res.Coverage, 0.001)
	require.Len(t, res.Suggestions, 1)
	assert.Equal(t, "UndocumentedFn", res.Suggestions[0].SymbolName)

	// Missing signals return nil + unavailable reasons, never invented constants or zeros
	emptyScores := artifacts.ComputeHonestScores(artifacts.ScoreInput{})
	assert.Nil(t, emptyScores.EffortScore)
	assert.Nil(t, emptyScores.MergeRiskScore)
	assert.Nil(t, emptyScores.DocstringCoverage)
	assert.Contains(t, emptyScores.Unavailable, "effort_score:insufficient_data")
	assert.Contains(t, emptyScores.Unavailable, "docstring_coverage:no_data_source")
}
