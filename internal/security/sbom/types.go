package sbom

import (
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/provenance/intoto"
)

// SBOMFormat identifies supported SBOM output standards.
type SBOMFormat string

const (
	FormatCycloneDX16 SBOMFormat = "cyclonedx-1.6"
	FormatCycloneDX17 SBOMFormat = "cyclonedx-1.7"
	FormatSPDX301     SBOMFormat = "spdx-3.0.1"
)

// Component represents one resolved software package or artifact inside an SBOM.
type Component struct {
	Name         string   `json:"name"`
	Version      string   `json:"version"`
	Ecosystem    string   `json:"ecosystem"` // golang | npm | pypi | cargo | gem | deb | rpm | generic
	PURL         string   `json:"purl"`
	Direct       bool     `json:"direct"`
	SourceFile   string   `json:"sourceFile,omitempty"`
	License      string   `json:"license,omitempty"`
	Dependencies []string `json:"dependencies,omitempty"` // child package names/PURLs
}

// ComponentUpgrade describes a version change between base and PR head SBOMs.
type ComponentUpgrade struct {
	Name        string `json:"name"`
	PURLBase    string `json:"purlBase"`
	PURLHead    string `json:"purlHead"`
	FromVersion string `json:"fromVersion"`
	ToVersion   string `json:"toVersion"`
}

// PRDrift compares base vs head dependency inventories on a PR.
type PRDrift struct {
	Added    []Component        `json:"added"`
	Removed  []Component        `json:"removed"`
	Upgraded []ComponentUpgrade `json:"upgraded"`
}

// SBOMSnapshot mirrors `public.sbom_snapshots`.
type SBOMSnapshot struct {
	ID              uuid.UUID            `json:"id"`
	WorkspaceID     uuid.UUID            `json:"workspaceId"`
	RepositoryID    uuid.UUID            `json:"repositoryId"`
	ScanID          *uuid.UUID           `json:"scanId,omitempty"`
	PullNumber      int                  `json:"pullNumber"`
	CommitSHA       string               `json:"commitSha"`
	Format          SBOMFormat           `json:"format"`
	SourceTool      string               `json:"sourceTool"` // syft | lockfile_parser | committed_sbom
	MissingLockfile bool                 `json:"missingLockfile"`
	WarningMessage  string               `json:"warningMessage,omitempty"`
	ComponentCount  int                  `json:"componentCount"`
	Components      []Component          `json:"components"`
	Drift           PRDrift              `json:"drift"`
	Document        map[string]any       `json:"document"`
	DSSEEnvelope    *intoto.DSSEEnvelope `json:"dsseEnvelope,omitempty"`
	SignatureKeyID  string               `json:"signatureKeyId,omitempty"`
	CreatedAt       time.Time            `json:"createdAt"`
}

// DependencyAdvisory mirrors `public.dependency_advisories` with OSV/MAL-*, distro backport,
// code-graph reachability, and mutable VEX status.
type DependencyAdvisory struct {
	ID                  uuid.UUID `json:"id"`
	WorkspaceID         uuid.UUID `json:"workspaceId"`
	RepositoryID        uuid.UUID `json:"repositoryId"`
	SBOMSnapshotID      *uuid.UUID `json:"sbomSnapshotId,omitempty"`
	PackagePURL         string    `json:"packagePurl"`
	PackageName         string    `json:"packageName"`
	InstalledVersion    string    `json:"installedVersion"`
	AdvisoryID          string    `json:"advisoryId"`
	SourceFeed          string    `json:"sourceFeed"` // osv | openssf_malicious | distro_tracker | ghsa
	Severity            string    `json:"severity"`
	IsMalware           bool      `json:"isMalware"`
	DistroBackportFixed bool      `json:"distroBackportFixed"`
	CodeGraphReachable  *bool     `json:"codeGraphReachable"`
	ReachabilityPath    []string  `json:"reachabilityPath"`
	VEXStatus           string    `json:"vexStatus"` // affected | not_affected | fixed | under_investigation
	VEXJustification    string    `json:"vexJustification,omitempty"`
	FixedVersion        string    `json:"fixedVersion,omitempty"`
	BumpPRURL           string    `json:"bumpPrUrl,omitempty"`
	Summary             string    `json:"summary,omitempty"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

// BumpPRProposal suggests an automated dependency bump PR for reachable/affected advisories.
type BumpPRProposal struct {
	PackageName string   `json:"packageName"`
	PURL        string   `json:"purl"`
	FromVersion string   `json:"fromVersion"`
	ToVersion   string   `json:"toVersion"`
	AdvisoryIDs []string `json:"advisoryIds"`
	BranchName  string   `json:"branchName"`
	Title       string   `json:"title"`
	Body        string   `json:"body"`
}
