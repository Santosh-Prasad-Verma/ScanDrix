package stripe

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultStripeBaseURL = "https://api.stripe.com/v1"

// Client talks directly to Stripe REST API v1 for USD/EUR subscriptions, cards, annual invoicing, and POs.
type Client struct {
	secretKey  string
	baseURL    string
	httpClient *http.Client
}

// NewClient initializes a Stripe REST API client reading STRIPE_SECRET_KEY when secretKey is omitted.
func NewClient(secretKey string) *Client {
	key := strings.TrimSpace(secretKey)
	if key == "" {
		key = strings.TrimSpace(os.Getenv("STRIPE_SECRET_KEY"))
	}
	return &Client{
		secretKey: key,
		baseURL:   defaultStripeBaseURL,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

// SetBaseURL overrides the Stripe base endpoint for unit tests.
func (c *Client) SetBaseURL(rawURL string) {
	c.baseURL = strings.TrimRight(strings.TrimSpace(rawURL), "/")
}

func isStripeProdEnv() bool {
	for _, key := range []string{"ENVIRONMENT", "APP_ENV", "SCANDRIX_ENV", "GO_ENV"} {
		v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
		if v == "production" || v == "prod" {
			return true
		}
	}
	return false
}

func isStripeNonProdEnv() bool {
	for _, key := range []string{"ENVIRONMENT", "APP_ENV", "SCANDRIX_ENV", "GO_ENV"} {
		switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
		case "development", "dev", "staging", "stage", "preview", "local":
			return true
		}
	}
	return false
}

// ValidateKeyEnvironment verifies that Stripe live/test key prefixes match the runtime environment.
// An empty key is treated as disabled/unconfigured and returns nil.
func (c *Client) ValidateKeyEnvironment() error {
	if c == nil {
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(c.secretKey))
	if key == "" {
		return nil
	}
	if isStripeProdEnv() && (strings.HasPrefix(key, "sk_test_") || strings.HasPrefix(key, "rk_test_")) {
		return errors.New("stripe test credentials (sk_test_*/rk_test_*) cannot be used in production")
	}
	if isStripeNonProdEnv() && (strings.HasPrefix(key, "sk_live_") || strings.HasPrefix(key, "rk_live_")) {
		return errors.New("stripe live credentials (sk_live_*/rk_live_*) cannot be used in non-production environments")
	}
	return nil
}

// Configured reports whether STRIPE_SECRET_KEY is configured and matches the current environment.
func (c *Client) Configured() bool {
	return c != nil && strings.TrimSpace(c.secretKey) != "" && c.ValidateKeyEnvironment() == nil
}

// PriceSpec defines server-verified Stripe price metadata so checkout amounts and credit grants cannot be forged client-side.
type PriceSpec struct {
	PriceID            string `json:"priceId"`
	Currency           string `json:"currency"`
	CreditsPerUnit     int64  `json:"creditsPerUnit"`
	AmountCentsPerUnit int64  `json:"amountCentsPerUnit"`
	Mode               string `json:"mode"` // "subscription" or "payment"
}

// LoadPriceCatalogFromEnv constructs the server-side Stripe price allowlist from environment configuration.
func LoadPriceCatalogFromEnv() map[string]PriceSpec {
	catalog := make(map[string]PriceSpec)
	if teamID := strings.TrimSpace(os.Getenv("STRIPE_PRICE_ID_TEAM_USD")); teamID != "" {
		catalog[teamID] = PriceSpec{
			PriceID:            teamID,
			Currency:           "usd",
			CreditsPerUnit:     1000,
			AmountCentsPerUnit: 2900,
			Mode:               "subscription",
		}
	}
	if entID := strings.TrimSpace(os.Getenv("STRIPE_PRICE_ID_ENTERPRISE_ANNUAL_USD")); entID != "" {
		catalog[entID] = PriceSpec{
			PriceID:            entID,
			Currency:           "usd",
			CreditsPerUnit:     12000,
			AmountCentsPerUnit: 120000,
			Mode:               "subscription",
		}
	}
	if raw := strings.TrimSpace(os.Getenv("STRIPE_PRICE_CATALOG_JSON")); raw != "" {
		var custom map[string]PriceSpec
		if json.Unmarshal([]byte(raw), &custom) == nil {
			for k, v := range custom {
				id := strings.TrimSpace(k)
				if v.PriceID != "" {
					id = strings.TrimSpace(v.PriceID)
				}
				if id != "" && v.CreditsPerUnit > 0 {
					v.PriceID = id
					catalog[id] = v
				}
			}
		}
	}
	return catalog
}

// CheckoutSessionRequest creates a hosted Stripe Checkout session in USD, EUR, or another supported currency.
type CheckoutSessionRequest struct {
	CustomerID          string
	WorkspaceID         string
	PriceID             string
	Currency            string // "usd", "eur", etc.
	Quantity            int64
	Credits             int64
	Mode                string // "subscription" or "payment"
	SuccessURL          string
	CancelURL           string
	PurchaseOrderNumber string
	IdempotencyKey      string
}

// CheckoutSessionResponse models the essential fields returned by POST /v1/checkout/sessions.
type CheckoutSessionResponse struct {
	ID            string `json:"id"`
	URL           string `json:"url"`
	Status        string `json:"status"`
	PaymentStatus string `json:"payment_status"`
	Customer      string `json:"customer"`
	Subscription  string `json:"subscription"`
}

// AnnualInvoiceRequest models an enterprise annual invoice (`send_invoice`) with PO tracking.
type AnnualInvoiceRequest struct {
	CustomerID          string
	WorkspaceID         string
	PriceID             string
	Quantity            int64
	Credits             int64
	Currency            string // "usd" or "eur"
	AmountCents         int64
	DaysUntilDue        int
	PurchaseOrderNumber string
	Description         string
	IdempotencyKey      string
}

// InvoiceResponse represents a finalized/sent Stripe Invoice.
type InvoiceResponse struct {
	ID               string `json:"id"`
	Status           string `json:"status"`
	HostedInvoiceURL string `json:"hosted_invoice_url"`
	InvoicePDF       string `json:"invoice_pdf"`
	Currency         string `json:"currency"`
	AmountDue        int64  `json:"amount_due"`
}

// CreateCheckoutSession registers a USD/EUR Stripe Checkout session.
func (c *Client) CreateCheckoutSession(ctx context.Context, req CheckoutSessionRequest) (*CheckoutSessionResponse, error) {
	if c.secretKey == "" {
		return nil, errors.New("STRIPE_SECRET_KEY is not configured")
	}
	if err := c.ValidateKeyEnvironment(); err != nil {
		return nil, err
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "subscription"
	}
	qty := req.Quantity
	if qty <= 0 {
		qty = 1
	}

	form := url.Values{}
	form.Set("mode", mode)
	form.Set("success_url", req.SuccessURL)
	form.Set("cancel_url", req.CancelURL)
	form.Set("line_items[0][price]", req.PriceID)
	form.Set("line_items[0][quantity]", strconv.FormatInt(qty, 10))
	if req.CustomerID != "" {
		form.Set("customer", req.CustomerID)
	}
	if req.Currency != "" {
		form.Set("currency", strings.ToLower(req.Currency))
	}
	if req.WorkspaceID != "" {
		form.Set("metadata[workspace_id]", req.WorkspaceID)
	}
	if req.PriceID != "" {
		form.Set("metadata[price_id]", req.PriceID)
	}
	form.Set("metadata[quantity]", strconv.FormatInt(qty, 10))
	if req.Credits > 0 {
		form.Set("metadata[credits]", strconv.FormatInt(req.Credits, 10))
	}
	if req.PurchaseOrderNumber != "" {
		form.Set("metadata[purchase_order_number]", req.PurchaseOrderNumber)
	}

	var out CheckoutSessionResponse
	if err := c.doFormWithIdempotency(ctx, "/checkout/sessions", req.IdempotencyKey, form, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateAnnualPOInvoice creates an invoice configured for `send_invoice` Net terms with Purchase Order metadata.
func (c *Client) CreateAnnualPOInvoice(ctx context.Context, req AnnualInvoiceRequest) (*InvoiceResponse, error) {
	if c.secretKey == "" {
		return nil, errors.New("STRIPE_SECRET_KEY is not configured")
	}
	if err := c.ValidateKeyEnvironment(); err != nil {
		return nil, err
	}
	if req.CustomerID == "" {
		return nil, errors.New("customer_id is required")
	}
	if req.AmountCents <= 0 {
		return nil, errors.New("amount_cents must be positive")
	}
	days := req.DaysUntilDue
	if days <= 0 {
		days = 30
	}
	cur := strings.ToLower(strings.TrimSpace(req.Currency))
	if cur == "" {
		cur = "usd"
	}

	itemForm := url.Values{}
	itemForm.Set("customer", req.CustomerID)
	itemForm.Set("currency", cur)
	itemForm.Set("amount", strconv.FormatInt(req.AmountCents, 10))
	if req.Description != "" {
		itemForm.Set("description", req.Description)
	}
	var itemOut struct {
		ID string `json:"id"`
	}
	if err := c.doForm(ctx, "/invoiceitems", itemForm, &itemOut); err != nil {
		return nil, err
	}

	invForm := url.Values{}
	invForm.Set("customer", req.CustomerID)
	invForm.Set("collection_method", "send_invoice")
	invForm.Set("days_until_due", strconv.Itoa(days))
	invForm.Set("metadata[workspace_id]", req.WorkspaceID)
	invForm.Set("metadata[billing_cycle]", "annual")
	if req.PriceID != "" {
		invForm.Set("metadata[price_id]", req.PriceID)
	}
	if req.Quantity > 0 {
		invForm.Set("metadata[quantity]", strconv.FormatInt(req.Quantity, 10))
	}
	if req.Credits > 0 {
		invForm.Set("metadata[credits]", strconv.FormatInt(req.Credits, 10))
	}
	if req.PurchaseOrderNumber != "" {
		invForm.Set("metadata[purchase_order_number]", req.PurchaseOrderNumber)
		invForm.Set("custom_fields[0][name]", "PO Number")
		invForm.Set("custom_fields[0][value]", req.PurchaseOrderNumber)
	}

	var inv InvoiceResponse
	baseKey := strings.TrimSpace(req.IdempotencyKey)
	var invKey, sendKey string
	if baseKey != "" {
		invKey = baseKey + ":invoice"
		sendKey = baseKey + ":send"
	}
	if err := c.doFormWithIdempotency(ctx, "/invoices", invKey, invForm, &inv); err != nil {
		return nil, err
	}
	var finalized InvoiceResponse
	if err := c.doFormWithIdempotency(ctx, "/invoices/"+url.PathEscape(inv.ID)+"/send", sendKey, url.Values{}, &finalized); err != nil {
		return &inv, err
	}
	return &finalized, nil
}

func newRandomIdempotencyKey() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "scx_" + hex.EncodeToString(b[:])
}

func paymentRetryDelay(attempt int) time.Duration {
	base := 100 * time.Millisecond
	backoff := base << attempt
	var jb [4]byte
	_, _ = rand.Read(jb[:])
	jitter := time.Duration(binary.LittleEndian.Uint32(jb[:])%uint32(50*time.Millisecond))
	return backoff + jitter
}

func (c *Client) doForm(ctx context.Context, path string, form url.Values, dst any) error {
	return c.doFormWithIdempotency(ctx, path, "", form, dst)
}

func (c *Client) doFormWithIdempotency(ctx context.Context, path, idempotencyKey string, form url.Values, dst any) error {
	key := strings.TrimSpace(idempotencyKey)
	if key == "" {
		key = newRandomIdempotencyKey()
	}
	encodedForm := form.Encode()

	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, strings.NewReader(encodedForm))
		if err != nil {
			return err
		}
		httpReq.SetBasicAuth(c.secretKey, "")
		httpReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		httpReq.Header.Set("Idempotency-Key", key)

		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			lastErr = err
			if attempt+1 < maxAttempts && ctx.Err() == nil {
				timer := time.NewTimer(paymentRetryDelay(attempt))
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
				continue
			}
			return lastErr
		}

		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()

		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
			lastErr = fmt.Errorf("stripe API %s returned %d: %s", path, resp.StatusCode, strings.TrimSpace(string(raw)))
			if attempt+1 < maxAttempts && ctx.Err() == nil {
				timer := time.NewTimer(paymentRetryDelay(attempt))
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
				continue
			}
			return lastErr
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("stripe API %s returned %d: %s", path, resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		if dst != nil {
			if err := json.Unmarshal(raw, dst); err != nil {
				return fmt.Errorf("decode stripe response: %w", err)
			}
		}
		return nil
	}
	return lastErr
}

// VerifyWebhookSignature validates Stripe's `Stripe-Signature` header (`t=<unix>,v1=<hex>`) against raw body and timestamp skew.
func VerifyWebhookSignature(body []byte, sigHeader, webhookSecret string, maxAge time.Duration, now time.Time) bool {
	if len(body) == 0 || sigHeader == "" || webhookSecret == "" {
		return false
	}
	if maxAge <= 0 {
		maxAge = 5 * time.Minute
	}
	var timestampStr string
	var signatures []string
	for _, part := range strings.Split(sigHeader, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch kv[0] {
		case "t":
			timestampStr = kv[1]
		case "v1":
			signatures = append(signatures, kv[1])
		}
	}
	if timestampStr == "" || len(signatures) == 0 {
		return false
	}
	ts, err := strconv.ParseInt(timestampStr, 10, 64)
	if err != nil {
		return false
	}
	signedAt := time.Unix(ts, 0)
	diff := now.Sub(signedAt)
	if diff < 0 {
		diff = -diff
	}
	if diff > maxAge {
		return false
	}

	mac := hmac.New(sha256.New, []byte(webhookSecret))
	mac.Write([]byte(timestampStr))
	mac.Write([]byte("."))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))

	for _, sig := range signatures {
		if hmac.Equal([]byte(expected), []byte(strings.ToLower(strings.TrimSpace(sig)))) {
			return true
		}
	}
	return false
}
