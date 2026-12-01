package mailer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	stdhtml "html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/notifications/templates"
)

// EmailSender defines the contract for sending transactional and commercial emails.
type EmailSender interface {
	SendPasswordResetEmail(ctx context.Context, recipientEmail, resetURL string) error
	SendPasswordResetWithDetailsEmail(ctx context.Context, recipientEmail string, details templates.PasswordResetDetails) error
	SendEmailConfirmation(ctx context.Context, recipientEmail, confirmURL string) error
	SendNewUserWelcomeEmail(ctx context.Context, recipientEmail, recipientName, dashboardURL string) error
	SendSubscriptionWelcomeEmail(ctx context.Context, recipientEmail, subscriberName, orgName, planTier string, monthlyTokens int64, allocatedModels []string, dashboardURL string) error
	SendPaymentInvoiceEmail(ctx context.Context, recipientEmail string, invoice templates.InvoiceDetails) error
	SendPaymentFailedEmail(ctx context.Context, recipientEmail, subscriberName, orgName, planTier, orderID, failureReason, retryURL string) error
	SendSpendLimitAlertEmail(ctx context.Context, recipientEmail, subscriberName, orgName string, percent int, usedTokens, limitTokens int64, upgradeURL string) error
	SendTeamInviteEmail(ctx context.Context, recipientEmail, inviterName, orgName, role, inviteURL string) error
	SendReferralInviteEmail(ctx context.Context, recipientEmail, referrerName, referrerEmail, referralURL string) error
	SendPasswordChangedEmail(ctx context.Context, recipientEmail string, details templates.PasswordChangedDetails) error
	SendSSOStatusChangedEmail(ctx context.Context, recipientEmail string, details templates.SSOStatusChangedDetails) error
	SendRoleOrMembershipChangedEmail(ctx context.Context, recipientEmail string, details templates.RoleOrMembershipChangedDetails) error
	SendInvitationAcceptedEmail(ctx context.Context, recipientEmail string, details templates.InvitationAcceptedDetails) error
	SendIntegrationDisconnectedEmail(ctx context.Context, recipientEmail string, details templates.IntegrationDisconnectedDetails) error
	SendSubscriptionCancelledEmail(ctx context.Context, recipientEmail string, details templates.SubscriptionCancelledDetails) error
	SendRefundIssuedEmail(ctx context.Context, recipientEmail string, details templates.RefundIssuedDetails) error
	SendLicenseExpiringEmail(ctx context.Context, recipientEmail string, details templates.LicenseExpiringDetails) error
	SendSeatReclaimedEmail(ctx context.Context, recipientEmail string, details templates.SeatReclaimedDetails) error
	SendEmailChangeVerificationEmail(ctx context.Context, recipientEmail string, details templates.EmailChangeVerificationDetails) error
	SendWorkspaceDeletedEmail(ctx context.Context, recipientEmail string, details templates.WorkspaceDeletedDetails) error
	SendDataExportReadyEmail(ctx context.Context, recipientEmail string, details templates.DataExportReadyDetails) error
}

// SMTPConfig holds credentials and server connection details for SMTP or Resend HTTP transport.
type SMTPConfig struct {
	Host           string
	Port           int
	Username       string
	Password       string
	From           string
	ResendEndpoint string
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

var (
	reStripHeadScriptStyle = regexp.MustCompile(`(?is)<(head|style|script)\b[^>]*>.*?</(?:head|style|script)>`)
	reAnchorTag            = regexp.MustCompile(`(?is)<a\b[^>]*href=["']([^"']+)["'][^>]*>(.*?)</a>`)
	reBlockBreakTag        = regexp.MustCompile(`(?i)</?(?:br|p|div|tr|li|h[1-6]|table|blockquote)\b[^>]*>`)
	reAnyTag               = regexp.MustCompile(`(?s)<[^>]*>`)
	reMultiBlankLines      = regexp.MustCompile(`\n{3,}`)
)

func htmlToPlainText(htmlBody string) string {
	cleaned := reStripHeadScriptStyle.ReplaceAllString(htmlBody, "")
	cleaned = reAnchorTag.ReplaceAllStringFunc(cleaned, func(match string) string {
		parts := reAnchorTag.FindStringSubmatch(match)
		if len(parts) != 3 {
			return match
		}
		href := strings.TrimSpace(stdhtml.UnescapeString(parts[1]))
		label := strings.TrimSpace(stdhtml.UnescapeString(reAnyTag.ReplaceAllString(parts[2], "")))
		switch {
		case label == "":
			return href
		case href == "" || strings.Contains(label, href):
			return label
		default:
			return label + " (" + href + ")"
		}
	})
	cleaned = reBlockBreakTag.ReplaceAllString(cleaned, "\n")
	cleaned = reAnyTag.ReplaceAllString(cleaned, "")
	cleaned = stdhtml.UnescapeString(cleaned)

	lines := strings.Split(cleaned, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		fields := strings.Fields(line)
		out = append(out, strings.Join(fields, " "))
	}
	joined := strings.TrimSpace(strings.Join(out, "\n"))
	return reMultiBlankLines.ReplaceAllString(joined, "\n\n")
}

func randomMIMEBoundary() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "scandrix-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("scandrix-%d", time.Now().UnixNano())
}

func (s *SMTPSender) sendHTML(ctx context.Context, recipientEmail, subject, htmlBody string) error {
	cleanSubj := sanitizeHeader(subject)
	fromName, fromAddr := parseMailbox(s.cfg.From, "ScanDrix Platform")
	toName, toAddr := parseMailbox(recipientEmail, "")

	fromAddr = sanitizeHeader(fromAddr)
	toAddr = sanitizeHeader(toAddr)

	if toAddr == "" || !strings.Contains(toAddr, "@") {
		return fmt.Errorf("invalid recipient email address: %q", recipientEmail)
	}

	plainBody := htmlToPlainText(htmlBody)

	if s.shouldUseResendHTTP() {
		resendErr := s.sendViaResendHTTP(ctx, fromName, fromAddr, toAddr, cleanSubj, htmlBody, plainBody)
		if resendErr == nil {
			return nil
		}
		if strings.TrimSpace(s.cfg.Host) == "" {
			return resendErr
		}
		slog.Warn("Resend HTTP dispatch failed; falling back to SMTP", "recipient", toAddr, "error", resendErr)
	}

	if strings.TrimSpace(s.cfg.Host) == "" {
		return ErrSMTPNotConfigured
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

	boundary := randomMIMEBoundary()
	mimeHeader := fmt.Sprintf("MIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=%q\r\n\r\n", boundary)
	multipartBody := fmt.Sprintf(
		"--%s\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n%s\r\n"+
			"--%s\r\nContent-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n%s\r\n"+
			"--%s--\r\n",
		boundary, strings.ReplaceAll(plainBody, "\n", "\r\n"),
		boundary, strings.ReplaceAll(strings.ReplaceAll(htmlBody, "\r\n", "\n"), "\n", "\r\n"),
		boundary,
	)

	msg := []byte(fromHeader + toHeader + subjectHeader + mimeHeader + multipartBody)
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
	return s.SendPasswordResetWithDetailsEmail(ctx, recipientEmail, templates.PasswordResetDetails{
		ResetURL: resetURL,
	})
}

// SendPasswordResetWithDetailsEmail sends a password reset link with request context details (IP, device, timestamp).
func (s *SMTPSender) SendPasswordResetWithDetailsEmail(ctx context.Context, recipientEmail string, details templates.PasswordResetDetails) error {
	subj, body := templates.RenderPasswordResetWithDetails(details)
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

func (s *SMTPSender) SendPasswordChangedEmail(ctx context.Context, recipientEmail string, details templates.PasswordChangedDetails) error {
	subj, body := templates.RenderPasswordChanged(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendSSOStatusChangedEmail(ctx context.Context, recipientEmail string, details templates.SSOStatusChangedDetails) error {
	subj, body := templates.RenderSSOStatusChanged(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendRoleOrMembershipChangedEmail(ctx context.Context, recipientEmail string, details templates.RoleOrMembershipChangedDetails) error {
	subj, body := templates.RenderRoleOrMembershipChanged(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendInvitationAcceptedEmail(ctx context.Context, recipientEmail string, details templates.InvitationAcceptedDetails) error {
	subj, body := templates.RenderInvitationAccepted(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendIntegrationDisconnectedEmail(ctx context.Context, recipientEmail string, details templates.IntegrationDisconnectedDetails) error {
	subj, body := templates.RenderIntegrationDisconnected(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendSubscriptionCancelledEmail(ctx context.Context, recipientEmail string, details templates.SubscriptionCancelledDetails) error {
	subj, body := templates.RenderSubscriptionCancelled(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendRefundIssuedEmail(ctx context.Context, recipientEmail string, details templates.RefundIssuedDetails) error {
	subj, body := templates.RenderRefundIssued(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendLicenseExpiringEmail(ctx context.Context, recipientEmail string, details templates.LicenseExpiringDetails) error {
	subj, body := templates.RenderLicenseExpiring(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendSeatReclaimedEmail(ctx context.Context, recipientEmail string, details templates.SeatReclaimedDetails) error {
	subj, body := templates.RenderSeatReclaimed(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendEmailChangeVerificationEmail(ctx context.Context, recipientEmail string, details templates.EmailChangeVerificationDetails) error {
	subj, body := templates.RenderEmailChangeVerification(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendWorkspaceDeletedEmail(ctx context.Context, recipientEmail string, details templates.WorkspaceDeletedDetails) error {
	subj, body := templates.RenderWorkspaceDeleted(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendDataExportReadyEmail(ctx context.Context, recipientEmail string, details templates.DataExportReadyDetails) error {
	subj, body := templates.RenderDataExportReady(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) resendAPIKey() string {
	if strings.HasPrefix(strings.TrimSpace(s.cfg.Password), "re_") {
		return strings.TrimSpace(s.cfg.Password)
	}
	if k := strings.TrimSpace(os.Getenv("RESEND_API_KEY")); k != "" {
		return k
	}
	return ""
}

func (s *SMTPSender) shouldUseResendHTTP() bool {
	return s.resendAPIKey() != ""
}

func (s *SMTPSender) sendViaResendHTTP(ctx context.Context, fromName, fromAddr, toAddr, subject, htmlBody, plainBody string) error {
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
		"text":    plainBody,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := strings.TrimSpace(s.cfg.ResendEndpoint)
	if endpoint == "" {
		endpoint = "https://api.resend.com/emails"
	}
	reqCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(raw))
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

func (UnconfiguredSender) SendPasswordResetWithDetailsEmail(context.Context, string, templates.PasswordResetDetails) error {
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

func (UnconfiguredSender) SendPasswordChangedEmail(context.Context, string, templates.PasswordChangedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendSSOStatusChangedEmail(context.Context, string, templates.SSOStatusChangedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendRoleOrMembershipChangedEmail(context.Context, string, templates.RoleOrMembershipChangedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendInvitationAcceptedEmail(context.Context, string, templates.InvitationAcceptedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendIntegrationDisconnectedEmail(context.Context, string, templates.IntegrationDisconnectedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendSubscriptionCancelledEmail(context.Context, string, templates.SubscriptionCancelledDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendRefundIssuedEmail(context.Context, string, templates.RefundIssuedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendLicenseExpiringEmail(context.Context, string, templates.LicenseExpiringDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendSeatReclaimedEmail(context.Context, string, templates.SeatReclaimedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendEmailChangeVerificationEmail(context.Context, string, templates.EmailChangeVerificationDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendWorkspaceDeletedEmail(context.Context, string, templates.WorkspaceDeletedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendDataExportReadyEmail(context.Context, string, templates.DataExportReadyDetails) error {
	return ErrSMTPNotConfigured
}

// NoopSender records the last message instead of sending it.
//
// It is intended for tests only. It must never be returned by NewSender in a
// running deployment, because it reports success for a message that was
// discarded. Use UnconfiguredSender instead.
type NoopSender struct {
	LastRecipient       string
	LastSubject         string
	LastResetURL        string
	LastResetDetails    *templates.PasswordResetDetails
	LastPlanTier        string
	LastInvoice         *templates.InvoiceDetails
	LastLifecycleAction string
	SentActions         []string
}

// NewNoopSender creates a recording sender for use in tests.
func NewNoopSender() *NoopSender {
	return &NoopSender{}
}

func (n *NoopSender) SendPasswordResetEmail(_ context.Context, recipientEmail, resetURL string) error {
	return n.SendPasswordResetWithDetailsEmail(context.Background(), recipientEmail, templates.PasswordResetDetails{
		ResetURL: resetURL,
	})
}

func (n *NoopSender) SendPasswordResetWithDetailsEmail(_ context.Context, recipientEmail string, details templates.PasswordResetDetails) error {
	n.LastRecipient = recipientEmail
	n.LastResetURL = details.ResetURL
	detailsCopy := details
	n.LastResetDetails = &detailsCopy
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
	n.LastLifecycleAction = "referral_invite"
	n.SentActions = append(n.SentActions, n.LastLifecycleAction)
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", "referral_invite", "referrer", referrerEmail)
	return nil
}

func (n *NoopSender) recordLifecycle(recipientEmail, subject, action string) error {
	n.LastRecipient = recipientEmail
	n.LastSubject = subject
	n.LastLifecycleAction = action
	n.SentActions = append(n.SentActions, action)
	slog.Info("Mock email dispatch", "recipient", recipientEmail, "action", action)
	return nil
}

func (n *NoopSender) SendPasswordChangedEmail(_ context.Context, recipientEmail string, details templates.PasswordChangedDetails) error {
	subj, _ := templates.RenderPasswordChanged(details)
	return n.recordLifecycle(recipientEmail, subj, "password_changed")
}

func (n *NoopSender) SendSSOStatusChangedEmail(_ context.Context, recipientEmail string, details templates.SSOStatusChangedDetails) error {
	subj, _ := templates.RenderSSOStatusChanged(details)
	return n.recordLifecycle(recipientEmail, subj, "sso_status_changed")
}

func (n *NoopSender) SendRoleOrMembershipChangedEmail(_ context.Context, recipientEmail string, details templates.RoleOrMembershipChangedDetails) error {
	subj, _ := templates.RenderRoleOrMembershipChanged(details)
	return n.recordLifecycle(recipientEmail, subj, "role_or_membership_changed")
}

func (n *NoopSender) SendInvitationAcceptedEmail(_ context.Context, recipientEmail string, details templates.InvitationAcceptedDetails) error {
	subj, _ := templates.RenderInvitationAccepted(details)
	return n.recordLifecycle(recipientEmail, subj, "invitation_accepted")
}

func (n *NoopSender) SendIntegrationDisconnectedEmail(_ context.Context, recipientEmail string, details templates.IntegrationDisconnectedDetails) error {
	subj, _ := templates.RenderIntegrationDisconnected(details)
	return n.recordLifecycle(recipientEmail, subj, "integration_disconnected")
}

func (n *NoopSender) SendSubscriptionCancelledEmail(_ context.Context, recipientEmail string, details templates.SubscriptionCancelledDetails) error {
	subj, _ := templates.RenderSubscriptionCancelled(details)
	return n.recordLifecycle(recipientEmail, subj, "subscription_cancelled")
}

func (n *NoopSender) SendRefundIssuedEmail(_ context.Context, recipientEmail string, details templates.RefundIssuedDetails) error {
	subj, _ := templates.RenderRefundIssued(details)
	return n.recordLifecycle(recipientEmail, subj, "refund_issued")
}

func (n *NoopSender) SendLicenseExpiringEmail(_ context.Context, recipientEmail string, details templates.LicenseExpiringDetails) error {
	subj, _ := templates.RenderLicenseExpiring(details)
	return n.recordLifecycle(recipientEmail, subj, "license_expiring")
}

func (n *NoopSender) SendSeatReclaimedEmail(_ context.Context, recipientEmail string, details templates.SeatReclaimedDetails) error {
	subj, _ := templates.RenderSeatReclaimed(details)
	return n.recordLifecycle(recipientEmail, subj, "seat_reclaimed")
}

func (n *NoopSender) SendEmailChangeVerificationEmail(_ context.Context, recipientEmail string, details templates.EmailChangeVerificationDetails) error {
	subj, _ := templates.RenderEmailChangeVerification(details)
	return n.recordLifecycle(recipientEmail, subj, "email_change_verification")
}

func (n *NoopSender) SendWorkspaceDeletedEmail(_ context.Context, recipientEmail string, details templates.WorkspaceDeletedDetails) error {
	subj, _ := templates.RenderWorkspaceDeleted(details)
	return n.recordLifecycle(recipientEmail, subj, "workspace_deleted")
}

func (n *NoopSender) SendDataExportReadyEmail(_ context.Context, recipientEmail string, details templates.DataExportReadyDetails) error {
	subj, _ := templates.RenderDataExportReady(details)
	return n.recordLifecycle(recipientEmail, subj, "data_export_ready")
}

func hasResendCredentials(cfg SMTPConfig) bool {
	return strings.HasPrefix(strings.TrimSpace(cfg.Password), "re_") ||
		strings.TrimSpace(os.Getenv("RESEND_API_KEY")) != ""
}

// NewSender constructs the appropriate EmailSender based on configuration.
//
// Returns *SMTPSender when either SMTP_HOST or a Resend API key is configured.
// When neither transport is configured it returns an UnconfiguredSender, whose
// methods fail loudly with ErrSMTPNotConfigured rather than silently dropping
// transactional mail (AUDIT_REMEDIATION.md F-04).
func NewSender(cfg SMTPConfig) EmailSender {
	if strings.TrimSpace(cfg.Host) != "" || hasResendCredentials(cfg) {
		return NewSMTPSender(cfg)
	}
	return UnconfiguredSender{}
}
