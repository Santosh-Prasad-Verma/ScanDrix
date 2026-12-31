// ScanDrix AI - Enterprise Multi-Agent Code Review Platform
// Copyright (c) 2026 ScanDrix Authors. All rights reserved.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).
// Domain: scandrix.dev

package knowledge

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// DependencyKind specifies the coupling between repositories or packages.
type DependencyKind string

const (
	DepKindInternalMonorepo DependencyKind = "INTERNAL_MONOREPO"
	DepKindLinkedRepository DependencyKind = "LINKED_REPOSITORY"
	DepKindSharedProtobuf   DependencyKind = "SHARED_PROTOBUF"
	DepKindOpenAPIContract  DependencyKind = "OPENAPI_CONTRACT"
)

// ContractSignature represents an exported programmatic interface or schema contract.
type ContractSignature struct {
	Name       string   `json:"name"`
	Package    string   `json:"package"`
	Kind       string   `json:"kind"` // "STRUCT", "INTERFACE", "FUNCTION", "ENDPOINT"
	Fields     []string `json:"fields,omitempty"`
	Params     []string `json:"params,omitempty"`
	Returns    []string `json:"returns,omitempty"`
	IsExported bool     `json:"is_exported"`
	Deprecate  bool     `json:"deprecate"`
}

// PackageNode models a module or package in a monorepo or linked repo.
type PackageNode struct {
	WorkspaceID string              `json:"workspace_id,omitempty"`
	ID          string              `json:"id"`
	RepoName    string              `json:"repo_name"`
	PackagePath string              `json:"package_path"`
	Contracts   []ContractSignature `json:"contracts"`
	DependsOn   []string            `json:"depends_on"` // List of package IDs
}

func scopedPkgKey(workspaceID, pkgID string) string {
	if workspaceID == "" {
		return pkgID
	}
	return workspaceID + "\x00" + pkgID
}

// BreakingChangeKind categorizes the severity of a cross-package contract violation.
type BreakingChangeKind string

const (
	BreakingDeletedSymbol  BreakingChangeKind = "DELETED_SYMBOL"
	BreakingFieldRemoval   BreakingChangeKind = "FIELD_REMOVAL"
	BreakingParamMismatch  BreakingChangeKind = "PARAM_MISMATCH"
	BreakingReturnMismatch BreakingChangeKind = "RETURN_MISMATCH"
)

// CrossRepoBreakingChange details an incompatibility introduced between modules.
type CrossRepoBreakingChange struct {
	SourceRepo      string             `json:"source_repo"`
	SourcePackage   string             `json:"source_package"`
	ImpactedRepo    string             `json:"impacted_repo"`
	ImpactedPackage string             `json:"impacted_package"`
	SymbolName      string             `json:"symbol_name"`
	Kind            BreakingChangeKind `json:"kind"`
	Description     string             `json:"description"`
	Remediation     string             `json:"remediation"`
}

// CrossRepoBlastRadiusReport summarizes the upstream/downstream impact across repositories.
type CrossRepoBlastRadiusReport struct {
	ChangedRepo          string                    `json:"changed_repo"`
	ChangedPackages      []string                  `json:"changed_packages"`
	DirectDependents     []string                  `json:"direct_dependents"`
	TransitiveDependents []string                  `json:"transitive_dependents"`
	BreakingChanges      []CrossRepoBreakingChange `json:"breaking_changes"`
	TopologicalOrder     []string                  `json:"topological_order"`
	HasCyclicDependency  bool                      `json:"has_cyclic_dependency"`
	CycleTrace           []string                  `json:"cycle_trace,omitempty"`
	CrossRepoRiskScore   float64                   `json:"cross_repo_risk_score"` // 0.0 to 1.0
	GeneratedAt          time.Time                 `json:"generated_at"`
}

// LinkedRepoGraphEngine manages multi-repository package dependency DAGs, contract validations,
// and cross-repository blast-radius calculations.
type LinkedRepoGraphEngine struct {
	mu         sync.RWMutex
	packages   map[string]*PackageNode // packageID -> PackageNode
	dependents map[string][]string     // packageID -> []dependentPackageIDs
}

// NewLinkedRepoGraphEngine constructs a new graph engine.
func NewLinkedRepoGraphEngine() *LinkedRepoGraphEngine {
	return &LinkedRepoGraphEngine{
		packages:   make(map[string]*PackageNode),
		dependents: make(map[string][]string),
	}
}

// RegisterPackage adds or updates a package node in the multi-repository graph.
func (g *LinkedRepoGraphEngine) RegisterPackage(pkg PackageNode) {
	g.mu.Lock()
	defer g.mu.Unlock()

	cp := pkg
	g.packages[scopedPkgKey(pkg.WorkspaceID, pkg.ID)] = &cp

	// Rebuild reverse dependency index
	g.rebuildDependents()
}

func (g *LinkedRepoGraphEngine) rebuildDependents() {
	g.dependents = make(map[string][]string)
	for pkgKey, node := range g.packages {
		for _, depID := range node.DependsOn {
			depKey := scopedPkgKey(node.WorkspaceID, depID)
			g.dependents[depKey] = append(g.dependents[depKey], pkgKey)
		}
	}
}

// AnalyzeCrossRepoBlastRadius evaluates modified packages against dependent services.
func (g *LinkedRepoGraphEngine) AnalyzeCrossRepoBlastRadius(
	ctx context.Context,
	changedRepo string,
	changedPkgIDs []string,
	modifiedContracts []ContractSignature,
) CrossRepoBlastRadiusReport {
	return g.AnalyzeWorkspaceCrossRepoBlastRadius(ctx, "", changedRepo, changedPkgIDs, modifiedContracts)
}

// AnalyzeWorkspaceCrossRepoBlastRadius evaluates modified packages strictly within workspaceID
// so identical package IDs from distinct tenants never collide or leak dependents.
func (g *LinkedRepoGraphEngine) AnalyzeWorkspaceCrossRepoBlastRadius(
	ctx context.Context,
	workspaceID string,
	changedRepo string,
	changedPkgIDs []string,
	modifiedContracts []ContractSignature,
) CrossRepoBlastRadiusReport {
	g.mu.RLock()
	defer g.mu.RUnlock()

	report := CrossRepoBlastRadiusReport{
		ChangedRepo:          changedRepo,
		ChangedPackages:      changedPkgIDs,
		DirectDependents:     make([]string, 0),
		TransitiveDependents: make([]string, 0),
		BreakingChanges:      make([]CrossRepoBreakingChange, 0),
		GeneratedAt:          time.Now().UTC(),
	}

	directSet := make(map[string]struct{})
	transitiveSet := make(map[string]struct{})

	// 1. Direct dependents traversal
	for _, pkgID := range changedPkgIDs {
		deps := g.dependents[scopedPkgKey(workspaceID, pkgID)]
		for _, depKey := range deps {
			directSet[depKey] = struct{}{}
		}
	}

	// 2. Transitive dependents traversal (BFS)
	queue := make([]string, 0, len(directSet))
	for depKey := range directSet {
		if node, ok := g.packages[depKey]; ok {
			report.DirectDependents = append(report.DirectDependents, node.ID)
		} else {
			report.DirectDependents = append(report.DirectDependents, depKey)
		}
		queue = append(queue, depKey)
	}

	for len(queue) > 0 {
		currKey := queue[0]
		queue = queue[1:]

		downstreams := g.dependents[currKey]
		for _, downKey := range downstreams {
			if _, seenDirect := directSet[downKey]; seenDirect {
				continue
			}
			if _, seenTrans := transitiveSet[downKey]; !seenTrans {
				transitiveSet[downKey] = struct{}{}
				queue = append(queue, downKey)
			}
		}
	}

	for transKey := range transitiveSet {
		if node, ok := g.packages[transKey]; ok {
			report.TransitiveDependents = append(report.TransitiveDependents, node.ID)
		} else {
			report.TransitiveDependents = append(report.TransitiveDependents, transKey)
		}
	}

	sort.Strings(report.DirectDependents)
	sort.Strings(report.TransitiveDependents)

	// 3. Breaking changes evaluation against dependent contracts
	report.BreakingChanges = g.detectContractBreakingChanges(workspaceID, changedRepo, changedPkgIDs, modifiedContracts)

	// 4. Topological sort & cycle detection
	topo, hasCycle, cycle := g.computeTopologicalSort(workspaceID)
	report.TopologicalOrder = topo
	report.HasCyclicDependency = hasCycle
	report.CycleTrace = cycle

	// 5. Composite Risk Score calculation
	totalImpacted := len(report.DirectDependents) + len(report.TransitiveDependents)
	riskScore := 0.20 + (float64(totalImpacted) * 0.15) + (float64(len(report.BreakingChanges)) * 0.25)
	if hasCycle {
		riskScore += 0.30
	}
	if riskScore > 1.0 {
		riskScore = 1.0
	}
	report.CrossRepoRiskScore = riskScore

	return report
}

func (g *LinkedRepoGraphEngine) detectContractBreakingChanges(
	workspaceID string,
	changedRepo string,
	changedPkgIDs []string,
	modifiedContracts []ContractSignature,
) []CrossRepoBreakingChange {
	if len(modifiedContracts) == 0 {
		return nil
	}

	var breaking []CrossRepoBreakingChange
	modMap := make(map[string]ContractSignature, len(modifiedContracts))
	for _, c := range modifiedContracts {
		modMap[c.Name] = c
	}

	for _, pkgID := range changedPkgIDs {
		pkgKey := scopedPkgKey(workspaceID, pkgID)
		originalPkg, exists := g.packages[pkgKey]
		if !exists {
			continue
		}

		dependents := g.dependents[pkgKey]
		for _, depKey := range dependents {
			depPkg := g.packages[depKey]
			depRepo := ""
			depID := depKey
			if depPkg != nil {
				depRepo = depPkg.RepoName
				depID = depPkg.ID
			}

			// Cross-examine original contracts
			for _, origContract := range originalPkg.Contracts {
				newContract, modified := modMap[origContract.Name]
				if !modified {
					// Contract was removed entirely!
					breaking = append(breaking, CrossRepoBreakingChange{
						SourceRepo:      changedRepo,
						SourcePackage:   pkgID,
						ImpactedRepo:    depRepo,
						ImpactedPackage: depID,
						SymbolName:      origContract.Name,
						Kind:            BreakingDeletedSymbol,
						Description:     fmt.Sprintf("Exported contract symbol `%s` was deleted or unexported, breaking dependent package `%s`.", origContract.Name, depID),
						Remediation:     "Restore symbol with a deprecation notice instead of immediate deletion.",
					})
					continue
				}

				// Check removed struct/interface fields
				removedFields := findRemovedElements(origContract.Fields, newContract.Fields)
				for _, rf := range removedFields {
					breaking = append(breaking, CrossRepoBreakingChange{
						SourceRepo:      changedRepo,
						SourcePackage:   pkgID,
						ImpactedRepo:    depRepo,
						ImpactedPackage: depID,
						SymbolName:      fmt.Sprintf("%s.%s", origContract.Name, rf),
						Kind:            BreakingFieldRemoval,
						Description:     fmt.Sprintf("Field `%s` was removed from contract `%s` consumed by `%s`.", rf, origContract.Name, depID),
						Remediation:     "Maintain field backwards compatibility or introduce a versioned schema.",
					})
				}

				// Check added function parameters (calling convention mismatch)
				if len(newContract.Params) > len(origContract.Params) {
					breaking = append(breaking, CrossRepoBreakingChange{
						SourceRepo:      changedRepo,
						SourcePackage:   pkgID,
						ImpactedRepo:    depRepo,
						ImpactedPackage: depID,
						SymbolName:      origContract.Name,
						Kind:            BreakingParamMismatch,
						Description:     fmt.Sprintf("Function signature `%s` added %d parameters without default fallback.", origContract.Name, len(newContract.Params)-len(origContract.Params)),
						Remediation:     "Use functional options or variadic parameters to avoid breaking callers.",
					})
				}
			}
		}
	}

	return breaking
}

// computeTopologicalSort runs Kahn's algorithm to determine build/validation order and cycles.
func (g *LinkedRepoGraphEngine) computeTopologicalSort(workspaceID string) ([]string, bool, []string) {
	inDegree := make(map[string]int)
	scopedCount := 0
	for pkgKey, node := range g.packages {
		if node.WorkspaceID != workspaceID {
			continue
		}
		inDegree[pkgKey] = 0
		scopedCount++
	}

	for pkgKey, node := range g.packages {
		if node.WorkspaceID != workspaceID {
			continue
		}
		for _, dep := range node.DependsOn {
			depKey := scopedPkgKey(workspaceID, dep)
			if _, exists := inDegree[depKey]; exists {
				inDegree[pkgKey]++
			}
		}
	}

	var zeroQueue []string
	for pkgKey, deg := range inDegree {
		if deg == 0 {
			zeroQueue = append(zeroQueue, pkgKey)
		}
	}
	sort.Strings(zeroQueue)

	var topo []string
	for len(zeroQueue) > 0 {
		curr := zeroQueue[0]
		zeroQueue = zeroQueue[1:]
		if node, ok := g.packages[curr]; ok {
			topo = append(topo, node.ID)
		} else {
			topo = append(topo, curr)
		}

		for _, dependent := range g.dependents[curr] {
			if _, ok := inDegree[dependent]; !ok {
				continue
			}
			inDegree[dependent]--
			if inDegree[dependent] == 0 {
				zeroQueue = append(zeroQueue, dependent)
			}
		}
	}

	if len(topo) < scopedCount {
		// Cycle detected
		var cyclicNodes []string
		for pkgKey, deg := range inDegree {
			if deg > 0 {
				if node, ok := g.packages[pkgKey]; ok {
					cyclicNodes = append(cyclicNodes, node.ID)
				} else {
					cyclicNodes = append(cyclicNodes, pkgKey)
				}
			}
		}
		sort.Strings(cyclicNodes)
		return topo, true, cyclicNodes
	}

	return topo, false, nil
}

func findRemovedElements(original, updated []string) []string {
	upMap := make(map[string]struct{}, len(updated))
	for _, u := range updated {
		upMap[u] = struct{}{}
	}

	var removed []string
	for _, o := range original {
		if _, exists := upMap[o]; !exists {
			removed = append(removed, o)
		}
	}
	return removed
}
