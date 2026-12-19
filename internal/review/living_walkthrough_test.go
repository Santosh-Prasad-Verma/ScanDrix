package review

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeStickyCommentHarness struct {
	nextID   int64
	comments map[int64]string
	created  int
	updated  int
}

func newFakeStickyHarness() *fakeStickyCommentHarness {
	return &fakeStickyCommentHarness{nextID: 100, comments: make(map[int64]string)}
}

func (f *fakeStickyCommentHarness) CreateIssueComment(_ context.Context, _, _ string, _ int, body string) (int64, error) {
	f.nextID++
	id := f.nextID
	f.comments[id] = body
	f.created++
	return id, nil
}

func (f *fakeStickyCommentHarness) UpdateIssueComment(_ context.Context, _, _ string, commentID int64, body string) error {
	f.comments[commentID] = body
	f.updated++
	return nil
}

func (f *fakeStickyCommentHarness) FindStickyIssueComment(_ context.Context, _, _ string, _ int, marker string) (int64, string, error) {
	for id, body := range f.comments {
		if strings.Contains(body, marker) {
			return id, body, nil
		}
	}
	return 0, "", nil
}

func TestValidateMermaidSyntax(t *testing.T) {
	validSeq := `sequenceDiagram
	autonumber
	Client->>API: POST /v1/reviews (payload)
	alt authorized
		API-->>Client: 202 Accepted
	else unauthorized
		API-->>Client: 401 Denied
	end`
	require.NoError(t, ValidateMermaidSyntax(validSeq))

	validFlow := `flowchart LR
	A[PR Webhook] --> B{Risk Gate}
	B -->|Low| C[Auto Approve]`
	require.NoError(t, ValidateMermaidSyntax(validFlow))

	badUnclosed := `sequenceDiagram
	alt missing_end
	A->>B: hello`
	assert.Error(t, ValidateMermaidSyntax(badUnclosed))

	badBracket := `flowchart TD
	A[Unclosed --> B`
	assert.Error(t, ValidateMermaidSyntax(badBracket))

	badScript := `sequenceDiagram
	Note over A: <script>alert(1)</script>`
	assert.Error(t, ValidateMermaidSyntax(badScript))

	fallbackMD, valid := RenderValidatedMermaidBlock(badUnclosed)
	assert.False(t, valid)
	assert.Contains(t, fallbackMD, "Validation Skipped")
}

func TestEnforceWalkthroughByteBudget_PreservesStickyMarkerAndValidTags(t *testing.T) {
	header := stickyProgressMarker + "\n# PR Walkthrough"
	blocks := []string{
		"**Summary:** Security and AST verification completed cleanly.",
		"<details>\n<summary>Huge Table</summary>\n\n" + strings.Repeat("| `pkg/file.go` | modified | 10 | 2 | 12 |\n", 40) + "\n</details>",
	}
	footer := "<sub>Powered by ScanDrix</sub>"

	body, trunc := EnforceWalkthroughByteBudget(header, blocks, footer, 420)
	require.LessOrEqual(t, len(body), 420)
	assert.Greater(t, trunc, 0)
	assert.True(t, strings.HasPrefix(body, stickyProgressMarker))
	assert.Contains(t, body, "Walkthrough truncated deterministically")
}

func TestLivingWalkthroughManager_PreservesStickyCheckboxesAcrossPatches(t *testing.T) {
	ctx := context.Background()
	harness := newFakeStickyHarness()
	mgr := NewLivingWalkthroughManager(nil, nil)

	task := ExecutionTask{
		WorkspaceID:   uuid.New(),
		RepositoryID:  uuid.New(),
		RepoNamespace: "acme/core",
		PullNumber:    42,
		HeadSHA:       "sha-111",
		Provider:      "github",
	}

	cid1, body1, rec1, err := mgr.PublishLivingWalkthrough(
		ctx,
		task,
		harness,
		0,
		stickyProgressMarker+"\n## Walkthrough v1",
		[]string{"Initial diff summary."},
		"<sub>v1</sub>",
		WalkthroughSections{
			SequenceDiagram: "sequenceDiagram\nA->>B: Sync",
		},
	)
	require.NoError(t, err)
	assert.Equal(t, 1, harness.created)
	assert.True(t, rec1.MermaidValid)
	assert.Contains(t, body1, "- [ ] Review all inline findings")

	// Simulate developer checking a box directly on GitHub before pushing a second commit.
	harness.comments[cid1] = strings.Replace(
		harness.comments[cid1],
		"- [ ] Review all inline findings and suggested patches",
		"- [x] Review all inline findings and suggested patches",
		1,
	)

	task.HeadSHA = "sha-222"
	cid2, body2, rec2, err := mgr.PublishLivingWalkthrough(
		ctx,
		task,
		harness,
		0,
		stickyProgressMarker+"\n## Walkthrough v2",
		[]string{"Second commit updated summary."},
		"<sub>v2</sub>",
		WalkthroughSections{
			SequenceDiagram: "sequenceDiagram\nalt unclosed", // broken on v2 -> safely downgraded
		},
	)
	require.NoError(t, err)
	assert.Equal(t, cid1, cid2, "must PATCH single sticky comment in-place without duplicates")
	assert.Equal(t, 1, harness.created)
	assert.Equal(t, 1, harness.updated)
	assert.False(t, rec2.MermaidValid)
	assert.Contains(t, body2, "- [x] Review all inline findings and suggested patches")
	assert.Contains(t, body2, "- [ ] Confirm custom pre-merge checks and security posture")
}
