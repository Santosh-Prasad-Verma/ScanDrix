package channels

import (
	"context"
	"fmt"
	"strings"

	"github.com/scandrix/backend/internal/notifications/domain/contracts"
	"github.com/scandrix/backend/internal/notifications/domain/enums"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/email_providers"
)

// EmailChannelAdapter delivers notifications to recipients over email.
// Auth & account transactional notifications route through provider (Resend -> Brevo SMTP -> SMTP),
// whereas PR review events (`review.*`) route through prReviewProvider
// (MailerSend -> Sender -> SendPulse -> EmailLabs -> Mailtrap -> Mailgun).
type EmailChannelAdapter struct {
	provider         email_providers.EmailProvider
	prReviewProvider email_providers.EmailProvider
	strictSplit      bool
	registry         *EmailTemplateRegistry
}

// NewEmailChannelAdapter creates an email adapter instance.
func NewEmailChannelAdapter(
	provider email_providers.EmailProvider,
	registry *EmailTemplateRegistry,
) *EmailChannelAdapter {
	return &EmailChannelAdapter{
		provider: provider,
		registry: registry,
	}
}

// SetPRReviewProvider attaches a dedicated provider chain for PR review emails (`review.*`).
// When strictSplit is true, PR review emails never fall back to the auth/transactional rail.
func (a *EmailChannelAdapter) SetPRReviewProvider(provider email_providers.EmailProvider, strictSplit bool) {
	if a == nil {
		return
	}
	a.prReviewProvider = provider
	a.strictSplit = strictSplit
}

// Channel returns enums.ChannelEmail.
func (a *EmailChannelAdapter) Channel() enums.Channel {
	return enums.ChannelEmail
}

func (a *EmailChannelAdapter) selectProvider(event string) (email_providers.EmailProvider, error) {
	if strings.HasPrefix(event, "review.") {
		if a.prReviewProvider != nil {
			return a.prReviewProvider, nil
		}
		if a.strictSplit {
			return nil, fmt.Errorf("no PR review email provider configured (configure MAILERSEND_API_KEY, SENDER_API_KEY, SENDPULSE_*, EMAILLABS_*, MAILTRAP_API_TOKEN, or MAILGUN_*)")
		}
	}
	if a.provider == nil {
		return nil, fmt.Errorf("no email provider configured")
	}
	return a.provider, nil
}

// Deliver renders the event email template and ships it via the event's designated provider rail.
func (a *EmailChannelAdapter) Deliver(ctx context.Context, deliveryCtx contracts.DeliveryContext) error {
	targetProvider, err := a.selectProvider(string(deliveryCtx.Event))
	if err != nil {
		return err
	}
	if deliveryCtx.UserEmail == "" {
		return fmt.Errorf("delivery context has no target user email")
	}

	if suppress, _ := deliveryCtx.Metadata["suppressEmail"].(bool); suppress {
		return nil
	}

	tpl := a.registry.ResolveEmail(deliveryCtx.Event, deliveryCtx.Metadata)
	if tpl == nil {
		return fmt.Errorf("no email template registered for event: %s", deliveryCtx.Event)
	}

	msg := email_providers.EmailMessage{
		From:           tpl.From,
		To:             deliveryCtx.UserEmail,
		Subject:        tpl.Subject,
		HTML:           tpl.HTML,
		ReplyTo:        tpl.ReplyTo,
		Category:       string(deliveryCtx.Event),
		IdempotencyKey: strings.TrimSpace(deliveryCtx.DeliveryID),
	}

	return targetProvider.Send(ctx, msg)
}
