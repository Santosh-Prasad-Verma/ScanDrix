package docdiscovery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	defaultCloudflareAISearchBaseURL = "https://api.cloudflare.com/client/v4/accounts"
	defaultCloudflareAISearchTimeout = 4 * time.Second
	maxAISearchResponseBytes         = 1 << 20 // 1 MiB
)

// CloudflareAISearchConfig holds credentials and scope for Cloudflare AI Search (AutoRAG).
type CloudflareAISearchConfig struct {
	AccountID      string
	Zone           string
	Namespace      string
	Instance       string
	APIToken       string
	BaseURL        string
	MatchThreshold float64
	MaxResults     int
	Timeout        time.Duration
}

// CloudflareAISearchProvider implements SearchProvider backed by Cloudflare AI Search REST v4.
type CloudflareAISearchProvider struct {
	endpoint       string
	apiToken       string
	matchThreshold float64
	maxResults     int
	httpClient     *http.Client
}

// NewCloudflareAISearchProvider constructs a Cloudflare AI Search provider.
// Returns nil if required credentials/target scope are not configured, letting callers fail open safely.
func NewCloudflareAISearchProvider(cfg CloudflareAISearchConfig) (*CloudflareAISearchProvider, error) {
	token := strings.TrimSpace(cfg.APIToken)
	accountID := strings.TrimSpace(cfg.AccountID)
	namespace := strings.TrimSpace(cfg.Namespace)
	explicitInstance := strings.TrimSpace(cfg.Instance)
	zone := strings.TrimSpace(cfg.Zone)
	if token == "" || accountID == "" || (namespace == "" && explicitInstance == "" && zone == "") {
		return nil, nil
	}

	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultCloudflareAISearchBaseURL
	}

	var endpoint string
	if namespace != "" && explicitInstance != "" {
		endpoint = fmt.Sprintf(
			"%s/%s/ai-search/namespaces/%s/instances/%s/search",
			base,
			url.PathEscape(accountID),
			url.PathEscape(namespace),
			url.PathEscape(explicitInstance),
		)
	} else {
		target := explicitInstance
		if target == "" {
			target = namespace
		}
		if target == "" {
			target = zone
		}
		endpoint = fmt.Sprintf(
			"%s/%s/ai-search/instances/%s/search",
			base,
			url.PathEscape(accountID),
			url.PathEscape(target),
		)
	}

	parsed, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid cloudflare ai search endpoint: %w", err)
	}
	host := strings.ToLower(parsed.Hostname())
	if parsed.Scheme != "https" && host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, fmt.Errorf("cloudflare ai search endpoint must use https scheme")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultCloudflareAISearchTimeout
	}
	threshold := cfg.MatchThreshold
	if threshold <= 0 || threshold >= 1 {
		threshold = 0.35
	}
	maxResults := cfg.MaxResults
	if maxResults <= 0 || maxResults > 10 {
		maxResults = 4
	}

	return &CloudflareAISearchProvider{
		endpoint:       endpoint,
		apiToken:       token,
		matchThreshold: threshold,
		maxResults:     maxResults,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}, nil
}

type cfAISearchRequest struct {
	Messages        []cfAISearchMessage `json:"messages"`
	AISearchOptions cfAISearchOptions   `json:"ai_search_options"`
}

type cfAISearchMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type cfAISearchOptions struct {
	Retrieval cfAISearchRetrieval `json:"retrieval"`
}

type cfAISearchRetrieval struct {
	MatchThreshold float64 `json:"match_threshold"`
	MaxNumResults  int     `json:"max_num_results"`
}

type cfAISearchChunk struct {
	ID    string  `json:"id"`
	Score float64 `json:"score"`
	Text  string  `json:"text"`
	Item  struct {
		Key string `json:"key"`
	} `json:"item"`
}

type cfAISearchResponse struct {
	Success bool `json:"success"`
	Result  struct {
		Chunks []cfAISearchChunk `json:"chunks"`
	} `json:"result"`
	Chunks []cfAISearchChunk `json:"chunks"`
}

// Search queries Cloudflare AI Search and converts retrieved chunks into DocumentationSnippet entries.
func (p *CloudflareAISearchProvider) Search(ctx context.Context, query string) ([]DocumentationSnippet, error) {
	if p == nil || p.httpClient == nil {
		return nil, nil
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	if len(q) > 800 {
		q = q[:800]
	}

	payload, err := json.Marshal(cfAISearchRequest{
		Messages: []cfAISearchMessage{{Role: "user", Content: q}},
		AISearchOptions: cfAISearchOptions{
			Retrieval: cfAISearchRetrieval{
				MatchThreshold: p.matchThreshold,
				MaxNumResults:  p.maxResults,
			},
		},
	})
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiToken)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cloudflare ai search request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAISearchResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("cloudflare ai search read failed: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("cloudflare ai search HTTP %d", resp.StatusCode)
	}

	var parsed cfAISearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("cloudflare ai search invalid json: %w", err)
	}

	chunks := parsed.Result.Chunks
	if len(chunks) == 0 {
		chunks = parsed.Chunks
	}
	if len(chunks) == 0 {
		return nil, nil
	}

	sort.Slice(chunks, func(i, j int) bool {
		return chunks[i].Score > chunks[j].Score
	})

	now := time.Now().UTC()
	out := make([]DocumentationSnippet, 0, len(chunks))
	for _, ch := range chunks {
		text := strings.TrimSpace(ch.Text)
		if text == "" {
			continue
		}
		if len(text) > 1200 {
			text = text[:1200] + "..."
		}
		key := strings.TrimSpace(ch.Item.Key)
		if key == "" {
			key = "runbook/adr"
		}
		out = append(out, DocumentationSnippet{
			PackageName:    q,
			Title:          "Runbook & Docs: " + key,
			URL:            key,
			Content:        text,
			RelevanceScore: ch.Score,
			FetchedAt:      now,
		})
		if len(out) >= p.maxResults {
			break
		}
	}
	return out, nil
}

var _ SearchProvider = (*CloudflareAISearchProvider)(nil)
