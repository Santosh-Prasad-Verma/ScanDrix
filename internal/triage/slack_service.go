package triage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/netguard"
)

const (
	slackViewsPublishURL = "https://slack.com/api/views.publish"
	slackPostMessageURL  = "https://slack.com/api/chat.postMessage"
)

// SlackService builds Block Kit Daily Digests and publishes Slack App Home views via views.publish.
type SlackService struct {
	httpClient   *http.Client
	viewsURL     string
	postMsgURL   string
	allowLocal   bool
	dashboardURL string
}

// NewSlackService initializes an SSRF-guarded Slack service for Triage App Home & Digests.
func NewSlackService(dashboardURL string) *SlackService {
	return &SlackService{
		httpClient: netguard.NewClient(15, netguard.Options{
			AllowHostSuffix:      "slack.com",
			BlockPrivateNetworks: true,
		}),
		viewsURL:     slackViewsPublishURL,
		postMsgURL:   slackPostMessageURL,
		dashboardURL: strings.TrimRight(dashboardURL, "/"),
	}
}

// BuildDailyDigestBlocks builds a Slack Block Kit digest of Focus Now/Next PRs and Close Candidates
// plus a deterministic content fingerprint so identical consecutive digests are deduplicated.
func (s *SlackService) BuildDailyDigestBlocks(workspaceName string, focus FocusViewResponse, prURLBase string) (blocks []map[string]any, fingerprint string) {
	if workspaceName == "" {
		workspaceName = "ScanDrix Triage"
	}
	blocks = []map[string]any{
		{
			"type": "header",
			"text": map[string]any{
				"type": "plain_text",
				"text": fmt.Sprintf("%s — Daily Triage Digest", workspaceName),
			},
		},
	}

	var digestLines []string
	addSection := func(title string, list []TriagePR, maxItems int) {
		if len(list) == 0 {
			return
		}
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("*%s (%d)*\n", title, len(list)))
		limit := min(len(list), maxItems)
		for i := 0; i < limit; i++ {
			pr := list[i]
			reason := derefStr(pr.PriorityReason)
			if reason == "" {
				reason = string(pr.WorkflowBucket)
			}
			link := pr.PRURL
			if link == "" && prURLBase != "" {
				link = fmt.Sprintf("%s/triage?pr=%s", strings.TrimRight(prURLBase, "/"), pr.ID)
			}
			line := fmt.Sprintf("• *[%s]* <#%d|%s> — `%s` (%s)", pr.EffectivePriority, pr.PRNumber, pr.Title, pr.WorkflowBucket, reason)
			if link != "" {
				line = fmt.Sprintf("• *[%s]* <%s|#%d %s> — `%s` (%s)", pr.EffectivePriority, link, pr.PRNumber, pr.Title, pr.WorkflowBucket, reason)
			}
			sb.WriteString(line + "\n")
			digestLines = append(digestLines, fmt.Sprintf("%s:%s:%s:%s", pr.ID, pr.HeadSHA, pr.EffectivePriority, pr.WorkflowBucket))
		}
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{
				"type": "mrkdwn",
				"text": strings.TrimSpace(sb.String()),
			},
		})
	}

	addSection("Focus Now", focus.Now, 5)
	addSection("Up Next", focus.Next, 5)

	if len(digestLines) == 0 {
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{
				"type": "mrkdwn",
				"text": "Your triage queue is clear across active Focus lanes.",
			},
		})
	}

	sum := sha256.Sum256([]byte(strings.Join(digestLines, "|")))
	fingerprint = hex.EncodeToString(sum[:])[:20]
	return blocks, fingerprint
}

// BuildAppHomeView constructs a Slack App Home tab (`type: "home"`) showing Now/Next PRs with inline
// interactive actions (Follow, Ignore Close, Bump P0).
func (s *SlackService) BuildAppHomeView(workspaceID uuid.UUID, focus FocusViewResponse, followed map[uuid.UUID]bool) map[string]any {
	blocks := []map[string]any{
		{
			"type": "header",
			"text": map[string]any{
				"type": "plain_text",
				"text": "ScanDrix PR Triage — Focus Lanes",
			},
		},
		{
			"type": "section",
			"text": map[string]any{
				"type": "mrkdwn",
				"text": fmt.Sprintf("*Now:* %d PR(s) (%.1f complexity units)   |   *Next:* %d PR(s)   |   *Later:* %d PR(s)",
					len(focus.Now), focus.UsedNowUnits, len(focus.Next), len(focus.Later)),
			},
		},
		{"type": "divider"},
	}

	appendLane := func(heading string, items []TriagePR, maxItems int) {
		blocks = append(blocks, map[string]any{
			"type": "section",
			"text": map[string]any{"type": "mrkdwn", "text": fmt.Sprintf("*%s*", heading)},
		})
		if len(items) == 0 {
			blocks = append(blocks, map[string]any{
				"type": "context",
				"elements": []map[string]any{
					{"type": "mrkdwn", "text": "_No pull requests in this lane._"},
				},
			})
			return
		}
		for i := 0; i < min(len(items), maxItems); i++ {
			pr := items[i]
			valBytes, _ := json.Marshal(map[string]any{
				"workspace_id": workspaceID.String(),
				"triage_pr_id": pr.ID.String(),
				"pr_number":    pr.PRNumber,
			})
			followLabel := "Follow PR"
			followAction := "triage_follow_pr"
			if followed[pr.ID] {
				followLabel = "Unfollow PR"
				followAction = "triage_unfollow_pr"
			}
			elements := []map[string]any{
				{
					"type":      "button",
					"action_id": followAction,
					"text":      map[string]any{"type": "plain_text", "text": followLabel},
					"value":     string(valBytes),
				},
				{
					"type":      "button",
					"action_id": "triage_bump_p0",
					"text":      map[string]any{"type": "plain_text", "text": "Set P0"},
					"style":     "primary",
					"value":     string(valBytes),
				},
			}
			if pr.CloseNominationSource != nil && *pr.CloseNominationSource != "" {
				elements = append(elements, map[string]any{
					"type":      "button",
					"action_id": "triage_ignore_close",
					"text":      map[string]any{"type": "plain_text", "text": "Ignore Close"},
					"value":     string(valBytes),
				})
			}

			blocks = append(blocks, map[string]any{
				"type": "section",
				"text": map[string]any{
					"type": "mrkdwn",
					"text": fmt.Sprintf("*[%s] #%d %s*\nAuthor: `%s` · Workflow: `%s` · %s",
						pr.EffectivePriority, pr.PRNumber, pr.Title, pr.AuthorGitID, pr.WorkflowBucket, derefStr(pr.PriorityReason)),
				},
			}, map[string]any{
				"type":     "actions",
				"elements": elements,
			})
		}
	}

	appendLane("Focus Now", focus.Now, 6)
	blocks = append(blocks, map[string]any{"type": "divider"})
	appendLane("Up Next", focus.Next, 4)

	return map[string]any{
		"type":   "home",
		"blocks": blocks,
	}
}

// PublishAppHome calls Slack's `views.publish` API using the workspace bot token.
func (s *SlackService) PublishAppHome(ctx context.Context, botToken, slackUserID string, view map[string]any) error {
	if strings.TrimSpace(botToken) == "" || strings.TrimSpace(slackUserID) == "" {
		return fmt.Errorf("slack bot token and slack user id required")
	}
	return s.postSlackAPI(ctx, s.viewsURL, botToken, map[string]any{
		"user_id": slackUserID,
		"view":    view,
	})
}

// PostChannelMessage delivers a digest or notification message to a Slack channel or DM user ID.
func (s *SlackService) PostChannelMessage(ctx context.Context, botToken, channelID string, text string, blocks []map[string]any) error {
	if strings.TrimSpace(botToken) == "" || strings.TrimSpace(channelID) == "" {
		return fmt.Errorf("slack bot token and target channel required")
	}
	return s.postSlackAPI(ctx, s.postMsgURL, botToken, map[string]any{
		"channel": channelID,
		"text":    text,
		"blocks":  blocks,
	})
}

func (s *SlackService) postSlackAPI(ctx context.Context, endpoint, botToken string, payload map[string]any) error {
	if !s.allowLocal {
		if _, err := netguard.Validate(endpoint, netguard.Options{
			AllowHostSuffix:      "slack.com",
			BlockPrivateNetworks: true,
		}); err != nil {
			return fmt.Errorf("slack endpoint blocked by SSRF policy: %w", err)
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+botToken)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("slack api request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("slack api error status %d", resp.StatusCode)
	}
	var slackResp struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &slackResp); err == nil && !slackResp.OK && slackResp.Error != "" {
		return fmt.Errorf("slack api returned error: %s", slackResp.Error)
	}
	return nil
}
