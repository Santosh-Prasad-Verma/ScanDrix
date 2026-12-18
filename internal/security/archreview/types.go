package archreview

import (
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/review/diff"
	"github.com/scandrix/backend/internal/review/knowledge"
	"github.com/scandrix/backend/pkg/models"
)

// RiskLevel mirrors PR merge risk severities for security architecture review.
type RiskLevel string

const (
	RiskLow         RiskLevel = "low"
	RiskMedium      RiskLevel = "medium"
	RiskHigh        RiskLevel = "high"
	RiskCritical    RiskLevel = "critical"
	RiskSkipped     RiskLevel = "skipped"
	RiskUnavailable RiskLevel = "unavailable"
)

// MaterialSignal represents one concrete diff hunk trigger detected at Stage 1.
type MaterialSignal struct {
	Category string `json:"category"`
	FilePath string `json:"filePath"`
	Line     int    `json:"line,omitempty"`
	Detail   string `json:"detail"`
}

// TrustBoundary captures an authentication or isolation boundary touched by a PR.
type TrustBoundary struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	BoundaryKind  string   `json:"boundaryKind"`
	AuthMechanism string   `json:"authMechanism"`
	AffectedFiles []string `json:"affectedFiles"`
	Status        string   `json:"status"` // enforced | review_required | gap_detected
}

// DataFlowAsset captures sensitive data sources and sinks touched by the diff.
type DataFlowAsset struct {
	ID          string   `json:"id"`
	Asset       string   `json:"asset"`
	Sensitivity string   `json:"sensitivity"` // restricted | confidential | internal
	SourcePath  string   `json:"sourcePath"`
	SinkPath    string   `json:"sinkPath"`
	Protections []string `json:"protections"`
}

// AttackVectorControl pairs an attack surface vector with existing/missing controls.
type AttackVectorControl struct {
	ID              string    `json:"id"`
	Vector          string    `json:"vector"`
	Severity        RiskLevel `json:"severity"`
	AffectedFiles   []string  `json:"affectedFiles"`
	ExistingControl string    `json:"existingControl"`
	MissingControl  string    `json:"missingControl,omitempty"`
	InstructionHit  string    `json:"instructionHit,omitempty"`
}

// ArchReviewReport persists Stage 1 gate decision, Triad analysis, and Walkthrough card.
type ArchReviewReport struct {
	ID                    uuid.UUID             `json:"id"`
	WorkspaceID           uuid.UUID             `json:"workspaceId"`
	ReviewID              *uuid.UUID            `json:"reviewId,omitempty"`
	RepositoryID          *uuid.UUID            `json:"repositoryId,omitempty"`
	RepoNamespace         string                `json:"repoNamespace"`
	PullNumber            int                   `json:"pullNumber"`
	HeadSHA               string                `json:"headSha"`
	SnapshotHash          string                `json:"snapshotHash"`
	Stage1Triggered       bool                  `json:"stage1Triggered"`
	Stage1Signals         []MaterialSignal      `json:"stage1Signals"`
	SkipReason            string                `json:"skipReason,omitempty"`
	InstructionsText      string                `json:"instructionsText,omitempty"`
	MaxSecurityRisk       RiskLevel             `json:"maxSecurityRisk"`
	TrustBoundaries       []TrustBoundary       `json:"trustBoundaries"`
	DataFlowsAssets       []DataFlowAsset       `json:"dataFlowsAssets"`
	AttackVectorsControls []AttackVectorControl `json:"attackVectorsControls"`
	WalkthroughMarkdown   string                `json:"walkthroughMarkdown"`
	Status                string                `json:"status"` // completed | skipped | unavailable
	CreatedAt             time.Time             `json:"createdAt"`
	UpdatedAt             time.Time             `json:"updatedAt"`
}

// BlastRadiusNode represents a file or entry point node in the PR impact graph.
type BlastRadiusNode struct {
	ID             string   `json:"id"`
	Path           string   `json:"path"`
	Tier           string   `json:"tier"` // direct | tier1 | tier2
	Role           string   `json:"role"` // modified | caller | downstream
	Symbols        []string `json:"symbols,omitempty"`
	SecuritySignal string   `json:"securitySignal,omitempty"`
}

// BlastRadiusEdge connects impacted nodes across call/import/diff boundaries.
type BlastRadiusEdge struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Symbol string `json:"symbol,omitempty"`
	Kind   string `json:"kind"` // call | import | data_flow
}

// BlastRadiusGraph persists the snapshot-pinned PR Blast Radius & Architecture Impact graph.
type BlastRadiusGraph struct {
	ID                   uuid.UUID         `json:"id"`
	WorkspaceID          uuid.UUID         `json:"workspaceId"`
	ReviewID             *uuid.UUID        `json:"reviewId,omitempty"`
	RepositoryID         *uuid.UUID        `json:"repositoryId,omitempty"`
	RepoNamespace        string            `json:"repoNamespace"`
	PullNumber           int               `json:"pullNumber"`
	HeadSHA              string            `json:"headSha"`
	SnapshotHash         string            `json:"snapshotHash"`
	DirectImpactCount    int               `json:"directImpactCount"`
	Tier1DownstreamCount int               `json:"tier1DownstreamCount"`
	Tier2DownstreamCount int               `json:"tier2DownstreamCount"`
	RiskScore            *float64          `json:"riskScore"`
	Nodes                []BlastRadiusNode `json:"nodes"`
	Edges                []BlastRadiusEdge `json:"edges"`
	ImpactSummary        string            `json:"impactSummary"`
	CreatedAt            time.Time         `json:"createdAt"`
	UpdatedAt            time.Time         `json:"updatedAt"`
}

// AnalyzeInput aggregates diff patches, findings, policy instructions, and optional knowledge graph.
type AnalyzeInput struct {
	WorkspaceID              uuid.UUID
	ReviewID                 *uuid.UUID
	RepositoryID             *uuid.UUID
	RepoNamespace            string
	PullNumber               int
	HeadSHA                  string
	Patches                  []*diff.FilePatch
	Findings                 []models.CodeFinding
	SecurityRiskInstructions string
	SymbolIndex              *knowledge.SymbolIndex
	CallGraph                *knowledge.CallGraph
}
