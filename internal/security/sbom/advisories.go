package sbom

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	defaultOSVBatchEndpoint = "https://api.osv.dev/v1/querybatch"
	defaultOSVVulnEndpoint  = "https://api.osv.dev/v1/vulns"
	osvBatchChunkSize       = 500
)

// OSVQuerier fetches vulnerability advisories for software components.
type OSVQuerier interface {
	QueryBatch(ctx context.Context, components []Component) ([]OSVComponentResult, error)
}

// OSVComponentResult binds raw advisories back to an indexed component.
type OSVComponentResult struct {
	Component  Component
	Advisories []OSVRawAdvisory
}

// OSVRawAdvisory models OSV schema fields plus OpenSSF MAL-* / fixed version extraction.
type OSVRawAdvisory struct {
	ID           string
	Summary      string
	Severity     string
	FixedVersion string
}

// HTTPOSVClient executes real OSV `/v1/querybatch` queries (chunked <= 500) and
// hydrates minimal stub responses via `GET /v1/vulns/{id}` when details are omitted.
type HTTPOSVClient struct {
	Endpoint          string
	VulnDetailBaseURL string
	HTTPClient        *http.Client
}

// NewHTTPOSVClient constructs a production OSV client.
func NewHTTPOSVClient() *HTTPOSVClient {
	return &HTTPOSVClient{
		Endpoint:          defaultOSVBatchEndpoint,
		VulnDetailBaseURL: defaultOSVVulnEndpoint,
		HTTPClient:        &http.Client{Timeout: 12 * time.Second},
	}
}

type osvVulnDetail struct {
	ID               string `json:"id"`
	Summary          string `json:"summary"`
	Details          string `json:"details"`
	DatabaseSpecific struct {
		Severity string `json:"severity"`
	} `json:"database_specific"`
	Severity []struct {
		Type  string `json:"type"`
		Score string `json:"score"`
	} `json:"severity"`
	Affected []struct {
		Ranges []struct {
			Events []struct {
				Fixed string `json:"fixed"`
			} `json:"events"`
		} `json:"ranges"`
	} `json:"affected"`
}

func (c *HTTPOSVClient) QueryBatch(ctx context.Context, components []Component) ([]OSVComponentResult, error) {
	if len(components) == 0 {
		return nil, nil
	}
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = defaultOSVBatchEndpoint
	}
	detailBase := c.VulnDetailBaseURL
	if detailBase == "" {
		if u, err := url.Parse(endpoint); err == nil && u.Scheme != "" && u.Host != "" {
			if endpoint == defaultOSVBatchEndpoint {
				detailBase = defaultOSVVulnEndpoint
			} else {
				detailBase = strings.TrimRight(u.Scheme+"://"+u.Host, "/") + "/v1/vulns"
			}
		}
	}
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 12 * time.Second}
	}

	out := make([]OSVComponentResult, len(components))
	stubsToHydrate := make(map[string]bool)

	for start := 0; start < len(components); start += osvBatchChunkSize {
		end := start + osvBatchChunkSize
		if end > len(components) {
			end = len(components)
		}
		chunk := components[start:end]

		type osvQuery struct {
			Package struct {
				PURL string `json:"purl,omitempty"`
			} `json:"package"`
		}
		reqBody := struct {
			Queries []osvQuery `json:"queries"`
		}{Queries: make([]osvQuery, 0, len(chunk))}
		for _, comp := range chunk {
			var q osvQuery
			q.Package.PURL = comp.PURL
			reqBody.Queries = append(reqBody.Queries, q)
		}
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			return nil, fmt.Errorf("osv batch query returned HTTP %d", resp.StatusCode)
		}
		if readErr != nil {
			return nil, readErr
		}

		var parsed struct {
			Results []struct {
				Vulns []osvVulnDetail `json:"vulns"`
			} `json:"results"`
		}
		if err := json.Unmarshal(respBytes, &parsed); err != nil {
			return nil, err
		}
		for i, comp := range chunk {
			res := OSVComponentResult{Component: comp}
			if i < len(parsed.Results) {
				for _, v := range parsed.Results[i].Vulns {
					adv := rawAdvisoryFromOSV(v)
					if adv.Summary == "" && adv.FixedVersion == "" && detailBase != "" {
						stubsToHydrate[v.ID] = true
					}
					res.Advisories = append(res.Advisories, adv)
				}
			}
			out[start+i] = res
		}
	}

	// Hydrate full summary, severity, and fixed version from /v1/vulns/{id} for stub entries.
	if len(stubsToHydrate) > 0 && detailBase != "" {
		hydrated := c.hydrateVulnDetails(ctx, httpClient, detailBase, stubsToHydrate)
		for i := range out {
			for j := range out[i].Advisories {
				id := out[i].Advisories[j].ID
				if det, ok := hydrated[id]; ok {
					if out[i].Advisories[j].Summary == "" {
						out[i].Advisories[j].Summary = det.Summary
					}
					if det.Severity != "" && (out[i].Advisories[j].Severity == "" || out[i].Advisories[j].Severity == "medium") {
						out[i].Advisories[j].Severity = det.Severity
					}
					if out[i].Advisories[j].FixedVersion == "" {
						out[i].Advisories[j].FixedVersion = det.FixedVersion
					}
				}
			}
		}
	}

	return out, nil
}

func (c *HTTPOSVClient) hydrateVulnDetails(
	ctx context.Context,
	httpClient *http.Client,
	detailBase string,
	ids map[string]bool,
) map[string]OSVRawAdvisory {
	var (
		mu       sync.Mutex
		hydrated = make(map[string]OSVRawAdvisory, len(ids))
		sem      = make(chan struct{}, 6)
		wg       sync.WaitGroup
	)
	for vulnID := range ids {
		if strings.TrimSpace(vulnID) == "" {
			continue
		}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(detailBase, "/")+"/"+url.PathEscape(id), nil)
			if err != nil {
				return
			}
			resp, err := httpClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 300 {
				return
			}
			raw, rErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if rErr != nil {
				return
			}
			var v osvVulnDetail
			if json.Unmarshal(raw, &v) == nil && v.ID != "" {
				mu.Lock()
				hydrated[id] = rawAdvisoryFromOSV(v)
				mu.Unlock()
			}
		}(vulnID)
	}
	wg.Wait()
	return hydrated
}

func rawAdvisoryFromOSV(v osvVulnDetail) OSVRawAdvisory {
	sev := "medium"
	if strings.HasPrefix(strings.ToUpper(v.ID), "MAL-") {
		sev = "critical"
	} else if s := strings.ToLower(strings.TrimSpace(v.DatabaseSpecific.Severity)); s != "" {
		switch s {
		case "critical", "high", "medium", "low":
			sev = s
		}
	}
	fixedVer := ""
	for _, af := range v.Affected {
		for _, rg := range af.Ranges {
			for _, ev := range rg.Events {
				if ev.Fixed != "" && fixedVer == "" {
					fixedVer = ev.Fixed
				}
			}
		}
	}
	summary := strings.TrimSpace(v.Summary)
	if summary == "" {
		summary = strings.TrimSpace(v.Details)
		if len(summary) > 220 {
			summary = summary[:220] + "..."
		}
	}
	return OSVRawAdvisory{
		ID:           v.ID,
		Summary:      summary,
		Severity:     sev,
		FixedVersion: fixedVer,
	}
}

var distroBackportSuffixRe = regexp.MustCompile(`(?i)(?:deb\d+u\d+|ubuntu\d+|~deb\d+|\+deb\d+|\.el\d+_\d+|\.amzn\d+|r\d+$)`)

// AnalyzeDependencies queries OSV/OpenSSF MAL-* feeds, checks Linux distro backports,
// evaluates source + transitive Code-Graph reachability across components & repoFiles,
// and assigns conservative, accurate VEX statuses.
func AnalyzeDependencies(
	ctx context.Context,
	wsID, repoID uuid.UUID,
	snap *SBOMSnapshot,
	repoFiles map[string]string,
	osv OSVQuerier,
) ([]DependencyAdvisory, string, error) {
	if snap == nil || len(snap.Components) == 0 {
		return nil, "", nil
	}
	if osv == nil {
		osv = NewHTTPOSVClient()
	}
	results, err := osv.QueryBatch(ctx, snap.Components)
	if err != nil {
		return nil, fmt.Sprintf("advisory_feed_unavailable: %v", err), err
	}

	now := time.Now().UTC()
	var snapID *uuid.UUID
	if snap.ID != uuid.Nil {
		sid := snap.ID
		snapID = &sid
	}

	var out []DependencyAdvisory
	for _, r := range results {
		for _, raw := range r.Advisories {
			isMalware := strings.HasPrefix(strings.ToUpper(strings.TrimSpace(raw.ID)), "MAL-")
			sourceFeed := "osv"
			sev := strings.ToLower(strings.TrimSpace(raw.Severity))
			if sev == "" {
				sev = "medium"
			}
			if isMalware {
				sourceFeed = "openssf_malicious"
				sev = "critical"
			}

			distroBackport := IsLinuxDistroBackportVersion(r.Component)
			reachable, reachPath := EvaluateCodeGraphReachabilityWithComponents(r.Component.Name, snap.Components, repoFiles)

			vexStatus := "under_investigation"
			vexJust := ""
			switch {
			case isMalware:
				vexStatus = "affected"
				vexJust = "OpenSSF malicious package alert (MAL-*): remove immediately"
			case distroBackport:
				sourceFeed = "distro_tracker"
				vexStatus = "not_affected"
				vexJust = "distro_security_backport_applied"
			case reachable != nil && !*reachable:
				vexStatus = "not_affected"
				vexJust = "vulnerable_code_not_in_execute_path"
			case reachable != nil && *reachable:
				vexStatus = "affected"
				vexJust = "reachable_from_repository_call_sites"
			default:
				vexStatus = "under_investigation"
				vexJust = "transitive_graph_incomplete_cannot_prove_unreachable"
			}

			out = append(out, DependencyAdvisory{
				ID:                  uuid.New(),
				WorkspaceID:         wsID,
				RepositoryID:        repoID,
				SBOMSnapshotID:      snapID,
				PackagePURL:         r.Component.PURL,
				PackageName:         r.Component.Name,
				InstalledVersion:    r.Component.Version,
				AdvisoryID:          raw.ID,
				SourceFeed:          sourceFeed,
				Severity:            sev,
				IsMalware:           isMalware,
				DistroBackportFixed: distroBackport,
				CodeGraphReachable:  reachable,
				ReachabilityPath:    reachPath,
				VEXStatus:           vexStatus,
				VEXJustification:    vexJust,
				FixedVersion:        raw.FixedVersion,
				Summary:             raw.Summary,
				CreatedAt:           now,
				UpdatedAt:           now,
			})
		}
	}
	return out, "", nil
}

// IsLinuxDistroBackportVersion detects Debian/Ubuntu/RHEL/Amazon/Alpine vendor-patched versions.
func IsLinuxDistroBackportVersion(comp Component) bool {
	eco := strings.ToLower(strings.TrimSpace(comp.Ecosystem))
	isDistroEco := eco == "deb" || eco == "rpm" || eco == "apk" || eco == "alpine" || strings.Contains(strings.ToLower(comp.PURL), "pkg:deb/") || strings.Contains(strings.ToLower(comp.PURL), "pkg:rpm/")
	if !isDistroEco {
		return false
	}
	return distroBackportSuffixRe.MatchString(comp.Version)
}

// EvaluateCodeGraphReachability inspects repository source files for direct imports of pkgName.
func EvaluateCodeGraphReachability(pkgName string, repoFiles map[string]string) (*bool, []string) {
	return EvaluateCodeGraphReachabilityWithComponents(pkgName, nil, repoFiles)
}

// EvaluateCodeGraphReachabilityWithComponents traces direct imports in repoFiles PLUS
// lockfile transitive dependency paths (`source_file -> direct_pkg -> ... -> target_pkg`)
// so vulnerable transitive packages are never marked false-negative `not_affected`.
func EvaluateCodeGraphReachabilityWithComponents(pkgName string, components []Component, repoFiles map[string]string) (*bool, []string) {
	if len(repoFiles) == 0 {
		return nil, []string{}
	}
	cleanTarget := strings.TrimSpace(pkgName)
	directHits := findDirectImportFiles(cleanTarget, repoFiles)
	if len(directHits) > 0 {
		reachable := true
		return &reachable, directHits
	}

	// Build parent -> child map from lockfile component dependency edges, and detect indirect packages.
	hasEdgeGraph := false
	isIndirect := false
	parentsByChild := make(map[string][]string)
	for _, c := range components {
		if c.Name == cleanTarget && !c.Direct {
			isIndirect = true
		}
		if len(c.Dependencies) > 0 {
			hasEdgeGraph = true
			for _, dep := range c.Dependencies {
				parentsByChild[dep] = append(parentsByChild[dep], c.Name)
			}
		}
	}

	if hasEdgeGraph {
		if chain := traceTransitiveImportChain(cleanTarget, parentsByChild, repoFiles); len(chain) > 0 {
			reachable := true
			return &reachable, chain
		}
	} else if isIndirect {
		// Without parent->child edges for an indirect dep, do NOT dishonestly claim unreachable.
		return nil, []string{}
	}

	reachable := false
	return &reachable, []string{}
}

func traceTransitiveImportChain(target string, parentsByChild map[string][]string, repoFiles map[string]string) []string {
	type qNode struct {
		pkg  string
		path []string
	}
	visited := map[string]bool{target: true}
	queue := []qNode{{pkg: target, path: []string{target}}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, parent := range parentsByChild[cur.pkg] {
			if visited[parent] {
				continue
			}
			visited[parent] = true
			nextPath := append([]string{parent}, cur.path...)
			if files := findDirectImportFiles(parent, repoFiles); len(files) > 0 {
				return append([]string{files[0]}, nextPath...)
			}
			if len(nextPath) < 6 {
				queue = append(queue, qNode{pkg: parent, path: nextPath})
			}
		}
	}
	return nil
}

func findDirectImportFiles(pkgName string, repoFiles map[string]string) []string {
	var hits []string
	cleanPkg := strings.TrimSpace(pkgName)
	for path, body := range repoFiles {
		ext := strings.ToLower(path)
		if !strings.HasSuffix(ext, ".go") && !strings.HasSuffix(ext, ".ts") && !strings.HasSuffix(ext, ".tsx") &&
			!strings.HasSuffix(ext, ".js") && !strings.HasSuffix(ext, ".py") {
			continue
		}
		if strings.Contains(body, `"`+cleanPkg+`"`) || strings.Contains(body, `'`+cleanPkg+`'`) ||
			strings.Contains(body, `import `+cleanPkg) || strings.Contains(body, `from `+cleanPkg) ||
			strings.Contains(body, cleanPkg+"/") {
			hits = append(hits, path)
		}
	}
	return hits
}

// BuildBumpPRPlans synthesizes concrete dependency bump PR plans for affected advisories with a fixedVersion.
func BuildBumpPRPlans(advisories []DependencyAdvisory) []BumpPRProposal {
	type grp struct {
		compName string
		purl     string
		from     string
		to       string
		advIDs   []string
	}
	byPkg := make(map[string]*grp)
	for _, a := range advisories {
		if a.VEXStatus != "affected" || strings.TrimSpace(a.FixedVersion) == "" {
			continue
		}
		g, ok := byPkg[a.PackagePURL]
		if !ok {
			g = &grp{
				compName: a.PackageName,
				purl:     a.PackagePURL,
				from:     a.InstalledVersion,
				to:       a.FixedVersion,
			}
			byPkg[a.PackagePURL] = g
		}
		g.advIDs = append(g.advIDs, a.AdvisoryID)
	}
	var out []BumpPRProposal
	for _, g := range byPkg {
		safeName := strings.NewReplacer("/", "-", "@", "", ".", "-").Replace(g.compName)
		out = append(out, BumpPRProposal{
			PackageName: g.compName,
			PURL:        g.purl,
			FromVersion: g.from,
			ToVersion:   g.to,
			AdvisoryIDs: g.advIDs,
			BranchName:  fmt.Sprintf("scandrix/bump-%s-%s", safeName, g.to),
			Title:       fmt.Sprintf("chore(security): bump %s from %s to %s", g.compName, g.from, g.to),
			Body:        fmt.Sprintf("Addresses advisories: %s for `%s` (`%s` -> `%s`).", strings.Join(g.advIDs, ", "), g.compName, g.from, g.to),
		})
	}
	return out
}
