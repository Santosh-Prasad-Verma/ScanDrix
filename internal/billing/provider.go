package billing

import (
	"context"
	"fmt"
	"strings"
)

// Customer models an enterprise account subscriber.
type Customer struct {
	TenantID    string `json:"tenant_id"`
	Name        string `json:"name"`
	Email       string `json:"email"`
	CountryCode string `json:"country_code"`
	Currency    string `json:"currency"` // "INR", "USD", "EUR"
}

// SubscriptionPlan models a recurring subscription tier with seat limits.
type SubscriptionPlan struct {
	PlanID      string `json:"plan_id"`
	Seats       int    `json:"seats"`
	AmountCents int64  `json:"amount_cents"`
	Interval    string `json:"interval"` // "monthly", "yearly"
}

// BillingProvider encapsulates payment processing across domestic and international gateways.
type BillingProvider interface {
	Name() ProviderType
	CreateCustomer(ctx context.Context, c Customer) (providerCustomerID string, err error)
	CreateSubscription(ctx context.Context, customerID string, plan SubscriptionPlan) (subID string, checkoutURL string, err error)
	CancelSubscription(ctx context.Context, subID string) error
	VerifyWebhookSignature(payload []byte, signature string) bool
	HandleWebhookEvent(ctx context.Context, payload []byte) error
}

// MultiProviderRouter dynamically routes checkout and subscription events to either
// Razorpay (for INR/India domestic) or Stripe (for USD/EUR global enterprise).
type MultiProviderRouter struct {
	razorpay BillingProvider
	stripe   BillingProvider
}

// NewMultiProviderRouter instantiates a unified multi-currency billing router.
func NewMultiProviderRouter(razorpay BillingProvider, stripe BillingProvider) *MultiProviderRouter {
	return &MultiProviderRouter{
		razorpay: razorpay,
		stripe:   stripe,
	}
}

// ResolveProvider selects the appropriate provider based on transaction currency and customer location.
func (r *MultiProviderRouter) ResolveProvider(currency, countryCode string) (BillingProvider, error) {
	curr := strings.ToUpper(strings.TrimSpace(currency))
	country := strings.ToUpper(strings.TrimSpace(countryCode))

	if curr == "INR" || country == "IN" {
		if r.razorpay != nil {
			return r.razorpay, nil
		}
		if r.stripe != nil {
			return r.stripe, nil
		}
		return nil, fmt.Errorf("no billing provider configured for INR/IN transactions")
	}

	// Default to Stripe for international corporate accounts (USD, EUR, GBP, etc.)
	if r.stripe != nil {
		return r.stripe, nil
	}
	if r.razorpay != nil {
		return r.razorpay, nil
	}

	return nil, fmt.Errorf("no billing provider configured for currency %s", curr)
}

// Razorpay returns the underlying Razorpay provider instance.
func (r *MultiProviderRouter) Razorpay() BillingProvider {
	return r.razorpay
}

// Stripe returns the underlying Stripe provider instance.
func (r *MultiProviderRouter) Stripe() BillingProvider {
	return r.stripe
}
