package scan

import (
	"sort"
	"strings"
	"time"
)

// MaxFocusModeMediumSpillover caps how many MEDIUM-severity findings Focus Mode includes below CRITICAL/HIGH.
const MaxFocusModeMediumSpillover = 20

// ScanCheckpointState tracks examined and remaining candidates so interrupted or budget-stopped scans
// can resume without re-analyzing already inspected files.
type ScanCheckpointState struct {
	ResumedFromScanID string    `json:"resumedFromScanId,omitempty"`
	ExaminedFiles     []string  `json:"examinedFiles"`
	RemainingPaths    []string  `json:"remainingPaths"`
	CompletedBatches  int       `json:"completedBatches"`
	TotalBatches      int       `json:"totalBatches"`
	FindingsRecorded  int       `json:"findingsRecorded"`
	CanContinue       bool      `json:"canContinue"`
	Reason            string    `json:"reason,omitempty"`
	UpdatedAt         time.Time `json:"updatedAt"`
}

// ComputeRemainingPaths computes unexamined file candidates relative to examined files.
func ComputeRemainingPaths(allCandidates []RepoFileCandidate, examined []string) []string {
	seen := make(map[string]bool, len(examined))
	for _, e := range examined {
		seen[e] = true
	}
	var rem []string
	for _, c := range allCandidates {
		if !seen[c.Path] {
			rem = append(rem, c.Path)
		}
	}
	return rem
}

// FocusModeFinding is the normalized view sorted by Focus Mode rules.
type FocusModeFinding struct {
	ID                 string `json:"id"`
	RepositoryID       string `json:"repositoryId"`
	SecurityScanID     string `json:"securityScanId,omitempty"`
	Title              string `json:"title"`
	Description        string `json:"description"`
	FilePath           string `json:"filePath"`
	StartLine          int    `json:"startLine"`
	EndLine            int    `json:"endLine"`
	Severity           string `json:"severity"`
	Category           string `json:"category"`
	Status             string `json:"status"`
	Remediation        string `json:"remediation,omitempty"`
	Fingerprint        string `json:"fingerprint"`
	VulnerabilityClass string `json:"vulnerabilityClass,omitempty"`
	CWE                string `json:"cwe,omitempty"`
	VEXStatus          string `json:"vexStatus,omitempty"`
	CreatedAt          string `json:"createdAt"`
	UpdatedAt          string `json:"updatedAt"`
}

// SelectFocusModeFindings implements Focus Mode:
//   - All CRITICAL and HIGH findings included;
//   - Up to 20 MEDIUM spillover findings included;
//   - LOW / INFO excluded when focusMode == true;
//   - Class-first ordering: classes ordered by their highest severity member, keeping all instances
//     of the same vulnerability class grouped together.
func SelectFocusModeFindings(findings []FocusModeFinding, focusMode bool) []FocusModeFinding {
	if len(findings) == 0 {
		return []FocusModeFinding{}
	}

	var selected []FocusModeFinding
	if !focusMode {
		selected = append(selected, findings...)
	} else {
		var highOrCrit []FocusModeFinding
		var medium []FocusModeFinding
		for _, f := range findings {
			switch strings.ToUpper(strings.TrimSpace(f.Severity)) {
			case "CRITICAL", "HIGH":
				highOrCrit = append(highOrCrit, f)
			case "MEDIUM":
				medium = append(medium, f)
			}
		}
		sort.SliceStable(medium, func(i, j int) bool {
			if medium[i].FilePath != medium[j].FilePath {
				return medium[i].FilePath < medium[j].FilePath
			}
			return medium[i].StartLine < medium[j].StartLine
		})
		if len(medium) > MaxFocusModeMediumSpillover {
			medium = medium[:MaxFocusModeMediumSpillover]
		}
		selected = append(selected, highOrCrit...)
		selected = append(selected, medium...)
	}

	// Class-first sort: rank vulnerability classes by max severity + count, then sort items inside each class.
	classMaxSev := make(map[string]int)
	for _, f := range selected {
		cls := normalizedVulnClass(f)
		r := focusSeverityRank(f.Severity)
		if r > classMaxSev[cls] {
			classMaxSev[cls] = r
		}
	}

	sort.SliceStable(selected, func(i, j int) bool {
		ci := normalizedVulnClass(selected[i])
		cj := normalizedVulnClass(selected[j])
		if ci != cj {
			if classMaxSev[ci] != classMaxSev[cj] {
				return classMaxSev[ci] > classMaxSev[cj]
			}
			return ci < cj
		}
		ri := focusSeverityRank(selected[i].Severity)
		rj := focusSeverityRank(selected[j].Severity)
		if ri != rj {
			return ri > rj
		}
		if selected[i].FilePath != selected[j].FilePath {
			return selected[i].FilePath < selected[j].FilePath
		}
		return selected[i].StartLine < selected[j].StartLine
	})

	return selected
}

func normalizedVulnClass(f FocusModeFinding) string {
	if c := strings.TrimSpace(f.VulnerabilityClass); c != "" {
		return strings.ToLower(c)
	}
	if c := strings.TrimSpace(f.CWE); c != "" {
		return strings.ToLower(c)
	}
	if c := strings.TrimSpace(f.Category); c != "" {
		return strings.ToLower(c)
	}
	return "general"
}

func focusSeverityRank(sev string) int {
	switch strings.ToUpper(strings.TrimSpace(sev)) {
	case "CRITICAL":
		return 5
	case "HIGH":
		return 4
	case "MEDIUM":
		return 3
	case "LOW":
		return 2
	default:
		return 1
	}
}
