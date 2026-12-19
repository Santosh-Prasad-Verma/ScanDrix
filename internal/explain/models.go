package explain

import (
	"time"

	"github.com/google/uuid"
)

// MaxSnapshotsPerPR bounds immutable Explain snapshot retention per PR.
const MaxSnapshotsPerPR = 25

// StaleChatGenerationTTL drives lazy recovery for stuck generating Q&A turns.
const StaleChatGenerationTTL = 10 * time.Minute

// DraftReviewTTL defines the 24-hour expiration for app-held GitLab/Bitbucket drafts.
const DraftReviewTTL = 24 * time.Hour

// EntityState classifies an AST entity across base and head blobs.
type EntityState string

const (
	EntityUnchanged         EntityState = "unchanged"
	EntityMoved             EntityState = "moved"
	EntityMovedAndModified  EntityState = "moved_and_modified"
	EntityModifiedInPlace   EntityState = "modified_in_place"
	EntityAdded             EntityState = "added"
	EntityDeleted           EntityState = "deleted"
)

// TokenOpKind labels intra-entity token diff operations.
type TokenOpKind string

const (
	TokenEqual  TokenOpKind = "equal"
	TokenInsert TokenOpKind = "insert"
	TokenDelete TokenOpKind = "delete"
)

// TokenSpan represents a single token-level highlight within an entity line.
type TokenSpan struct {
	Kind TokenOpKind `json:"kind"`
	Text string      `json:"text"`
}

// SemanticEntity captures a structural code block extracted from base or head source.
type SemanticEntity struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"` // function, method, class, struct, interface, type, component, test, block
	Name          string `json:"name"`
	Signature     string `json:"signature"`
	FilePath      string `json:"filePath"`
	StartLine     int    `json:"startLine"`
	EndLine       int    `json:"endLine"`
	NormHash      string `json:"normHash"`
	RawSource     string `json:"rawSource,omitempty"`
	Tokens        []string `json:"-"`
}

// EntityDiff pairs an old and/or new semantic entity with state & intra-entity token highlights.
type EntityDiff struct {
	EntityID       string       `json:"entityId"`
	Kind           string       `json:"kind"`
	Name           string       `json:"name"`
	Signature      string       `json:"signature"`
	State          EntityState  `json:"state"`
	OldFilePath    string       `json:"oldFilePath,omitempty"`
	NewFilePath    string       `json:"newFilePath,omitempty"`
	OldStartLine   int          `json:"oldStartLine,omitempty"`
	OldEndLine     int          `json:"oldEndLine,omitempty"`
	NewStartLine   int          `json:"newStartLine,omitempty"`
	NewEndLine     int          `json:"newEndLine,omitempty"`
	Similarity     float64      `json:"similarity,omitempty"`
	TokenSpans     []TokenSpan  `json:"tokenSpans,omitempty"`
	OldSource      string       `json:"oldSource,omitempty"`
	NewSource      string       `json:"newSource,omitempty"`
}

// FileSemanticDiff holds semantic diff results (or per-file line fallback) for one file.
type FileSemanticDiff struct {
	FilePath         string       `json:"filePath"`
	OldPath          string       `json:"oldPath,omitempty"`
	Language         string       `json:"language"`
	RichKind         string       `json:"richKind"` // code | prose | svg | image
	FallbackLineDiff bool         `json:"fallbackLineDiff"`
	FallbackReason   string       `json:"fallbackReason,omitempty"`
	WhitespaceOnly   bool         `json:"whitespaceOnly,omitempty"`
	Entities         []EntityDiff `json:"entities"`
	OldContent       string       `json:"oldContent,omitempty"`
	NewContent       string       `json:"newContent,omitempty"`
	Patch            string       `json:"patch,omitempty"`
}

// SnapshotProvenance records how the Change Stack layers were validated/repaired.
type SnapshotProvenance string

const (
	ProvenanceGenerated         SnapshotProvenance = "generated"
	ProvenanceGeneratedRepaired SnapshotProvenance = "generated_repaired"
	ProvenanceFallbackFlat      SnapshotProvenance = "fallback_flat"
)

// ReadinessBand summarizes AI merge readiness separately from live SCM mergeability.
type ReadinessBand string

const (
	ReadinessReady   ReadinessBand = "ready"
	ReadinessCaution ReadinessBand = "caution"
	ReadinessRisky   ReadinessBand = "risky"
	ReadinessBlocked ReadinessBand = "blocked"
)

// AttentionItem classifies findings/remarks along the 4 Explain metadata axes.
type AttentionItem struct {
	ID              string `json:"id"`
	Title           string `json:"title"`
	Type            string `json:"type"`     // bug, security, architecture, style, remark
	Severity        string `json:"severity"` // critical, high, medium, low, info
	Category        string `json:"category"`
	EffortToReward  string `json:"effortToReward"` // quick_win, high_value, moderate, heavy_defer
	PriorityBand    string `json:"priorityBand"`   // needs_attention, pending, advisory
	FilePath        string `json:"filePath"`
	Line            int    `json:"line"`
	Resolved        bool   `json:"resolved"`
	Outdated        bool   `json:"outdated"`
	AuthorKind      string `json:"authorKind"` // scandrix, human, third_party_bot
}

// LayerFileRange links a Change Stack layer to exact file hunks and entity IDs.
type LayerFileRange struct {
	FilePath   string   `json:"filePath"`
	StartLine  int      `json:"startLine"`
	EndLine    int      `json:"endLine"`
	EntityIDs  []string `json:"entityIds,omitempty"`
	HunkHeader string   `json:"hunkHeader,omitempty"`
}

// ExplainLayer models a topologically ordered Change Stack layer.
type ExplainLayer struct {
	ID               uuid.UUID        `json:"id"`
	WorkspaceID      uuid.UUID        `json:"workspaceId"`
	SnapshotID       uuid.UUID        `json:"snapshotId"`
	LayerIndex       int              `json:"layerIndex"`
	CohortName       string           `json:"cohortName"`
	Title            string           `json:"title"`
	SummaryMD        string           `json:"summaryMd"`
	MermaidDiagramMD *string          `json:"mermaidDiagramMd,omitempty"`
	FileRanges       []LayerFileRange `json:"fileRanges"`
}

// ComplexityLevel ranks diff range cognitive complexity.
type ComplexityLevel string

const (
	ComplexityLow    ComplexityLevel = "low"
	ComplexityMedium ComplexityLevel = "medium"
	ComplexityHigh   ComplexityLevel = "high"
)

// ExplainRangeSummary describes one complexity-scored range inside a layer.
type ExplainRangeSummary struct {
	ID         uuid.UUID       `json:"id"`
	SnapshotID uuid.UUID       `json:"snapshotId"`
	LayerID    uuid.UUID       `json:"layerId"`
	FilePath   string          `json:"filePath"`
	EntityName string          `json:"entityName"`
	LineStart  int             `json:"lineStart"`
	LineEnd    int             `json:"lineEnd"`
	Complexity ComplexityLevel `json:"complexity"`
	SummaryMD  string          `json:"summaryMd"`
}

// ExplainSnapshot represents an immutable commit-pinned Explain artifact.
type ExplainSnapshot struct {
	ID                  uuid.UUID             `json:"id"`
	WorkspaceID         uuid.UUID             `json:"workspaceId"`
	RepositoryID        uuid.UUID             `json:"repositoryId"`
	Provider            string                `json:"provider"`
	PullNumber          int                   `json:"pullNumber"`
	ReviewRunID         uuid.UUID             `json:"reviewRunId"`
	HeadSHA             string                `json:"headSha"`
	BaseSHA             string                `json:"baseSha"`
	Provenance          SnapshotProvenance    `json:"provenance"`
	OverviewSummaryMD   string                `json:"overviewSummaryMd"`
	ReadinessBand       ReadinessBand         `json:"readinessBand"`
	ReadinessConfidence *float64              `json:"readinessConfidence"`
	ReadinessDrivers    []string              `json:"readinessDrivers"`
	AttentionItems      []AttentionItem       `json:"attentionItems"`
	SemanticDiffs       []FileSemanticDiff    `json:"semanticDiffs"`
	SemanticDiffBlobKey string                `json:"semanticDiffBlobKey"`
	RawDiffBlobKey      string                `json:"rawDiffBlobKey"`
	InScopeFileCount    int                   `json:"inScopeFileCount"`
	ExcludedFileCount   int                   `json:"excludedFileCount"`
	IsPublicRepo        bool                  `json:"isPublicRepo"`
	Layers              []ExplainLayer        `json:"layers,omitempty"`
	RangeSummaries      []ExplainRangeSummary `json:"rangeSummaries,omitempty"`
	CreatedAt           time.Time             `json:"createdAt"`
}

// ExplainChatThread anchors a Q&A conversation permanently to a snapshot and target scope.
type ExplainChatThread struct {
	ID              uuid.UUID  `json:"id"`
	WorkspaceID     uuid.UUID  `json:"workspaceId"`
	RepositoryID    uuid.UUID  `json:"repositoryId"`
	PullNumber      int        `json:"pullNumber"`
	SnapshotID      uuid.UUID  `json:"snapshotId"`
	AnchorKind      string     `json:"anchorKind"` // overview | layer | file | range
	LayerID         *uuid.UUID `json:"layerId,omitempty"`
	FilePath        string     `json:"filePath,omitempty"`
	LineStart       int        `json:"lineStart,omitempty"`
	LineEnd         int        `json:"lineEnd,omitempty"`
	CreatedByUserID uuid.UUID  `json:"createdByUserId"`
	CreatedAt       time.Time  `json:"createdAt"`
}

// TraceStep captures one of the 3 live Q&A execution traces.
type TraceStep struct {
	Kind   string `json:"kind"`   // repo | connected | web
	Label  string `json:"label"`
	Status string `json:"status"` // active | complete | error
	Detail string `json:"detail,omitempty"`
}

// CodingActionOffer proposes an inline Coding Agent handoff from a Q&A turn.
type CodingActionOffer struct {
	Title       string   `json:"title"`
	Summary     string   `json:"summary"`
	TargetFiles []string `json:"targetFiles"`
	Prompt      string   `json:"prompt"`
}

// ExplainChatMessage models one user or assistant Q&A turn.
type ExplainChatMessage struct {
	ID                uuid.UUID          `json:"id"`
	WorkspaceID       uuid.UUID          `json:"workspaceId"`
	ThreadID          uuid.UUID          `json:"threadId"`
	Role              string             `json:"role"`   // user | assistant
	Status            string             `json:"status"` // generating | complete | stopped | error
	AuthorUserID      *uuid.UUID         `json:"authorUserId,omitempty"`
	ContentMD         string             `json:"contentMd"`
	TraceSteps        []TraceStep        `json:"traceSteps"`
	CodingActionOffer *CodingActionOffer `json:"codingActionOffer,omitempty"`
	LastHeartbeatAt   time.Time          `json:"lastHeartbeatAt"`
	CreatedAt         time.Time          `json:"createdAt"`
}

// DraftCommentItem represents one staged inline or file review comment.
type DraftCommentItem struct {
	ID             string   `json:"id"`
	FilePath       string   `json:"filePath"`
	Line           int      `json:"line"`
	StartLine      int      `json:"startLine,omitempty"`
	Side           string   `json:"side,omitempty"` // RIGHT | LEFT
	Body           string   `json:"body"`
	SuggestionDiff string   `json:"suggestionDiff,omitempty"`
	ImageURLs      []string `json:"imageUrls,omitempty"`
	CreatedAt      string   `json:"createdAt"`
}

// ExplainDraftReview persists GitHub pending reviews or 24h DB-held GitLab/Bitbucket drafts.
type ExplainDraftReview struct {
	ID               uuid.UUID          `json:"id"`
	WorkspaceID      uuid.UUID          `json:"workspaceId"`
	RepositoryID     uuid.UUID          `json:"repositoryId"`
	PullNumber       int                `json:"pullNumber"`
	SnapshotID       uuid.UUID          `json:"snapshotId"`
	UserID           uuid.UUID          `json:"userId"`
	Provider         string             `json:"provider"`
	ExternalReviewID string             `json:"externalReviewId,omitempty"`
	Comments         []DraftCommentItem `json:"comments"`
	ExpiresAt        time.Time          `json:"expiresAt"`
	UpdatedAt        time.Time          `json:"updatedAt"`
}

// ExplainUserPreferences stores server-side UI preferences per signed-in reviewer.
type ExplainUserPreferences struct {
	WorkspaceID        uuid.UUID      `json:"workspaceId"`
	UserID             uuid.UUID      `json:"userId"`
	DiffMode           string         `json:"diffMode"`           // semantic | line
	DiffLayout         string         `json:"diffLayout"`         // split | unified
	CollapseComplexity string         `json:"collapseComplexity"` // none | low | low_and_medium
	IgnoreWhitespace   bool           `json:"ignoreWhitespace"`
	PreferencesJSON    map[string]any `json:"preferencesJson,omitempty"`
	UpdatedAt          time.Time      `json:"updatedAt"`
}

// ProviderCapabilities drives Explain UI controls from a central capability matrix.
type ProviderCapabilities struct {
	Provider            string `json:"provider"`
	SupportsLiveHead    bool   `json:"supportsLiveHead"`
	StaticSnapshotOnly  bool   `json:"staticSnapshotOnly"`
	SupportsViewedSync  bool   `json:"supportsViewedSync"`
	SupportsPendingSync bool   `json:"supportsPendingSync"`
	SupportsSuggestions bool   `json:"supportsSuggestions"`
	SupportsRepoTrace   bool   `json:"supportsRepoTrace"`
	SupportsMarkReady   bool   `json:"supportsMarkReady"`
	SupportsDirectMerge bool   `json:"supportsDirectMerge"`
	SupportsMergeQueue  bool   `json:"supportsMergeQueue"`
	SupportsAnonymous   bool   `json:"supportsAnonymous"`
}

// CapabilitiesForProvider returns the canonical capability matrix entry for a VCS provider.
func CapabilitiesForProvider(provider string) ProviderCapabilities {
	switch provider {
	case "github":
		return ProviderCapabilities{
			Provider:            "github",
			SupportsLiveHead:    true,
			SupportsViewedSync:  true,
			SupportsPendingSync: true,
			SupportsSuggestions: true,
			SupportsRepoTrace:   true,
			SupportsMarkReady:   true,
			SupportsDirectMerge: true,
			SupportsMergeQueue:  true,
			SupportsAnonymous:   true,
		}
	case "gitlab":
		return ProviderCapabilities{
			Provider:            "gitlab",
			SupportsLiveHead:    true,
			SupportsSuggestions: true,
			SupportsRepoTrace:   true,
			SupportsMarkReady:   true,
			SupportsAnonymous:   true,
		}
	case "bitbucket":
		return ProviderCapabilities{
			Provider:          "bitbucket",
			SupportsLiveHead:  true,
			SupportsMarkReady: true,
		}
	case "azure_devops":
		return ProviderCapabilities{
			Provider:           "azure_devops",
			StaticSnapshotOnly: true,
		}
	default:
		return ProviderCapabilities{
			Provider:         provider,
			SupportsLiveHead: true,
		}
	}
}
