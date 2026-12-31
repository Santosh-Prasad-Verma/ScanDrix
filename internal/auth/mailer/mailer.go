package mailer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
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

	"github.com/scandrix/backend/internal/billing/invoicepdf"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/email_providers"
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
	SendTrialStartedEmail(ctx context.Context, recipientEmail string, details templates.TrialStartedDetails) error
	SendTrialExpiringEmail(ctx context.Context, recipientEmail string, details templates.TrialExpiringDetails) error
	SendTrialEndedEmail(ctx context.Context, recipientEmail string, details templates.TrialEndedDetails) error
	SendCreditsPurchasedEmail(ctx context.Context, recipientEmail string, details templates.CreditsPurchasedDetails) error
	SendCheckoutCancelledEmail(ctx context.Context, recipientEmail string, details templates.CheckoutCancelledDetails) error
}

// SMTPConfig holds credentials and server connection details for Auth & Account Transactional Email
// (Resend REST HTTP -> Brevo SMTP Fallback -> Optional Generic Custom SMTP).
type SMTPConfig struct {
	Host           string
	Port           int
	Username       string
	Password       string
	From           string
	ResendAPIKey   string
	ResendEndpoint string
	Fallback       *SMTPConfig
}

// DeadLetterEntry captures a retryable outbound email after inline delivery attempts fail.
type DeadLetterEntry struct {
	Recipient string
	Subject   string
	HTMLBody  string
	PlainBody string
	Category  string
	LastError string
}

// DeadLetterStore persists failed retryable emails for asynchronous recovery.
type DeadLetterStore interface {
	EnqueueEmailDeadLetter(ctx context.Context, entry DeadLetterEntry) error
}

// SMTPSender implements EmailSender using configured multi-provider HTTP transport or SMTP fallback.
type SMTPSender struct {
	cfg                   SMTPConfig
	httpClient            *http.Client
	emailProvider         email_providers.EmailProvider
	fallbackEmailProvider email_providers.EmailProvider
	unsubscribeStore      UnsubscribeStore
	unsubscribeSecret     string
	unsubscribeBaseURL    string
	deadLetterStore       DeadLetterStore
}

var defaultBoundedMailerTransport = &http.Transport{
	DialContext: (&net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}).DialContext,
	MaxIdleConns:        100,
	MaxIdleConnsPerHost: 20,
	TLSHandshakeTimeout: 5 * time.Second,
	IdleConnTimeout:     60 * time.Second,
}

func newBoundedMailerHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: defaultBoundedMailerTransport,
	}
}

var defaultBoundedMailerClient = newBoundedMailerHTTPClient()

// ConfigureEmailProvider attaches the ordered HTTP email provider chain
// (MailerSend -> Sender -> SendPulse -> EmailLabs -> Mailtrap -> Mailgun) as primary transport.
func (s *SMTPSender) ConfigureEmailProvider(p email_providers.EmailProvider) {
	if s == nil {
		return
	}
	s.emailProvider = p
}

// ConfigureFallbackEmailProvider attaches an ordered HTTP email provider chain that runs
// only after Resend HTTP and Brevo/custom SMTP delivery attempts fail.
func (s *SMTPSender) ConfigureFallbackEmailProvider(p email_providers.EmailProvider) {
	if s == nil {
		return
	}
	s.fallbackEmailProvider = p
}

// NewSMTPSender creates a sender connected to an SMTP server.
func NewSMTPSender(cfg SMTPConfig) *SMTPSender {
	if cfg.Port <= 0 {
		cfg.Port = 587
	}
	if cfg.From == "" {
		cfg.From = "no-reply@scandrix.dev"
	}
	return &SMTPSender{
		cfg:        cfg,
		httpClient: defaultBoundedMailerClient,
	}
}

// ConfigureDeadLetter attaches a persistent dead-letter queue for retryable email failures.
func (s *SMTPSender) ConfigureDeadLetter(store DeadLetterStore) {
	if s == nil {
		return
	}
	s.deadLetterStore = store
}

// ConfigureUnsubscribe attaches preference checking and HMAC one-click unsubscribe headers.
func (s *SMTPSender) ConfigureUnsubscribe(store UnsubscribeStore, signingSecret, publicBaseURL string) {
	if s == nil {
		return
	}
	s.unsubscribeStore = store
	s.unsubscribeSecret = strings.TrimSpace(signingSecret)
	s.unsubscribeBaseURL = strings.TrimRight(strings.TrimSpace(publicBaseURL), "/")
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

type emailAttachment struct {
	Filename    string
	ContentType string
	Data        []byte
}

func (s *SMTPSender) sendHTML(ctx context.Context, recipientEmail, subject, htmlBody string) error {
	return s.sendHTMLInternal(ctx, recipientEmail, subject, htmlBody, "", "", nil, true)
}

func (s *SMTPSender) sendSensitiveHTML(ctx context.Context, recipientEmail, subject, htmlBody string) error {
	return s.sendHTMLInternal(ctx, recipientEmail, subject, htmlBody, "", "", nil, false)
}

func (s *SMTPSender) sendCategorizedHTML(ctx context.Context, recipientEmail, subject, htmlBody, category string) error {
	return s.sendHTMLInternal(ctx, recipientEmail, subject, htmlBody, "", category, nil, true)
}

func (s *SMTPSender) sendHTMLWithAttachments(ctx context.Context, recipientEmail, subject, htmlBody string, attachments []emailAttachment) error {
	return s.sendHTMLInternal(ctx, recipientEmail, subject, htmlBody, "", "", attachments, true)
}

// SendRawHTML delivers a pre-rendered HTML/text email without re-enqueueing to the dead-letter store.
func (s *SMTPSender) SendRawHTML(ctx context.Context, recipientEmail, subject, htmlBody, plainBody, category string) error {
	return s.sendHTMLInternal(ctx, recipientEmail, subject, htmlBody, plainBody, category, nil, false)
}

func maskLogEmail(email string) string {
	trimmed := strings.TrimSpace(email)
	if at := strings.LastIndex(trimmed, "@"); at >= 0 && at+1 < len(trimmed) {
		return "***@" + trimmed[at+1:]
	}
	return "[redacted]"
}

func (s *SMTPSender) persistDeadLetter(ctx context.Context, recipient, subject, htmlBody, plainBody, category string, sendErr error) {
	if s == nil || s.deadLetterStore == nil || sendErr == nil || errors.Is(sendErr, ErrSMTPNotConfigured) {
		return
	}
	dlqCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if qErr := s.deadLetterStore.EnqueueEmailDeadLetter(dlqCtx, DeadLetterEntry{
		Recipient: recipient,
		Subject:   subject,
		HTMLBody:  htmlBody,
		PlainBody: plainBody,
		Category:  category,
		LastError: sendErr.Error(),
	}); qErr != nil {
		slog.Warn("Failed queueing failed email into dead-letter store", "recipient", maskLogEmail(recipient), "error", qErr)
	}
}

func (s *SMTPSender) sendHTMLInternal(ctx context.Context, recipientEmail, subject, htmlBody, plainBody, category string, attachments []emailAttachment, allowDeadLetter bool) error {
	if deadline, hasDeadline := ctx.Deadline(); !hasDeadline || time.Until(deadline) > 15*time.Second {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}

	cleanSubj := sanitizeHeader(subject)
	fromName, fromAddr := parseMailbox(s.cfg.From, "ScanDrix Platform")
	toName, toAddr := parseMailbox(recipientEmail, "")

	fromAddr = sanitizeHeader(fromAddr)
	toAddr = sanitizeHeader(toAddr)

	if toAddr == "" || !strings.Contains(toAddr, "@") {
		return fmt.Errorf("invalid recipient email address: %q", recipientEmail)
	}

	if category != "" && s.unsubscribeStore != nil {
		optedOut, err := s.unsubscribeStore.IsEmailCategoryUnsubscribed(ctx, toAddr, category)
		if err != nil {
			slog.Warn("Failed checking email unsubscribe preference; proceeding safely", "recipient", maskLogEmail(toAddr), "category", category, "error", err)
		} else if optedOut {
			slog.Info("Skipping email dispatch: recipient opted out of category", "recipient", maskLogEmail(toAddr), "category", category)
			return nil
		}
	}

	var listUnsubscribeURL string
	if category != "" {
		listUnsubscribeURL = buildOneClickUnsubscribeURL(s.unsubscribeBaseURL, toAddr, category, s.unsubscribeSecret)
	}

	if strings.TrimSpace(plainBody) == "" {
		plainBody = htmlToPlainText(htmlBody)
	}

	sum := sha256.Sum256([]byte(strings.ToLower(toAddr) + "|" + cleanSubj + "|" + category + "|" + htmlBody + "|" + plainBody))
	idempotencyKey := "scx-auth-" + hex.EncodeToString(sum[:16])
	messageIDHeader := fmt.Sprintf("<%s@scandrix.dev>", idempotencyKey)

	if s.emailProvider != nil {
		if providerErr := s.dispatchViaEmailProvider(ctx, s.emailProvider, fromName, fromAddr, toName, toAddr, cleanSubj, htmlBody, plainBody, category, listUnsubscribeURL, idempotencyKey, messageIDHeader, attachments); providerErr == nil {
			slog.Info("Email dispatched via notification provider chain", "recipient", maskLogEmail(toAddr), "subject", cleanSubj)
			return nil
		} else if strings.TrimSpace(s.cfg.Host) == "" && !s.shouldUseResendHTTP() && s.cfg.Fallback == nil {
			if allowDeadLetter {
				s.persistDeadLetter(ctx, toAddr, cleanSubj, htmlBody, plainBody, category, providerErr)
			}
			return providerErr
		} else {
			slog.Warn("Primary HTTP email provider chain failed; checking transactional rails", "recipient", maskLogEmail(toAddr), "error", providerErr)
		}
	}

	var resendErr error
	resendAttempted := false
	if s.shouldUseResendHTTP() {
		resendAttempted = true
		resendErr = s.sendViaResendHTTP(ctx, fromName, fromAddr, toAddr, cleanSubj, htmlBody, plainBody, listUnsubscribeURL, idempotencyKey, messageIDHeader, attachments)
		if resendErr == nil {
			return nil
		}
		slog.Warn("Resend HTTP dispatch failed; checking SMTP fallback", "recipient", maskLogEmail(toAddr), "error", resendErr)
	}

	targets := s.resolveSMTPTargets(resendAttempted)
	if len(targets) == 0 {
		if s.fallbackEmailProvider != nil {
			if fbErr := s.dispatchViaEmailProvider(ctx, s.fallbackEmailProvider, fromName, fromAddr, toName, toAddr, cleanSubj, htmlBody, plainBody, category, listUnsubscribeURL, idempotencyKey, messageIDHeader, attachments); fbErr == nil {
				slog.Info("Email dispatched via fallback notification provider chain", "recipient", maskLogEmail(toAddr), "subject", cleanSubj)
				return nil
			}
		}
		if resendAttempted && resendErr != nil {
			if allowDeadLetter {
				s.persistDeadLetter(ctx, toAddr, cleanSubj, htmlBody, plainBody, category, resendErr)
			}
			return resendErr
		}
		return ErrSMTPNotConfigured
	}

	var lastErr error
	for idx, target := range targets {
		targetFromName, targetFromAddr := fromName, fromAddr
		if strings.TrimSpace(target.From) != "" && idx > 0 {
			fn, fa := parseMailbox(target.From, "ScanDrix Platform")
			if fa != "" {
				targetFromName, targetFromAddr = fn, sanitizeHeader(fa)
			}
		}
		err := s.sendViaSMTPTarget(ctx, target, targetFromName, targetFromAddr, toName, toAddr, cleanSubj, htmlBody, plainBody, listUnsubscribeURL, messageIDHeader, attachments)
		if err == nil {
			return nil
		}
		lastErr = err
		if idx+1 < len(targets) {
			slog.Warn("SMTP target delivery failed; trying fallback SMTP target", "host", target.Host, "recipient", maskLogEmail(toAddr), "error", err)
		}
	}

	if s.fallbackEmailProvider != nil {
		if fbErr := s.dispatchViaEmailProvider(ctx, s.fallbackEmailProvider, fromName, fromAddr, toName, toAddr, cleanSubj, htmlBody, plainBody, category, listUnsubscribeURL, idempotencyKey, messageIDHeader, attachments); fbErr == nil {
			slog.Info("Email dispatched via fallback notification provider chain", "recipient", maskLogEmail(toAddr), "subject", cleanSubj)
			return nil
		}
	}

	if allowDeadLetter && lastErr != nil && !isPermanentSMTPError(lastErr) {
		s.persistDeadLetter(ctx, toAddr, cleanSubj, htmlBody, plainBody, category, lastErr)
	}
	return lastErr
}

func (s *SMTPSender) dispatchViaEmailProvider(
	ctx context.Context,
	provider email_providers.EmailProvider,
	fromName, fromAddr, toName, toAddr, cleanSubj, htmlBody, plainBody, category, listUnsubscribeURL, idempotencyKey, messageIDHeader string,
	attachments []emailAttachment,
) error {
	fromFormatted := fromAddr
	if fromName != "" {
		fromFormatted = fmt.Sprintf("%s <%s>", sanitizeHeader(fromName), fromAddr)
	}
	headers := map[string]string{
		"Idempotency-Key": idempotencyKey,
		"Message-ID":      messageIDHeader,
	}
	if listUnsubscribeURL != "" {
		safeUnsubURL := sanitizeHeader(listUnsubscribeURL)
		headers["List-Unsubscribe"] = fmt.Sprintf("<%s>", safeUnsubURL)
		headers["List-Unsubscribe-Post"] = "List-Unsubscribe=One-Click"
	}
	var providerAttachments []email_providers.EmailAttachment
	for _, att := range attachments {
		if att.Filename == "" || len(att.Data) == 0 {
			continue
		}
		providerAttachments = append(providerAttachments, email_providers.EmailAttachment{
			Filename:    att.Filename,
			ContentType: att.ContentType,
			Data:        att.Data,
		})
	}
	return provider.Send(ctx, email_providers.EmailMessage{
		From:           fromFormatted,
		To:             toAddr,
		ToName:         toName,
		Subject:        cleanSubj,
		HTML:           htmlBody,
		Text:           plainBody,
		Category:       category,
		IdempotencyKey: idempotencyKey,
		Headers:        headers,
		Attachments:    providerAttachments,
	})
}

func (s *SMTPSender) resolveSMTPTargets(skipResendSMTP bool) []SMTPConfig {
	var targets []SMTPConfig
	appendUnique := func(c SMTPConfig) {
		c.Host = strings.TrimSpace(c.Host)
		if c.Host == "" {
			return
		}
		if c.Port <= 0 {
			c.Port = 587
		}
		for _, existing := range targets {
			if strings.EqualFold(existing.Host, c.Host) && existing.Port == c.Port && existing.Username == c.Username {
				return
			}
		}
		targets = append(targets, c)
	}

	primaryHost := strings.TrimSpace(s.cfg.Host)
	isResendSMTP := strings.Contains(strings.ToLower(primaryHost), "resend.com")
	if primaryHost != "" && !(skipResendSMTP && isResendSMTP) {
		appendUnique(s.cfg)
	}
	if s.cfg.Fallback != nil {
		appendUnique(*s.cfg.Fallback)
	}
	if skipResendSMTP && isResendSMTP {
		appendUnique(s.cfg)
	}
	return targets
}

func (s *SMTPSender) sendViaSMTPTarget(
	ctx context.Context,
	target SMTPConfig,
	fromName, fromAddr, toName, toAddr, cleanSubj, htmlBody, plainBody, listUnsubscribeURL, messageIDHeader string,
	attachments []emailAttachment,
) error {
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

	extraHeaders := ""
	if messageIDHeader != "" {
		extraHeaders += fmt.Sprintf("Message-ID: %s\r\n", sanitizeHeader(messageIDHeader))
	}
	if listUnsubscribeURL != "" {
		safeUnsubURL := sanitizeHeader(listUnsubscribeURL)
		extraHeaders += fmt.Sprintf("List-Unsubscribe: <%s>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n", safeUnsubURL)
	}

	msg := buildMIMEMessage(fromHeader, toHeader, subjectHeader+extraHeaders, plainBody, htmlBody, attachments)
	addr := fmt.Sprintf("%s:%d", target.Host, target.Port)

	const maxAttempts = 3
	backoff := 50 * time.Millisecond
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			lastErr = ctx.Err()
			break
		}
		err := dispatchSMTPTargetSession(ctx, target, addr, fromAddr, toAddr, cleanSubj, msg)
		if err == nil {
			return nil
		}
		lastErr = err
		if isPermanentSMTPError(err) || attempt == maxAttempts {
			break
		}
		slog.Warn("Transient SMTP delivery failure; retrying", "host", target.Host, "recipient", maskLogEmail(toAddr), "attempt", attempt, "error", err)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			lastErr = ctx.Err()
			attempt = maxAttempts
		case <-timer.C:
		}
		backoff *= 3
	}
	return lastErr
}

func isPermanentSMTPError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "smtp authentication failed") ||
		strings.Contains(msg, " 550") ||
		strings.Contains(msg, " 551") ||
		strings.Contains(msg, " 552") ||
		strings.Contains(msg, " 553") ||
		strings.Contains(msg, " 554")
}

func dispatchSMTPTargetSession(ctx context.Context, target SMTPConfig, addr, fromAddr, toAddr, cleanSubj string, msg []byte) error {
	// Context-aware dialer supporting cancellation and bounded socket timeouts
	dialer := net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("failed connecting to smtp server: %w", err)
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	}

	var c *smtp.Client
	if target.Port == 465 {
		// Implicit TLS (SMTPS)
		tlsConfig := &tls.Config{ServerName: target.Host}
		tlsConn := tls.Client(conn, tlsConfig)
		c, err = smtp.NewClient(tlsConn, target.Host)
	} else {
		// Plain connection with explicit STARTTLS upgrade if supported
		c, err = smtp.NewClient(conn, target.Host)
		if err == nil {
			if ok, _ := c.Extension("STARTTLS"); ok {
				tlsConfig := &tls.Config{ServerName: target.Host}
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

	if target.Username != "" && target.Password != "" {
		smtpAuth := smtp.PlainAuth("", target.Username, target.Password, target.Host)
		if ok, _ := c.Extension("AUTH"); ok {
			if err := c.Auth(smtpAuth); err != nil {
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

	slog.Info("Email dispatched successfully", "recipient", maskLogEmail(toAddr), "subject", cleanSubj)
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
	return s.sendSensitiveHTML(ctx, recipientEmail, subj, body)
}

// SendEmailConfirmation sends an email confirmation link via SMTP using the branded template.
func (s *SMTPSender) SendEmailConfirmation(ctx context.Context, recipientEmail, confirmURL string) error {
	subj, body := templates.RenderEmailVerification("", confirmURL)
	return s.sendSensitiveHTML(ctx, recipientEmail, subj, body)
}

// SendNewUserWelcomeEmail sends the onboarding welcome email when an account is activated.
func (s *SMTPSender) SendNewUserWelcomeEmail(ctx context.Context, recipientEmail, recipientName, dashboardURL string) error {
	subj, body := templates.RenderNewUserWelcome(recipientName, dashboardURL)
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryOnboarding)
}

// SendSubscriptionWelcomeEmail sends an onboarding email with unlocked frontier models and quotas.
func (s *SMTPSender) SendSubscriptionWelcomeEmail(ctx context.Context, recipientEmail, subscriberName, orgName, planTier string, monthlyTokens int64, allocatedModels []string, dashboardURL string) error {
	subj, body := templates.RenderSubscriptionWelcome(subscriberName, orgName, planTier, monthlyTokens, allocatedModels, dashboardURL)
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryOnboarding)
}

// SendPaymentInvoiceEmail sends an itemized payment receipt and invoice to the subscriber
// with the ScanDrix editorial PDF tax invoice attached.
func (s *SMTPSender) SendPaymentInvoiceEmail(ctx context.Context, recipientEmail string, invoice templates.InvoiceDetails) error {
	subj, body := templates.RenderInvoiceReceipt(invoice)
	var attachments []emailAttachment
	if att, err := buildInvoiceAttachment(invoice); err != nil {
		slog.Warn("Failed generating invoice PDF attachment; sending email without attachment", "invoice", invoice.InvoiceNumber, "error", err)
	} else {
		attachments = append(attachments, att)
	}
	return s.sendHTMLWithAttachments(ctx, recipientEmail, subj, body, attachments)
}

// SendPaymentFailedEmail notifies the subscriber of a declined payment with retry instructions.
func (s *SMTPSender) SendPaymentFailedEmail(ctx context.Context, recipientEmail, subscriberName, orgName, planTier, orderID, failureReason, retryURL string) error {
	subj, body := templates.RenderPaymentFailed(subscriberName, orgName, planTier, orderID, failureReason, retryURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendSpendLimitAlertEmail alerts admins when token consumption reaches threshold caps (e.g. 80% or 100%).
func (s *SMTPSender) SendSpendLimitAlertEmail(ctx context.Context, recipientEmail, subscriberName, orgName string, percent int, usedTokens, limitTokens int64, upgradeURL string) error {
	subj, body := templates.RenderSpendLimitAlert(subscriberName, orgName, percent, usedTokens, limitTokens, upgradeURL)
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryUsageAlerts)
}

// SendTeamInviteEmail sends an invitation to join a workspace.
func (s *SMTPSender) SendTeamInviteEmail(ctx context.Context, recipientEmail, inviterName, orgName, role, inviteURL string) error {
	subj, body := templates.RenderTeamInvite(inviterName, recipientEmail, orgName, role, inviteURL)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

// SendReferralInviteEmail sends a referral invitation from a ScanDrix user to a peer.
func (s *SMTPSender) SendReferralInviteEmail(ctx context.Context, recipientEmail, referrerName, referrerEmail, referralURL string) error {
	subj, body := templates.RenderReferralInvite(referrerName, referrerEmail, referralURL)
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryMarketing)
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
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryOnboarding)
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
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryBillingReminders)
}

func (s *SMTPSender) SendSeatReclaimedEmail(ctx context.Context, recipientEmail string, details templates.SeatReclaimedDetails) error {
	subj, body := templates.RenderSeatReclaimed(details)
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryBillingReminders)
}

func (s *SMTPSender) SendEmailChangeVerificationEmail(ctx context.Context, recipientEmail string, details templates.EmailChangeVerificationDetails) error {
	subj, body := templates.RenderEmailChangeVerification(details)
	return s.sendSensitiveHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendWorkspaceDeletedEmail(ctx context.Context, recipientEmail string, details templates.WorkspaceDeletedDetails) error {
	subj, body := templates.RenderWorkspaceDeleted(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendDataExportReadyEmail(ctx context.Context, recipientEmail string, details templates.DataExportReadyDetails) error {
	subj, body := templates.RenderDataExportReady(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendTrialStartedEmail(ctx context.Context, recipientEmail string, details templates.TrialStartedDetails) error {
	subj, body := templates.RenderTrialStarted(details)
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryTrialReminders)
}

func (s *SMTPSender) SendTrialExpiringEmail(ctx context.Context, recipientEmail string, details templates.TrialExpiringDetails) error {
	subj, body := templates.RenderTrialExpiring(details)
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryTrialReminders)
}

func (s *SMTPSender) SendTrialEndedEmail(ctx context.Context, recipientEmail string, details templates.TrialEndedDetails) error {
	subj, body := templates.RenderTrialEnded(details)
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryTrialReminders)
}

func (s *SMTPSender) SendCreditsPurchasedEmail(ctx context.Context, recipientEmail string, details templates.CreditsPurchasedDetails) error {
	subj, body := templates.RenderCreditsPurchased(details)
	return s.sendHTML(ctx, recipientEmail, subj, body)
}

func (s *SMTPSender) SendCheckoutCancelledEmail(ctx context.Context, recipientEmail string, details templates.CheckoutCancelledDetails) error {
	subj, body := templates.RenderCheckoutCancelled(details)
	return s.sendCategorizedHTML(ctx, recipientEmail, subj, body, CategoryBillingReminders)
}

func buildMIMEMessage(fromHeader, toHeader, subjectHeader, plainBody, htmlBody string, attachments []emailAttachment) []byte {
	altBoundary := randomMIMEBoundary()
	altBody := fmt.Sprintf(
		"--%s\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n%s\r\n"+
			"--%s\r\nContent-Type: text/html; charset=UTF-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n%s\r\n"+
			"--%s--\r\n",
		altBoundary, strings.ReplaceAll(plainBody, "\n", "\r\n"),
		altBoundary, strings.ReplaceAll(strings.ReplaceAll(htmlBody, "\r\n", "\n"), "\n", "\r\n"),
		altBoundary,
	)

	if len(attachments) == 0 {
		mimeHeader := fmt.Sprintf("MIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=%q\r\n\r\n", altBoundary)
		return []byte(fromHeader + toHeader + subjectHeader + mimeHeader + altBody)
	}

	mixedBoundary := randomMIMEBoundary()
	var buf bytes.Buffer
	buf.WriteString(fromHeader)
	buf.WriteString(toHeader)
	buf.WriteString(subjectHeader)
	fmt.Fprintf(&buf, "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=%q\r\n\r\n", mixedBoundary)
	fmt.Fprintf(&buf, "--%s\r\nContent-Type: multipart/alternative; boundary=%q\r\n\r\n%s\r\n", mixedBoundary, altBoundary, altBody)
	for _, att := range attachments {
		ctype := att.ContentType
		if ctype == "" {
			ctype = "application/pdf"
		}
		fname := sanitizeAttachmentFilename(att.Filename)
		fmt.Fprintf(&buf, "--%s\r\nContent-Type: %s; name=%q\r\nContent-Transfer-Encoding: base64\r\nContent-Disposition: attachment; filename=%q\r\n\r\n%s\r\n",
			mixedBoundary, ctype, fname, fname, wrapBase6476(att.Data))
	}
	fmt.Fprintf(&buf, "--%s--\r\n", mixedBoundary)
	return buf.Bytes()
}

func wrapBase6476(data []byte) string {
	encoded := base64.StdEncoding.EncodeToString(data)
	var out strings.Builder
	for i := 0; i < len(encoded); i += 76 {
		end := i + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		out.WriteString(encoded[i:end])
		out.WriteString("\r\n")
	}
	return out.String()
}

func sanitizeAttachmentFilename(name string) string {
	cleaned := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, strings.TrimSpace(name))
	if cleaned == "" {
		return "scandrix-invoice.pdf"
	}
	return cleaned
}

func buildInvoiceAttachment(inv templates.InvoiceDetails) (emailAttachment, error) {
	billedName := strings.TrimSpace(inv.OrganizationName)
	if billedName == "" {
		billedName = strings.TrimSpace(inv.RecipientName)
	}
	var billedDetails []string
	if strings.TrimSpace(inv.RecipientName) != "" && !strings.EqualFold(strings.TrimSpace(inv.RecipientName), billedName) {
		billedDetails = append(billedDetails, inv.RecipientName)
	}
	if strings.TrimSpace(inv.RecipientEmail) != "" {
		billedDetails = append(billedDetails, inv.RecipientEmail)
	}

	desc := strings.TrimSpace(inv.ItemDescription)
	if desc == "" {
		tier := strings.TrimSpace(inv.PlanTier)
		interval := strings.TrimSpace(inv.BillingInterval)
		if interval == "" {
			interval = "monthly"
		}
		if tier != "" {
			desc = fmt.Sprintf("ScanDrix %s Plan (%s)", strings.ToUpper(tier), interval)
		} else {
			desc = "ScanDrix AI Workspace Subscription"
		}
	}

	grandTotal := invoicepdf.SanitizeWinAnsi(strings.TrimSpace(inv.AmountFormatted))
	if grandTotal == "" {
		grandTotal = "INR 0.00"
	}
	subtotal := invoicepdf.SanitizeWinAnsi(strings.TrimSpace(inv.AmountSubtotal))
	if subtotal == "" {
		subtotal = grandTotal
	}
	taxAmt := invoicepdf.SanitizeWinAnsi(strings.TrimSpace(inv.TaxAmount))
	taxLabel := ""
	if inv.TaxRatePercent > 0 || taxAmt != "" {
		if inv.TaxRatePercent > 0 {
			taxLabel = fmt.Sprintf("TAX (%.0f%% GST)", inv.TaxRatePercent)
		} else {
			taxLabel = "TAX"
		}
	}

	provider := strings.TrimSpace(inv.PaymentProvider)
	if provider == "" {
		provider = "Razorpay"
	}
	billingPeriod := ""
	if !inv.BillingDate.IsZero() && !inv.NextBillingDate.IsZero() {
		billingPeriod = fmt.Sprintf("Period: %s - %s", inv.BillingDate.UTC().Format("Jan 2, 2006"), inv.NextBillingDate.UTC().Format("Jan 2, 2006"))
	}

	pdfBytes, err := invoicepdf.Render(invoicepdf.Data{
		InvoiceNumber:   inv.InvoiceNumber,
		IssuedAt:        inv.BillingDate,
		BilledToName:    billedName,
		BilledToDetails: billedDetails,
		Items: []invoicepdf.LineItem{{
			Description: desc,
			Qty:         "1",
			UnitPrice:   subtotal,
			Total:       subtotal,
		}},
		Subtotal:          subtotal,
		TaxLabel:          taxLabel,
		TaxAmount:         taxAmt,
		GrandTotal:        grandTotal,
		PaymentProvider:   provider,
		PaymentMethod:     inv.PaymentMethod,
		PaymentID:         inv.PaymentID,
		OrderID:           inv.OrderID,
		Status:            "paid",
		BillingPeriodText: billingPeriod,
	})
	if err != nil {
		return emailAttachment{}, err
	}

	safeNum := strings.TrimSuffix(sanitizeAttachmentFilename(inv.InvoiceNumber), ".pdf")
	if safeNum == "" {
		safeNum = "invoice"
	}
	if !strings.HasPrefix(strings.ToLower(safeNum), "scandrix-") {
		safeNum = "scandrix-" + safeNum
	}
	return emailAttachment{
		Filename:    safeNum + ".pdf",
		ContentType: "application/pdf",
		Data:        pdfBytes,
	}, nil
}

func (s *SMTPSender) resendAPIKey() string {
	if k := strings.TrimSpace(s.cfg.ResendAPIKey); k != "" {
		return k
	}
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

func (s *SMTPSender) sendViaResendHTTP(ctx context.Context, fromName, fromAddr, toAddr, subject, htmlBody, plainBody, listUnsubscribeURL, idempotencyKey, messageIDHeader string, attachments []emailAttachment) error {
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
	headers := map[string]string{}
	if messageIDHeader != "" {
		headers["Message-ID"] = sanitizeHeader(messageIDHeader)
	}
	if listUnsubscribeURL != "" {
		headers["List-Unsubscribe"] = fmt.Sprintf("<%s>", sanitizeHeader(listUnsubscribeURL))
		headers["List-Unsubscribe-Post"] = "List-Unsubscribe=One-Click"
	}
	if len(headers) > 0 {
		payload["headers"] = headers
	}
	if len(attachments) > 0 {
		attList := make([]map[string]string, 0, len(attachments))
		for _, att := range attachments {
			attList = append(attList, map[string]string{
				"filename": sanitizeAttachmentFilename(att.Filename),
				"content":  base64.StdEncoding.EncodeToString(att.Data),
			})
		}
		payload["attachments"] = attList
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := strings.TrimSpace(s.cfg.ResendEndpoint)
	if endpoint == "" {
		endpoint = "https://api.resend.com/emails"
	}

	const maxAttempts = 3
	backoff := 50 * time.Millisecond
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		reqCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if reqErr != nil {
			cancel()
			return reqErr
		}
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		if idempotencyKey != "" {
			req.Header.Set("Idempotency-Key", sanitizeHeader(idempotencyKey))
		}

		client := s.httpClient
		if client == nil {
			client = defaultBoundedMailerClient
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			cancel()
			lastErr = fmt.Errorf("resend HTTP request failed: %w", doErr)
		} else {
			errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			cancel()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				slog.Info("Email dispatched via Resend HTTPS API", "recipient", maskLogEmail(toAddr), "subject", subject)
				return nil
			}
			lastErr = fmt.Errorf("resend API returned %d: %s", resp.StatusCode, strings.TrimSpace(string(errBody)))
			if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				// Permanent 4xx error — do not burn retries
				return lastErr
			}
		}

		if attempt == maxAttempts {
			break
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff *= 3
	}
	return lastErr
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

func (UnconfiguredSender) SendTrialStartedEmail(context.Context, string, templates.TrialStartedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendTrialExpiringEmail(context.Context, string, templates.TrialExpiringDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendTrialEndedEmail(context.Context, string, templates.TrialEndedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendCreditsPurchasedEmail(context.Context, string, templates.CreditsPurchasedDetails) error {
	return ErrSMTPNotConfigured
}

func (UnconfiguredSender) SendCheckoutCancelledEmail(context.Context, string, templates.CheckoutCancelledDetails) error {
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

func (n *NoopSender) SendTrialStartedEmail(_ context.Context, recipientEmail string, details templates.TrialStartedDetails) error {
	subj, _ := templates.RenderTrialStarted(details)
	return n.recordLifecycle(recipientEmail, subj, "trial_started")
}

func (n *NoopSender) SendTrialExpiringEmail(_ context.Context, recipientEmail string, details templates.TrialExpiringDetails) error {
	subj, _ := templates.RenderTrialExpiring(details)
	return n.recordLifecycle(recipientEmail, subj, "trial_expiring")
}

func (n *NoopSender) SendTrialEndedEmail(_ context.Context, recipientEmail string, details templates.TrialEndedDetails) error {
	subj, _ := templates.RenderTrialEnded(details)
	return n.recordLifecycle(recipientEmail, subj, "trial_ended")
}

func (n *NoopSender) SendCreditsPurchasedEmail(_ context.Context, recipientEmail string, details templates.CreditsPurchasedDetails) error {
	subj, _ := templates.RenderCreditsPurchased(details)
	return n.recordLifecycle(recipientEmail, subj, "credits_purchased")
}

func (n *NoopSender) SendCheckoutCancelledEmail(_ context.Context, recipientEmail string, details templates.CheckoutCancelledDetails) error {
	subj, _ := templates.RenderCheckoutCancelled(details)
	n.LastPlanTier = details.PlanTier
	return n.recordLifecycle(recipientEmail, subj, "checkout_cancelled")
}

func hasResendCredentials(cfg SMTPConfig) bool {
	return strings.TrimSpace(cfg.ResendAPIKey) != "" ||
		strings.HasPrefix(strings.TrimSpace(cfg.Password), "re_") ||
		strings.TrimSpace(os.Getenv("RESEND_API_KEY")) != ""
}

func buildOrderedNotificationProviderFromConfig(cfg *config.Config) email_providers.EmailProvider {
	if cfg == nil || !cfg.HasNotificationEmailProvider() {
		return nil
	}
	defaultFrom := strings.TrimSpace(cfg.DefaultEmailFrom)
	if defaultFrom == "" {
		defaultFrom = strings.TrimSpace(cfg.SMTPFrom)
	}
	if defaultFrom == "" {
		defaultFrom = "no-reply@scandrix.dev"
	}
	primaryProv := ""
	if strings.TrimSpace(cfg.NotificationEmailProvider) != "" &&
		!strings.EqualFold(strings.TrimSpace(cfg.NotificationEmailProvider), "resend") {
		primaryProv = strings.TrimSpace(cfg.NotificationEmailProvider)
	}
	ordered, _ := email_providers.BuildOrderedNotificationEmailProvider(email_providers.EmailStackConfig{
		DefaultFrom:           defaultFrom,
		PrimaryProvider:       primaryProv,
		SecondaryProvider:     strings.TrimSpace(os.Getenv("API_NOTIFICATION_SECONDARY_EMAIL_PROVIDER")),
		MailerSendAPIKey:      cfg.MailerSendAPIKey,
		MailerSendFrom:        cfg.MailerSendFrom,
		SenderAPIKey:          cfg.SenderAPIKey,
		SenderFrom:            cfg.SenderFrom,
		SendPulseClientID:     cfg.SendPulseClientID,
		SendPulseClientSecret: cfg.SendPulseClientSecret,
		SendPulseFrom:         cfg.SendPulseFrom,
		EmailLabsAppKey:       cfg.EmailLabsAppKey,
		EmailLabsSecretKey:    cfg.EmailLabsSecretKey,
		EmailLabsSMTPAccount:  cfg.EmailLabsSMTPAccount,
		EmailLabsFrom:         cfg.EmailLabsFrom,
		MailtrapAPIToken:      cfg.MailtrapAPIToken,
		MailtrapFrom:          cfg.MailtrapFrom,
		MailtrapCategory:      cfg.MailtrapCategory,
		MailgunAPIKey:         cfg.MailgunAPIKey,
		MailgunDomain:         cfg.MailgunDomain,
		MailgunRegion:         cfg.MailgunRegion,
		MailgunFrom:           cfg.MailgunFrom,
	})
	return ordered
}

// NewSenderFromConfig builds an auth & account transactional EmailSender from application config,
// using Resend REST API as primary transport, Brevo/custom SMTP as fallback, and any configured
// notification HTTP provider chain as secondary failover (or primary when only notification keys exist).
func NewSenderFromConfig(cfg *config.Config) EmailSender {
	if cfg == nil {
		return UnconfiguredSender{}
	}
	var fallback *SMTPConfig
	if strings.TrimSpace(cfg.BrevoSMTPHost) != "" &&
		strings.TrimSpace(cfg.BrevoSMTPUsername) != "" &&
		strings.TrimSpace(cfg.BrevoSMTPPassword) != "" &&
		!strings.EqualFold(strings.TrimSpace(cfg.SMTPHost), strings.TrimSpace(cfg.BrevoSMTPHost)) {
		fallback = &SMTPConfig{
			Host:     cfg.BrevoSMTPHost,
			Port:     cfg.BrevoSMTPPort,
			Username: cfg.BrevoSMTPUsername,
			Password: cfg.BrevoSMTPPassword,
			From:     cfg.BrevoSMTPFrom,
		}
	}
	smtpCfg := SMTPConfig{
		Host:         cfg.SMTPHost,
		Port:         cfg.SMTPPort,
		Username:     cfg.SMTPUsername,
		Password:     cfg.SMTPPassword,
		From:         cfg.DefaultEmailFrom,
		ResendAPIKey: cfg.ResendAPIKey,
		Fallback:     fallback,
	}
	notifFallback := buildOrderedNotificationProviderFromConfig(cfg)
	sender := NewSender(smtpCfg)
	if smtpSender, ok := sender.(*SMTPSender); ok {
		if notifFallback != nil {
			smtpSender.ConfigureFallbackEmailProvider(notifFallback)
		}
		return smtpSender
	}
	if notifFallback != nil {
		smtpSender := NewSMTPSender(smtpCfg)
		smtpSender.ConfigureEmailProvider(notifFallback)
		return smtpSender
	}
	return sender
}

// NewSender constructs the appropriate EmailSender based on configuration.
//
// Returns *SMTPSender when SMTP_HOST, a Resend API key, or a fallback SMTP server (Brevo) is configured.
// When no transport is configured it returns an UnconfiguredSender, whose
// methods fail loudly with ErrSMTPNotConfigured rather than silently dropping
// transactional mail (AUDIT_REMEDIATION.md F-04).
func NewSender(cfg SMTPConfig) EmailSender {
	if strings.TrimSpace(cfg.Host) != "" || hasResendCredentials(cfg) || (cfg.Fallback != nil && strings.TrimSpace(cfg.Fallback.Host) != "") {
		return NewSMTPSender(cfg)
	}
	return UnconfiguredSender{}
}
