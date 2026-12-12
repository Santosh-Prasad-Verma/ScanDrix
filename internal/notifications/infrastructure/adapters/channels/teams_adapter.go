package channels

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/scandrix/backend/internal/netguard"
	"github.com/scandrix/backend/internal/notifications/domain/contracts"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
)

// TeamsChannelAdapter formats and delivers MessageCard notifications to Microsoft Teams incoming webhooks.
type TeamsChannelAdapter struct {
	defaultURL   string
	httpClient   *http.Client
	netguardOpts netguard.Options
}

// NewTeamsChannelAdapter creates a Microsoft Teams adapter enforcing private-network SSRF protection.
func NewTeamsChannelAdapter(defaultURL string) *TeamsChannelAdapter {
	return NewTeamsChannelAdapterWithOptions(defaultURL, defaultChannelNetguardOptions())
}

// NewTeamsChannelAdapterWithOptions creates a Microsoft Teams adapter with explicit netguard policy options.
func NewTeamsChannelAdapterWithOptions(defaultURL string, opts netguard.Options) *TeamsChannelAdapter {
	return &TeamsChannelAdapter{
		defaultURL:   defaultURL,
		httpClient:   newGuardedHTTPClient(opts),
		netguardOpts: opts,
	}
}

// Channel returns enums.ChannelTeams.
func (a *TeamsChannelAdapter) Channel() enums.Channel {
	return enums.ChannelTeams
}

// Deliver formats a Teams MessageCard payload and posts to the designated webhook URL.
func (a *TeamsChannelAdapter) Deliver(ctx context.Context, deliveryCtx contracts.DeliveryContext) error {
	webhookURL := a.defaultURL
	if custom, ok := deliveryCtx.Metadata["teamsWebhookUrl"].(string); ok && custom != "" {
		webhookURL = custom
	}
	if webhookURL == "" {
		return fmt.Errorf("no teams webhook URL provided")
	}
	if err := validateTargetURL(webhookURL, a.netguardOpts); err != nil {
		return err
	}

	themeColor := "4f46e5" // Indigo
	switch deliveryCtx.Criticality {
	case enums.CriticalityCritical, enums.CriticalitySystem:
		themeColor = "e11d48"
	case enums.CriticalityTransactional:
		themeColor = "ea580c"
	}

	facts := []map[string]string{
		{"name": "Event", "value": string(deliveryCtx.Event)},
		{"name": "Priority", "value": string(deliveryCtx.Criticality)},
	}
	if repoName, ok := deliveryCtx.Metadata["repoName"].(string); ok && repoName != "" {
		facts = append(facts, map[string]string{"name": "Repository", "value": repoName})
	}

	payload := map[string]any{
		"@type":      "MessageCard",
		"@context":   "https://schema.org/extensions",
		"themeColor": themeColor,
		"summary":    deliveryCtx.Title,
		"sections": []map[string]any{
			{
				"activityTitle": deliveryCtx.Title,
				"text":          deliveryCtx.Body,
				"facts":         facts,
				"markdown":      true,
			},
		},
	}

	if deliveryCtx.CtaURL != "" {
		payload["potentialAction"] = []map[string]any{
			{
				"@type": "OpenUri",
				"name":  "View Details in ScanDrix",
				"targets": []map[string]string{
					{"os": "default", "uri": deliveryCtx.CtaURL},
				},
			},
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal teams payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("failed to build teams request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ScanDrix-Notification-Engine/1.0")

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("teams request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("teams webhook error %d: %s", resp.StatusCode, string(respBody))
	}

	return nil
}
