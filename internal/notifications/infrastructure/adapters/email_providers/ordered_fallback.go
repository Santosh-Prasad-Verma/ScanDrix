package email_providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"
)

const (
	defaultEmailAggregateDeadline = 15 * time.Second
	defaultCircuitFailThreshold   = 3
	defaultCircuitOpenCooldown    = 30 * time.Second
	maxNotificationChainProviders = 2 // Primary + Secondary only
)

// EmailStackConfig captures credentials for ScanDrix's notification email providers
// and optional Primary/Secondary selection for bounded two-provider failover.
type EmailStackConfig struct {
	DefaultFrom       string
	PrimaryProvider   string
	SecondaryProvider string

	MailerSendAPIKey string
	MailerSendFrom   string

	SenderAPIKey string
	SenderFrom   string

	SendPulseClientID     string
	SendPulseClientSecret string
	SendPulseFrom         string

	EmailLabsAppKey      string
	EmailLabsSecretKey   string
	EmailLabsSMTPAccount string
	EmailLabsFrom        string

	MailtrapAPIToken string
	MailtrapFrom     string
	MailtrapCategory string

	MailgunAPIKey string
	MailgunDomain string
	MailgunRegion string
	MailgunFrom   string
}

// HasConfiguredProvider reports whether at least one email API provider has credentials set.
func (c EmailStackConfig) HasConfiguredProvider() bool {
	return strings.TrimSpace(c.MailerSendAPIKey) != "" ||
		strings.TrimSpace(c.SenderAPIKey) != "" ||
		(strings.TrimSpace(c.SendPulseClientID) != "" && strings.TrimSpace(c.SendPulseClientSecret) != "") ||
		(strings.TrimSpace(c.EmailLabsAppKey) != "" && strings.TrimSpace(c.EmailLabsSecretKey) != "" && strings.TrimSpace(c.EmailLabsSMTPAccount) != "") ||
		strings.TrimSpace(c.MailtrapAPIToken) != "" ||
		(strings.TrimSpace(c.MailgunAPIKey) != "" && strings.TrimSpace(c.MailgunDomain) != "")
}

type emailCircuitState int

const (
	circuitClosed emailCircuitState = iota
	circuitOpen
	circuitHalfOpen
)

type providerCircuitBreaker struct {
	mu               sync.Mutex
	state            emailCircuitState
	failures         int
	openUntil        time.Time
	halfOpenInFlight bool
	threshold        int
	cooldown         time.Duration
}

func newProviderCircuitBreaker(threshold int, cooldown time.Duration) *providerCircuitBreaker {
	if threshold <= 0 {
		threshold = defaultCircuitFailThreshold
	}
	if cooldown <= 0 {
		cooldown = defaultCircuitOpenCooldown
	}
	return &providerCircuitBreaker{
		state:     circuitClosed,
		threshold: threshold,
		cooldown:  cooldown,
	}
}

func (b *providerCircuitBreaker) Allow(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case circuitClosed:
		return true
	case circuitOpen:
		if !now.Before(b.openUntil) {
			b.state = circuitHalfOpen
			b.halfOpenInFlight = true
			return true
		}
		return false
	case circuitHalfOpen:
		if b.halfOpenInFlight {
			return false
		}
		b.halfOpenInFlight = true
		return true
	default:
		return true
	}
}

func (b *providerCircuitBreaker) RecordSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = circuitClosed
	b.failures = 0
	b.openUntil = time.Time{}
	b.halfOpenInFlight = false
}

func (b *providerCircuitBreaker) RecordFailure(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.halfOpenInFlight = false
	if b.state == circuitHalfOpen {
		b.state = circuitOpen
		b.openUntil = now.Add(b.cooldown)
		return
	}
	b.failures++
	if b.failures >= b.threshold {
		b.state = circuitOpen
		b.openUntil = now.Add(b.cooldown)
	}
}

func (b *providerCircuitBreaker) State(now time.Time) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case circuitOpen:
		if !now.Before(b.openUntil) {
			return "half_open"
		}
		return "open"
	case circuitHalfOpen:
		return "half_open"
	default:
		return "closed"
	}
}

// OrderedFallbackEmailProvider executes EmailProviders in priority order behind per-provider
// circuit breakers, a bounded 15s aggregate deadline, and deterministic idempotency keys.
type OrderedFallbackEmailProvider struct {
	providers []NamedEmailProvider
	breakers  map[string]*providerCircuitBreaker
}

// NewOrderedFallbackEmailProvider creates a bounded multi-provider email chain ignoring nil entries.
func NewOrderedFallbackEmailProvider(providers ...NamedEmailProvider) *OrderedFallbackEmailProvider {
	active := make([]NamedEmailProvider, 0, len(providers))
	breakers := make(map[string]*providerCircuitBreaker, len(providers))
	for _, p := range providers {
		name := strings.TrimSpace(p.Name)
		if p.Provider != nil && name != "" {
			active = append(active, NamedEmailProvider{Name: name, Provider: p.Provider})
			breakers[name] = newProviderCircuitBreaker(defaultCircuitFailThreshold, defaultCircuitOpenCooldown)
		}
	}
	return &OrderedFallbackEmailProvider{
		providers: active,
		breakers:  breakers,
	}
}

// ProviderNames returns the active provider names in exact execution order.
func (o *OrderedFallbackEmailProvider) ProviderNames() []string {
	if o == nil {
		return nil
	}
	names := make([]string, 0, len(o.providers))
	for _, p := range o.providers {
		names = append(names, p.Name)
	}
	return names
}

// ProviderCircuitState returns the current circuit breaker state ("closed", "open", "half_open") for name.
func (o *OrderedFallbackEmailProvider) ProviderCircuitState(name string) string {
	if o == nil || o.breakers == nil {
		return "closed"
	}
	if b, ok := o.breakers[name]; ok && b != nil {
		return b.State(time.Now())
	}
	return "closed"
}

func ensureEmailIdempotency(msg EmailMessage) EmailMessage {
	idempKey := strings.TrimSpace(msg.IdempotencyKey)
	if idempKey == "" && msg.Headers != nil {
		idempKey = strings.TrimSpace(msg.Headers["Idempotency-Key"])
	}
	if idempKey == "" {
		sum := sha256.Sum256([]byte(
			strings.ToLower(strings.TrimSpace(msg.To)) + "|" +
				strings.TrimSpace(msg.Subject) + "|" +
				strings.TrimSpace(msg.Category) + "|" +
				msg.HTML + "|" + msg.Text,
		))
		idempKey = "scx-" + hex.EncodeToString(sum[:16])
	}

	cloned := make(map[string]string, len(msg.Headers)+2)
	maps.Copy(cloned, msg.Headers)
	if strings.TrimSpace(cloned["Idempotency-Key"]) == "" {
		cloned["Idempotency-Key"] = idempKey
	}
	if strings.TrimSpace(cloned["Message-ID"]) == "" {
		cloned["Message-ID"] = fmt.Sprintf("<%s@scandrix.dev>", sanitizeHeaderValue(idempKey))
	}
	msg.IdempotencyKey = idempKey
	msg.Headers = cloned
	return msg
}

// Send dispatches msg through configured providers in order within a 15s aggregate deadline,
// skipping providers with open circuit breakers and preserving idempotency headers across failover.
func (o *OrderedFallbackEmailProvider) Send(ctx context.Context, msg EmailMessage) error {
	if o == nil || len(o.providers) == 0 {
		return fmt.Errorf("no notification email provider configured")
	}

	if deadline, hasDeadline := ctx.Deadline(); !hasDeadline || time.Until(deadline) > defaultEmailAggregateDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultEmailAggregateDeadline)
		defer cancel()
	}

	prepared := ensureEmailIdempotency(msg)

	var errs []string
	for idx, entry := range o.providers {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		breaker := o.breakers[entry.Name]
		now := time.Now()
		if breaker != nil && !breaker.Allow(now) {
			errs = append(errs, fmt.Sprintf("%s: circuit open", entry.Name))
			continue
		}

		err := entry.Provider.Send(ctx, prepared)
		if err == nil {
			if breaker != nil {
				breaker.RecordSuccess()
			}
			if idx > 0 {
				slog.Info("Email delivered via fallback email provider",
					"provider", entry.Name,
					"attempt_order", idx+1,
					"idempotency_key", prepared.IdempotencyKey,
					"recipient_domain", recipientDomain(prepared.To),
				)
			}
			return nil
		}

		if breaker != nil {
			breaker.RecordFailure(time.Now())
		}
		slog.Warn("Email provider delivery failed; checking next fallback",
			"provider", entry.Name,
			"idempotency_key", prepared.IdempotencyKey,
			"has_next_fallback", idx+1 < len(o.providers),
			"error", err,
		)
		errs = append(errs, fmt.Sprintf("%s: %s", entry.Name, err.Error()))
	}

	return fmt.Errorf("all %d configured email provider(s) failed (%s)", len(o.providers), strings.Join(errs, "; "))
}

// BuildOrderedNotificationEmailProvider constructs a Primary + Secondary notification HTTP email
// chain (maximum 2 providers) from configured vendor credentials.
func BuildOrderedNotificationEmailProvider(cfg EmailStackConfig, opts ...ProviderOption) (*OrderedFallbackEmailProvider, []string) {
	pickFrom := func(specific string) string {
		if v := strings.TrimSpace(specific); v != "" {
			return v
		}
		if v := strings.TrimSpace(cfg.DefaultFrom); v != "" {
			return v
		}
		return "ScanDrix <no-reply@scandrix.dev>"
	}

	candidates := make([]NamedEmailProvider, 0, 6)
	byName := make(map[string]NamedEmailProvider, 6)
	add := func(name string, p EmailProvider) {
		entry := NamedEmailProvider{Name: name, Provider: p}
		candidates = append(candidates, entry)
		byName[name] = entry
	}

	if strings.TrimSpace(cfg.MailerSendAPIKey) != "" {
		add("mailersend", NewMailerSendEmailProvider(cfg.MailerSendAPIKey, pickFrom(cfg.MailerSendFrom), opts...))
	}
	if strings.TrimSpace(cfg.SenderAPIKey) != "" {
		add("sender", NewSenderEmailProvider(cfg.SenderAPIKey, pickFrom(cfg.SenderFrom), opts...))
	}
	if strings.TrimSpace(cfg.SendPulseClientID) != "" && strings.TrimSpace(cfg.SendPulseClientSecret) != "" {
		add("sendpulse", NewSendPulseEmailProvider(cfg.SendPulseClientID, cfg.SendPulseClientSecret, pickFrom(cfg.SendPulseFrom), opts...))
	}
	if strings.TrimSpace(cfg.EmailLabsAppKey) != "" && strings.TrimSpace(cfg.EmailLabsSecretKey) != "" && strings.TrimSpace(cfg.EmailLabsSMTPAccount) != "" {
		add("emaillabs", NewEmailLabsEmailProvider(cfg.EmailLabsAppKey, cfg.EmailLabsSecretKey, cfg.EmailLabsSMTPAccount, pickFrom(cfg.EmailLabsFrom), opts...))
	}
	if strings.TrimSpace(cfg.MailtrapAPIToken) != "" {
		add("mailtrap", NewMailtrapEmailProvider(cfg.MailtrapAPIToken, pickFrom(cfg.MailtrapFrom), cfg.MailtrapCategory, opts...))
	}
	if strings.TrimSpace(cfg.MailgunAPIKey) != "" && strings.TrimSpace(cfg.MailgunDomain) != "" {
		add("mailgun", NewMailgunEmailProvider(cfg.MailgunAPIKey, cfg.MailgunDomain, cfg.MailgunRegion, pickFrom(cfg.MailgunFrom), opts...))
	}

	if len(candidates) == 0 {
		return nil, nil
	}

	selected := make([]NamedEmailProvider, 0, maxNotificationChainProviders)
	seen := make(map[string]bool, maxNotificationChainProviders)

	primaryKey := strings.ToLower(strings.TrimSpace(cfg.PrimaryProvider))
	secondaryKey := strings.ToLower(strings.TrimSpace(cfg.SecondaryProvider))

	if primaryKey != "" {
		if entry, ok := byName[primaryKey]; ok {
			selected = append(selected, entry)
			seen[primaryKey] = true
		}
	}
	if len(selected) == 0 {
		for _, entry := range candidates {
			if entry.Name != secondaryKey {
				selected = append(selected, entry)
				seen[entry.Name] = true
				break
			}
		}
		if len(selected) == 0 {
			selected = append(selected, candidates[0])
			seen[candidates[0].Name] = true
		}
	}
	if secondaryKey != "" && !seen[secondaryKey] && len(selected) < maxNotificationChainProviders {
		if entry, ok := byName[secondaryKey]; ok {
			selected = append(selected, entry)
			seen[secondaryKey] = true
		}
	}
	for _, entry := range candidates {
		if len(selected) >= maxNotificationChainProviders {
			break
		}
		if !seen[entry.Name] {
			selected = append(selected, entry)
			seen[entry.Name] = true
		}
	}

	ordered := NewOrderedFallbackEmailProvider(selected...)
	return ordered, ordered.ProviderNames()
}

func recipientDomain(addr string) string {
	_, clean := parseMailboxAddress(addr, "")
	if idx := strings.LastIndex(clean, "@"); idx >= 0 && idx+1 < len(clean) {
		return strings.ToLower(clean[idx+1:])
	}
	return "unknown"
}
