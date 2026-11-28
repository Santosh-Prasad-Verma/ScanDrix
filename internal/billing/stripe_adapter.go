package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// StripeProvider implements BillingProvider for global USD/EUR enterprise customers.
type StripeProvider struct {
	secretKey     string
	webhookSecret string
	baseURL       string
	httpClient    *http.Client
}

func NewStripeProvider(secretKey, webhookSecret string) *StripeProvider {
	return &StripeProvider{
		secretKey:     secretKey,
		webhookSecret: webhookSecret,
		baseURL:       "https://api.stripe.com/v1",
		httpClient:    &http.Client{Timeout: 15 * time.Second},
	}
}

func (s *StripeProvider) Name() ProviderType {
	return ProviderStripe
}

func (s *StripeProvider) SetBaseURL(url string) {
	s.baseURL = url
}

func (s *StripeProvider) CreateCustomer(ctx context.Context, c Customer) (string, error) {
	if s.secretKey == "" {
		return "", fmt.Errorf("stripe credentials not configured (STRIPE_SECRET_KEY missing)")
	}

	data := url.Values{}
	data.Set("name", c.Name)
	data.Set("email", c.Email)
	data.Set("metadata[tenant_id]", c.TenantID)
	data.Set("metadata[country]", c.CountryCode)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/customers", strings.NewReader(data.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+s.secretKey)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("create stripe customer request: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("create stripe customer failed (HTTP %d): %s", resp.StatusCode, string(bodyBytes))
	}

	var res struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(bodyBytes, &res); err != nil {
		return "", err
	}

	return res.ID, nil
}

func (s *StripeProvider) CreateSubscription(ctx context.Context, customerID string, plan SubscriptionPlan) (string, string, error) {
	if s.secretKey == "" {
		return "", "", fmt.Errorf("stripe credentials not configured")
	}

	// Create Stripe Checkout Session in subscription mode
	data := url.Values{}
	data.Set("customer", customerID)
	data.Set("mode", "subscription")
	data.Set("success_url", "https://scandrix.dev/dashboard/settings/billing?status=success&session_id={CHECKOUT_SESSION_ID}")
	data.Set("cancel_url", "https://scandrix.dev/dashboard/settings/billing?status=cancelled")

	data.Set("line_items[0][price_data][currency]", "usd")
	data.Set("line_items[0][price_data][product_data][name]", fmt.Sprintf("ScanDrix %s", plan.PlanID))
	data.Set("line_items[0][price_data][unit_amount]", strconv.FormatInt(plan.AmountCents, 10))
	data.Set("line_items[0][price_data][recurring][interval]", plan.Interval)
	data.Set("line_items[0][quantity]", strconv.Itoa(plan.Seats))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/checkout/sessions", strings.NewReader(data.Encode()))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Authorization", "Bearer "+s.secretKey)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("create stripe checkout session: %w", err)
	}
	defer resp.Body.Close()

	bodyBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("create checkout session failed (HTTP %d): %s", resp.StatusCode, string(bodyBytes))
	}

	var res struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := json.Unmarshal(bodyBytes, &res); err != nil {
		return "", "", err
	}

	return res.ID, res.URL, nil
}

func (s *StripeProvider) CancelSubscription(ctx context.Context, subID string) error {
	if s.secretKey == "" {
		return fmt.Errorf("stripe credentials not configured")
	}

	url := fmt.Sprintf("%s/subscriptions/%s", s.baseURL, subID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.secretKey)

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("cancel stripe subscription failed (HTTP %d): %s", resp.StatusCode, string(bodyBytes))
	}
	return nil
}

// VerifyWebhookSignature validates Stripe's t=timestamp,v1=signature header with HMAC-SHA256.
func (s *StripeProvider) VerifyWebhookSignature(payload []byte, signatureHeader string) bool {
	if s.webhookSecret == "" || signatureHeader == "" {
		return false
	}

	var timestamp string
	var signatures []string

	items := strings.Split(signatureHeader, ",")
	for _, item := range items {
		parts := strings.SplitN(item, "=", 2)
		if len(parts) == 2 {
			key := strings.TrimSpace(parts[0])
			val := strings.TrimSpace(parts[1])
			if key == "t" {
				timestamp = val
			} else if key == "v1" {
				signatures = append(signatures, val)
			}
		}
	}

	if timestamp == "" || len(signatures) == 0 {
		return false
	}

	signedPayload := []byte(fmt.Sprintf("%s.%s", timestamp, string(payload)))
	mac := hmac.New(sha256.New, []byte(s.webhookSecret))
	mac.Write(signedPayload)
	expectedSig := hex.EncodeToString(mac.Sum(nil))

	for _, sig := range signatures {
		if hmac.Equal([]byte(sig), []byte(expectedSig)) {
			return true
		}
	}

	return false
}

func (s *StripeProvider) HandleWebhookEvent(ctx context.Context, payload []byte) error {
	var raw struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return fmt.Errorf("parse stripe webhook event: %w", err)
	}
	return nil
}
