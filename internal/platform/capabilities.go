package platform

import (
	"strings"

	"github.com/scandrix/backend/pkg/models"
)

// ProviderCapabilities describes the SCM integration capabilities supported by a ScanDrix provider adapter.
type ProviderCapabilities struct {
	Provider                    string `json:"provider"`
	DisplayName                 string `json:"displayName"`
	InlineComments              bool   `json:"inlineComments"`
	MultiLineComments           bool   `json:"multiLineComments"`
	InlineSuggestions           bool   `json:"inlineSuggestions"`
	BatchReviews                bool   `json:"batchReviews"`
	ThreadResolution            bool   `json:"threadResolution"`
	CommitStatus                bool   `json:"commitStatus"`
	CheckRuns                   bool   `json:"checkRuns"`
	PullRequestApproval         bool   `json:"pullRequestApproval"`
	PullRequestMerge            bool   `json:"pullRequestMerge"`
	WebhookSignatureVerified    bool   `json:"webhookSignatureVerified"`
	SelfHostedSupported         bool   `json:"selfHostedSupported"`
	SupportsMergeQueue          bool   `json:"supportsMergeQueue"`
	SupportsRefreshBranch       bool   `json:"supportsRefreshBranch"`
	SupportsTeamFilter          bool   `json:"supportsTeamFilter"`
	SupportsAutoClose           bool   `json:"supportsAutoClose"`
	SupportsLabelAutomation     bool   `json:"supportsLabelAutomation"`
	SupportsWalkthroughCheckbox bool   `json:"supportsWalkthroughCheckbox"`
}

var providerCapabilityRegistry = map[string]ProviderCapabilities{
	string(models.ProviderGitHub): {
		Provider:                    string(models.ProviderGitHub),
		DisplayName:                 "GitHub",
		InlineComments:              true,
		MultiLineComments:           true,
		InlineSuggestions:           true,
		BatchReviews:                true,
		ThreadResolution:            true,
		CommitStatus:                true,
		CheckRuns:                   true,
		PullRequestApproval:         true,
		PullRequestMerge:            true,
		WebhookSignatureVerified:    true,
		SelfHostedSupported:         true,
		SupportsMergeQueue:          true,
		SupportsRefreshBranch:       true,
		SupportsTeamFilter:          true,
		SupportsAutoClose:           true,
		SupportsLabelAutomation:     true,
		SupportsWalkthroughCheckbox: true,
	},
	string(models.ProviderGitLab): {
		Provider:                    string(models.ProviderGitLab),
		DisplayName:                 "GitLab",
		InlineComments:              true,
		MultiLineComments:           false,
		InlineSuggestions:           true,
		BatchReviews:                false,
		ThreadResolution:            true,
		CommitStatus:                true,
		CheckRuns:                   false,
		PullRequestApproval:         true,
		PullRequestMerge:            true,
		WebhookSignatureVerified:    true,
		SelfHostedSupported:         true,
		SupportsMergeQueue:          true,
		SupportsRefreshBranch:       false,
		SupportsTeamFilter:          false,
		SupportsAutoClose:           true,
		SupportsLabelAutomation:     true,
		SupportsWalkthroughCheckbox: false,
	},
	string(models.ProviderBitbucket): {
		Provider:                    string(models.ProviderBitbucket),
		DisplayName:                 "Bitbucket",
		InlineComments:              true,
		MultiLineComments:           false,
		InlineSuggestions:           false,
		BatchReviews:                false,
		ThreadResolution:            true,
		CommitStatus:                true,
		CheckRuns:                   false,
		PullRequestApproval:         true,
		PullRequestMerge:            true,
		WebhookSignatureVerified:    true,
		SelfHostedSupported:         true,
		SupportsMergeQueue:          false,
		SupportsRefreshBranch:       false,
		SupportsTeamFilter:          false,
		SupportsAutoClose:           true,
		SupportsLabelAutomation:     false,
		SupportsWalkthroughCheckbox: false,
	},
	string(models.ProviderAzure): {
		Provider:                    string(models.ProviderAzure),
		DisplayName:                 "Azure Repos",
		InlineComments:              true,
		MultiLineComments:           true,
		InlineSuggestions:           false,
		BatchReviews:                false,
		ThreadResolution:            true,
		CommitStatus:                true,
		CheckRuns:                   false,
		PullRequestApproval:         true,
		PullRequestMerge:            true,
		WebhookSignatureVerified:    true,
		SelfHostedSupported:         true,
		SupportsMergeQueue:          false,
		SupportsRefreshBranch:       false,
		SupportsTeamFilter:          false,
		SupportsAutoClose:           true,
		SupportsLabelAutomation:     true,
		SupportsWalkthroughCheckbox: false,
	},
	string(models.ProviderForgejo): {
		Provider:                    string(models.ProviderForgejo),
		DisplayName:                 "Forgejo / Gitea",
		InlineComments:              true,
		MultiLineComments:           false,
		InlineSuggestions:           false,
		BatchReviews:                true,
		ThreadResolution:            true,
		CommitStatus:                true,
		CheckRuns:                   true,
		PullRequestApproval:         true,
		PullRequestMerge:            true,
		WebhookSignatureVerified:    true,
		SelfHostedSupported:         true,
		SupportsMergeQueue:          false,
		SupportsRefreshBranch:       false,
		SupportsTeamFilter:          false,
		SupportsAutoClose:           true,
		SupportsLabelAutomation:     true,
		SupportsWalkthroughCheckbox: false,
	},
}

// AllProviderCapabilities returns a copy of the capability registry keyed by canonical SCM provider ID.
func AllProviderCapabilities() map[string]ProviderCapabilities {
	out := make(map[string]ProviderCapabilities, len(providerCapabilityRegistry))
	for k, v := range providerCapabilityRegistry {
		out[k] = v
	}
	return out
}

// GetProviderCapabilities resolves capabilities for provider ID or common aliases such as azure_repos and gitea.
func GetProviderCapabilities(provider string) (ProviderCapabilities, bool) {
	norm := strings.ToLower(strings.TrimSpace(provider))
	switch norm {
	case "azure_repos", "azure-repos", "azuredevops", "azure-devops", "ado":
		norm = string(models.ProviderAzure)
	case "gitea":
		norm = string(models.ProviderForgejo)
	}
	caps, ok := providerCapabilityRegistry[norm]
	return caps, ok
}
