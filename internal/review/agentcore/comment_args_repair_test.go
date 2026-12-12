// Copyright (c) ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package agentcore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/agentharness/contracts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRepairedSuggestions(t *testing.T) {
	// 1. Valid JSON stringified array recovers cleanly
	validStr := `[{"relevantFile":"auth.go","suggestionContent":"Check token expiry","existingCode":"parse(tok)","improvedCode":"parseAndVerify(tok)","severity":"high"}]`
	got, info := parseRepairedSuggestions(validStr)
	require.NotNil(t, info)
	require.Len(t, got, 1)
	assert.Equal(t, "auth.go", got[0].RelevantFile)

	// 2. Unescaped prose quotes, bare newline, and invalid backslash (\d) recover cleanly
	malformed := "[{\"relevantFile\":\"regex.go\",\"suggestionContent\":\"Use \\d+ safely\nwithout \"evil\" backtracking\",\"existingCode\":\"re := compile(x)\",\"improvedCode\":\"re := compileSafe(x)\"}]"
	got, info = parseRepairedSuggestions(malformed)
	require.NotNil(t, info)
	require.Len(t, got, 1)
	assert.Greater(t, info.EscapedChars, 0)
	assert.Contains(t, got[0].SuggestionContent, `"evil"`)
	assert.Contains(t, got[0].SuggestionContent, `\d+`)

	// 3. Unknown field in direct or repaired payloads is rejected
	unknownField := `[{"relevantFile":"a.go","suggestionContent":"bad \"x\": 1","unexpectedKey":"val"}]`
	got, info = parseRepairedSuggestions(unknownField)
	assert.Nil(t, info)
	assert.Empty(t, got)

	malformedUnknownField := `[{"relevantFile":"a.go","suggestionContent":"bad "quote"","unexpectedKey":"val"}]`
	got, info = parseRepairedSuggestions(malformedUnknownField)
	assert.Nil(t, info)
	assert.Empty(t, got)

	// 4. Odd double quotes suggesting truncation is rejected
	oddQuotes := "[{\"relevantFile\":\"a.go\",\"suggestionContent\":\"missing closing \"quote\",\"existingCode\":\"a\",\"improvedCode\":\"b\"}]"
	got, info = parseRepairedSuggestions(oddQuotes)
	assert.Nil(t, info)
	assert.Empty(t, got)
}

func TestExtractFindings_RecoversSerializedSuggestionsString(t *testing.T) {
	malformed := "[{\"relevantFile\":\"db.go\",\"suggestionContent\":\"Query is \"unparameterized\" here\",\"existingCode\":\"db.Exec(q)\",\"improvedCode\":\"db.Exec(q, id)\",\"severity\":\"critical\"}]"
	state := &contracts.RunState{
		Artifacts: []contracts.Artifact{
			{
				Type: FinderDoneTool,
				Payload: map[string]any{
					"reasoning":   "Found SQLi",
					"suggestions": malformed,
				},
			},
		},
	}
	reasoning, sugg := ExtractFindings(state)
	assert.Equal(t, "Found SQLi", reasoning)
	require.Len(t, sugg, 1)
	assert.Equal(t, "db.go", sugg[0].RelevantFile)
	assert.Equal(t, "critical", sugg[0].Severity)
}

type stubMissingDiffFS struct{}

func (s *stubMissingDiffFS) ReadFile(context.Context, string, int, int) (string, error) {
	return "", nil
}
func (s *stubMissingDiffFS) ListDir(context.Context, string) ([]string, error) {
	return nil, nil
}
func (s *stubMissingDiffFS) Grep(context.Context, string, string) (string, error) {
	return "", nil
}
func (s *stubMissingDiffFS) GetCallers(context.Context, string, string) (string, error) {
	return "", nil
}
func (s *stubMissingDiffFS) GitDiff(_ context.Context, path string) (string, error) {
	return "", errors.New("file not in PR diff: " + path)
}

func TestGitDiffTool_MissingPathReturnsSelfCorrectingHints(t *testing.T) {
	changed := []string{
		"z.go", "a.go", "b.go", "c.go", "d.go", "e.go",
		"f.go", "g.go", "h.go", "i.go", "j.go", "k.go",
	}
	reg, _ := BuildFinderToolRegistry(FinderToolRegistryOptions{
		FS:           &stubMissingDiffFS{},
		ChangedFiles: changed,
	})
	diffTool, ok := reg.Get("gitDiff")
	require.True(t, ok)

	res, err := diffTool.Execute(contracts.ToolContext{Context: context.Background()}, map[string]any{"path": "missing.go"})
	require.NoError(t, err)
	assert.True(t, res.IsError)
	assert.Contains(t, res.Output, "Available changed files in this PR:")
	assert.Contains(t, res.Output, "a.go")
	assert.Contains(t, res.Output, "(+ 2 more)")
	assert.True(t, strings.Contains(res.Output, "readFile"))
}
