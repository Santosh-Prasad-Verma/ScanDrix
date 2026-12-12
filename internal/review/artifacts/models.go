package artifacts

import (
	"time"

	"github.com/google/uuid"
)

// ArtifactKind identifies an on-demand or pipeline-generated PR review artifact.
type ArtifactKind string

const (
	KindSequenceDiagram ArtifactKind = "sequence_diagram"
	KindUnitTest        ArtifactKind = "unit_test"
	KindDocstring       ArtifactKind = "docstring"
	KindWalkthrough     ArtifactKind = "walkthrough"
)

// ReviewArtifact captures one persisted review artifact generated for a PR commit.
type ReviewArtifact struct {
	ID              uuid.UUID    `json:"id"`
	WorkspaceID     uuid.UUID    `json:"workspaceId"`
	RepositoryID    string       `json:"repositoryId"`
	PullNumber      int          `json:"pullNumber"`
	HeadSHA         string       `json:"headSha"`
	Kind            ArtifactKind `json:"kind"`
	TargetPath      string       `json:"targetPath"`
	Content         string       `json:"content"`
	SandboxVerified bool         `json:"sandboxVerified"`
	CreatedAt       time.Time    `json:"createdAt"`
}

// PRReviewScores holds derived review metrics using explicit nil pointers and unavailable
// reasons whenever source signals are absent rather than substituting constants or zeros.
type PRReviewScores struct {
	EffortScore       *int     `json:"effortScore"`
	MergeRiskScore    *int     `json:"mergeRiskScore"`
	DocstringCoverage *float64 `json:"docstringCoverage"`
	Unavailable       []string `json:"unavailable,omitempty"`
}
