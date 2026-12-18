package razorpay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// RazorpayClient communicates directly with Razorpay REST APIs.
type RazorpayClient struct {
	keyID      string
	keySecret  string
	baseURL    string
	httpClient *http.Client
}

// NewRazorpayClient initializes a client with API credentials.
func NewRazorpayClient(keyID, keySecret string) *RazorpayClient {
	return &RazorpayClient{
		keyID:     keyID,
		keySecret: keySecret,
		baseURL:   "https://api.razorpay.com/v1",
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

// SetBaseURL allows overriding the API endpoint (for unit test mock servers).
func (c *RazorpayClient) SetBaseURL(url string) {
	c.baseURL = url
}

// OrderRequest contains fields required to initialize a Razorpay checkout order.
type OrderRequest struct {
	Amount   int64             `json:"amount"` // In smallest currency unit (e.g. paise: 100 paise = 1 INR)
	Currency string            `json:"currency"`
	Receipt  string            `json:"receipt"`
	Notes    map[string]string `json:"notes,omitempty"`
}

// OrderResponse represents a created Razorpay order.
type OrderResponse struct {
	ID        string            `json:"id"`
	Entity    string            `json:"entity"`
	Amount    int64             `json:"amount"`
	AmountDue int64             `json:"amount_due"`
	Currency  string            `json:"currency"`
	Receipt   string            `json:"receipt"`
	Status    string            `json:"status"`
	Attempts  int               `json:"attempts"`
	Notes     map[string]string `json:"notes"`
	CreatedAt int64             `json:"created_at"`
}

func razorpayRetryDelay(attempt int) time.Duration {
	base := 100 * time.Millisecond
	backoff := base << attempt
	var jb [4]byte
	_, _ = rand.Read(jb[:])
	jitter := time.Duration(binary.LittleEndian.Uint32(jb[:]) % uint32(50*time.Millisecond))
	return backoff + jitter
}

func (c *RazorpayClient) doJSON(ctx context.Context, method, path string, bodyBytes []byte) (int, []byte, error) {
	authStr := base64.StdEncoding.EncodeToString([]byte(c.keyID + ":" + c.keySecret))
	const maxAttempts = 3
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		var bodyReader io.Reader
		if len(bodyBytes) > 0 {
			bodyReader = bytes.NewReader(bodyBytes)
		}
		httpReq, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
		if err != nil {
			return 0, nil, fmt.Errorf("failed creating HTTP request: %w", err)
		}
		httpReq.Header.Set("Authorization", "Basic "+authStr)
		if len(bodyBytes) > 0 {
			httpReq.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(httpReq)
		if err != nil {
			lastErr = err
			if attempt+1 < maxAttempts && ctx.Err() == nil {
				timer := time.NewTimer(razorpayRetryDelay(attempt))
				select {
				case <-ctx.Done():
					timer.Stop()
					return 0, nil, ctx.Err()
				case <-timer.C:
				}
				continue
			}
			return 0, nil, lastErr
		}

		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return resp.StatusCode, nil, fmt.Errorf("failed reading razorpay response: %w", readErr)
		}
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError) && attempt+1 < maxAttempts && ctx.Err() == nil {
			lastErr = fmt.Errorf("status %d: %s", resp.StatusCode, string(respBytes))
			timer := time.NewTimer(razorpayRetryDelay(attempt))
			select {
			case <-ctx.Done():
				timer.Stop()
				return resp.StatusCode, respBytes, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		return resp.StatusCode, respBytes, nil
	}
	return 0, nil, lastErr
}

// CreateOrder registers a new order with Razorpay.
func (c *RazorpayClient) CreateOrder(ctx context.Context, req OrderRequest) (*OrderResponse, error) {
	if c.keyID == "" || c.keySecret == "" {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID or RAZORPAY_KEY_SECRET missing)")
	}

	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed marshaling order payload: %w", err)
	}

	status, respBytes, err := c.doJSON(ctx, http.MethodPost, "/orders", bodyBytes)
	if err != nil {
		return nil, fmt.Errorf("razorpay request failed: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("razorpay order creation failed (status %d): %s", status, string(respBytes))
	}

	var orderResp OrderResponse
	if err := json.Unmarshal(respBytes, &orderResp); err != nil {
		return nil, fmt.Errorf("failed unmarshaling razorpay response: %w", err)
	}

	return &orderResp, nil
}

// PaymentCardMetadata captures non-sensitive card fingerprint metadata returned by Razorpay.
type PaymentCardMetadata struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
	Last4       string `json:"last4"`
	Network     string `json:"network"`
}

// PaymentResponse represents a fetched Razorpay payment object.
type PaymentResponse struct {
	ID          string               `json:"id"`
	Entity      string               `json:"entity"`
	Amount      int64                `json:"amount"`
	Currency    string               `json:"currency"`
	Status      string               `json:"status"` // "created", "authorized", "captured", "refunded", "failed"
	OrderID     string               `json:"order_id"`
	Method      string               `json:"method"`
	CardID      string               `json:"card_id,omitempty"`
	Card        *PaymentCardMetadata `json:"card,omitempty"`
	VPA         string               `json:"vpa,omitempty"`
	Description string               `json:"description"`
	Email       string               `json:"email"`
	Contact     string               `json:"contact"`
	Notes       map[string]string    `json:"notes"`
	CreatedAt   int64                `json:"created_at"`
}

// FetchPayment retrieves payment status directly from Razorpay API.
func (c *RazorpayClient) FetchPayment(ctx context.Context, paymentID string) (*PaymentResponse, error) {
	if c.keyID == "" || c.keySecret == "" {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID or RAZORPAY_KEY_SECRET missing)")
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/payments/"+paymentID, nil)
	if err != nil {
		return nil, fmt.Errorf("failed creating HTTP request: %w", err)
	}

	authStr := base64.StdEncoding.EncodeToString([]byte(c.keyID + ":" + c.keySecret))
	httpReq.Header.Set("Authorization", "Basic "+authStr)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("razorpay fetch payment request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading razorpay response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("razorpay fetch payment failed (status %d): %s", resp.StatusCode, string(respBytes))
	}

	var paymentResp PaymentResponse
	if err := json.Unmarshal(respBytes, &paymentResp); err != nil {
		return nil, fmt.Errorf("failed unmarshaling razorpay payment response: %w", err)
	}

	return &paymentResp, nil
}

// FetchOrder retrieves order status from Razorpay API.
func (c *RazorpayClient) FetchOrder(ctx context.Context, orderID string) (*OrderResponse, error) {
	if c.keyID == "" || c.keySecret == "" {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID or RAZORPAY_KEY_SECRET missing)")
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/orders/"+orderID, nil)
	if err != nil {
		return nil, fmt.Errorf("failed creating HTTP request: %w", err)
	}

	authStr := base64.StdEncoding.EncodeToString([]byte(c.keyID + ":" + c.keySecret))
	httpReq.Header.Set("Authorization", "Basic "+authStr)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("razorpay fetch order request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading razorpay response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("razorpay fetch order failed (status %d): %s", resp.StatusCode, string(respBytes))
	}

	var orderResp OrderResponse
	if err := json.Unmarshal(respBytes, &orderResp); err != nil {
		return nil, fmt.Errorf("failed unmarshaling razorpay order response: %w", err)
	}

	return &orderResp, nil
}

// FetchOrderPayments retrieves payments associated with an order from Razorpay API.
// Endpoint: GET /v1/orders/:id/payments
func (c *RazorpayClient) FetchOrderPayments(ctx context.Context, orderID string) ([]PaymentResponse, error) {
	if c.keyID == "" || c.keySecret == "" {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID or RAZORPAY_KEY_SECRET missing)")
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/orders/"+orderID+"/payments", nil)
	if err != nil {
		return nil, fmt.Errorf("failed creating HTTP request: %w", err)
	}

	authStr := base64.StdEncoding.EncodeToString([]byte(c.keyID + ":" + c.keySecret))
	httpReq.Header.Set("Authorization", "Basic "+authStr)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("razorpay fetch order payments request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading razorpay response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("razorpay fetch order payments failed (status %d): %s", resp.StatusCode, string(respBytes))
	}

	var collection struct {
		Entity string            `json:"entity"`
		Count  int               `json:"count"`
		Items  []PaymentResponse `json:"items"`
	}
	if err := json.Unmarshal(respBytes, &collection); err != nil {
		return nil, fmt.Errorf("failed unmarshaling razorpay payments collection response: %w", err)
	}

	return collection.Items, nil
}

// PaymentLinkCustomer holds optional buyer details on a Razorpay Payment Link.
type PaymentLinkCustomer struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email,omitempty"`
}

// PaymentLinkRequest creates a Razorpay hosted payment link for prepaid credits or card setup.
type PaymentLinkRequest struct {
	Amount         int64                `json:"amount"`
	Currency       string               `json:"currency"`
	Description    string               `json:"description"`
	ReferenceID    string               `json:"reference_id,omitempty"`
	CallbackURL    string               `json:"callback_url,omitempty"`
	CallbackMethod string               `json:"callback_method,omitempty"`
	Customer       *PaymentLinkCustomer `json:"customer,omitempty"`
	Notes          map[string]string    `json:"notes,omitempty"`
}

// PaymentLinkResponse represents a Razorpay Payment Link returned by POST /v1/payment_links.
type PaymentLinkResponse struct {
	ID          string            `json:"id"`
	OrderID     string            `json:"order_id,omitempty"`
	Amount      int64             `json:"amount"`
	Currency    string            `json:"currency"`
	Status      string            `json:"status"`
	ShortURL    string            `json:"short_url"`
	ReferenceID string            `json:"reference_id"`
	Notes       map[string]string `json:"notes,omitempty"`
}

// CreatePaymentLink initializes a hosted checkout URL via Razorpay Payment Links API.
func (c *RazorpayClient) CreatePaymentLink(ctx context.Context, req PaymentLinkRequest) (*PaymentLinkResponse, error) {
	if c.keyID == "" || c.keySecret == "" {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID or RAZORPAY_KEY_SECRET missing)")
	}
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed marshaling payment link payload: %w", err)
	}
	status, respBytes, err := c.doJSON(ctx, http.MethodPost, "/payment_links", bodyBytes)
	if err != nil {
		return nil, fmt.Errorf("razorpay payment_links request failed: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("razorpay payment link creation failed (status %d): %s", status, string(respBytes))
	}
	var out PaymentLinkResponse
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return nil, fmt.Errorf("failed unmarshaling payment link response: %w", err)
	}
	return &out, nil
}

// CancelSubscription cancels a Razorpay recurring subscription at cycle end or immediately.
// Endpoint: POST /v1/subscriptions/:id/cancel
func (c *RazorpayClient) CancelSubscription(ctx context.Context, subscriptionID string, cancelAtCycleEnd bool) error {
	if c == nil || c.keyID == "" || c.keySecret == "" {
		return errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID or RAZORPAY_KEY_SECRET missing)")
	}
	cleanID := strings.TrimSpace(subscriptionID)
	if cleanID == "" {
		return errors.New("razorpay subscription ID is required")
	}
	cycleEndFlag := 0
	if cancelAtCycleEnd {
		cycleEndFlag = 1
	}
	bodyBytes, err := json.Marshal(map[string]int{
		"cancel_at_cycle_end": cycleEndFlag,
	})
	if err != nil {
		return fmt.Errorf("failed marshaling subscription cancel request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/subscriptions/"+cleanID+"/cancel", bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("failed creating subscription cancel request: %w", err)
	}
	authStr := base64.StdEncoding.EncodeToString([]byte(c.keyID + ":" + c.keySecret))
	httpReq.Header.Set("Authorization", "Basic "+authStr)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return fmt.Errorf("razorpay cancel subscription request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed reading razorpay cancel response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Treat idempotent already-cancelled Razorpay responses cleanly.
		lower := strings.ToLower(string(respBytes))
		if resp.StatusCode == http.StatusBadRequest && strings.Contains(lower, "already cancelled") {
			return nil
		}
		return fmt.Errorf("razorpay cancel subscription failed (status %d): %s", resp.StatusCode, string(respBytes))
	}
	return nil
}

// CreateSubscriptionRequest creates a Razorpay recurring subscription.
type CreateSubscriptionRequest struct {
	PlanID         string            `json:"plan_id"`
	TotalCount     int               `json:"total_count"`
	Quantity       int               `json:"quantity"`
	CustomerNotify int               `json:"customer_notify"`
	Notes          map[string]string `json:"notes,omitempty"`
}

// SubscriptionResponse represents a Razorpay subscription returned by /v1/subscriptions.
type SubscriptionResponse struct {
	ID           string            `json:"id"`
	Entity       string            `json:"entity"`
	PlanID       string            `json:"plan_id"`
	Status       string            `json:"status"`
	Quantity     int               `json:"quantity"`
	CurrentStart int64             `json:"current_start"`
	CurrentEnd   int64             `json:"current_end"`
	ShortURL     string            `json:"short_url"`
	Notes        map[string]string `json:"notes,omitempty"`
}

// CreateSubscription creates a recurring Razorpay subscription via POST /v1/subscriptions.
func (c *RazorpayClient) CreateSubscription(ctx context.Context, req CreateSubscriptionRequest) (*SubscriptionResponse, error) {
	if c == nil || c.keyID == "" || c.keySecret == "" {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID or RAZORPAY_KEY_SECRET missing)")
	}
	if strings.TrimSpace(req.PlanID) == "" {
		return nil, errors.New("razorpay subscription plan_id is required")
	}
	if req.Quantity <= 0 {
		req.Quantity = 1
	}
	if req.TotalCount <= 0 {
		req.TotalCount = 12
	}
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed marshaling create subscription request: %w", err)
	}
	status, respBytes, err := c.doJSON(ctx, http.MethodPost, "/subscriptions", bodyBytes)
	if err != nil {
		return nil, fmt.Errorf("razorpay create subscription request failed: %w", err)
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("razorpay create subscription failed (status %d): %s", status, string(respBytes))
	}

	var out SubscriptionResponse
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return nil, fmt.Errorf("failed unmarshaling razorpay subscription response: %w", err)
	}
	return &out, nil
}

// FetchSubscription retrieves a Razorpay recurring subscription via GET /v1/subscriptions/:id.
func (c *RazorpayClient) FetchSubscription(ctx context.Context, subscriptionID string) (*SubscriptionResponse, error) {
	if c == nil || c.keyID == "" || c.keySecret == "" {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID or RAZORPAY_KEY_SECRET missing)")
	}
	cleanID := strings.TrimSpace(subscriptionID)
	if cleanID == "" {
		return nil, errors.New("razorpay subscription ID is required")
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/subscriptions/"+cleanID, nil)
	if err != nil {
		return nil, fmt.Errorf("failed creating fetch subscription request: %w", err)
	}
	authStr := base64.StdEncoding.EncodeToString([]byte(c.keyID + ":" + c.keySecret))
	httpReq.Header.Set("Authorization", "Basic "+authStr)

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("razorpay fetch subscription request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading razorpay subscription response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("razorpay fetch subscription failed (status %d): %s", resp.StatusCode, string(respBytes))
	}

	var out SubscriptionResponse
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return nil, fmt.Errorf("failed unmarshaling razorpay subscription response: %w", err)
	}
	return &out, nil
}
