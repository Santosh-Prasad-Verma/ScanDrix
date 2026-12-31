package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
	"github.com/scandrix/backend/internal/netguard"
)

// ═══════════════════════════════════════════════════════════════
// 1. RUNTIME TARGETS & ENVIRONMENT CONSTANTS (Deployment environment targets)
// ═══════════════════════════════════════════════════════════════

// AppEnvironment represents the runtime target (development, staging, production).
type AppEnvironment string

const (
	EnvDevelopment AppEnvironment = "development"
	EnvStaging     AppEnvironment = "staging"
	EnvProduction  AppEnvironment = "production"
)

// ═══════════════════════════════════════════════════════════════
// 2. CONFIG SCHEMA & SETTINGS DEFINITION (Enterprise configuration model)
// ═══════════════════════════════════════════════════════════════

// Config encapsulates all validated runtime configuration settings.
type Config struct {
	Environment AppEnvironment

	// Server Ports
	APIPort      int
	WebhooksPort int

	// Database (Neon PostgreSQL)
	DatabaseURL       string
	DatabaseDirectURL string

	// Message Queue & Ordered Multi-Provider Failover Chain
	// Order: Primary RabbitMQ (CloudAMQP) -> Self-hosted RabbitMQ -> AWS SQS FIFO -> Cloudflare Queues -> Upstash QStash -> Postgres In-Process Outbox
	RabbitMQURL                     string
	RabbitMQFallbackURL             string
	SQSFIFOQueueURL                 string
	SQSFallbackQueueURL             string
	SQSEndpoint                     string
	SQSFallbackEndpoint             string
	SQSRegion                       string
	SQSAccessKeyID                  string
	SQSSecretAccessKey              string
	CloudflareAccountID             string
	CloudflareQueueID               string
	CloudflareQueuesToken           string
	CloudflareQueuesBaseURL         string
	CloudflareQueuesPollIntervalSec int
	QStashURL                       string
	QStashToken                     string
	QStashCallbackURL               string
	QStashCurrentSigningKey         string
	QStashNextSigningKey            string
	WorkerQStashDispatchURL         string

	// Cache & Redis
	RedisURL string

	// Backblaze B2 / AWS S3 / Cloudflare R2 Primary Artifact Storage (with zstd compression)
	S3Endpoint        string
	S3Region          string
	S3Bucket          string
	S3AccessKeyID     string
	S3SecretAccessKey string
	S3ForcePathStyle  bool

	// Dedicated Avatar Storage: Neon Object Storage
	AvatarBucket string

	NeonStorageBucket          string
	NeonStorageEndpoint        string
	NeonStorageRegion          string
	NeonStorageAccessKeyID     string
	NeonStorageSecretAccessKey string
	NeonStorageUseCase         string

	// Security & Auth Secrets
	JWTSecret                    string
	JWTPrivateKey                string
	JWTPublicKeys                string
	JWTKeyID                     string
	JWTAllowLegacyHS256          bool
	Experimental                 ExperimentalFlags
	KMSMasterKey                 string
	SCIMBearerToken              string
	HelpdeskJWTPrivateKeyPEM     string
	GDPRPseudonymSecret          string
	PrivacyGrievanceOfficerName  string
	PrivacyGrievanceOfficerEmail string
	PrivacyNoticeVersion         string
	AirGapped                    bool
	AirGapAllowedHosts           []string

	// Web App & OAuth Configuration
	AppBaseURL                 string
	APIPublicURL               string
	GitHubAppID                string
	GitHubAppSlug              string
	GitHubAppClientID          string
	GitHubAppClientSecret      string
	GitHubAppPrivateKey        string
	GitHubOAuthClientID        string
	GitHubOAuthClientSecret    string
	GitLabOAuthClientID        string
	GitLabOAuthClientSecret    string
	BitbucketOAuthClientID     string
	BitbucketOAuthClientSecret string
	GoogleOAuthClientID        string
	GoogleOAuthClientSecret    string
	GitHubOAuthRedirectURI     string
	GitLabOAuthRedirectURI     string
	BitbucketOAuthRedirectURI  string
	GoogleOAuthRedirectURI     string

	// Auth & Account Transactional Email (Resend -> Brevo SMTP -> Generic SMTP)
	NotificationEmailProvider string
	ResendAPIKey              string
	ResendTestEmail           string
	SMTPHost                  string
	SMTPPort                  int
	SMTPUsername              string
	SMTPPassword              string
	SMTPFrom                  string
	DefaultEmailFrom          string

	// Multi-Provider PR Review Email Failover Chain
	// Order: MailerSend -> Sender -> SendPulse -> EmailLabs -> Mailtrap -> Mailgun
	MailerSendAPIKey      string
	MailerSendFrom        string
	SenderAPIKey          string
	SenderFrom            string
	SendPulseClientID     string
	SendPulseClientSecret string
	SendPulseFrom         string
	EmailLabsAppKey       string
	EmailLabsSecretKey    string
	EmailLabsSMTPAccount  string
	EmailLabsFrom         string
	MailtrapAPIToken      string
	MailtrapFrom          string
	MailtrapCategory      string
	MailgunAPIKey         string
	MailgunDomain         string
	MailgunRegion         string
	MailgunFrom           string

	// Brevo Fallback SMTP Configuration (Auth & Account Transactional Email Fallback)
	BrevoAPIKey       string
	BrevoSMTPHost     string
	BrevoSMTPPort     int
	BrevoSMTPUsername string
	BrevoSMTPPassword string
	BrevoSMTPFrom     string

	// Registration Anti-Abuse & Email Security
	RequireEmailVerification bool
	BlockedEmailDomains      []string
	TurnstileSecretKey       string

	// IP Intelligence (BigDataCloud) & Support Ticketing (Zoho Desk)
	BigDataCloudAPIKey       string
	BigDataCloudAPIURL       string
	BigDataCloudBlockTor     bool
	BigDataCloudBlockHosting bool
	ZohoDeskOrgID            string
	ZohoDeskDepartmentID     string
	ZohoDeskClientID         string
	ZohoDeskClientSecret     string
	ZohoDeskRefreshToken     string
	ZohoDeskAccountsURL      string
	ZohoDeskAPIDomain        string

	// SCM API & Webhook Secrets
	GitHubToken              string
	GitLabToken              string
	GitHubWebhookSecret      string
	WebhookPublicURL         string
	GitLabWebhookSecret      string
	BitbucketUsername        string
	BitbucketPassword        string
	BitbucketWebhookSecret   string
	AzureDevOpsPAT           string
	AzureDevOpsWebhookSecret string
	ForgejoToken             string
	ForgejoWebhookSecret     string
	ForgejoBaseURL           string

	// Project Management Webhooks (Jira & Linear)
	JiraWebhookSecret   string
	LinearWebhookSecret string

	// Interactive Chatbot Bot Secrets (Slack & Microsoft Teams)
	SlackBotToken      string
	SlackSigningSecret string
	TeamsAppID         string
	TeamsAppPassword   string
	TeamsWebhookSecret string

	// AI Engine Credentials (BYOK / Enterprise Cloud)
	AnthropicAPIKey       string
	OpenAIAPIKey          string
	OpenAIBaseURL         string
	GeminiAPIKey          string
	GeminiAPIKeys         []string
	DeepSeekAPIKey        string
	OpenRouterAPIKey      string
	OpenRouterAPIKeys     []string
	OpenRouterChatModel   string
	BedrockToken          string
	BedrockRegion         string
	VertexToken           string
	VertexProject         string
	VertexLocation        string
	VLLMEndpoint          string
	LocalLLMEndpoint      string
	MoonshotAPIKey        string
	AlibabaAPIKey         string
	MiniMaxAPIKey         string
	XAIAPIKey             string
	MistralAPIKey         string
	MistralAPIKeys        []string
	NovitaAPIKey          string
	GroqAPIKey            string
	GroqAPIKeys           []string
	CohereAPIKey          string
	CohereAPIKeys         []string
	CohereChatModel       string
	RequestyAPIKey        string
	RequestyAPIKeys       []string
	RequestyBaseURL       string
	RequestyModel         string
	CloudflareAIAPIToken  string
	CloudflareAIAPITokens []string
	CloudflareAIAccountID string
	CloudflareAIBaseURL   string
	CloudflareAIModel     string

	// Section 46: Cloudflare AI Search (AutoRAG) & Cloudflare Workflows
	CloudflareAISearchZone           string
	CloudflareAISearchNamespace      string
	CloudflareAISearchInstance       string
	CloudflareAISearchAPIToken       string
	CloudflareWorkflowName           string
	CloudflareWorkflowCallbackSecret string

	// Section 48: Neon Realtime & Neon AI Gateway
	NeonRealtimeURL      string
	NeonRealtimeSecret   string
	NeonAIGatewayBaseURL string
	NeonAIGatewayToken   string
	NeonAIGatewayModel   string

	// PR Bot Commands & Auto-Discovered Instruction Rules (F1 / F3)
	CommandsEnabled              bool
	CommandRegistryShadow        bool
	CommandsRateLimitPerUser     int
	CommandsRememberRequireAdmin bool
	RulesAutoDiscover            bool
	RulesMaxPerFile              int
	RulesLLMMinConfidence        float64

	// Ephemeral Sandbox Execution & Ordered Multi-Provider Failover
	SandboxProvider              string
	SandboxProdFallbackProviders []string
	E2BAPIKey                    string
	E2BAPIKeys                   []string
	E2BPlan                      string
	SandboxMaxConcurrentSlots    int
	SandboxMaxWorkspaceSlots     int
	SandboxSlotTTLSec            int
	E2BDomain                    string
	E2BEndpoint                  string
	E2BTemplateID                string
	E2BTemplateStaticID          string
	E2BTemplateTestID            string
	E2BTemplateGraphID           string
	E2BProxyHost                 string
	E2BProxyPort                 string
	E2BProxyPassword             string
	E2BProxyMethod               string
	E2BFallbackAPIKey            string
	E2BFallbackProjectID         string
	E2BFallbackLegacyProjectID   string
	E2BFallbackRegion            string
	E2BFallbackEndpoint          string
	E2BFallbackTemplateID        string
	E2BFallbackTemplateStaticID  string
	E2BFallbackTemplateTestID    string
	E2BFallbackTemplateGraphID   string
	CloneEnclaveURL              string
	CloneEnclaveSharedSecret     string
	VercelToken                  string
	VercelAccountSlug            string
	VercelProjectID              string
	VercelTeamID                 string
	VercelSandboxEnabled         bool
	VercelSnapshotID             string
	VercelSnapshotStaticID       string
	VercelSnapshotTestID         string
	VercelSnapshotGraphID        string
	VercelSandboxVCPUs           int
	InstaboxAPIKey               string
	InstaboxAPIURL               string
	InstaboxTemplateID           string
	InstaboxTemplateStaticID     string
	InstaboxTemplateTestID       string
	InstaboxTemplateGraphID      string
	InstaboxGuestUser            string
	InstaboxVCPUs                int
	InstaboxMemMiB               int
	SandscaleAPIKey              string
	SandscaleAPIURL              string
	SandscaleTemplateID          string
	SandscaleTemplateStaticID    string
	SandscaleTemplateTestID      string
	SandscaleTemplateGraphID     string
	SandscaleCPUCount            int
	SandscaleMemMB               int
	SandscaleDiskMB              int
	SandscaleEnvironmentID       string
	ProofOfFixSandboxEnabled     bool

	// Multi-Model Configuration
	AIModelTriage      string
	AIModelLogic       string
	AIModelSecurity    string
	AIModelThreatModel string
	AIModelArbiter     string
	AIModelSynthesizer string
	AIModelDefault     string
	AIModelFallback    string

	// Razorpay Billing & Subscription Configuration
	RazorpayKeyID         string
	RazorpayKeySecret     string
	RazorpayWebhookSecret string
	BillingWebhookSecret  string

	// Azure Code Management Token Crypto
	CodeManagementSecret       string
	CodeManagementWebhookToken string

	// Asynchronous Worker Tuning
	WorkerRole           string
	WorkerHealthPort     int
	WorkerDrainTimeoutMs int
	WorkerConcurrency    int
}

// ═══════════════════════════════════════════════════════════════
// 3. ENVIRONMENT VARIABLE LOADER (.env discovery & runtime mapping)
// ═══════════════════════════════════════════════════════════════

// LoadEnvFiles loads .env.local and .env cascade cleanly before early logger/tracer initialization.
// If SCANDRIX_ENV_FILE is set, only that explicit file is loaded.
func LoadEnvFiles() {
	if envFile := strings.TrimSpace(os.Getenv("SCANDRIX_ENV_FILE")); envFile != "" {
		_ = godotenv.Load(envFile)
		return
	}
	// Cascade: .env.local (per-dev overrides) wins, .env provides team baseline defaults.
	_ = godotenv.Load(".env.local")
	_ = godotenv.Load(".env")
	_ = godotenv.Load("../.env.local")
	_ = godotenv.Load("../.env")
}

// Load reads and validates configuration from environment variables.
// Callers in cmd/*/main.go should call LoadEnvFiles() explicitly before Load().
// In accordance with Master Rule 1.6, it fails fast if critical variables are missing.
func Load() (*Config, error) {

	envStr := resolveEffectiveEnvString()
	var appEnv AppEnvironment
	switch envStr {
	case "production", "prod":
		appEnv = EnvProduction
	case "staging", "stage":
		appEnv = EnvStaging
	default:
		appEnv = EnvDevelopment
	}

	portVal := os.Getenv("PORT")
	if portVal == "" {
		portVal = os.Getenv("API_PORT")
	}
	if portVal == "" {
		portVal = "8080"
	}
	apiPort, err := strconv.Atoi(portVal)
	if err != nil {
		return nil, fmt.Errorf("invalid PORT / API_PORT value: %w", err)
	}

	webhooksPort, err := strconv.Atoi(getEnvOrDefault("WEBHOOKS_PORT", getEnvOrDefault("API_WEBHOOKS_PORT", "8081")))
	if err != nil {
		return nil, fmt.Errorf("invalid WEBHOOKS_PORT value: %w", err)
	}

	smtpPort, _ := strconv.Atoi(getEnvOrDefault("SMTP_PORT", "587"))
	smtpHost := strings.TrimSpace(os.Getenv("SMTP_HOST"))
	smtpUser := os.Getenv("SMTP_USERNAME")
	smtpPass := os.Getenv("SMTP_PASSWORD")
	notificationEmailProvider := strings.TrimSpace(getEnvOrDefault("API_NOTIFICATION_EMAIL_PROVIDER", "resend"))
	resendKey := strings.TrimSpace(os.Getenv("RESEND_API_KEY"))
	resendTestEmail := strings.TrimSpace(os.Getenv("RESEND_TEST_EMAIL"))

	brevoKey := strings.TrimSpace(os.Getenv("BREVO_API_KEY"))
	brevoHost := strings.TrimSpace(getEnvOrDefault("BREVO_SMTP_HOST", "smtp-relay.brevo.com"))
	brevoPort, _ := strconv.Atoi(getEnvOrDefault("BREVO_SMTP_PORT", "587"))
	brevoUser := os.Getenv("BREVO_SMTP_USERNAME")
	brevoPass := os.Getenv("BREVO_SMTP_PASSWORD")
	if brevoPass == "" && brevoKey != "" {
		brevoPass = brevoKey
	}
	brevoFrom := getEnvOrDefault("BREVO_SMTP_FROM", getEnvOrDefault("SMTP_FROM", "no-reply@scandrix.dev"))

	if smtpHost == "" && resendKey != "" {
		smtpHost = "smtp.resend.com"
		if smtpUser == "" {
			smtpUser = "resend"
		}
		if smtpPass == "" {
			smtpPass = resendKey
		}
	} else if smtpHost == "" && brevoUser != "" && brevoPass != "" {
		smtpHost = brevoHost
		smtpPort = brevoPort
		smtpUser = brevoUser
		smtpPass = brevoPass
	}

	workerRole := strings.ToLower(getEnvOrDefault("WORKER_ROLE", "all"))
	workerHealthPort, _ := strconv.Atoi(getEnvOrDefault("WORKER_HEALTH_PORT", getEnvOrDefault("API_WORKER_PORT", "8082")))
	if workerHealthPort <= 0 {
		workerHealthPort = 8082
	}
	workerDrainTimeoutMs, _ := strconv.Atoi(getEnvOrDefault("API_WORKER_DRAIN_TIMEOUT_MS", getEnvOrDefault("WORKER_DRAIN_TIMEOUT_MS", "25000")))
	if workerDrainTimeoutMs <= 0 {
		workerDrainTimeoutMs = 25000
	}
	workerConcurrency, _ := strconv.Atoi(getEnvOrDefault("WORKER_CONCURRENCY", "8"))
	if workerConcurrency <= 0 {
		workerConcurrency = 8
	}

	dbDirectURL := firstNonEmptyEnv("MIGRATION_DATABASE_URL", "DIRECT_URL", "DATABASE_URL_UNPOOLED")
	dbURL := firstNonEmptyEnv("DATABASE_URL", "NEON_DATABASE_URL")

	rmqURL := os.Getenv("RABBITMQ_URL")
	if rmqURL == "" {
		rmqURL = os.Getenv("API_RABBITMQ_URI")
	}
	if rmqURL == "" {
		rmqURL = os.Getenv("CLOUDAMQP_URL")
	}
	if rmqURL == "" && appEnv != EnvProduction && appEnv != EnvStaging {
		rmqURL = "amqp://guest:guest@localhost:5672/"
	}

	requireEmailVerification := appEnv == EnvProduction
	if rawReqVerify := strings.TrimSpace(os.Getenv("REQUIRE_EMAIL_VERIFICATION")); rawReqVerify != "" {
		if appEnv == EnvProduction {
			// Fail closed in production so env misconfiguration cannot bypass email verification.
			requireEmailVerification = true
		} else {
			requireEmailVerification = strings.EqualFold(rawReqVerify, "true") || rawReqVerify == "1"
		}
	}

	rmqFallbackURL := firstNonEmptyEnv("RABBITMQ_FALLBACK_URL", "DOCKER_RABBITMQ_URL")
	cfPollSec := 30
	if rawPoll := strings.TrimSpace(os.Getenv("CLOUDFLARE_QUEUES_POLL_INTERVAL_SECONDS")); rawPoll != "" {
		if p, err := strconv.Atoi(rawPoll); err == nil && p >= 0 {
			cfPollSec = p
		}
	}
	qstashCallback := strings.TrimSpace(os.Getenv("QSTASH_CALLBACK_URL"))
	if qstashCallback == "" {
		if pubWebhook := resolveWebhookPublicURL(); pubWebhook != "" {
			qstashCallback = strings.TrimRight(pubWebhook, "/") + "/webhooks/qstash"
		}
	}

	apiPublicURL := firstNonEmptyEnv("API_PUBLIC_URL", "API_URL")

	cfg := &Config{
		Environment:                     appEnv,
		APIPort:                         apiPort,
		WebhooksPort:                    webhooksPort,
		DatabaseURL:                     dbURL,
		DatabaseDirectURL:               dbDirectURL,
		RabbitMQURL:                     rmqURL,
		RabbitMQFallbackURL:             rmqFallbackURL,
		SQSFIFOQueueURL:                 strings.TrimSpace(os.Getenv("SQS_FIFO_QUEUE_URL")),
		SQSFallbackQueueURL:             strings.TrimSpace(os.Getenv("SQS_FALLBACK_QUEUE_URL")),
		SQSEndpoint:                     firstNonEmptyEnv("SQS_ENDPOINT", "AWS_ENDPOINT_URL"),
		SQSFallbackEndpoint:             strings.TrimSpace(os.Getenv("SQS_FALLBACK_ENDPOINT")),
		SQSRegion:                       firstNonEmptyEnv("SQS_REGION", "AWS_REGION", "AWS_DEFAULT_REGION"),
		SQSAccessKeyID:                  firstNonEmptyEnv("SQS_ACCESS_KEY_ID", "AWS_ACCESS_KEY_ID"),
		SQSSecretAccessKey:              firstNonEmptyEnv("SQS_SECRET_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY"),
		CloudflareAccountID:             strings.TrimSpace(os.Getenv("CLOUDFLARE_ACCOUNT_ID")),
		CloudflareQueueID:               strings.TrimSpace(os.Getenv("CLOUDFLARE_QUEUE_ID")),
		CloudflareQueuesToken:           firstNonEmptyEnv("CLOUDFLARE_QUEUES_API_TOKEN", "CLOUDFLARE_API_TOKEN"),
		CloudflareQueuesBaseURL:         getEnvOrDefault("CLOUDFLARE_QUEUES_BASE_URL", "https://api.cloudflare.com/client/v4"),
		CloudflareQueuesPollIntervalSec: cfPollSec,
		QStashURL:                       getEnvOrDefault("QSTASH_URL", "https://qstash.upstash.io"),
		QStashToken:                     strings.TrimSpace(os.Getenv("QSTASH_TOKEN")),
		QStashCallbackURL:               qstashCallback,
		QStashCurrentSigningKey:         strings.TrimSpace(os.Getenv("QSTASH_CURRENT_SIGNING_KEY")),
		QStashNextSigningKey:            strings.TrimSpace(os.Getenv("QSTASH_NEXT_SIGNING_KEY")),
		WorkerQStashDispatchURL:         strings.TrimSpace(os.Getenv("WORKER_QSTASH_DISPATCH_URL")),
		RedisURL:                        getEnvOrDefault("REDIS_URL", "redis://localhost:6379"),
		S3Endpoint:                      getEnvOrDefault("S3_ENDPOINT", os.Getenv("AWS_S3_ENDPOINT")),
		S3Region:                        getEnvOrDefault("S3_REGION", getEnvOrDefault("AWS_REGION", "ap-south-1")),
		S3Bucket:                        getEnvOrDefault("S3_BUCKET", getEnvOrDefault("AWS_S3_BUCKET", "scandrix-artifacts")),
		S3AccessKeyID:                   firstNonEmptyEnv("S3_ACCESS_KEY_ID", "AWS_ACCESS_KEY_ID"),
		S3SecretAccessKey:               firstNonEmptyEnv("S3_SECRET_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY"),
		S3ForcePathStyle:                getEnvBoolOrDefault("S3_FORCE_PATH_STYLE", os.Getenv("S3_ENDPOINT") != ""),
		AvatarBucket:                    getEnvOrDefault("AVATAR_BUCKET", "user-avatars"),
		NeonStorageBucket:               getEnvOrDefault("NEON_STORAGE_BUCKET", "uploads"),
		NeonStorageEndpoint:             strings.TrimSpace(os.Getenv("NEON_STORAGE_ENDPOINT")),
		NeonStorageRegion:               getEnvOrDefault("NEON_STORAGE_REGION", "us-east-1"),
		NeonStorageAccessKeyID:          strings.TrimSpace(os.Getenv("NEON_STORAGE_ACCESS_KEY_ID")),
		NeonStorageSecretAccessKey:      strings.TrimSpace(os.Getenv("NEON_STORAGE_SECRET_ACCESS_KEY")),
		NeonStorageUseCase:              getEnvOrDefault("NEON_STORAGE_USE_CASE", "avatar_and_media_only"),
		GitHubToken:                     os.Getenv("GITHUB_TOKEN"),
		GitLabToken:                     os.Getenv("GITLAB_TOKEN"),
		GitHubWebhookSecret:             os.Getenv("GITHUB_WEBHOOK_SECRET"),
		GitLabWebhookSecret:             os.Getenv("GITLAB_WEBHOOK_SECRET"),
		BitbucketUsername:               os.Getenv("BITBUCKET_USERNAME"),
		BitbucketPassword:               os.Getenv("BITBUCKET_PASSWORD"),
		BitbucketWebhookSecret:          os.Getenv("BITBUCKET_WEBHOOK_SECRET"),
		AzureDevOpsPAT:                  os.Getenv("AZURE_DEVOPS_PAT"),
		AzureDevOpsWebhookSecret:        os.Getenv("AZURE_DEVOPS_WEBHOOK_SECRET"),
		ForgejoToken:                    os.Getenv("FORGEJO_TOKEN"),
		ForgejoWebhookSecret:            os.Getenv("FORGEJO_WEBHOOK_SECRET"),
		ForgejoBaseURL:                  getEnvOrDefault("FORGEJO_BASE_URL", "https://codeberg.org"),
		JWTSecret:                       os.Getenv("JWT_SECRET"),
		JWTPrivateKey:                   LoadPEMFromEnvOrFile("JWT_PRIVATE_KEY", "JWT_PRIVATE_KEY_PATH"),
		JWTPublicKeys:                   strings.TrimSpace(os.Getenv("JWT_PUBLIC_KEYS")),
		JWTKeyID:                        strings.TrimSpace(os.Getenv("JWT_KEY_ID")),
		JWTAllowLegacyHS256:             getEnvBoolOrDefault("JWT_ALLOW_LEGACY_HS256", false),
		Experimental:                    LoadExperimentalFlags(),
		KMSMasterKey:                    os.Getenv("KMS_MASTER_KEY"),
		SCIMBearerToken:                 os.Getenv("SCIM_BEARER_TOKEN"),
		HelpdeskJWTPrivateKeyPEM:        os.Getenv("HELPDESK_JWT_PRIVATE_KEY_PEM"),
		GDPRPseudonymSecret:             strings.TrimSpace(os.Getenv("GDPR_PSEUDONYM_SECRET")),
		PrivacyGrievanceOfficerName:     getEnvOrDefault("PRIVACY_GRIEVANCE_OFFICER_NAME", "Grievance & Data Protection Officer"),
		PrivacyGrievanceOfficerEmail:    getEnvOrDefault("PRIVACY_GRIEVANCE_OFFICER_EMAIL", "privacy@scandrix.dev"),
		PrivacyNoticeVersion:            getEnvOrDefault("PRIVACY_NOTICE_VERSION", "2026-12"),
		AirGapped:                       os.Getenv("AIR_GAPPED") == "true",
		AirGapAllowedHosts:              parseCommaSeparated(getEnvOrDefault("AIRGAP_ALLOWED_HOSTS", "localhost,127.0.0.1,::1")),
		AppBaseURL: func() string {
			v := strings.TrimSpace(os.Getenv("APP_BASE_URL"))
			if v == "" && appEnv != EnvProduction && appEnv != EnvStaging {
				return "http://localhost:3001"
			}
			return v
		}(),
		APIPublicURL:               apiPublicURL,
		GitHubAppID:                strings.TrimSpace(os.Getenv("GITHUB_APP_ID")),
		GitHubAppSlug:              strings.TrimSpace(os.Getenv("GITHUB_APP_SLUG")),
		GitHubAppClientID:          strings.TrimSpace(os.Getenv("GITHUB_APP_CLIENT_ID")),
		GitHubAppClientSecret:      strings.TrimSpace(os.Getenv("GITHUB_APP_CLIENT_SECRET")),
		GitHubAppPrivateKey:        LoadPEMFromEnvOrFile("GITHUB_APP_PRIVATE_KEY", "GITHUB_APP_PRIVATE_KEY_PATH"),
		WebhookPublicURL:           resolveWebhookPublicURL(),
		GitHubOAuthClientID:        os.Getenv("GITHUB_OAUTH_CLIENT_ID"),
		GitHubOAuthClientSecret:    os.Getenv("GITHUB_OAUTH_CLIENT_SECRET"),
		GitLabOAuthClientID:        firstNonEmptyEnv("GITLAB_OAUTH_CLIENT_ID", "GLOBAL_GITLAB_CLIENT_ID"),
		GitLabOAuthClientSecret:    firstNonEmptyEnv("GITLAB_OAUTH_CLIENT_SECRET", "GLOBAL_GITLAB_CLIENT_SECRET"),
		BitbucketOAuthClientID:     os.Getenv("BITBUCKET_OAUTH_CLIENT_ID"),
		BitbucketOAuthClientSecret: os.Getenv("BITBUCKET_OAUTH_CLIENT_SECRET"),
		GoogleOAuthClientID:        firstNonEmptyEnv("GOOGLE_OAUTH_CLIENT_ID", "API_GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_ID"),
		GoogleOAuthClientSecret:    firstNonEmptyEnv("GOOGLE_OAUTH_CLIENT_SECRET", "API_GOOGLE_CLIENT_SECRET", "GOOGLE_CLIENT_SECRET"),
		GitHubOAuthRedirectURI:     oauthRedirectOrDefault(os.Getenv("GITHUB_OAUTH_REDIRECT_URI"), apiPublicURL, "github"),
		GitLabOAuthRedirectURI:     oauthRedirectOrDefault(firstNonEmptyEnv("GITLAB_OAUTH_REDIRECT_URI", "GLOBAL_GITLAB_REDIRECT_URL"), apiPublicURL, "gitlab"),
		BitbucketOAuthRedirectURI:  oauthRedirectOrDefault(os.Getenv("BITBUCKET_OAUTH_REDIRECT_URI"), apiPublicURL, "bitbucket"),
		GoogleOAuthRedirectURI:     oauthRedirectOrDefault(firstNonEmptyEnv("GOOGLE_OAUTH_REDIRECT_URI", "API_GOOGLE_REDIRECT_URI"), apiPublicURL, "google"),
		NotificationEmailProvider:  notificationEmailProvider,
		ResendAPIKey:               resendKey,
		ResendTestEmail:            resendTestEmail,
		SMTPHost:                   smtpHost,
		SMTPPort:                   smtpPort,
		SMTPUsername:               smtpUser,
		SMTPPassword:               smtpPass,
		SMTPFrom:                   getEnvOrDefault("SMTP_FROM", "no-reply@scandrix.dev"),
		DefaultEmailFrom:           firstNonEmptyEnv("EMAIL_FROM", "DEFAULT_EMAIL_FROM", "SMTP_FROM"),
		MailerSendAPIKey:           strings.TrimSpace(os.Getenv("MAILERSEND_API_KEY")),
		MailerSendFrom:             strings.TrimSpace(os.Getenv("MAILERSEND_FROM")),
		SenderAPIKey:               strings.TrimSpace(os.Getenv("SENDER_API_KEY")),
		SenderFrom:                 strings.TrimSpace(os.Getenv("SENDER_FROM")),
		SendPulseClientID:          strings.TrimSpace(os.Getenv("SENDPULSE_CLIENT_ID")),
		SendPulseClientSecret:      strings.TrimSpace(os.Getenv("SENDPULSE_CLIENT_SECRET")),
		SendPulseFrom:              strings.TrimSpace(os.Getenv("SENDPULSE_FROM")),
		EmailLabsAppKey:            strings.TrimSpace(os.Getenv("EMAILLABS_APP_KEY")),
		EmailLabsSecretKey:         strings.TrimSpace(os.Getenv("EMAILLABS_SECRET_KEY")),
		EmailLabsSMTPAccount:       strings.TrimSpace(os.Getenv("EMAILLABS_SMTP_ACCOUNT")),
		EmailLabsFrom:              strings.TrimSpace(os.Getenv("EMAILLABS_FROM")),
		MailtrapAPIToken:           strings.TrimSpace(os.Getenv("MAILTRAP_API_TOKEN")),
		MailtrapFrom:               strings.TrimSpace(os.Getenv("MAILTRAP_FROM")),
		MailtrapCategory:           strings.TrimSpace(os.Getenv("MAILTRAP_CATEGORY")),
		MailgunAPIKey:              strings.TrimSpace(os.Getenv("MAILGUN_API_KEY")),
		MailgunDomain:              strings.TrimSpace(os.Getenv("MAILGUN_DOMAIN")),
		MailgunRegion:              getEnvOrDefault("MAILGUN_REGION", "us"),
		MailgunFrom:                strings.TrimSpace(os.Getenv("MAILGUN_FROM")),
		BrevoAPIKey:                brevoKey,
		BrevoSMTPHost:              brevoHost,
		BrevoSMTPPort:              brevoPort,
		BrevoSMTPUsername:          brevoUser,
		BrevoSMTPPassword:          brevoPass,
		BrevoSMTPFrom:              brevoFrom,
		RequireEmailVerification:   requireEmailVerification,
		BlockedEmailDomains:        parseCommaSeparated(os.Getenv("BLOCKED_EMAIL_DOMAINS")),
		TurnstileSecretKey:         os.Getenv("TURNSTILE_SECRET_KEY"),
		BigDataCloudAPIKey:         strings.TrimSpace(os.Getenv("BIGDATACLOUD_API_KEY")),
		BigDataCloudAPIURL:         getEnvOrDefault("BIGDATACLOUD_API_URL", "https://api-bdc.net/data"),
		BigDataCloudBlockTor:       parseBoolOrDefault(os.Getenv("BIGDATACLOUD_BLOCK_TOR"), true),
		BigDataCloudBlockHosting:   parseBoolOrDefault(os.Getenv("BIGDATACLOUD_BLOCK_HOSTING"), false),
		ZohoDeskOrgID:              strings.TrimSpace(os.Getenv("ZOHO_DESK_ORG_ID")),
		ZohoDeskDepartmentID:       strings.TrimSpace(os.Getenv("ZOHO_DESK_DEPARTMENT_ID")),
		ZohoDeskClientID:           strings.TrimSpace(os.Getenv("ZOHO_DESK_CLIENT_ID")),
		ZohoDeskClientSecret:       strings.TrimSpace(os.Getenv("ZOHO_DESK_CLIENT_SECRET")),
		ZohoDeskRefreshToken:       strings.TrimSpace(os.Getenv("ZOHO_DESK_REFRESH_TOKEN")),
		ZohoDeskAccountsURL:        firstNonEmptyEnv("ZOHO_DESK_ACCOUNTS_URL", "ZOHO_ACCOUNTS_URL"),
		ZohoDeskAPIDomain:          getEnvOrDefault("ZOHO_DESK_API_DOMAIN", "https://desk.zoho.in"),
		AnthropicAPIKey:            getEnvOrDefault("ANTHROPIC_API_KEY", os.Getenv("API_ANTHROPIC_API_KEY")),
		OpenAIAPIKey:               getEnvOrDefault("OPENAI_API_KEY", os.Getenv("API_OPEN_AI_API_KEY")),
		OpenAIBaseURL:              getEnvOrDefault("OPENAI_BASE_URL", getEnvOrDefault("API_OPENAI_FORCE_BASE_URL", "https://api.openai.com/v1")),
		GeminiAPIKey:               getEnvOrDefault("GEMINI_API_KEY", os.Getenv("API_GOOGLE_AI_API_KEY")),
		GeminiAPIKeys:              mergeEnvKeyLists(os.Getenv("GEMINI_API_KEYS"), os.Getenv("GEMINI_API_KEY"), os.Getenv("API_GOOGLE_AI_API_KEY")),
		DeepSeekAPIKey:             getEnvOrDefault("DEEPSEEK_API_KEY", os.Getenv("API_DEEPSEEK_API_KEY")),
		OpenRouterAPIKey:           getEnvOrDefault("OPENROUTER_API_KEY", os.Getenv("API_OPEN_ROUTER_API_KEY")),
		OpenRouterAPIKeys:          mergeEnvKeyLists(os.Getenv("OPENROUTER_API_KEYS"), os.Getenv("OPENROUTER_API_KEY"), os.Getenv("API_OPEN_ROUTER_API_KEY")),
		OpenRouterChatModel:        getEnvOrDefault("OPENROUTER_CHAT_MODEL", "nvidia/nemotron-3-ultra-550b-a55b:free"),
		BedrockToken:               os.Getenv("BEDROCK_BEARER_TOKEN"),
		BedrockRegion:              getEnvOrDefault("BEDROCK_REGION", "us-east-1"),
		VertexToken:                os.Getenv("VERTEX_ACCESS_TOKEN"),
		VertexProject:              os.Getenv("VERTEX_PROJECT_ID"),
		VertexLocation:             getEnvOrDefault("VERTEX_LOCATION", "us-central1"),
		VLLMEndpoint: func() string {
			v := strings.TrimSpace(os.Getenv("VLLM_ENDPOINT"))
			if v == "" && appEnv != EnvProduction && appEnv != EnvStaging {
				return "http://localhost:8000"
			}
			return v
		}(),
		LocalLLMEndpoint:                 os.Getenv("VLLM_ENDPOINT"),
		MoonshotAPIKey:                   getEnvOrDefault("MOONSHOT_API_KEY", os.Getenv("API_MOONSHOT_API_KEY")),
		AlibabaAPIKey:                    os.Getenv("ALIBABA_API_KEY"),
		MiniMaxAPIKey:                    os.Getenv("MINIMAX_API_KEY"),
		XAIAPIKey:                        os.Getenv("XAI_API_KEY"),
		MistralAPIKey:                    getEnvOrDefault("MISTRAL_API_KEY", os.Getenv("API_MISTRAL_API_KEY")),
		MistralAPIKeys:                   mergeEnvKeyLists(os.Getenv("MISTRAL_API_KEYS"), os.Getenv("MISTRAL_API_KEY"), os.Getenv("API_MISTRAL_API_KEY")),
		NovitaAPIKey:                     getEnvOrDefault("NOVITA_API_KEY", os.Getenv("API_NOVITA_AI_API_KEY")),
		GroqAPIKey:                       getEnvOrDefault("GROQ_API_KEY", os.Getenv("API_GROQ_API_KEY")),
		GroqAPIKeys:                      mergeEnvKeyLists(os.Getenv("GROQ_API_KEYS"), os.Getenv("GROQ_API_KEY"), os.Getenv("API_GROQ_API_KEY")),
		CohereAPIKey:                     getEnvOrDefault("COHERE_API_KEY", os.Getenv("API_COHERE_API_KEY")),
		CohereAPIKeys:                    mergeEnvKeyLists(os.Getenv("COHERE_API_KEYS"), os.Getenv("COHERE_API_KEY"), os.Getenv("API_COHERE_API_KEY")),
		CohereChatModel:                  getEnvOrDefault("COHERE_CHAT_MODEL", "command-a-03-2025"),
		RequestyAPIKey:                   strings.TrimSpace(os.Getenv("REQUESTY_API_KEY")),
		RequestyAPIKeys:                  mergeEnvKeyLists(os.Getenv("REQUESTY_API_KEYS"), os.Getenv("REQUESTY_API_KEY")),
		RequestyBaseURL:                  getEnvOrDefault("REQUESTY_BASE_URL", "https://router.requesty.ai/v1"),
		RequestyModel:                    getEnvOrDefault("REQUESTY_MODEL", "nvidia/nemotron-3-ultra-550b-a55b"),
		CloudflareAIAPIToken:             strings.TrimSpace(os.Getenv("CLOUDFLARE_AI_API_TOKEN")),
		CloudflareAIAPITokens:            mergeEnvKeyLists(os.Getenv("CLOUDFLARE_AI_API_TOKENS"), os.Getenv("CLOUDFLARE_AI_API_TOKEN")),
		CloudflareAIAccountID:            firstNonEmptyEnv("CLOUDFLARE_AI_ACCOUNT_ID", "CLOUDFLARE_ACCOUNT_ID"),
		CloudflareAIBaseURL:              getEnvOrDefault("CLOUDFLARE_AI_BASE_URL", "https://api.cloudflare.com/client/v4/accounts"),
		CloudflareAIModel:                getEnvOrDefault("CLOUDFLARE_AI_MODEL", "@cf/meta/llama-3.3-70b-instruct-fp8-fast"),
		CloudflareAISearchZone:           strings.TrimSpace(os.Getenv("CLOUDFLARE_AI_SEARCH_ZONE")),
		CloudflareAISearchNamespace:      strings.TrimSpace(os.Getenv("CLOUDFLARE_AI_SEARCH_NAMESPACE")),
		CloudflareAISearchInstance:       strings.TrimSpace(os.Getenv("CLOUDFLARE_AI_SEARCH_INSTANCE")),
		CloudflareAISearchAPIToken:       strings.TrimSpace(os.Getenv("CLOUDFLARE_AI_SEARCH_API_TOKEN")),
		CloudflareWorkflowName:           strings.TrimSpace(os.Getenv("CLOUDFLARE_WORKFLOW_NAME")),
		CloudflareWorkflowCallbackSecret: strings.TrimSpace(os.Getenv("CLOUDFLARE_WORKFLOW_CALLBACK_SECRET")),
		NeonRealtimeURL:                  strings.TrimSpace(os.Getenv("NEON_REALTIME_URL")),
		NeonRealtimeSecret:               strings.TrimSpace(os.Getenv("NEON_REALTIME_SECRET")),
		NeonAIGatewayBaseURL:             strings.TrimSpace(os.Getenv("NEON_AI_GATEWAY_BASE_URL")),
		NeonAIGatewayToken:               strings.TrimSpace(os.Getenv("NEON_AI_GATEWAY_TOKEN")),
		NeonAIGatewayModel:               getEnvOrDefault("NEON_AI_GATEWAY_MODEL", "gpt-5-mini"),
		CommandsEnabled:                  parseBoolOrDefault(os.Getenv("SCANDRIX_COMMANDS_ENABLED"), true),
		CommandRegistryShadow:            parseBoolOrDefault(os.Getenv("SCANDRIX_COMMAND_REGISTRY_SHADOW"), true),
		CommandsRateLimitPerUser:         parseIntOrDefault(os.Getenv("SCANDRIX_COMMANDS_RATE_LIMIT_PER_USER"), 30),
		CommandsRememberRequireAdmin:     parseBoolOrDefault(os.Getenv("SCANDRIX_COMMANDS_REMEMBER_REQUIRE_ADMIN"), false),
		RulesAutoDiscover:                parseBoolOrDefault(os.Getenv("SCANDRIX_RULES_AUTO_DISCOVER"), true),
		RulesMaxPerFile:                  parseIntOrDefault(os.Getenv("SCANDRIX_RULES_MAX_PER_FILE"), 25),
		RulesLLMMinConfidence:            parseFloatOrDefault(os.Getenv("SCANDRIX_RULES_LLM_MIN_CONFIDENCE"), 0.75),
		SandboxProvider:                  getEnvOrDefault("SANDBOX_PROVIDER", "auto"),
		SandboxProdFallbackProviders:     normalizeLowerList(mergeEnvKeyLists(os.Getenv("SANDBOX_PROD_FALLBACK_PROVIDERS"))),
		E2BAPIKey:                        getEnvOrDefault("E2B_API_KEY", os.Getenv("API_E2B_KEY")),
		E2BAPIKeys:                       mergeEnvKeyLists(os.Getenv("E2B_API_KEYS"), firstNonEmptyEnv("E2B_API_KEY", "API_E2B_KEY"), os.Getenv("E2B_FALLBACK_API_KEY")),
		E2BPlan:                          strings.ToLower(getEnvOrDefault("E2B_PLAN", "hobby")),
		SandboxMaxConcurrentSlots:        parseIntOrDefault(os.Getenv("SANDBOX_MAX_CONCURRENT_SLOTS"), 0),
		SandboxMaxWorkspaceSlots:         parseIntOrDefault(os.Getenv("SANDBOX_MAX_WORKSPACE_SLOTS"), 5),
		SandboxSlotTTLSec:                parseIntOrDefault(os.Getenv("SANDBOX_SLOT_TTL_SEC"), 1890),
		E2BDomain:                        getEnvOrDefault("E2B_DOMAIN", "e2b.dev"),
		E2BEndpoint:                      getEnvOrDefault("E2B_ENDPOINT", os.Getenv("E2B_API_URL")),
		E2BTemplateID:                    getEnvOrDefault("E2B_TEMPLATE_ID", os.Getenv("API_E2B_TEMPLATE_ID")),
		E2BTemplateStaticID:              getEnvOrDefault("E2B_TEMPLATE_STATIC_ID", getEnvOrDefault("E2B_TEMPLATE_ID", os.Getenv("API_E2B_TEMPLATE_ID"))),
		E2BTemplateTestID:                getEnvOrDefault("E2B_TEMPLATE_TEST_ID", getEnvOrDefault("E2B_TEMPLATE_ID", os.Getenv("API_E2B_TEMPLATE_ID"))),
		E2BTemplateGraphID:               getEnvOrDefault("E2B_TEMPLATE_GRAPH_ID", os.Getenv("API_E2B_TEMPLATE_GRAPH_ID")),
		E2BProxyHost:                     os.Getenv("E2B_PROXY_HOST"),
		E2BProxyPort:                     getEnvOrDefault("E2B_PROXY_PORT", "8388"),
		E2BProxyPassword:                 os.Getenv("E2B_PROXY_PASSWORD"),
		E2BProxyMethod:                   getEnvOrDefault("E2B_PROXY_METHOD", "aes-256-gcm"),
		E2BFallbackAPIKey:                strings.TrimSpace(os.Getenv("E2B_FALLBACK_API_KEY")),
		E2BFallbackProjectID:             strings.TrimSpace(os.Getenv("E2B_FALLBACK_PROJECT_ID")),
		E2BFallbackLegacyProjectID:       strings.TrimSpace(os.Getenv("E2B_FALLBACK_LEGACY_PROJECT_ID")),
		E2BFallbackRegion:                getEnvOrDefault("E2B_FALLBACK_REGION", "us-east-1"),
		E2BFallbackEndpoint:              strings.TrimSpace(os.Getenv("E2B_FALLBACK_ENDPOINT")),
		E2BFallbackTemplateID:            strings.TrimSpace(os.Getenv("E2B_FALLBACK_TEMPLATE_ID")),
		E2BFallbackTemplateStaticID:      strings.TrimSpace(os.Getenv("E2B_FALLBACK_TEMPLATE_STATIC_ID")),
		E2BFallbackTemplateTestID:        strings.TrimSpace(os.Getenv("E2B_FALLBACK_TEMPLATE_TEST_ID")),
		E2BFallbackTemplateGraphID:       strings.TrimSpace(os.Getenv("E2B_FALLBACK_TEMPLATE_GRAPH_ID")),
		CloneEnclaveURL:                  strings.TrimSpace(os.Getenv("CLONE_ENCLAVE_URL")),
		CloneEnclaveSharedSecret:         strings.TrimSpace(os.Getenv("CLONE_ENCLAVE_SHARED_SECRET")),
		VercelToken:                      strings.TrimSpace(os.Getenv("VERCEL_TOKEN")),
		VercelAccountSlug:                strings.TrimSpace(os.Getenv("VERCEL_ACCOUNT_SLUG")),
		VercelProjectID:                  strings.TrimSpace(os.Getenv("VERCEL_PROJECT_ID")),
		VercelTeamID:                     strings.TrimSpace(os.Getenv("VERCEL_TEAM_ID")),
		VercelSandboxEnabled:             getEnvBoolOrDefault("VERCEL_SANDBOX_ENABLED", false),
		VercelSnapshotID:                 strings.TrimSpace(os.Getenv("VERCEL_SANDBOX_SNAPSHOT_ID")),
		VercelSnapshotStaticID:           strings.TrimSpace(os.Getenv("VERCEL_SANDBOX_SNAPSHOT_STATIC_ID")),
		VercelSnapshotTestID:             strings.TrimSpace(os.Getenv("VERCEL_SANDBOX_SNAPSHOT_TEST_ID")),
		VercelSnapshotGraphID:            strings.TrimSpace(os.Getenv("VERCEL_SANDBOX_SNAPSHOT_GRAPH_ID")),
		VercelSandboxVCPUs:               parseIntOrDefault(os.Getenv("VERCEL_SANDBOX_VCPUS"), 0),
		InstaboxAPIKey:                   strings.TrimSpace(os.Getenv("INSTABOX_API_KEY")),
		InstaboxAPIURL:                   strings.TrimSpace(os.Getenv("INSTABOX_API_URL")),
		InstaboxTemplateID:               strings.TrimSpace(os.Getenv("INSTABOX_TEMPLATE_ID")),
		InstaboxTemplateStaticID:         strings.TrimSpace(os.Getenv("INSTABOX_TEMPLATE_STATIC_ID")),
		InstaboxTemplateTestID:           strings.TrimSpace(os.Getenv("INSTABOX_TEMPLATE_TEST_ID")),
		InstaboxTemplateGraphID:          strings.TrimSpace(os.Getenv("INSTABOX_TEMPLATE_GRAPH_ID")),
		InstaboxGuestUser:                strings.TrimSpace(os.Getenv("INSTABOX_GUEST_USER")),
		InstaboxVCPUs:                    parseIntOrDefault(os.Getenv("INSTABOX_VCPUS"), 0),
		InstaboxMemMiB:                   parseIntOrDefault(os.Getenv("INSTABOX_MEM_MIB"), 0),
		SandscaleAPIKey:                  strings.TrimSpace(os.Getenv("SANDSCALE_API_KEY")),
		SandscaleAPIURL:                  strings.TrimSpace(os.Getenv("SANDSCALE_API_URL")),
		SandscaleTemplateID:              strings.TrimSpace(os.Getenv("SANDSCALE_TEMPLATE_ID")),
		SandscaleTemplateStaticID:        strings.TrimSpace(os.Getenv("SANDSCALE_TEMPLATE_STATIC_ID")),
		SandscaleTemplateTestID:          strings.TrimSpace(os.Getenv("SANDSCALE_TEMPLATE_TEST_ID")),
		SandscaleTemplateGraphID:         strings.TrimSpace(os.Getenv("SANDSCALE_TEMPLATE_GRAPH_ID")),
		SandscaleCPUCount:                parseIntOrDefault(os.Getenv("SANDSCALE_CPU_COUNT"), 0),
		SandscaleMemMB:                   parseIntOrDefault(os.Getenv("SANDSCALE_MEM_MB"), 0),
		SandscaleDiskMB:                  parseIntOrDefault(os.Getenv("SANDSCALE_DISK_MB"), 0),
		SandscaleEnvironmentID:           strings.TrimSpace(os.Getenv("SANDSCALE_ENVIRONMENT_ID")),
		AIModelTriage:                    os.Getenv("AI_MODEL_TRIAGE"),
		AIModelLogic:                     os.Getenv("AI_MODEL_LOGIC"),
		AIModelSecurity:                  os.Getenv("AI_MODEL_SECURITY"),
		AIModelThreatModel:               os.Getenv("AI_MODEL_THREAT_MODEL"),
		AIModelArbiter:                   os.Getenv("AI_MODEL_ARBITER"),
		AIModelSynthesizer:               os.Getenv("AI_MODEL_SYNTHESIZER"),
		AIModelDefault:                   getEnvOrDefault("AI_MODEL_DEFAULT", os.Getenv("API_LLM_PROVIDER_MODEL")),
		AIModelFallback:                  os.Getenv("AI_MODEL_FALLBACK"),
		RazorpayKeyID:                    os.Getenv("RAZORPAY_KEY_ID"),
		RazorpayKeySecret:                os.Getenv("RAZORPAY_KEY_SECRET"),
		RazorpayWebhookSecret:            os.Getenv("RAZORPAY_WEBHOOK_SECRET"),
		BillingWebhookSecret:             getBillingWebhookSecret(),
		JiraWebhookSecret:                os.Getenv("JIRA_WEBHOOK_SECRET"),
		LinearWebhookSecret:              os.Getenv("LINEAR_WEBHOOK_SECRET"),
		SlackBotToken:                    os.Getenv("SLACK_BOT_TOKEN"),
		SlackSigningSecret:               getEnvOrDefault("SLACK_SIGNING_SECRET", os.Getenv("SLACK_WEBHOOK_SECRET")),
		TeamsAppID:                       os.Getenv("TEAMS_APP_ID"),
		TeamsAppPassword:                 os.Getenv("TEAMS_APP_PASSWORD"),
		TeamsWebhookSecret:               getEnvOrDefault("TEAMS_WEBHOOK_SECRET", os.Getenv("TEAMS_SIGNING_SECRET")),
		CodeManagementSecret:             os.Getenv("CODE_MANAGEMENT_SECRET"),
		CodeManagementWebhookToken:       os.Getenv("CODE_MANAGEMENT_WEBHOOK_TOKEN"),
		WorkerRole:                       workerRole,
		WorkerHealthPort:                 workerHealthPort,
		WorkerDrainTimeoutMs:             workerDrainTimeoutMs,
		WorkerConcurrency:                workerConcurrency,
	}

	// ═══════════════════════════════════════════════════════════════
	// 4. ENTERPRISE INTEGRITY & SECRET VALIDATION (Fail-fast security rules)
	// ═══════════════════════════════════════════════════════════════

	var validationErrors []string

	if cfg.DatabaseURL == "" && (appEnv == EnvProduction || appEnv == EnvStaging) {
		validationErrors = append(validationErrors, "DATABASE_URL is required (Master Rule 1.6)")
	}

	if appEnv == EnvProduction || appEnv == EnvStaging {
		// Enforce TLS verification/encryption on database connection strings in deployed environments.
		if cfg.DatabaseURL != "" {
			if err := validatePostgresTLSMode("DATABASE_URL", cfg.DatabaseURL); err != nil {
				validationErrors = append(validationErrors, err.Error())
			}
		}
		if cfg.DatabaseDirectURL != "" {
			if err := validatePostgresTLSMode("DIRECT_URL", cfg.DatabaseDirectURL); err != nil {
				validationErrors = append(validationErrors, err.Error())
			}
		}
		// Never silently dial localhost Redis in deployed environments when REDIS_URL is unset.
		if strings.TrimSpace(os.Getenv("REDIS_URL")) == "" {
			cfg.RedisURL = ""
		}
		if strings.TrimSpace(cfg.JWTSecret) == "" && strings.TrimSpace(cfg.JWTPrivateKey) == "" {
			validationErrors = append(validationErrors, "JWT_PRIVATE_KEY (or JWT_SECRET) is required in production and staging (Master Rule 1.1 & 1.6)")
		}
		hasQueueTransport := strings.TrimSpace(cfg.RabbitMQURL) != "" ||
			strings.TrimSpace(cfg.RabbitMQFallbackURL) != "" ||
			strings.TrimSpace(cfg.SQSFallbackQueueURL) != "" ||
			(strings.TrimSpace(cfg.CloudflareAccountID) != "" && strings.TrimSpace(cfg.CloudflareQueueID) != "" && strings.TrimSpace(cfg.CloudflareQueuesToken) != "") ||
			(strings.TrimSpace(cfg.QStashToken) != "" && strings.TrimSpace(cfg.QStashCallbackURL) != "")
		if !hasQueueTransport {
			validationErrors = append(validationErrors, "RABBITMQ_URL (or a configured fallback queue: RABBITMQ_FALLBACK_URL, SQS_FALLBACK_QUEUE_URL, Cloudflare Queues, or QStash) is required in production and staging (Master Rule 1.6)")
		}
		if strings.Contains(cfg.RabbitMQURL, "guest:guest") || strings.Contains(cfg.RabbitMQFallbackURL, "guest:guest") {
			validationErrors = append(validationErrors, "RABBITMQ_URL and RABBITMQ_FALLBACK_URL cannot use default 'guest:guest' credentials in production or staging (Master Rule 1.1 & 1.6)")
		}
		// Artifact storage is deliberately NOT a startup requirement (F-63).
		//
		// Primary storage is AWS S3 / Backblaze B2 / Cloudflare R2 (with zstd compression).
		// Every call site degrades gracefully: NewS3StorageDriver/NewDualRailStorage guards on nil,
		// and upload failures are logged as warnings without crash-looping the API.
		if appEnv == EnvProduction && strings.TrimSpace(cfg.S3Bucket) == "" {
			slog.Warn("Primary S3 artifact storage is not configured: review diff and audit-report " +
				"archival will be skipped. Set S3_BUCKET (and S3/AWS credentials) to enable it. " +
				"No other feature depends on this.")
		}
		// Without SMTP_HOST the mailer returns ErrSMTPNotConfigured for every
		// send, so password reset and email confirmation deliver nothing while
		// appearing to succeed. That locks users out of their accounts, so it
		// is a hard startup failure rather than a warning
		// (AUDIT_REMEDIATION.md F-04).
		if !cfg.HasTransactionalEmailProvider() && !cfg.HasNotificationEmailProvider() {
			validationErrors = append(validationErrors,
				"At least one email provider (RESEND_API_KEY, BREVO_SMTP_*, MAILERSEND_API_KEY, SENDER_API_KEY, SENDPULSE_CLIENT_ID/SECRET, EMAILLABS_APP_KEY/SECRET/SMTP_ACCOUNT, MAILTRAP_API_TOKEN, MAILGUN_API_KEY/DOMAIN, or SMTP_HOST) is required in production and staging")
		}
		if cfg.AnthropicAPIKey == "" && cfg.OpenAIAPIKey == "" && cfg.GeminiAPIKey == "" &&
			cfg.DeepSeekAPIKey == "" && cfg.OpenRouterAPIKey == "" && cfg.BedrockToken == "" && cfg.VertexToken == "" &&
			cfg.VLLMEndpoint == "" && cfg.MistralAPIKey == "" && cfg.GroqAPIKey == "" && cfg.CohereAPIKey == "" {
			validationErrors = append(validationErrors, "At least one AI provider key or local LLM endpoint must be configured in environment variables")
		}
		if appEnv == EnvProduction {
			for _, urlField := range []struct {
				name string
				val  string
			}{
				{name: "APP_BASE_URL", val: cfg.AppBaseURL},
				{name: "API_PUBLIC_URL", val: cfg.APIPublicURL},
			} {
				lower := strings.ToLower(strings.TrimSpace(urlField.val))
				if lower == "" {
					continue
				}
				if strings.HasPrefix(lower, "http://") || strings.Contains(lower, "localhost") || strings.Contains(lower, "127.0.0.1") {
					validationErrors = append(validationErrors,
						fmt.Sprintf("%s must use https:// and must not target localhost or loopback in production (got %q)", urlField.name, urlField.val))
				}
			}
		}
		if firstNonEmptyEnv(
			"INTEGRATION_ENCRYPTION_KEY",
			"KMS_MASTER_KEY",
			"SCANDRIX_MASTER_ENCRYPTION_KEY",
			"DATABASE_ENCRYPTION_KEY",
			"SCANDRIX_ENCRYPTION_KEY",
		) == "" {
			validationErrors = append(validationErrors, "SCANDRIX_ENCRYPTION_KEY or INTEGRATION_ENCRYPTION_KEY (or KMS_MASTER_KEY) is required in production and staging (Master Rule 1.1 & 1.6)")
		}
		if strings.TrimSpace(cfg.GDPRPseudonymSecret) == "" {
			slog.Warn("GDPR_PSEUDONYM_SECRET is unset; GDPR account erasure pseudonymization will fall back to AUDIT_HMAC_SECRET/JWT_SECRET")
		}
	}

	if netguard.IsAirgappedMode() {
		if len(netguard.ParseEgressAllowlist()) == 0 {
			validationErrors = append(validationErrors, "SCANDRIX_EGRESS_ALLOWLIST must specify allowed self-hosted hosts when SCANDRIX_AIRGAPPED_MODE=true")
		}
		for _, ep := range []string{cfg.LocalLLMEndpoint, cfg.VLLMEndpoint, cfg.S3Endpoint} {
			if strings.TrimSpace(ep) != "" {
				if err := netguard.ValidateAirgapURL(ep); err != nil {
					validationErrors = append(validationErrors, err.Error())
				}
			}
		}
	}

	if len(validationErrors) > 0 {
		return nil, errors.New("configuration validation failed:\n - " + strings.Join(validationErrors, "\n - "))
	}

	return cfg, nil
}

// resolveEffectiveEnvString inspects APP_ENV, ENVIRONMENT, SCANDRIX_ENV, and GO_ENV uniformly,
// preferring the highest-privilege environment ("production" > "staging" > first configured value).
func resolveEffectiveEnvString() string {
	candidates := []string{
		strings.ToLower(strings.TrimSpace(os.Getenv("APP_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("ENVIRONMENT"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("SCANDRIX_ENV"))),
		strings.ToLower(strings.TrimSpace(os.Getenv("GO_ENV"))),
	}
	for _, c := range candidates {
		if c == "production" || c == "prod" {
			return "production"
		}
	}
	for _, c := range candidates {
		if c == "staging" || c == "stage" {
			return "staging"
		}
	}
	for _, c := range candidates {
		if c != "" {
			return c
		}
	}
	return "development"
}

// ═══════════════════════════════════════════════════════════════
// 5. TYPE CONVERSION & SANITIZATION HELPERS (Fallback strings & slices)
// ═══════════════════════════════════════════════════════════════

func getEnvOrDefault(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

func validatePostgresTLSMode(name, rawURL string) error {
	sslMode := ""
	trimmed := strings.TrimSpace(rawURL)
	if strings.Contains(trimmed, "://") {
		parsed, err := url.Parse(trimmed)
		if err != nil {
			return fmt.Errorf("%s is not a valid PostgreSQL connection URL", name)
		}
		sslMode = strings.ToLower(strings.TrimSpace(parsed.Query().Get("sslmode")))
	} else {
		for _, field := range strings.Fields(trimmed) {
			if k, v, ok := strings.Cut(field, "="); ok && strings.EqualFold(strings.TrimSpace(k), "sslmode") {
				sslMode = strings.ToLower(strings.Trim(strings.TrimSpace(v), `'"`))
				break
			}
		}
	}
	switch sslMode {
	case "require", "verify-ca", "verify-full":
		return nil
	case "disable", "allow", "prefer":
		return fmt.Errorf("%s must not use sslmode=%s in production or staging (require verify-full, verify-ca, or require)", name, sslMode)
	default:
		return fmt.Errorf("%s must explicitly specify sslmode=require, verify-ca, or verify-full in production or staging", name)
	}
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if val := strings.TrimSpace(os.Getenv(k)); val != "" {
			return val
		}
	}
	return ""
}

func resolveWebhookPublicURL() string {
	if raw := firstNonEmptyEnv("WEBHOOK_PUBLIC_URL", "API_WEBHOOK_PUBLIC_URL"); raw != "" {
		return raw
	}
	if ghWebhook := strings.TrimSpace(os.Getenv("API_GITHUB_CODE_MANAGEMENT_WEBHOOK")); strings.HasPrefix(strings.ToLower(ghWebhook), "https://") {
		return ghWebhook
	}
	return ""
}

func getBillingWebhookSecret() string {
	if val := os.Getenv("API_BILLING_WEBHOOK_SECRET"); val != "" {
		return val
	}
	if val := os.Getenv("BILLING_WEBHOOK_SECRET"); val != "" {
		return val
	}
	return os.Getenv("RAZORPAY_WEBHOOK_SECRET")
}

func oauthRedirectOrDefault(explicit, apiPublicURL, provider string) string {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed
	}
	if base := strings.TrimRight(strings.TrimSpace(apiPublicURL), "/"); base != "" {
		return base + "/api/v1/auth/oauth/" + provider + "/callback"
	}
	return ""
}

func parseCommaSeparated(val string) []string {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return nil
	}
	var res []string
	for _, part := range strings.Split(trimmed, ",") {
		if p := strings.TrimSpace(part); p != "" {
			res = append(res, p)
		}
	}
	return res
}

func normalizeLowerList(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, raw := range items {
		v := strings.ToLower(strings.TrimSpace(raw))
		if v == "" {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

func mergeEnvKeyLists(values ...string) []string {
	var res []string
	seen := make(map[string]struct{})
	for _, raw := range values {
		for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r' || r == ';'
		}) {
			k := strings.TrimSpace(strings.Trim(strings.TrimSpace(part), `"'`))
			if k == "" {
				continue
			}
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			res = append(res, k)
		}
	}
	return res
}

func getEnvBoolOrDefault(key string, fallback bool) bool {
	return parseBoolOrDefault(os.Getenv(key), fallback)
}

func parseBoolOrDefault(raw string, fallback bool) bool {
	val := strings.TrimSpace(raw)
	if val == "" {
		return fallback
	}
	return strings.EqualFold(val, "true") || val == "1"
}

func parseIntOrDefault(raw string, fallback int) int {
	val := strings.TrimSpace(raw)
	if val == "" {
		return fallback
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		return fallback
	}
	return n
}

func parseFloatOrDefault(raw string, fallback float64) float64 {
	val := strings.TrimSpace(raw)
	if val == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(val, 64)
	if err != nil {
		return fallback
	}
	return f
}

// LoadPEMFromEnvOrFile reads a PEM credential directly from envKey (with
// escaped newline normalization) or from the file path in filePathKey.
func LoadPEMFromEnvOrFile(envKey, filePathKey string) string {
	if raw := strings.TrimSpace(os.Getenv(envKey)); raw != "" {
		raw = strings.Trim(raw, `"'`)
		raw = strings.ReplaceAll(raw, `\r\n`, "\n")
		raw = strings.ReplaceAll(raw, `\n`, "\n")
		return raw
	}
	if p := strings.TrimSpace(os.Getenv(filePathKey)); p != "" {
		clean := filepath.Clean(p)
		for _, seg := range strings.Split(filepath.ToSlash(clean), "/") {
			if seg == ".." {
				return ""
			}
		}
		b, err := os.ReadFile(clean) // #nosec G703 -- filePathKey is an explicit operator-configured PEM file path validated against '..' traversal
		if err == nil {
			return strings.TrimSpace(string(b))
		}
	}
	return ""
}

// HasTransactionalEmailProvider reports whether an auth/account transactional email rail
// (Resend REST/SMTP, Brevo SMTP fallback, or generic custom SMTP) is configured.
func (c *Config) HasTransactionalEmailProvider() bool {
	if c == nil {
		return false
	}
	return strings.TrimSpace(c.SMTPHost) != "" ||
		strings.TrimSpace(c.ResendAPIKey) != "" ||
		(strings.TrimSpace(c.BrevoSMTPHost) != "" &&
			strings.TrimSpace(c.BrevoSMTPUsername) != "" &&
			strings.TrimSpace(c.BrevoSMTPPassword) != "")
}

// HasNotificationEmailProvider reports whether at least one of ScanDrix's 6 ordered
// PR review email delivery providers (MailerSend, Sender, SendPulse, EmailLabs, Mailtrap, Mailgun)
// has valid credentials configured.
func (c *Config) HasNotificationEmailProvider() bool {
	if c == nil {
		return false
	}
	return strings.TrimSpace(c.MailerSendAPIKey) != "" ||
		strings.TrimSpace(c.SenderAPIKey) != "" ||
		(strings.TrimSpace(c.SendPulseClientID) != "" && strings.TrimSpace(c.SendPulseClientSecret) != "") ||
		(strings.TrimSpace(c.EmailLabsAppKey) != "" && strings.TrimSpace(c.EmailLabsSecretKey) != "" && strings.TrimSpace(c.EmailLabsSMTPAccount) != "") ||
		strings.TrimSpace(c.MailtrapAPIToken) != "" ||
		(strings.TrimSpace(c.MailgunAPIKey) != "" && strings.TrimSpace(c.MailgunDomain) != "")
}
