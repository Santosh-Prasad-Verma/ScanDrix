package artifacts

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/scandrix/backend/internal/review/knowledge"
)

const (
	DefaultMaxDiagramDepth        = 3
	DefaultMaxDiagramParticipants = 12
	DefaultMaxDiagramEdges        = 40
)

type diagramEdge struct {
	from  string
	to    string
	label string
}

// GenerateSequenceDiagram renders a bounded Mermaid sequenceDiagram from PR changed files
// and the AST CallGraph (maxDepth=3, maxParticipants=12, maxEdges=40).
func GenerateSequenceDiagram(changedFiles []string, index *knowledge.SymbolIndex, graph *knowledge.CallGraph) (string, error) {
	if len(changedFiles) == 0 {
		return "", errors.New("at least one changed file is required to build sequence diagram")
	}

	var roots []string
	rootSet := make(map[string]struct{})
	if index != nil {
		for _, f := range changedFiles {
			for _, def := range index.GetDefinitionsInFile(f) {
				if def.Name != "" {
					if _, exists := rootSet[def.Name]; !exists {
						rootSet[def.Name] = struct{}{}
						roots = append(roots, def.Name)
					}
				}
			}
		}
	}
	sort.Strings(roots)

	edges := collectBoundedEdges(roots, changedFiles, graph, DefaultMaxDiagramDepth, DefaultMaxDiagramParticipants, DefaultMaxDiagramEdges)
	if len(edges) == 0 {
		// Deterministic file-flow diagram when symbol graph has zero cross-function edges
		edges = buildFallbackFileFlow(changedFiles, DefaultMaxDiagramParticipants)
	}

	participants, participantIDs := extractSortedParticipants(edges, DefaultMaxDiagramParticipants)

	var sb strings.Builder
	sb.WriteString("sequenceDiagram\n")
	for _, p := range participants {
		id := participantIDs[p]
		sb.WriteString(fmt.Sprintf("    participant %s as %s\n", id, sanitizeMermaidLabel(p)))
	}
	written := 0
	for _, e := range edges {
		if written >= DefaultMaxDiagramEdges {
			break
		}
		fromID, okF := participantIDs[e.from]
		toID, okT := participantIDs[e.to]
		if !okF || !okT {
			continue
		}
		sb.WriteString(fmt.Sprintf("    %s->>+%s: %s\n", fromID, toID, sanitizeMermaidLabel(e.label)))
		sb.WriteString(fmt.Sprintf("    %s-->>-%s: return\n", toID, fromID))
		written++
	}

	out := strings.TrimSpace(sb.String())
	if err := ValidateMermaidSequenceDiagram(out); err != nil {
		return "", err
	}
	return out, nil
}

// ValidateMermaidSequenceDiagram checks syntax structure and enforces hard anti-bloat caps.
func ValidateMermaidSequenceDiagram(src string) error {
	lines := strings.Split(strings.TrimSpace(src), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "sequenceDiagram" {
		return errors.New("mermaid sequence diagram must start with sequenceDiagram")
	}
	participants := 0
	callEdges := 0
	for _, line := range lines[1:] {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "participant ") {
			participants++
			continue
		}
		if strings.Contains(trimmed, "->>") {
			callEdges++
		}
	}
	if participants == 0 || participants > DefaultMaxDiagramParticipants {
		return fmt.Errorf("sequence diagram participant count %d out of bounds [1,%d]", participants, DefaultMaxDiagramParticipants)
	}
	if callEdges == 0 || callEdges > DefaultMaxDiagramEdges {
		return fmt.Errorf("sequence diagram edge count %d out of bounds [1,%d]", callEdges, DefaultMaxDiagramEdges)
	}
	return nil
}

func collectBoundedEdges(
	roots []string,
	changedFiles []string,
	graph *knowledge.CallGraph,
	maxDepth, maxParticipants, maxEdges int,
) []diagramEdge {
	if graph == nil || len(roots) == 0 {
		return nil
	}

	type queueItem struct {
		node  string
		depth int
	}
	visited := make(map[string]bool)
	participants := make(map[string]struct{})
	edgeSeen := make(map[string]bool)
	var edges []diagramEdge

	q := make([]queueItem, 0, len(roots))
	for _, r := range roots {
		q = append(q, queueItem{node: r, depth: 0})
		participants[r] = struct{}{}
	}

	for len(q) > 0 && len(edges) < maxEdges {
		cur := q[0]
		q = q[1:]
		if cur.depth >= maxDepth || visited[cur.node] {
			continue
		}
		visited[cur.node] = true

		// Outbound calls
		callees := graph.GetCallees(cur.node)
		sort.Slice(callees, func(i, j int) bool {
			return callees[i].CalleeName < callees[j].CalleeName
		})
		for _, c := range callees {
			if len(edges) >= maxEdges {
				break
			}
			if c.CalleeName == "" || c.CalleeName == cur.node {
				continue
			}
			if _, exists := participants[c.CalleeName]; !exists && len(participants) >= maxParticipants {
				continue
			}
			participants[c.CalleeName] = struct{}{}
			key := cur.node + "->" + c.CalleeName
			if !edgeSeen[key] {
				edgeSeen[key] = true
				edges = append(edges, diagramEdge{
					from:  cur.node,
					to:    c.CalleeName,
					label: c.CalleeName + "()",
				})
				q = append(q, queueItem{node: c.CalleeName, depth: cur.depth + 1})
			}
		}

		// Inbound callers (depth 0/1) so reviewers see entrypoints into changed code
		if cur.depth == 0 {
			callers := graph.GetCallers(cur.node)
			sort.Slice(callers, func(i, j int) bool {
				return callers[i].CallerName < callers[j].CallerName
			})
			for _, clr := range callers {
				if len(edges) >= maxEdges {
					break
				}
				if clr.CallerName == "" || clr.CallerName == cur.node {
					continue
				}
				if _, exists := participants[clr.CallerName]; !exists && len(participants) >= maxParticipants {
					continue
				}
				participants[clr.CallerName] = struct{}{}
				key := clr.CallerName + "->" + cur.node
				if !edgeSeen[key] {
					edgeSeen[key] = true
					edges = append(edges, diagramEdge{
						from:  clr.CallerName,
						to:    cur.node,
						label: "calls " + cur.node + "()",
					})
				}
			}
		}
	}

	_ = changedFiles
	return edges
}

func buildFallbackFileFlow(changedFiles []string, maxParticipants int) []diagramEdge {
	limit := minInt(len(changedFiles), maxParticipants-1)
	var edges []diagramEdge
	for i := 0; i < limit; i++ {
		f := strings.TrimSpace(changedFiles[i])
		if f == "" {
			continue
		}
		edges = append(edges, diagramEdge{
			from:  "Caller",
			to:    f,
			label: "PR change",
		})
	}
	return edges
}

func extractSortedParticipants(edges []diagramEdge, limit int) ([]string, map[string]string) {
	seen := make(map[string]struct{})
	var list []string
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; !ok && len(list) < limit {
			seen[name] = struct{}{}
			list = append(list, name)
		}
	}
	for _, e := range edges {
		add(e.from)
		add(e.to)
	}
	idMap := make(map[string]string, len(list))
	for i, name := range list {
		idMap[name] = fmt.Sprintf("P%d", i+1)
	}
	return list, idMap
}

func sanitizeMermaidLabel(s string) string {
	s = strings.NewReplacer("\r", " ", "\n", " ", ";", ",", "\"", "'", "`", "").Replace(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 48 {
			break
		}
	}
	if b.Len() == 0 {
		return "component"
	}
	return b.String()
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
