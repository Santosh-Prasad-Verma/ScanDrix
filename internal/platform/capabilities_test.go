package platform

import (
	"testing"

	"github.com/scandrix/backend/pkg/models"
)

func TestAllProviderCapabilities_CoversAllCanonicalProviders(t *testing.T) {
	all := AllProviderCapabilities()
	expected := []models.SCMProvider{
		models.ProviderGitHub,
		models.ProviderGitLab,
		models.ProviderBitbucket,
		models.ProviderAzure,
		models.ProviderForgejo,
	}
	if len(all) != len(expected) {
		t.Fatalf("expected %d providers, got %d", len(expected), len(all))
	}
	for _, p := range expected {
		caps, ok := all[string(p)]
		if !ok {
			t.Fatalf("missing provider %q from AllProviderCapabilities", p)
		}
		if caps.Provider != string(p) || caps.DisplayName == "" {
			t.Fatalf("incomplete capability entry for %q: %+v", p, caps)
		}
		if !caps.InlineComments || !caps.CommitStatus || !caps.WebhookSignatureVerified {
			t.Fatalf("expected core SCM features enabled for %q: %+v", p, caps)
		}
	}
}

func TestGetProviderCapabilities_AliasesAndUnknown(t *testing.T) {
	ado, ok := GetProviderCapabilities("azure_repos")
	if !ok || ado.Provider != string(models.ProviderAzure) || !ado.MultiLineComments {
		t.Fatalf("expected azure_repos alias to resolve to Azure Repos capabilities, got ok=%v %+v", ok, ado)
	}
	gitea, ok := GetProviderCapabilities("Gitea")
	if !ok || gitea.Provider != string(models.ProviderForgejo) || !gitea.CheckRuns {
		t.Fatalf("expected Gitea alias to resolve to Forgejo capabilities, got ok=%v %+v", ok, gitea)
	}
	if _, ok := GetProviderCapabilities("unknown-vcs"); ok {
		t.Fatal("expected unknown provider lookup to return false")
	}
}

func TestAllProviderCapabilities_TriageAndVerifyFlags(t *testing.T) {
	all := AllProviderCapabilities()

	gh := all[string(models.ProviderGitHub)]
	if !gh.SupportsMergeQueue || !gh.SupportsRefreshBranch || !gh.SupportsTeamFilter ||
		!gh.SupportsAutoClose || !gh.SupportsLabelAutomation || !gh.SupportsWalkthroughCheckbox {
		t.Fatalf("expected all 6 triage/verify capability flags enabled for GitHub, got %+v", gh)
	}

	gl := all[string(models.ProviderGitLab)]
	if !gl.SupportsMergeQueue || gl.SupportsRefreshBranch || gl.SupportsTeamFilter ||
		!gl.SupportsAutoClose || !gl.SupportsLabelAutomation || gl.SupportsWalkthroughCheckbox {
		t.Fatalf("unexpected GitLab triage/verify capability flags: %+v", gl)
	}

	bb := all[string(models.ProviderBitbucket)]
	if bb.SupportsMergeQueue || !bb.SupportsAutoClose || bb.SupportsLabelAutomation {
		t.Fatalf("unexpected Bitbucket triage/verify capability flags: %+v", bb)
	}

	ado := all[string(models.ProviderAzure)]
	if ado.SupportsMergeQueue || !ado.SupportsAutoClose || !ado.SupportsLabelAutomation {
		t.Fatalf("unexpected Azure Repos triage/verify capability flags: %+v", ado)
	}

	fg := all[string(models.ProviderForgejo)]
	if fg.SupportsMergeQueue || !fg.SupportsAutoClose || !fg.SupportsLabelAutomation {
		t.Fatalf("unexpected Forgejo triage/verify capability flags: %+v", fg)
	}
}
