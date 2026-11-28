package mailer

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"os"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/notifications/templates"
)

// EmailSender defines the contract for sending transactional and commercial emails.
type EmailSender interface {
	SendPasswordResetEmail(ctx context.Context, recipientEmail, resetURL string) error
	SendEmailConfirmation(ctx context.Context, recipientEmail, confirmURL string) error
	SendNewUserWelcomeEmail(ctx context.Context, recipientEmail, recipientName, dashboardURL string) error
	SendSubscriptionWelcomeEmail(ctx context.Context, recipientEmail, subscriberName, orgName, planTier string, monthlyTokens int64, allocatedModels []string, dashboardURL string) error
	SendPaymentInvoiceEmail(ctx context.Context, recipientEmail string, invoice templates.InvoiceDetails) error
	SendPaymentFailedEmail(ctx context.Context, recipientEmail, subscriberName, orgName, planTier, orderID, failureReason, retryURL string) error
	SendSpendLimitAlertEmail(ctx context.Context, recipientEmail, subscriberName, orgName string, percent int, usedTokens, limitTokens int64, upgradeURL string) error
	SendTeamInviteEmail(ctx context.Context, recipientEmail, inviterName, orgName, role, inviteURL string) error
	SendReferralInviteEmail(ctx context.Context, recipientEmail, referrerName, referrerEmail, referralURL string) error
}

// SMTPConfig holds credentials and server connection details for SMTP.
type SMTPConfig struct {
	Host     string
	Port     int
	Username string
	Password string
	From     string
}

// SMTPSender implements EmailSender using standard SMTP transport.
type SMTPSender struct {
	cfg SMTPConfig
}

// NewSMTPSender creates a sender connected to an SMTP server.
func NewSMTPSender(cfg SMTPConfig) *SMTPSender {
	if cfg.Port <= 0 {
		cfg.Port = 587
	}
	if cfg.From == "" {
		cfg.From = "no-reply@scandrix.dev"
	}
	return &SMTPSender{cfg: cfg}
}

// sanitizeHeader strips carriage returns and line feeds to prevent CRLF injection / SMTP smuggling.
func sanitizeHeader(val string) string {
	val = strings.ReplaceAll(val, "\r", "")
	val = strings.ReplaceAll(val, "\n", "")
	return strings.TrimSpace(val)
}

func parseMailbox(raw string, defaultName string) (displayName, address string) {
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	if parsed, err := mail.ParseAddress(raw); err == nil && parsed != nil {
		name := parsed.Name
		if name == "" {
			name = defaultName
		}
		return name, parsed.Address
	}
	if start := strings.Index(raw, "<"); start != -1 {
		if end := strings.Index(raw, ">"); end > start {
			name := strings.Trim(strings.TrimSpace(raw[:start]), `"'`)
			if name == "" {
				name = defaultName
			}
			return name, strings.TrimSpace(raw[start+1 : end])
		}
	}
	return defaultName, strings.Trim(raw, "<>")
}

func (s *SMTPSender) sendHTML(ctx context.Context, recipientEmail, subject, htmlBody string) error {
	if s.cfg.Host == "" {
		slog.Info("SMTP host not configured; skipping email dispatch", "recipient", recipientEmail, "subject", subject)
		return nil
	}

	cleanSubj := sanitizeHeader(subject)
	fromName, fromAddr := parseMailbox(s.cfg.From, "ScanDrix Platform")
	toName, toAddr := parseMailbox(recipientEmail, "")

	fromAddr = sanitizeHeader(fromAddr)
	toAddr = sanitizeHeader(toAddr)

	if toAddr == "" || !strings.Contains(toAddr, "@") {
		return fmt.Errorf("invalid recipient email address: %q", recipientEmail)
	}

	if s.shouldUseResendHTTP() {
		if err := s.sendViaResendHTTP(ctx, fromName, fromAddr, toAddr, cleanSubj, htmlBody); err == nil {
			return nil
		} else {
			slog.Warn("Resend HTTP dispatch failed; falling back to SMTP", "recipient", toAddr, "error", err)
		}
	}

	subjectHeader := fmt.Sprintf("Subject: %s\r\n", cleanSubj)
	var fromHeader string
	if fromName != "" {
		fromHeader = fmt.Sprintf("From: %s <%s>\r\n", sanitizeHeader(fromName), fromAddr)
	} else {
		fromHeader = fmt.Sprintf("From: <%s>\r\n", fromAddr)
	}
	var toHeader string
	if toName != "" {
		toHeader = fmt.Sprintf("To: %s <%s>\r\n", sanitizeHeader(toName), toAddr)
	} else {
		toHeader = fmt.Sprintf("To: <%s>\r\n", toAddr)
	}
	mimeHeader := "MIME-Version: 1.0\r\nContent-Type: text/html; charset=UTF-8\r\n\r\n"

	msg := []byte(fromHeader + toHeader + subjectHeader + mimeHeader + htmlBody)
	addr := fmt.Sprintf("%s:%d", s.cfg.Host, s.cfg.Port)

	// Context-aware dialer supporting cancellation and timeouts
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("failed connecting to smtp server: %w", err)
	}

	var c *smtp.Client
	if s.cfg.Port == 465 {
		// Implicit TLS (SMTPS)
		tlsConfig := &tls.Config{ServerName: s.cfg.Host}
		tlsConn := tls.Client(conn, tlsConfig)
		c, err = smtp.NewClient(tlsConn, s.cfg.Host)
	} else {
		// Plain connection with explicit STARTTLS upgrade if supported
		c, err = smtp.NewClient(conn, s.cfg.Host)
		if err == nil {
			if ok, _ := c.Extension("STARTTLS"); ok {
				tlsConfig := &tls.Config{ServerName: s.cfg.Host}
				if err := c.StartTLS(tlsConfig); err != nil {
					c.Close()
					return fmt.Errorf("smtp starttls upgrade failed: %w", err)
				}
			}
		}
	}
	if err != nil {
		conn.Close()
		return fmt.Errorf("failed creating smtp client: %w", err)
	}
	defer c.Close()

	if s.cfg.Username != "" && s.cfg.Password != "" {
		auth := smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, s.cfg.Host)
		if ok, _ := c.Extension("AUTH"); ok {
			if err := c.Auth(auth); err != nil {
				return fmt.Errorf("smtp authentication failed: %w", err)
			}
		}
	}

	if err := c.Mail(fromAddr); err != nil {
		return fmt.Errorf("smtp mail from failed: %w", err)
	}
	if err := c.Rcpt(toAddr); err != nil {
		return fmt.Errorf("smtp rcpt to failed: %w", err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("smtp data initiation failed: %w", err)
	}
	if _, err := w.Write(msg); err != nil {
		_ = w.Close()
		return fmt.Errorf("smtp write data failed: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("smtp close data failed: %w", err)
	}
	_ = c.Quit()

	slog.Info("Email dispatched successfully", "recipient", toAddr, "subject", cleanSubj)
	return nil
}

// SendPasswordResetEmail sends a password reset link to the recipient via SMTP.
func (s *SMTPSender) SendPasswordResetEmail(ctx context.Context, recipientEmail, resetURL string) error {
	subj, body := templates.RenderPasswordReset("", resetURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendEmailConfirmation sends an email confirmation link via SMTP using the branded template.
func (s *SMTPSender) SendEmailConfirmation(ctx context.Context, recipientEmail, confirmURL string) error {
	subj, body := templates.RenderEmailVerification("", confirmURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendNewUserWelcomeEmail sends the onboarding welcome email when an account is activated.
func (s *SMTPSender) SendNewUserWelcomeEmail(ctx context.Context, recipientEmail, recipientName, dashboardURL string) error {
	subj, body := templates.RenderNewUserWelcome(recipientName, dashboardURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendSubscriptionWelcomeEmail sends an onboarding email with unlocked frontier models and quotas.
func (s *SMTPSender) SendSubscriptionWelcomeEmail(ctx context.Context, recipientEmail, subscriberName, orgName, planTier string, monthlyTokens int64, allocatedModels []string, dashboardURL string) error {
	subj, body := templates.RenderSubscriptionWelcome(subscriberName, orgName, planTier, monthlyTokens, allocatedModels, dashboardURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendPaymentInvoiceEmail sends an itemized payment receipt and invoice to the subscriber.
func (s *SMTPSender) SendPaymentInvoiceEmail(ctx context.Context, recipientEmail string, invoice templates.InvoiceDetails) error {
	subj, body := templates.RenderInvoiceReceipt(invoice)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendPaymentFailedEmail notifies the subscriber of a declined payment with retry instructions.
func (s *SMTPSender) SendPaymentFailedEmail(ctx context.Context, recipientEmail, subscriberName, orgName, planTier, orderID, failureReason, retryURL string) error {
	subj, body := templates.RenderPaymentFailed(subscriberName, orgName, planTier, orderID, failureReason, retryURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendSpendLimitAlertEmail alerts admins when token consumption reaches threshold caps (e.g. 80% or 100%).
func (s *SMTPSender) SendSpendLimitAlertEmail(ctx context.Context, recipientEmail, subscriberName, orgName string, percent int, usedTokens, limitTokens int64, upgradeURL string) error {
	subj, body := templates.RenderSpendLimitAlert(subscriberName, orgName, percent, usedTokens, limitTokens, upgradeURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendTeamInviteEmail sends an invitation to join a workspace.
func (s *SMTPSender) SendTeamInviteEmail(ctx context.Context, recipientEmail, inviterName, orgName, role, inviteURL string) error {
	subj, body := templates.RenderTeamInvite(inviterName, recipientEmail, orgName, role, inviteURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendReferralInviteEmail sends a referral invitation from a ScanDrix user to a peer.
func (s *SMTPSender) SendReferralInviteEmail(ctx context.Context, recipientEmail, referrerName, referrerEmail, referralURL string) error {
	subj, body := templates.RenderReferralInvite(referrerName, referrerEmail, referralURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) resendAPIKey() string {
	if strings.HasPrefix(strings.TrimSpace(s.cfg.Password), "re_") {
		return strings.TrimSpace(s.cfg.Password)
	}
	if strings.EqualFold(strings.TrimSpace(s.cfg.Host), "smtp.resend.com") {
		if k := strings.TrimSpace(os.Getenv("RESEND_API_KEY")); k != "" {
			return k
		}
	}
	return ""
}

func (s *SMTPSender) shouldUseResendHTTP() bool {
	return s.resendAPIKey() != "" && (strings.EqualFold(strings.TrimSpace(s.cfg.Host), "smtp.resend.com") || strings.TrimSpace(os.Getenv("RESEND_API_KEY")) != "")
}

func (s *SMTPSender) sendViaResendHTTP(ctx context.Context, fromName, fromAddr, toAddr, subject, htmlBody string) error {
	apiKey := s.resendAPIKey()
	if apiKey == "" {
		return errors.New("resend API key unavailable")
	}
	fromFormatted := fromAddr
	if fromName != "" {
		fromFormatted = fmt.Sprintf("%s <%s>", sanitizeHeader(fromName), fromAddr)
	}
	payload := map[string]any{
		"from":    fromFormatted,
		"to":      []string{toAddr},
		"subject": subject,
		"html":    htmlBody,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "https://api.resend.com/emails", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("resend HTTP request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("resend API returned %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
	}
	slog.Info("Email dispatched via Resend HTTPS API", "recipient", toAddr, "subject", subject)
	return nil
}

// NoopSender is a fallback that logs dispatch events without network requests (for testing/dev).
// ErrSMTPNotConfigured is returned by every send method when no SMTP host is
// configured. Callers must surface it rather than treating delivery as
// successful.
var ErrSMTPNotConfigured = errors.New("mailer: SMTP is not configured; set SMTP_HOST to send email")

// UnconfiguredSender is returned by NewSender when no SMTP host is configured.
//
// It exists so that a deployment without SMTP fails loudly. Previously
// NewSender returned NoopSender, whose methods all returned nil, so every
// email path reported success while discarding the message: password reset,
// email confirmation, subscription welcome, payment invoice, payment failed,
// spend-limit alerts and team invites were all silently lost, locking users
// out of their accounts with no signal (AUDIT_REMEDIATION.md F-04).
type UnconfiguredSender struct{}

// Err reports the configuration failure. Every send method returns it.
func (UnconfiguredSender) Err() error { return ErrSMTPNotConfigured }

func (UnconfiguredSender) SendPasswordResetEmail(context.Context, string, string) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendEmailConfirmation(context.Context, string, string) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendNewUserWelcomeEmail(context.Context, string, string, string) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendSubscriptionWelcomeEmail(context.Context, string, string, string, string, int64, []string, string) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendPaymentInvoiceEmail(context.Context, string, templates.InvoiceDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendPaymentFailedEmail(context.Context, string, string, string, string, string, string, string) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendSpendLimitAlertEmail(context.Context, string, string, string, int, int64, int64, string) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendTeamInviteEmail(context.Context, string, string, string, string, string) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendReferralInviteEmail(context.Context, string, string, string, string) error {
	return ErrSMTPNotConfigured
}

// NoopSender records the last message instead of sending it.
//
// It is intended for tests only. It must never be returned by NewSender in a
// running deployment, because it reports success for a message that was
// discarded. Use UnconfiguredSender instead.
type NoopSender struct {
	LastRecipient string
	LastSubject   string
	LastResetURL  string
	LastPlanTier  string
	LastInvoice   *templates.InvoiceDetails
}

// NewNoopSender creates a recording sender for use in tests.
func NewNoopSender() *NoopSender {
	return &NoopSender{}
}

func (n *NoopSender) SendPasswordResetEmail(_ context.Context, recipientEmail, resetURL string) error {
	n.LastRecipient = recipientEmail
	n.LastResetURL = resetURL
	n.LastSubject = "Reset your ScanDrix Password"
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "password_reset")
	return nil
}

func (n *NoopSender) SendEmailConfirmation(_ context.Context, recipientEmail, confirmURL string) error {
	n.LastRecipient = recipientEmail
	n.LastSubject = "Verify your email to activate ScanDrix"
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "confirm_email")
	return nil
}

func (n *NoopSender) SendNewUserWelcomeEmail(_ context.Context, recipientEmail, recipientName, dashboardURL string) error {
	n.LastRecipient = recipientEmail
	n.LastSubject = "Welcome to ScanDrix"
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "new_user_welcome")
	return nil
}

func (n *NoopSender) SendSubscriptionWelcomeEmail(_ context.Context, recipientEmail, subscriberName, orgName, planTier string, monthlyTokens int64, allocatedModels []string, dashboardURL string) error {
	n.LastRecipient = recipientEmail
	n.LastPlanTier = planTier
	n.LastSubject = fmt.Sprintf("Welcome to ScanDrix %s", planTier)
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "subscription_welcome", "plan", planTier)
	return nil
}

func (n *NoopSender) SendPaymentInvoiceEmail(_ context.Context, recipientEmail string, invoice templates.InvoiceDetails) error {
	n.LastRecipient = recipientEmail
	n.LastInvoice = &invoice
	n.LastSubject = fmt.Sprintf("Your ScanDrix Invoice %s", invoice.InvoiceNumber)
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "payment_invoice", "invoice", invoice.InvoiceNumber)
	return nil
}

func (n *NoopSender) SendPaymentFailedEmail(_ context.Context, recipientEmail, subscriberName, orgName, planTier, orderID, failureReason, retryURL string) error {
	n.LastRecipient = recipientEmail
	n.LastSubject = "Payment failed for ScanDrix"
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "payment_failed", "order", orderID)
	return nil
}

func (n *NoopSender) SendSpendLimitAlertEmail(_ context.Context, recipientEmail, subscriberName, orgName string, percent int, usedTokens, limitTokens int64, upgradeURL string) error {
	n.LastRecipient = recipientEmail
	n.LastSubject = fmt.Sprintf("Token quota alert (%d%%)", percent)
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "spend_limit_alert", "percent", percent)
	return nil
}

func (n *NoopSender) SendTeamInviteEmail(_ context.Context, recipientEmail, inviterName, orgName, role, inviteURL string) error {
	n.LastRecipient = recipientEmail
	n.LastSubject = fmt.Sprintf("Invitation to join %s", orgName)
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "team_invite", "org", orgName)
	return nil
}

func (n *NoopSender) SendReferralInviteEmail(_ context.Context, recipientEmail, referrerName, referrerEmail, referralURL string) error {
	n.LastRecipient = recipientEmail
	n.LastSubject = fmt.Sprintf("%s invited you to try ScanDrix AI code reviews", referrerName)
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "referral_invite", "referrer", referrerEmail)
	return nil
}

// NewSender constructs the appropriate EmailSender based on configuration.
//
// When no SMTP host is configured it returns an UnconfiguredSender, whose
// methods return ErrSMTPNotConfigured. It deliberately does NOT return a
// sender that reports success without delivering: a silently-discarded
// password-reset email locks the user out of their account permanently
// (AUDIT_REMEDIATION.md F-04).
func NewSender(cfg SMTPConfig) EmailSender {
	if strings.TrimSpace(cfg.Host) != "" {
		return NewSMTPSender(cfg)
	}
	return UnconfiguredSender{}
}
