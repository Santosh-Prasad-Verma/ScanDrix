package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/scandrix/backend/internal/sandbox/contracts"
)

type stubForensicProvider struct {
	name            string
	items           []contracts.RemoteSandboxSummary
	destroyed       []string
	requireNonEmpty bool
}

func (s *stubForensicProvider) ProviderName() string { return s.name }
func (s *stubForensicProvider) ListRemoteSandboxes(_ context.Context, envTag string) ([]contracts.RemoteSandboxSummary, error) {
	if envTag == "" {
		if s.requireNonEmpty {
			return nil, errors.New("ListRemoteSandboxes requires non-empty envTag")
		}
		return s.items, nil
	}
	var out []contracts.RemoteSandboxSummary
	for _, it := range s.items {
		if it.Metadata["env"] == envTag {
			out = append(out, it)
		}
	}
	return out, nil
}
func (s *stubForensicProvider) DestroyExternal(_ context.Context, id string) error {
	s.destroyed = append(s.destroyed, id)
	return nil
}

func TestRunFallbackForensicExport_ExportsBeforeDeleteAndScopesEnv(t *testing.T) {
	prov := &stubForensicProvider{
		name: "instabox",
		items: []contracts.RemoteSandboxSummary{
			{ProviderName: "instabox", ExternalID: "m_prod_1", State: "running", Metadata: map[string]string{"env": "production"}},
			{ProviderName: "instabox", ExternalID: "m_prod_2", State: "paused", Metadata: map[string]string{"env": "production"}},
			{ProviderName: "instabox", ExternalID: "m_dev_1", State: "running", Metadata: map[string]string{"env": "development"}},
		},
	}

	outDir := t.TempDir()
	rep, err := runFallbackForensicExport(context.Background(), prov, fallbackForensicConfig{
		TargetEnv:     "production",
		OutDir:        outDir,
		ConfirmDelete: false,
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if rep.MatchedSandboxes != 2 || rep.RunningCount != 1 || rep.PausedCount != 1 || rep.DeletedCount != 0 || len(prov.destroyed) != 0 {
		t.Fatalf("unexpected read-only export report: %+v destroyed=%v", rep, prov.destroyed)
	}
	data, err := os.ReadFile(filepath.Join(outDir, "instabox_sandboxes.json"))
	if err != nil {
		t.Fatalf("expected artifact written: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("invalid artifact JSON: %v", err)
	}

	repDel, err := runFallbackForensicExport(context.Background(), prov, fallbackForensicConfig{
		TargetEnv:     "production",
		SandboxIDs:    map[string]struct{}{"m_prod_2": {}},
		OutDir:        outDir,
		ConfirmDelete: true,
	})
	if err != nil {
		t.Fatalf("unexpected delete export error: %v", err)
	}
	if repDel.MatchedSandboxes != 1 || repDel.DeletedCount != 1 || len(prov.destroyed) != 1 || prov.destroyed[0] != "m_prod_2" {
		t.Fatalf("unexpected filtered delete report: %+v destroyed=%v", repDel, prov.destroyed)
	}

	// Verify -all-envs works even when providers strictly require non-empty envTag (e.g. instabox/sandscale).
	strictProv := &stubForensicProvider{
		name:            "sandscale",
		requireNonEmpty: true,
		items:           prov.items,
	}
	repAll, err := runFallbackForensicExport(context.Background(), strictProv, fallbackForensicConfig{
		AllEnvs: true,
		OutDir:  outDir,
	})
	if err != nil {
		t.Fatalf("expected AllEnvs export to succeed across env tags, got %v", err)
	}
	if repAll.MatchedSandboxes != 3 || repAll.RunningCount != 2 || repAll.PausedCount != 1 {
		t.Fatalf("unexpected AllEnvs report: %+v", repAll)
	}
}
