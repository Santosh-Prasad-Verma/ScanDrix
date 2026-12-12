package notifications

import (
	"log/slog"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/notifications/application"
	"github.com/scandrix/backend/internal/notifications/infrastructure/adapters/email_providers"
)

// BuildEmailStackConfig converts runtime application Config into the ordered 6-provider email config.
func BuildEmailStackConfig(cfg *config.Config) email_providers.EmailStackConfig {
	if cfg == nil {
		return email_providers.EmailStackConfig{DefaultFrom: "no-reply@scandrix.dev"}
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
	return email_providers.EmailStackConfig{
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
	}
}

// BuildTransactionalAuthEmailProvider builds the auth & account transactional failover chain:
// Resend REST API -> Brevo SMTP -> Generic Custom SMTP.
func BuildTransactionalAuthEmailProvider(cfg *config.Config, opts ...email_providers.ProviderOption) (email_providers.EmailProvider, []string) {
	if cfg == nil {
		return nil, nil
	}

	var chain []email_providers.NamedEmailProvider
	var names []string

	if key := strings.TrimSpace(cfg.ResendAPIKey); key != "" {
		chain = append(chain, email_providers.NamedEmailProvider{
			Name:     "resend",
			Provider: email_providers.NewResendEmailProvider(key, opts...),
		})
		names = append(names, "resend")
	}

	if host := strings.TrimSpace(cfg.BrevoSMTPHost); host != "" &&
		strings.TrimSpace(cfg.BrevoSMTPUsername) != "" &&
		strings.TrimSpace(cfg.BrevoSMTPPassword) != "" {
		port := cfg.BrevoSMTPPort
		if port <= 0 {
			port = 587
		}
		chain = append(chain, email_providers.NamedEmailProvider{
			Name: "brevo_smtp",
			Provider: email_providers.NewSmtpEmailProvider(email_providers.SmtpConfig{
				Host:     host,
				Port:     port,
				Username: cfg.BrevoSMTPUsername,
				Password: cfg.BrevoSMTPPassword,
			}),
		})
		names = append(names, "brevo_smtp")
	}

	if host := strings.TrimSpace(cfg.SMTPHost); host != "" &&
		!strings.EqualFold(host, strings.TrimSpace(cfg.BrevoSMTPHost)) &&
		!strings.Contains(strings.ToLower(host), "resend.com") {
		port := cfg.SMTPPort
		if port <= 0 {
			port = 587
		}
		chain = append(chain, email_providers.NamedEmailProvider{
			Name: "custom_smtp",
			Provider: email_providers.NewSmtpEmailProvider(email_providers.SmtpConfig{
				Host:     host,
				Port:     port,
				Username: cfg.SMTPUsername,
				Password: cfg.SMTPPassword,
			}),
		})
		names = append(names, "custom_smtp")
	}

	if len(chain) == 0 {
		return nil, nil
	}
	if len(chain) == 1 {
		return chain[0].Provider, names
	}
	return email_providers.NewOrderedFallbackEmailProvider(chain...), names
}

// BuildOrderedEmailProvider builds the strict 6-provider PR review email failover chain:
// MailerSend -> Sender -> SendPulse -> EmailLabs -> Mailtrap -> Mailgun.
func BuildOrderedEmailProvider(cfg *config.Config, opts ...email_providers.ProviderOption) (email_providers.EmailProvider, []string) {
	if cfg == nil {
		return nil, nil
	}
	ordered, names := email_providers.BuildOrderedNotificationEmailProvider(BuildEmailStackConfig(cfg), opts...)
	if ordered == nil {
		return nil, nil
	}
	return ordered, names
}

// BuildConfiguredEngine constructs the shared Notification Engine wired with separated email rails:
// - Auth & account transactional notifications use Resend -> Brevo SMTP -> Generic SMTP
// - PR review notifications (`review.*`) enforce Primary + Secondary circuit-breaker failover (default mailersend -> sender, or configured Primary/Secondary pair)
func BuildConfiguredEngine(
	cfg *config.Config,
	pool *pgxpool.Pool,
	rdb *redis.Client,
	userLookup application.UserLookupService,
	publisher application.OutboxPublisher,
	wsChannelReader application.WorkspaceChannelReader,
) *Engine {
	var dbClient *database.Client
	if pool != nil {
		dbClient = database.NewClientWithPool(pool)
	}
	return BuildConfiguredEngineWithClient(cfg, dbClient, rdb, userLookup, publisher, wsChannelReader)
}

// BuildConfiguredEngineWithClient constructs the notification engine using the RLS-aware database.Client.
func BuildConfiguredEngineWithClient(
	cfg *config.Config,
	dbClient *database.Client,
	rdb *redis.Client,
	userLookup application.UserLookupService,
	publisher application.OutboxPublisher,
	wsChannelReader application.WorkspaceChannelReader,
) *Engine {
	txProvider, txNames := BuildTransactionalAuthEmailProvider(cfg)
	if txProvider == nil {
		slog.Warn("Transactional/auth email rail initialized without active provider (configure RESEND_API_KEY, BREVO_SMTP_*, or SMTP_HOST)")
	} else {
		slog.Info("Transactional/auth email rail initialized", "providers_in_order", txNames)
	}

	prProvider, prNames := BuildOrderedEmailProvider(cfg)
	if prProvider == nil {
		slog.Warn("PR review email rail initialized without active EmailProvider (configure MAILERSEND_API_KEY, SENDER_API_KEY, SENDPULSE_*, EMAILLABS_*, MAILTRAP_API_TOKEN, or MAILGUN_*)")
	} else {
		slog.Info("PR review email rail initialized", "providers_in_order", prNames)
	}

	appBaseURL := "https://app.scandrix.dev"
	if cfg != nil && strings.TrimSpace(cfg.AppBaseURL) != "" {
		appBaseURL = cfg.AppBaseURL
	}

	engine := NewEngineWithClient(dbClient, rdb, txProvider, userLookup, publisher, Config{WebURL: appBaseURL})
	if prProvider != nil {
		engine.SetPRReviewEmailProvider(prProvider)
	}
	if engine != nil && engine.Dispatcher != nil && wsChannelReader != nil {
		engine.Dispatcher.SetWorkspaceChannelReader(wsChannelReader)
	}
	return engine
}

// BuildConfiguredEngineForRepo constructs the notification engine from standard repo + redis handles.
func BuildConfiguredEngineForRepo(
	cfg *config.Config,
	repo *database.Repository,
	rdb *redis.Client,
	publisher application.OutboxPublisher,
) *Engine {
	var dbClient *database.Client
	if repo != nil {
		dbClient = repo.Client()
	}
	var wsReader application.WorkspaceChannelReader
	if repo != nil {
		wsReader = repo
	}
	if publisher == nil && repo != nil {
		publisher = NewRepoOutboxPublisher(repo)
	}
	return BuildConfiguredEngineWithClient(cfg, dbClient, rdb, NewRepoUserLookup(repo), publisher, wsReader)
}
