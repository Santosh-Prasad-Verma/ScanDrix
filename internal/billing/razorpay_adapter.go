package billing

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// RBI recurring mandate ceiling in paise: ₹15,000 * 100 paise = 1,500,000 paise.
// Under RBI e-mandate guidelines, automatic debits above ₹15,000 fail without AFA OTP.
const RBIMandateCeilingPaise int64 = 1_500_000

// RazorpayProvider implements BillingProvider for INR domestic Indian customers.
type RazorpayProvider struct {
	keyID         string
	keySecret     string
	webhookSecret string
	baseURL       string
	httpClient    *http.Client
}

func NewRazorpayProvider(keyID, keySecret, webhookSecret string) *RazorpayProvider {
	return &RazorpayProvider{
		keyID:         keyID,
		keySecret:     keySecret,
		webhookSecret: webhookSecret,
		baseURL:       "https://api.razorpay.com/v1",
		httpClient:    &http.Client{Timeout: 15 * time.Second},
	}
}

func (p *RazorpayProvider) Name() ProviderType {
	return ProviderRazorpay
}

func (p *RazorpayProvider) SetBaseURL(url string) {
	p.baseURL = url
}

func (p *RazorpayProvider) CreateCustomer(ctx context.Context, c Customer) (string, error) {
	if p.keyID == "" || p.keySecret == "" {
		return "", fmt.Errorf("razorpay credentials not configured")
	}

	payload := map[string]any{
		"name":  c.Name,
		"email": c.Email,
		"notes": map[string]string{
			"tenant_id": c.TenantID,
		},
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal razorpay customer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/customers", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(p.keyID, p.keySecret)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("create razorpay customer http request: %w", err)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("create razorpay customer failed (HTTP %d): %s", resp.StatusCode, string(respBytes))
	}

	var res struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBytes, &res); err != nil {
		return "", fmt.Errorf("decode razorpay customer response: %w", err)
	}

	return res.ID, nil
}

func (p *RazorpayProvider) CreateSubscription(ctx context.Context, customerID string, plan SubscriptionPlan) (string, string, error) {
	if p.keyID == "" || p.keySecret == "" {
		return "", "", fmt.Errorf("razorpay credentials not configured")
	}

	// Check RBI ₹15,000 mandate threshold
	// If amount exceeds ₹15,000 (1,500,000 paise), route to Razorpay Payment Links API
	// so the customer receives an explicit 3DS link and pre-debit OTP notification.
	if plan.AmountCents > RBIMandateCeilingPaise {
		linkPayload := map[string]any{
			"amount":       plan.AmountCents,
			"currency":     "INR",
			"description":  fmt.Sprintf("ScanDrix %s Subscription (%d seats) - RBI AFA Compliant", plan.PlanID, plan.Seats),
			"customer": map[string]string{
				"id": customerID,
			},
			"notify": map[string]bool{
				"sms":   true,
				"email": true,
			},
			"reminder_enable": true,
			"notes": map[string]string{
				"plan_id":  plan.PlanID,
				"rbi_mode": "payment_link_afa",
			},
		}
		bodyBytes, _ := json.Marshal(linkPayload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/payment_links", bytes.NewReader(bodyBytes))
		if err != nil {
			return "", "", err
		}
		req.SetBasicAuth(p.keyID, p.keySecret)
		req.Header.Set("Content-Type", "application/json")

		resp, err := p.httpClient.Do(req)
		if err != nil {
			return "", "", fmt.Errorf("create razorpay payment link: %w", err)
		}
		defer resp.Body.Close()

		respBytes, _ := io.ReadAll(resp.Body)
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", "", fmt.Errorf("create payment link failed (HTTP %d): %s", resp.StatusCode, string(respBytes))
		}

		var linkRes struct {
			ID       string `json:"id"`
			ShortURL string `json:"short_url"`
		}
		if err := json.Unmarshal(respBytes, &linkRes); err != nil {
			return "", "", err
		}
		return linkRes.ID, linkRes.ShortURL, nil
	}

	// Standard recurring subscription (<= ₹15,000)
	subPayload := map[string]any{
		"plan_id":         plan.PlanID,
		"total_count":     12,
		"quantity":        plan.Seats,
		"customer_notify": 1,
	}
	bodyBytes, _ := json.Marshal(subPayload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/subscriptions", bytes.NewReader(bodyBytes))
	if err != nil {
		return "", "", err
	}
	req.SetBasicAuth(p.keyID, p.keySecret)
	req.Header.Set("Content-Type", "application/json")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("create razorpay subscription: %w", err)
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("create subscription failed (HTTP %d): %s", resp.StatusCode, string(respBytes))
	}

	var subRes struct {
		ID       string `json:"id"`
		ShortURL string `json:"short_url"`
	}
	if err := json.Unmarshal(respBytes, &subRes); err != nil {
		return "", "", err
	}

	return subRes.ID, subRes.ShortURL, nil
}

func (p *RazorpayProvider) CancelSubscription(ctx context.Context, subID string) error {
	if p.keyID == "" || p.keySecret == "" {
		return fmt.Errorf("razorpay credentials not configured")
	}

	url := fmt.Sprintf("%s/subscriptions/%s/cancel", p.baseURL, subID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return err
	}
	req.SetBasicAuth(p.keyID, p.keySecret)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBytes, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("cancel subscription failed (HTTP %d): %s", resp.StatusCode, string(respBytes))
	}
	return nil
}

func (p *RazorpayProvider) VerifyWebhookSignature(payload []byte, signature string) bool {
	if p.webhookSecret == "" || signature == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(p.webhookSecret))
	mac.Write(payload)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(strings.ToLower(expected)), []byte(strings.ToLower(signature)))
}

func (p *RazorpayProvider) HandleWebhookEvent(ctx context.Context, payload []byte) error {
	var raw struct {
		Event string `json:"event"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return fmt.Errorf("parse razorpay webhook: %w", err)
	}
	// Event dispatch handled by billing handlers
	return nil
}
