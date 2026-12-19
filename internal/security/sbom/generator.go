package sbom

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/provenance/intoto"
)

// SyftRunner abstracts invoking Syft when present in container PATH.
type SyftRunner func(ctx context.Context, targetDir string) ([]byte, error)

func defaultSyftRunner(ctx context.Context, targetDir string) ([]byte, error) {
	if _, err := exec.LookPath("syft"); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "syft", "dir:"+targetDir, "-o", "cyclonedx-json", "--quiet")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir()}
	return cmd.Output()
}

// GenerateInput supplies repository manifests, lockfiles, optional committed SBOMs, and base comparison.
type GenerateInput struct {
	WorkspaceID    uuid.UUID
	RepositoryID   uuid.UUID
	ScanID         *uuid.UUID
	RepoNamespace  string
	PullNumber     int
	CommitSHA      string
	Format         SBOMFormat
	HeadFiles      map[string]string
	BaseComponents []Component
	Advisories     []DependencyAdvisory
	Syft           SyftRunner
	MasterKey      string
}

// GenerateSnapshot executes Syft (if available) or deterministic lockfile/committed-SBOM ingestion,
// checks for missing lockfiles, computes PR dependency drift, serializes CycloneDX 1.6/1.7 or
// SPDX 3.0.1 JSON, and signs the SBOM with an in-toto Ed25519 DSSE envelope.
func GenerateSnapshot(ctx context.Context, in GenerateInput) (*SBOMSnapshot, error) {
	if in.Format == "" {
		in.Format = FormatCycloneDX16
	}
	now := time.Now().UTC()

	components, sourceTool, missingLockfile, warnMsg := collectComponents(ctx, in.HeadFiles, in.Syft)
	drift := ComputePRDrift(in.BaseComponents, components)

	snap := &SBOMSnapshot{
		ID:              uuid.New(),
		WorkspaceID:     in.WorkspaceID,
		RepositoryID:    in.RepositoryID,
		ScanID:          in.ScanID,
		PullNumber:      in.PullNumber,
		CommitSHA:       strings.TrimSpace(in.CommitSHA),
		Format:          in.Format,
		SourceTool:      sourceTool,
		MissingLockfile: missingLockfile,
		WarningMessage:  warnMsg,
		ComponentCount:  len(components),
		Components:      components,
		Drift:           drift,
		CreatedAt:       now,
	}

	repoLabel := strings.TrimSpace(in.RepoNamespace)
	if repoLabel == "" {
		repoLabel = "repository"
	}

	switch in.Format {
	case FormatSPDX301:
		snap.Document = BuildSPDX301Document(repoLabel, snap.CommitSHA, components, in.Advisories, now)
	case FormatCycloneDX17:
		snap.Document = BuildCycloneDXDocument("1.7", repoLabel, snap.CommitSHA, components, in.Advisories, now)
	default:
		snap.Format = FormatCycloneDX16
		snap.Document = BuildCycloneDXDocument("1.6", repoLabel, snap.CommitSHA, components, in.Advisories, now)
	}

	snap.signDocument(in.WorkspaceID, in.MasterKey, repoLabel)
	return snap, nil
}

// AdvisoriesEmbedUpdate re-serializes the snapshot document with resolved VEX advisories and re-signs DSSE.
func (s *SBOMSnapshot) AdvisoriesEmbedUpdate(advisories []DependencyAdvisory) {
	if s == nil {
		return
	}
	now := s.CreatedAt
	if now.IsZero() {
		now = time.Now().UTC()
	}
	repoLabel := s.RepositoryID.String()
	switch s.Format {
	case FormatSPDX301:
		s.Document = BuildSPDX301Document(repoLabel, s.CommitSHA, s.Components, advisories, now)
	case FormatCycloneDX17:
		s.Document = BuildCycloneDXDocument("1.7", repoLabel, s.CommitSHA, s.Components, advisories, now)
	default:
		s.Document = BuildCycloneDXDocument("1.6", repoLabel, s.CommitSHA, s.Components, advisories, now)
	}
	s.signDocument(s.WorkspaceID, "", repoLabel)
}

func (s *SBOMSnapshot) signDocument(wsID uuid.UUID, masterKey, repoLabel string) {
	docBytes, err := json.Marshal(s.Document)
	if err != nil {
		return
	}
	docHash := sha256.Sum256(docBytes)
	priv, pub, keyID := intoto.DeriveTenantKeypair(wsID, masterKey)
	att := intoto.NewProvenanceAttestor(keyID, priv, pub)
	subjects := []intoto.ResourceDescriptor{
		{
			Name: fmt.Sprintf("%s#%s", repoLabel, s.Format),
			Digest: map[string]string{
				"sha256":    hex.EncodeToString(docHash[:]),
				"gitCommit": s.CommitSHA,
			},
		},
	}
	if env, sErr := att.AttestGenericStatement(subjects, predicateTypeForFormat(s.Format), s.Document); sErr == nil {
		s.DSSEEnvelope = env
		s.SignatureKeyID = keyID
	}
}

func predicateTypeForFormat(f SBOMFormat) string {
	switch f {
	case FormatSPDX301:
		return "https://spdx.org/rdf/3.0.1"
	case FormatCycloneDX17:
		return "https://cyclonedx.org/bom/v1.7"
	default:
		return "https://cyclonedx.org/bom/v1.6"
	}
}

// ComputePRDrift compares base vs head dependency lists.
func ComputePRDrift(baseComponents, headComponents []Component) PRDrift {
	drift := PRDrift{
		Added:    []Component{},
		Removed:  []Component{},
		Upgraded: []ComponentUpgrade{},
	}
	if len(baseComponents) == 0 {
		return drift
	}
	baseByName := make(map[string]Component, len(baseComponents))
	for _, b := range baseComponents {
		baseByName[b.Ecosystem+":"+b.Name] = b
	}
	headByName := make(map[string]Component, len(headComponents))
	for _, h := range headComponents {
		key := h.Ecosystem + ":" + h.Name
		headByName[key] = h
		if b, existed := baseByName[key]; !existed {
			drift.Added = append(drift.Added, h)
		} else if b.Version != h.Version {
			drift.Upgraded = append(drift.Upgraded, ComponentUpgrade{
				Name:        h.Name,
				PURLBase:    b.PURL,
				PURLHead:    h.PURL,
				FromVersion: b.Version,
				ToVersion:   h.Version,
			})
		}
	}
	for key, b := range baseByName {
		if _, ok := headByName[key]; !ok {
			drift.Removed = append(drift.Removed, b)
		}
	}
	return drift
}

func collectComponents(ctx context.Context, files map[string]string, syftFn SyftRunner) ([]Component, string, bool, string) {
	byKey := make(map[string]Component)
	sourceTool := "lockfile_parser"
	addComp := func(c Component) {
		if strings.TrimSpace(c.Name) == "" {
			return
		}
		if c.PURL == "" {
			c.PURL = BuildPURL(c.Ecosystem, c.Name, c.Version)
		}
		if existing, exists := byKey[c.PURL]; exists {
			if c.Direct {
				existing.Direct = true
			}
			if len(c.Dependencies) > 0 {
				existing.Dependencies = mergeUniqueStrings(existing.Dependencies, c.Dependencies)
			}
			byKey[c.PURL] = existing
			return
		}
		byKey[c.PURL] = c
	}

	// 1. Committed SBOM ingestion (.cdx.json / bom.json / .spdx.json)
	for path, body := range files {
		lower := strings.ToLower(path)
		if strings.HasSuffix(lower, ".cdx.json") || strings.HasSuffix(lower, "bom.json") || strings.HasSuffix(lower, ".spdx.json") {
			if parsed := parseCommittedSBOM(path, body); len(parsed) > 0 {
				sourceTool = "committed_sbom"
				for _, c := range parsed {
					addComp(c)
				}
			}
		}
	}

	// 2. Optional Syft invocation when present in PATH or injected
	if syftFn == nil {
		syftFn = defaultSyftRunner
	}
	if len(files) > 0 {
		if tmpDir, err := os.MkdirTemp("", "scandrix-syft-*"); err == nil {
			defer func() { _ = os.RemoveAll(tmpDir) }()
			wrote := false
			for path, body := range files {
				cleanRel := filepath.Clean(filepath.FromSlash(strings.TrimLeft(path, "/")))
				if cleanRel == "" || strings.HasPrefix(cleanRel, "..") {
					continue
				}
				dest := filepath.Join(tmpDir, cleanRel)
				if _ = os.MkdirAll(filepath.Dir(dest), 0o750); os.WriteFile(dest, []byte(body), 0o600) == nil {
					wrote = true
				}
			}
			if wrote {
				sCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
				out, sErr := syftFn(sCtx, tmpDir)
				cancel()
				if sErr == nil && len(out) > 0 {
					if syftComps := parseCommittedSBOM("syft", string(out)); len(syftComps) > 0 {
						sourceTool = "syft"
						for _, c := range syftComps {
							addComp(c)
						}
					}
				}
			}
		}
	}

	// 3. Deterministic lockfile / manifest parsing across Go, Node, Python, Rust, Ruby + missing_lockfile detection
	hasNodeManifest := false
	hasNodeLock := false
	hasPyManifest := false
	hasPyLock := false
	hasAnyLockfile := false

	for path, body := range files {
		base := strings.ToLower(filepath.Base(path))
		switch base {
		case "go.mod":
			hasAnyLockfile = true
			for _, c := range parseGoModWithReplace(path, body) {
				addComp(c)
			}
		case "go.sum":
			hasAnyLockfile = true
			for _, c := range parseGoSum(path, body) {
				addComp(c)
			}
		case "package.json":
			hasNodeManifest = true
			for _, c := range parsePackageJSON(path, body) {
				addComp(c)
			}
		case "package-lock.json", "npm-shrinkwrap.json":
			hasNodeLock = true
			hasAnyLockfile = true
			for _, c := range parsePackageLockJSON(path, body) {
				addComp(c)
			}
		case "pnpm-lock.yaml":
			hasNodeLock = true
			hasAnyLockfile = true
			for _, c := range parsePNPMLockYAML(path, body) {
				addComp(c)
			}
		case "yarn.lock":
			hasNodeLock = true
			hasAnyLockfile = true
			for _, c := range parseYarnLock(path, body) {
				addComp(c)
			}
		case "requirements.txt":
			hasPyLock = true
			hasAnyLockfile = true
			for _, c := range parseRequirementsTxt(path, body) {
				addComp(c)
			}
		case "pyproject.toml":
			hasPyManifest = true
		case "poetry.lock", "uv.lock":
			hasPyLock = true
			hasAnyLockfile = true
			for _, c := range parseTOMLLock(path, body, "pypi") {
				addComp(c)
			}
		case "pipfile.lock":
			hasPyLock = true
			hasAnyLockfile = true
			for _, c := range parsePipfileLock(path, body) {
				addComp(c)
			}
		case "cargo.lock":
			hasAnyLockfile = true
			for _, c := range parseTOMLLock(path, body, "cargo") {
				addComp(c)
			}
		case "gemfile.lock":
			hasAnyLockfile = true
			for _, c := range parseGemfileLock(path, body) {
				addComp(c)
			}
		}
	}

	var missingLockfile bool
	var warnMsg string
	if (hasNodeManifest && !hasNodeLock) || (hasPyManifest && !hasPyLock) || (len(files) > 0 && !hasAnyLockfile && len(byKey) == 0) {
		missingLockfile = true
		var reasons []string
		if hasNodeManifest && !hasNodeLock {
			reasons = append(reasons, "package.json present without package-lock.json/pnpm-lock.yaml/yarn.lock")
		}
		if hasPyManifest && !hasPyLock {
			reasons = append(reasons, "pyproject.toml present without poetry.lock/uv.lock")
		}
		if len(reasons) == 0 {
			reasons = append(reasons, "no supported lockfile or committed SBOM found in scanned paths")
		}
		warnMsg = "missing_lockfile: " + strings.Join(reasons, "; ")
	}

	out := make([]Component, 0, len(byKey))
	for _, c := range byKey {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PURL < out[j].PURL
	})
	return out, sourceTool, missingLockfile, warnMsg
}

// BuildCycloneDXDocument builds a CycloneDX 1.6 or 1.7 BOM + embedded VEX vulnerabilities.
func BuildCycloneDXDocument(
	specVersion string,
	repoNamespace string,
	commitSHA string,
	components []Component,
	advisories []DependencyAdvisory,
	ts time.Time,
) map[string]any {
	cdxComps := make([]map[string]any, 0, len(components))
	for _, c := range components {
		entry := map[string]any{
			"type":    "library",
			"bom-ref": c.PURL,
			"name":    c.Name,
			"version": c.Version,
			"purl":    c.PURL,
		}
		if c.License != "" {
			entry["licenses"] = []map[string]any{{"license": map[string]any{"id": c.License}}}
		}
		cdxComps = append(cdxComps, entry)
	}

	vulns := make([]map[string]any, 0, len(advisories))
	for _, adv := range advisories {
		vulns = append(vulns, map[string]any{
			"id":          adv.AdvisoryID,
			"source":      map[string]any{"name": adv.SourceFeed},
			"description": adv.Summary,
			"analysis": map[string]any{
				"state":         adv.VEXStatus,
				"justification": adv.VEXJustification,
				"detail":        adv.VEXJustification,
			},
			"affects": []map[string]any{{"ref": adv.PackagePURL}},
		})
	}

	doc := map[string]any{
		"$schema":      fmt.Sprintf("http://cyclonedx.org/schema/bom-%s.schema.json", specVersion),
		"bomFormat":    "CycloneDX",
		"specVersion":  specVersion,
		"serialNumber": "urn:uuid:" + uuid.NewString(),
		"version":      1,
		"metadata": map[string]any{
			"timestamp": ts.UTC().Format(time.RFC3339),
			"tools": []map[string]any{
				{"vendor": "ScanDrix", "name": "scandrix-sbom", "version": "2.0.0"},
			},
			"component": map[string]any{
				"type":    "application",
				"name":    repoNamespace,
				"version": commitSHA,
			},
		},
		"components": cdxComps,
	}
	if len(vulns) > 0 {
		doc["vulnerabilities"] = vulns
	}
	return doc
}

// BuildSPDX301Document constructs an SPDX 3.0.1 JSON-LD @graph payload.
func BuildSPDX301Document(
	repoNamespace string,
	commitSHA string,
	components []Component,
	advisories []DependencyAdvisory,
	ts time.Time,
) map[string]any {
	creationID := "_:creationinfo_1"
	docID := "urn:spdx:scandrix:" + uuid.NewString()
	pkgRefs := make([]string, 0, len(components))
	graph := []map[string]any{
		{
			"type":        "CreationInfo",
			"spdxId":      creationID,
			"specVersion": "3.0.1",
			"created":     ts.UTC().Format(time.RFC3339),
			"createdBy":   []string{"Organization:ScanDrix"},
		},
	}

	for i, c := range components {
		pkgID := fmt.Sprintf("urn:spdx:pkg:%d:%s", i+1, url.PathEscape(c.Name))
		pkgRefs = append(pkgRefs, pkgID)
		graph = append(graph, map[string]any{
			"type":                    "software_Package",
			"spdxId":                  pkgID,
			"creationInfo":            creationID,
			"name":                    c.Name,
			"software_packageVersion": c.Version,
			"software_packageUrl":     c.PURL,
		})
	}

	for i, adv := range advisories {
		vulnID := fmt.Sprintf("urn:spdx:vex:%d:%s", i+1, adv.AdvisoryID)
		pkgRefs = append(pkgRefs, vulnID)
		graph = append(graph, map[string]any{
			"type":                     "security_VexVulnAssessmentRelationship",
			"spdxId":                   vulnID,
			"creationInfo":             creationID,
			"relationshipType":         adv.VEXStatus,
			"security_vexVersion":      "3.0.1",
			"security_statusNotes":     adv.VEXJustification,
			"security_assessedElement": adv.PackagePURL,
		})
	}

	graph = append(graph, map[string]any{
		"type":         "SpdxDocument",
		"spdxId":       docID,
		"creationInfo": creationID,
		"name":         fmt.Sprintf("%s@%s", repoNamespace, commitSHA),
		"rootElement":  pkgRefs,
	})

	return map[string]any{
		"@context": "https://spdx.org/rdf/3.0.1/spdx-context.jsonld",
		"@graph":   graph,
	}
}

// BuildPURL formats canonical Package URLs (pkg:<type>/<name>@<version>).
func BuildPURL(ecosystem, name, version string) string {
	eco := strings.ToLower(strings.TrimSpace(ecosystem))
	if eco == "" {
		eco = "generic"
	}
	ver := strings.TrimSpace(version)
	cleanName := strings.TrimSpace(name)
	if ver == "" {
		return fmt.Sprintf("pkg:%s/%s", eco, cleanName)
	}
	return fmt.Sprintf("pkg:%s/%s@%s", eco, cleanName, ver)
}

func parseCommittedSBOM(path, body string) []Component {
	var raw struct {
		Components []struct {
			Name    string `json:"name"`
			Version string `json:"version"`
			PURL    string `json:"purl"`
		} `json:"components"`
		Packages []struct {
			Name        string `json:"name"`
			VersionInfo string `json:"versionInfo"`
		} `json:"packages"`
	}
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return nil
	}
	var out []Component
	for _, c := range raw.Components {
		if strings.TrimSpace(c.Name) == "" {
			continue
		}
		out = append(out, Component{
			Name:       c.Name,
			Version:    c.Version,
			Ecosystem:  ecosystemFromPURL(c.PURL),
			PURL:       c.PURL,
			SourceFile: path,
		})
	}
	for _, p := range raw.Packages {
		if strings.TrimSpace(p.Name) == "" {
			continue
		}
		out = append(out, Component{
			Name:       p.Name,
			Version:    p.VersionInfo,
			Ecosystem:  "generic",
			SourceFile: path,
		})
	}
	return out
}

func ecosystemFromPURL(purl string) string {
	if !strings.HasPrefix(purl, "pkg:") {
		return "generic"
	}
	rest := strings.TrimPrefix(purl, "pkg:")
	if idx := strings.IndexByte(rest, '/'); idx > 0 {
		return rest[:idx]
	}
	return "generic"
}

var (
	goModReqRe     = regexp.MustCompile(`^\s*([^\s/]+(?:/[^\s]+)+)\s+(v[^\s]+)`)
	goModReplaceRe = regexp.MustCompile(`^\s*(?:replace\s+)?([^\s]+)\s*(?:v[^\s]+)?\s*=>\s*([^\s]+)(?:\s+(v[^\s]+))?`)
)

func parseGoModWithReplace(path, body string) []Component {
	replaces := make(map[string]struct{ target, ver string })
	inReplaceBlock := false
	for _, line := range strings.Split(body, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "replace (") {
			inReplaceBlock = true
			continue
		}
		if inReplaceBlock && trim == ")" {
			inReplaceBlock = false
			continue
		}
		if strings.HasPrefix(trim, "replace ") || inReplaceBlock {
			if m := goModReplaceRe.FindStringSubmatch(trim); len(m) >= 3 {
				ver := ""
				if len(m) >= 4 {
					ver = m[3]
				}
				replaces[m[1]] = struct{ target, ver string }{target: m[2], ver: ver}
			}
		}
	}

	var out []Component
	for _, line := range strings.Split(body, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "//") || strings.HasPrefix(trim, "module ") || strings.HasPrefix(trim, "go ") || strings.HasPrefix(trim, "replace ") {
			continue
		}
		direct := !strings.Contains(trim, "// indirect")
		if m := goModReqRe.FindStringSubmatch(trim); len(m) == 3 {
			name, ver := m[1], m[2]
			if rep, ok := replaces[name]; ok {
				if rep.ver != "" {
					ver = rep.ver
				}
				if !strings.HasPrefix(rep.target, ".") && !strings.HasPrefix(rep.target, "/") {
					name = rep.target
				}
			}
			out = append(out, Component{
				Name:       name,
				Version:    ver,
				Ecosystem:  "golang",
				Direct:     direct,
				SourceFile: path,
			})
		}
	}
	return out
}

func parseGoSum(path, body string) []Component {
	seen := make(map[string]bool)
	var out []Component
	for _, line := range strings.Split(body, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		ver := strings.TrimSuffix(fields[1], "/go.mod")
		key := fields[0] + "@" + ver
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, Component{
			Name:       fields[0],
			Version:    ver,
			Ecosystem:  "golang",
			Direct:     false,
			SourceFile: path,
		})
	}
	return out
}

func parsePackageJSON(path, body string) []Component {
	var pkg struct {
		Dependencies map[string]string `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(body), &pkg); err != nil {
		return nil
	}
	var out []Component
	for name, ver := range pkg.Dependencies {
		out = append(out, Component{
			Name:       name,
			Version:    strings.TrimLeft(ver, "^~>=< "),
			Ecosystem:  "npm",
			Direct:     true,
			SourceFile: path,
		})
	}
	return out
}

func parsePackageLockJSON(path, body string) []Component {
	var lock struct {
		Packages map[string]struct {
			Version      string            `json:"version"`
			Dependencies map[string]string `json:"dependencies"`
		} `json:"packages"`
		Dependencies map[string]struct {
			Version  string            `json:"version"`
			Requires map[string]string `json:"requires"`
		} `json:"dependencies"`
	}
	if err := json.Unmarshal([]byte(body), &lock); err != nil {
		return nil
	}
	var out []Component
	for k, v := range lock.Packages {
		if k == "" || v.Version == "" {
			continue
		}
		name := strings.TrimPrefix(k, "node_modules/")
		if idx := strings.LastIndex(name, "node_modules/"); idx >= 0 {
			name = name[idx+len("node_modules/"):]
		}
		deps := make([]string, 0, len(v.Dependencies))
		for depName := range v.Dependencies {
			deps = append(deps, depName)
		}
		out = append(out, Component{
			Name:         name,
			Version:      v.Version,
			Ecosystem:    "npm",
			Direct:       !strings.Contains(k, "node_modules/"),
			SourceFile:   path,
			Dependencies: deps,
		})
	}
	for name, v := range lock.Dependencies {
		deps := make([]string, 0, len(v.Requires))
		for depName := range v.Requires {
			deps = append(deps, depName)
		}
		out = append(out, Component{
			Name:         name,
			Version:      v.Version,
			Ecosystem:    "npm",
			Direct:       true,
			SourceFile:   path,
			Dependencies: deps,
		})
	}
	return out
}

var pnpmPkgKeyRe = regexp.MustCompile(`^\s*['"]?/?((?:@[^/@\s]+/)?[^@:\s(]+)@([^\s(:']+)(?:\([^)]*\))?['"]?:\s*$`)

func parsePNPMLockYAML(path, body string) []Component {
	var out []Component
	seen := make(map[string]bool)
	for _, line := range strings.Split(body, "\n") {
		if m := pnpmPkgKeyRe.FindStringSubmatch(line); len(m) == 3 {
			key := m[1] + "@" + m[2]
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, Component{
				Name:       m[1],
				Version:    strings.Trim(m[2], `"'`),
				Ecosystem:  "npm",
				SourceFile: path,
			})
		}
	}
	return out
}

func parseYarnLock(path, body string) []Component {
	var out []Component
	var curName string
	seen := make(map[string]bool)
	for _, raw := range strings.Split(body, "\n") {
		if len(raw) > 0 && raw[0] != ' ' && raw[0] != '\t' && !strings.HasPrefix(raw, "#") && strings.HasSuffix(strings.TrimSpace(raw), ":") {
			header := strings.TrimSuffix(strings.TrimSpace(raw), ":")
			first := strings.Split(header, ",")[0]
			first = strings.Trim(strings.TrimSpace(first), `"'`)
			if idx := strings.LastIndex(first, "@"); idx > 0 {
				curName = first[:idx]
			}
			continue
		}
		trim := strings.TrimSpace(raw)
		if curName != "" && strings.HasPrefix(trim, "version ") {
			ver := strings.Trim(strings.TrimPrefix(trim, "version "), `"'`)
			key := curName + "@" + ver
			if !seen[key] && ver != "" {
				seen[key] = true
				out = append(out, Component{
					Name:       curName,
					Version:    ver,
					Ecosystem:  "npm",
					SourceFile: path,
				})
			}
			curName = ""
		}
	}
	return out
}

var pyReqRe = regexp.MustCompile(`^([A-Za-z0-9_.\-]+)\s*==\s*([^\s;]+)`)

func parseRequirementsTxt(path, body string) []Component {
	var out []Component
	for _, line := range strings.Split(body, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		if m := pyReqRe.FindStringSubmatch(trim); len(m) == 3 {
			out = append(out, Component{
				Name:       m[1],
				Version:    m[2],
				Ecosystem:  "pypi",
				Direct:     true,
				SourceFile: path,
			})
		}
	}
	return out
}

func parseTOMLLock(path, body, ecosystem string) []Component {
	var out []Component
	var curName, curVer string
	flush := func() {
		if curName != "" && curVer != "" {
			out = append(out, Component{
				Name:       curName,
				Version:    curVer,
				Ecosystem:  ecosystem,
				SourceFile: path,
			})
		}
		curName, curVer = "", ""
	}
	for _, raw := range strings.Split(body, "\n") {
		trim := strings.TrimSpace(raw)
		if trim == "[[package]]" {
			flush()
			continue
		}
		if strings.HasPrefix(trim, "name = ") {
			curName = strings.Trim(strings.TrimPrefix(trim, "name = "), `"'`)
		} else if strings.HasPrefix(trim, "version = ") {
			curVer = strings.Trim(strings.TrimPrefix(trim, "version = "), `"'`)
		}
	}
	flush()
	return out
}

func parsePipfileLock(path, body string) []Component {
	var pf struct {
		Default map[string]struct {
			Version string `json:"version"`
		} `json:"default"`
	}
	if err := json.Unmarshal([]byte(body), &pf); err != nil {
		return nil
	}
	var out []Component
	for name, info := range pf.Default {
		out = append(out, Component{
			Name:       name,
			Version:    strings.TrimPrefix(info.Version, "=="),
			Ecosystem:  "pypi",
			Direct:     true,
			SourceFile: path,
		})
	}
	return out
}

var gemSpecRe = regexp.MustCompile(`^\s{4}([A-Za-z0-9_.\-]+)\s+\(([^)\s]+)\)`)

func parseGemfileLock(path, body string) []Component {
	var out []Component
	inSpecs := false
	for _, line := range strings.Split(body, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "specs:" {
			inSpecs = true
			continue
		}
		if inSpecs && trim == "" {
			inSpecs = false
			continue
		}
		if inSpecs {
			if m := gemSpecRe.FindStringSubmatch(line); len(m) == 3 {
				out = append(out, Component{
					Name:       m[1],
					Version:    m[2],
					Ecosystem:  "gem",
					SourceFile: path,
				})
			}
		}
	}
	return out
}

func mergeUniqueStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
