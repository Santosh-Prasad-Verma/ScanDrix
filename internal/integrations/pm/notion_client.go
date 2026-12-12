package pm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/netguard"
)

const notionAPIVersion = "2022-06-28"

// NotionAdapter implements PMAdapter against Notion REST v1 using strict SSRF netguard defense.
type NotionAdapter struct {
	baseURL    string
	apiToken   string
	httpClient *http.Client
}

// NewNotionAdapter creates an SSRF-safe Notion database/page integration adapter.
func NewNotionAdapter(apiToken string) *NotionAdapter {
	return &NotionAdapter{
		baseURL:  "https://api.notion.com",
		apiToken: strings.TrimSpace(apiToken),
		httpClient: netguard.NewClient(30, netguard.Options{
			AllowedHosts:         []string{"api.notion.com"},
			BlockPrivateNetworks: true,
			DisableRedirects:     true,
		}),
	}
}

func (n *NotionAdapter) Platform() PMPlatform {
	return PlatformNotion
}

func (n *NotionAdapter) CreateIssue(ctx context.Context, req IssueCreationRequest) (*PMIssue, error) {
	if strings.TrimSpace(req.ProjectKey) == "" {
		return nil, errors.New("notion database_id (project_key) is required")
	}
	if strings.TrimSpace(n.apiToken) == "" {
		return nil, errors.New("notion api token is missing")
	}

	desc := req.Description
	if len(desc) > 1900 {
		desc = desc[:1900]
	}

	payload := map[string]any{
		"parent": map[string]any{
			"database_id": strings.TrimSpace(req.ProjectKey),
		},
		"properties": map[string]any{
			"Name": map[string]any{
				"title": []map[string]any{
					{"text": map[string]any{"content": req.Title}},
				},
			},
		},
		"children": []map[string]any{
			{
				"object": "block",
				"type":   "paragraph",
				"paragraph": map[string]any{
					"rich_text": []map[string]any{
						{"type": "text", "text": map[string]any{"content": desc}},
					},
				},
			},
		},
	}

	raw, err := n.doJSON(ctx, http.MethodPost, "/v1/pages", payload)
	if err != nil {
		return nil, err
	}

	var parsed struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode notion page response: %w", err)
	}
	key := "NOTION-" + compactNotionID(parsed.ID)
	return &PMIssue{
		ID:        parsed.ID,
		Key:       key,
		Platform:  PlatformNotion,
		Title:     req.Title,
		Status:    "Open",
		URL:       parsed.URL,
		CreatedAt: time.Now().UTC(),
	}, nil
}

func (n *NotionAdapter) GetIssue(ctx context.Context, issueKey string) (*PMIssue, error) {
	if strings.TrimSpace(issueKey) == "" {
		return nil, errors.New("notion page id is required")
	}
	raw, err := n.doJSON(ctx, http.MethodGet, "/v1/pages/"+strings.TrimSpace(issueKey), nil)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		ID         string         `json:"id"`
		URL        string         `json:"url"`
		Properties map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("decode notion page fetch: %w", err)
	}
	title := extractNotionTitle(parsed.Properties)
	return &PMIssue{
		ID:       parsed.ID,
		Key:      "NOTION-" + compactNotionID(parsed.ID),
		Platform: PlatformNotion,
		Title:    title,
		Status:   "Open",
		URL:      parsed.URL,
	}, nil
}

func (n *NotionAdapter) AddComment(ctx context.Context, issueKey, comment string) error {
	if strings.TrimSpace(issueKey) == "" || strings.TrimSpace(comment) == "" {
		return errors.New("notion page id and comment body are required")
	}
	if len(comment) > 1900 {
		comment = comment[:1900]
	}
	payload := map[string]any{
		"parent": map[string]any{"page_id": strings.TrimSpace(issueKey)},
		"rich_text": []map[string]any{
			{"type": "text", "text": map[string]any{"content": comment}},
		},
	}
	_, err := n.doJSON(ctx, http.MethodPost, "/v1/comments", payload)
	return err
}

func (n *NotionAdapter) LinkPR(ctx context.Context, issueKey, prURL string) error {
	return n.AddComment(ctx, issueKey, fmt.Sprintf("Linked ScanDrix Pull Request: %s", strings.TrimSpace(prURL)))
}

func (n *NotionAdapter) doJSON(ctx context.Context, method, path string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	targetURL := strings.TrimRight(n.baseURL, "/") + path
	req, err := http.NewRequestWithContext(ctx, method, targetURL, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+n.apiToken)
	req.Header.Set("Notion-Version", notionAPIVersion)
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("notion API %s returned HTTP %d", path, resp.StatusCode)
	}
	return respBytes, nil
}

func compactNotionID(id string) string {
	clean := strings.ReplaceAll(strings.TrimSpace(id), "-", "")
	if len(clean) > 8 {
		return strings.ToUpper(clean[:8])
	}
	return strings.ToUpper(clean)
}

func extractNotionTitle(props map[string]any) string {
	for _, v := range props {
		propMap, ok := v.(map[string]any)
		if !ok || propMap["type"] != "title" {
			continue
		}
		items, ok := propMap["title"].([]any)
		if !ok {
			continue
		}
		var sb strings.Builder
		for _, item := range items {
			if m, ok := item.(map[string]any); ok {
				if txt, ok := m["plain_text"].(string); ok {
					sb.WriteString(txt)
				}
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	return ""
}
