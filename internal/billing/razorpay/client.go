package razorpay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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

// CreateOrder registers a new order with Razorpay.
func (c *RazorpayClient) CreateOrder(ctx context.Context, req OrderRequest) (*OrderResponse, error) {
	if c.keyID == "" || c.keySecret == "" {
		return nil, errors.New("razorpay credentials not configured (RAZORPAY_KEY_ID or RAZORPAY_KEY_SECRET missing)")
	}

	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed marshaling order payload: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/orders", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed creating HTTP request: %w", err)
	}

	// Basic Auth credentials
	authStr := base64.StdEncoding.EncodeToString([]byte(c.keyID + ":" + c.keySecret))
	httpReq.Header.Set("Authorization", "Basic "+authStr)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("razorpay request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading razorpay response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("razorpay order creation failed (status %d): %s", resp.StatusCode, string(respBytes))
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
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/payment_links", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed creating payment link request: %w", err)
	}
	authStr := base64.StdEncoding.EncodeToString([]byte(c.keyID + ":" + c.keySecret))
	httpReq.Header.Set("Authorization", "Basic "+authStr)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("razorpay payment_links request failed: %w", err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed reading razorpay payment link response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("razorpay payment link creation failed (status %d): %s", resp.StatusCode, string(respBytes))
	}
	var out PaymentLinkResponse
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return nil, fmt.Errorf("failed unmarshaling razorpay payment link response: %w", err)
	}
	return &out, nil
}
