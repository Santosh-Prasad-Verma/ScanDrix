package teams

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/pkg/models"
)

// Notifier sends Adaptive Cards to Microsoft Teams channels.
type Notifier struct {
	webhookURL    string
	httpClient    *http.Client
	allowLoopback bool
}

// NewNotifier initializes the Teams webhook client.
func NewNotifier(webhookURL string) *Notifier {
	return &Notifier{
		webhookURL: webhookURL,
		httpClient: netguard.NewClient(10, netguard.Options{
			BlockPrivateNetworks: true,
		}),
	}
}

// PostReviewSummary sends an Adaptive Card summarizing pull request review findings.
func (n *Notifier) PostReviewSummary(ctx context.Context, repoName string, prNumber int, prTitle string, findings []models.CodeFinding) error {
	return n.PostInteractiveReviewSummary(ctx, repoName, prNumber, prTitle, "", findings, "")
}

// PostInteractiveReviewSummary sends an Adaptive Card v1.5 with action execution buttons.
func (n *Notifier) PostInteractiveReviewSummary(
	ctx context.Context,
	repoName string,
	prNumber int,
	prTitle string,
	dashboardURL string,
	findings []models.CodeFinding,
	workspaceID string,
) error {
	if n.webhookURL == "" {
		return nil
	}

	opts := netguard.Options{
		AllowHTTPLoopback:    n.allowLoopback,
		BlockPrivateNetworks: !n.allowLoopback,
	}
	if _, err := netguard.Validate(n.webhookURL, opts); err != nil {
		return fmt.Errorf("teams webhook URL blocked by SSRF policy: %w", err)
	}

	payload := BuildInteractiveTeamsCard(repoName, prNumber, prTitle, dashboardURL, findings, workspaceID)

	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.webhookURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed sending teams card: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return fmt.Errorf("teams webhook failed with status: %d", resp.StatusCode)
	}

	return nil
}
