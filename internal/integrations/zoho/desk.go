package zoho

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/scandrix/backend/internal/netguard"
)

const defaultDeskAPIDomain = "https://desk.zoho.in"

// DeskConfig holds credentials and routing identifiers for the Zoho Desk REST API.
type DeskConfig struct {
	OrgID        string
	DepartmentID string
	ClientID     string
	ClientSecret string
	RefreshToken string
	AccountsURL  string // e.g. https://accounts.zoho.in or https://accounts.zoho.com
	APIDomain    string // e.g. https://desk.zoho.in or https://desk.zoho.com
}

// DeskTicketRequest represents a support ticket to file in Zoho Desk.
type DeskTicketRequest struct {
	Subject     string
	Description string
	Email       string
	ContactName string
	ContactID   string
	Channel     string // e.g. "API", "Web", "Email"
	Priority    string // e.g. "Low", "Medium", "High"
	Status      string // e.g. "Open"
}

// DeskTicketResponse holds identifiers returned by Zoho Desk when a ticket is created.
type DeskTicketResponse struct {
	ID           string `json:"id"`
	TicketNumber string `json:"ticketNumber"`
	WebURL       string `json:"webUrl"`
	Status       string `json:"status"`
}

// DeskClient creates contacts and support tickets in Zoho Desk using OAuth 2.0.
type DeskClient struct {
	cfg           DeskConfig
	httpClient    *http.Client
	oauth         *oauthTokenSource
	allowLoopback bool
}

// NewDeskClient initializes a Zoho Desk REST client with SSRF-guarded outbound HTTP.
func NewDeskClient(cfg DeskConfig) *DeskClient {
	cfg.OrgID = strings.TrimSpace(cfg.OrgID)
	cfg.DepartmentID = strings.TrimSpace(cfg.DepartmentID)
	cfg.ClientID = strings.TrimSpace(cfg.ClientID)
	cfg.ClientSecret = strings.TrimSpace(cfg.ClientSecret)
	cfg.RefreshToken = strings.TrimSpace(cfg.RefreshToken)
	cfg.AccountsURL = strings.TrimRight(strings.TrimSpace(cfg.AccountsURL), "/")
	cfg.APIDomain = strings.TrimRight(strings.TrimSpace(cfg.APIDomain), "/")

	if cfg.AccountsURL == "" {
		cfg.AccountsURL = defaultAccountsURL
	}
	if cfg.APIDomain == "" {
		cfg.APIDomain = defaultDeskAPIDomain
	}

	return &DeskClient{
		cfg: cfg,
		httpClient: netguard.NewClient(10, netguard.Options{
			BlockPrivateNetworks: true,
		}),
		oauth: &oauthTokenSource{
			accountsURL:  cfg.AccountsURL,
			clientID:     cfg.ClientID,
			clientSecret: cfg.ClientSecret,
			refreshToken: cfg.RefreshToken,
		},
	}
}

// NewDeskClientFromEnv builds a Zoho Desk client from ZOHO_DESK_* environment variables.
func NewDeskClientFromEnv() *DeskClient {
	return NewDeskClient(DeskConfig{
		OrgID:        os.Getenv("ZOHO_DESK_ORG_ID"),
		DepartmentID: os.Getenv("ZOHO_DESK_DEPARTMENT_ID"),
		ClientID:     os.Getenv("ZOHO_DESK_CLIENT_ID"),
		ClientSecret: os.Getenv("ZOHO_DESK_CLIENT_SECRET"),
		RefreshToken: os.Getenv("ZOHO_DESK_REFRESH_TOKEN"),
		AccountsURL:  firstNonEmptyEnv("ZOHO_DESK_ACCOUNTS_URL", "ZOHO_ACCOUNTS_URL"),
		APIDomain:    os.Getenv("ZOHO_DESK_API_DOMAIN"),
	})
}

// IsEnabled returns true when Zoho Desk org, department, and OAuth credentials are configured.
func (c *DeskClient) IsEnabled() bool {
	if c == nil {
		return false
	}
	return c.cfg.OrgID != "" &&
		c.cfg.DepartmentID != "" &&
		c.cfg.ClientID != "" &&
		c.cfg.ClientSecret != "" &&
		c.cfg.RefreshToken != ""
}

// CreateTicket resolves or creates the Zoho Desk contact for req.Email and files a ticket.
func (c *DeskClient) CreateTicket(ctx context.Context, req DeskTicketRequest) (*DeskTicketResponse, error) {
	if !c.IsEnabled() {
		return nil, errors.New("zoho desk: client not configured")
	}
	if strings.TrimSpace(req.Subject) == "" {
		return nil, errors.New("zoho desk: ticket subject is required")
	}
	if strings.TrimSpace(req.ContactID) == "" && strings.TrimSpace(req.Email) == "" {
		return nil, errors.New("zoho desk: contact email or contactId is required")
	}

	token, err := c.oauth.getAccessToken(ctx, c.httpClient, "zoho desk")
	if err != nil {
		return nil, fmt.Errorf("zoho desk: failed to obtain access token: %w", err)
	}

	contactID := strings.TrimSpace(req.ContactID)
	if contactID == "" {
		contactID, err = c.findOrCreateContact(ctx, token, strings.TrimSpace(req.Email), strings.TrimSpace(req.ContactName))
		if err != nil {
			return nil, err
		}
	}

	channel := strings.TrimSpace(req.Channel)
	if channel == "" {
		channel = "API"
	}
	priority := strings.TrimSpace(req.Priority)
	if priority == "" {
		priority = "Medium"
	}
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "Open"
	}

	payload := map[string]any{
		"subject":      strings.TrimSpace(req.Subject),
		"departmentId": c.cfg.DepartmentID,
		"contactId":    contactID,
		"channel":      channel,
		"priority":     priority,
		"status":       status,
	}
	if strings.TrimSpace(req.Email) != "" {
		payload["email"] = strings.TrimSpace(req.Email)
	}
	if strings.TrimSpace(req.Description) != "" {
		payload["description"] = req.Description
	}

	var out DeskTicketResponse
	if err := c.doJSON(ctx, http.MethodPost, c.cfg.APIDomain+"/api/v1/tickets", token, payload, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *DeskClient) findOrCreateContact(ctx context.Context, token, email, contactName string) (string, error) {
	searchURL := fmt.Sprintf("%s/api/v1/contacts/search?email=%s&limit=1", c.cfg.APIDomain, url.QueryEscape(email))
	if err := validateZohoEndpoint(searchURL, c.allowLoopback, "zoho desk"); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return "", fmt.Errorf("zoho desk: failed creating contact search request: %w", err)
	}
	req.Header.Set("Authorization", "Zoho-oauthtoken "+token)
	req.Header.Set("orgId", c.cfg.OrgID)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("zoho desk: contact search failed: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("zoho desk: failed reading contact search response: %w", err)
	}

	if resp.StatusCode == http.StatusOK {
		var searchResp struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if json.Unmarshal(bodyBytes, &searchResp) == nil && len(searchResp.Data) > 0 && strings.TrimSpace(searchResp.Data[0].ID) != "" {
			return strings.TrimSpace(searchResp.Data[0].ID), nil
		}
	} else if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotFound {
		return "", fmt.Errorf("zoho desk: contact search returned status %d", resp.StatusCode)
	}

	lastName := contactName
	if lastName == "" {
		if at := strings.Index(email, "@"); at > 0 {
			lastName = email[:at]
		} else {
			lastName = "ScanDrix User"
		}
	}

	var created struct {
		ID string `json:"id"`
	}
	createPayload := map[string]any{
		"lastName": lastName,
		"email":    email,
	}
	if err := c.doJSON(ctx, http.MethodPost, c.cfg.APIDomain+"/api/v1/contacts", token, createPayload, &created); err != nil {
		return "", err
	}
	if strings.TrimSpace(created.ID) == "" {
		return "", errors.New("zoho desk: created contact returned empty id")
	}
	return strings.TrimSpace(created.ID), nil
}

func (c *DeskClient) doJSON(ctx context.Context, method, endpoint, token string, body any, out any) error {
	if err := validateZohoEndpoint(endpoint, c.allowLoopback, "zoho desk"); err != nil {
		return err
	}

	rawBody, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("zoho desk: failed marshaling request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return fmt.Errorf("zoho desk: failed creating request: %w", err)
	}
	req.Header.Set("Authorization", "Zoho-oauthtoken "+token)
	req.Header.Set("orgId", c.cfg.OrgID)
	req.Header.Set("Content-Type", "application/json;charset=UTF-8")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("zoho desk: request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return fmt.Errorf("zoho desk: failed reading response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("zoho desk: api returned status %d", resp.StatusCode)
	}

	if out != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("zoho desk: failed parsing response: %w", err)
		}
	}
	return nil
}
