package config

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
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

	// Database & Supabase Dual-Rail Connection Strings
	DatabaseURL       string
	SupabasePoolerURL string
	SupabaseDirectURL string

	// Message Queue
	RabbitMQURL string

	// Cache & Redis
	RedisURL string

	// AWS S3 / Cloudflare R2 Primary Artifact Storage (with zstd compression)
	S3Endpoint        string
	S3Region          string
	S3Bucket          string
	S3AccessKeyID     string
	S3SecretAccessKey string
	S3ForcePathStyle  bool

	// Appwrite Platform & Storage (Deprecated: superseded by S3StorageDriver)
	AppwriteEndpoint  string
	AppwriteProjectID string
	AppwriteAPIKey    string

	// Supabase Platform & Storage Fallback
	SupabaseURL           string
	SupabaseServiceKey    string
	SupabaseStorageBucket string

	// Security & Auth Secrets
	JWTSecret                string
	JWTPrivateKey            string
	JWTPublicKeys            string
	JWTKeyID                 string
	JWTAllowLegacyHS256      bool
	Experimental             ExperimentalFlags
	KMSMasterKey             string
	SCIMBearerToken          string
	HelpdeskJWTPrivateKeyPEM string
	AirGapped                bool
	AirGapAllowedHosts       []string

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

	// Transactional Email / SMTP Configuration
	SMTPHost     string
	SMTPPort     int
	SMTPUsername string
	SMTPPassword string
	SMTPFrom     string

	// Brevo Fallback Email Configuration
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
	AnthropicAPIKey  string
	OpenAIAPIKey     string
	OpenAIBaseURL    string
	GeminiAPIKey     string
	DeepSeekAPIKey   string
	OpenRouterAPIKey string
	BedrockToken     string
	BedrockRegion    string
	VertexToken      string
	VertexProject    string
	VertexLocation   string
	VLLMEndpoint     string
	LocalLLMEndpoint string
	MoonshotAPIKey   string
	AlibabaAPIKey    string
	MiniMaxAPIKey    string
	XAIAPIKey        string
	MistralAPIKey    string
	NovitaAPIKey     string
	GroqAPIKey       string
	CohereAPIKey     string

	// Ephemeral Sandbox Execution
	SandboxProvider          string
	E2BAPIKey                string
	E2BDomain                string
	E2BEndpoint              string
	E2BTemplateID            string
	E2BTemplateGraphID       string
	E2BProxyHost             string
	E2BProxyPort             string
	E2BProxyPassword         string
	E2BProxyMethod           string
	ProofOfFixSandboxEnabled bool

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

// Load reads and validates configuration from environment variables and local .env files.
// In accordance with Master Rule 1.6, it fails fast if critical variables are missing.
func Load() (*Config, error) {
	// Cascade: .env.local (per-dev overrides) wins, .env provides team baseline defaults.
	_ = godotenv.Load(".env.local")
	_ = godotenv.Load(".env")
	_ = godotenv.Load("../.env.local")
	_ = godotenv.Load("../.env")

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
	resendKey := strings.TrimSpace(os.Getenv("RESEND_API_KEY"))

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

	supabasePoolerURL := os.Getenv("SUPABASE_POOLER_URL")
	supabaseDirectURL := firstNonEmptyEnv("SUPABASE_DIRECT_URL", "MIGRATION_DATABASE_URL", "DIRECT_URL")

	dbURL := supabasePoolerURL
	if dbURL == "" {
		dbURL = os.Getenv("DATABASE_URL")
	}
	if dbURL == "" {
		dbURL = os.Getenv("SUPABASE_DATABASE_URL")
	}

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

	cfg := &Config{
		Environment:                appEnv,
		APIPort:                    apiPort,
		WebhooksPort:               webhooksPort,
		DatabaseURL:                dbURL,
		SupabasePoolerURL:          supabasePoolerURL,
		SupabaseDirectURL:          supabaseDirectURL,
		RabbitMQURL:                rmqURL,
		RedisURL:                   getEnvOrDefault("REDIS_URL", "redis://localhost:6379"),
		S3Endpoint:                 getEnvOrDefault("S3_ENDPOINT", os.Getenv("AWS_S3_ENDPOINT")),
		S3Region:                   getEnvOrDefault("S3_REGION", getEnvOrDefault("AWS_REGION", "ap-south-1")),
		S3Bucket:                   getEnvOrDefault("S3_BUCKET", getEnvOrDefault("AWS_S3_BUCKET", "scandrix-artifacts")),
		S3AccessKeyID:              getEnvOrDefault("AWS_ACCESS_KEY_ID", os.Getenv("S3_ACCESS_KEY_ID")),
		S3SecretAccessKey:          getEnvOrDefault("AWS_SECRET_ACCESS_KEY", os.Getenv("S3_SECRET_ACCESS_KEY")),
		S3ForcePathStyle:           getEnvBoolOrDefault("S3_FORCE_PATH_STYLE", os.Getenv("S3_ENDPOINT") != ""),
		AppwriteEndpoint:           getEnvOrDefault("APPWRITE_ENDPOINT", "https://sgp.cloud.appwrite.io/v1"),
		AppwriteProjectID:          os.Getenv("APPWRITE_PROJECT_ID"),
		AppwriteAPIKey:             os.Getenv("APPWRITE_API_KEY"),
		SupabaseURL:                os.Getenv("SUPABASE_URL"),
		SupabaseServiceKey:         firstNonEmptyEnv("SUPABASE_SERVICE_ROLE_KEY", "SUPABASE_SECRET_KEY"),
		SupabaseStorageBucket:      getEnvOrDefault("SUPABASE_STORAGE_BUCKET", "scandrix-artifacts"),
		GitHubToken:                os.Getenv("GITHUB_TOKEN"),
		GitLabToken:                os.Getenv("GITLAB_TOKEN"),
		GitHubWebhookSecret:        os.Getenv("GITHUB_WEBHOOK_SECRET"),
		GitLabWebhookSecret:        os.Getenv("GITLAB_WEBHOOK_SECRET"),
		BitbucketUsername:          os.Getenv("BITBUCKET_USERNAME"),
		BitbucketPassword:          os.Getenv("BITBUCKET_PASSWORD"),
		BitbucketWebhookSecret:     os.Getenv("BITBUCKET_WEBHOOK_SECRET"),
		AzureDevOpsPAT:             os.Getenv("AZURE_DEVOPS_PAT"),
		AzureDevOpsWebhookSecret:   os.Getenv("AZURE_DEVOPS_WEBHOOK_SECRET"),
		ForgejoToken:               os.Getenv("FORGEJO_TOKEN"),
		ForgejoWebhookSecret:       os.Getenv("FORGEJO_WEBHOOK_SECRET"),
		ForgejoBaseURL:             getEnvOrDefault("FORGEJO_BASE_URL", "https://codeberg.org"),
		JWTSecret:                  os.Getenv("JWT_SECRET"),
		JWTPrivateKey:              LoadPEMFromEnvOrFile("JWT_PRIVATE_KEY", "JWT_PRIVATE_KEY_PATH"),
		JWTPublicKeys:              strings.TrimSpace(os.Getenv("JWT_PUBLIC_KEYS")),
		JWTKeyID:                   strings.TrimSpace(os.Getenv("JWT_KEY_ID")),
		JWTAllowLegacyHS256:        getEnvBoolOrDefault("JWT_ALLOW_LEGACY_HS256", false),
		Experimental:               LoadExperimentalFlags(),
		KMSMasterKey:               os.Getenv("KMS_MASTER_KEY"),
		SCIMBearerToken:            os.Getenv("SCIM_BEARER_TOKEN"),
		HelpdeskJWTPrivateKeyPEM:   os.Getenv("HELPDESK_JWT_PRIVATE_KEY_PEM"),
		AirGapped:                  os.Getenv("AIR_GAPPED") == "true",
		AirGapAllowedHosts:         parseCommaSeparated(getEnvOrDefault("AIRGAP_ALLOWED_HOSTS", "localhost,127.0.0.1,::1")),
		AppBaseURL:                 getEnvOrDefault("APP_BASE_URL", "http://localhost:3001"),
		APIPublicURL:               firstNonEmptyEnv("API_PUBLIC_URL", "API_URL"),
		GitHubAppID:                strings.TrimSpace(os.Getenv("GITHUB_APP_ID")),
		GitHubAppSlug:              strings.TrimSpace(os.Getenv("GITHUB_APP_SLUG")),
		GitHubAppClientID:          strings.TrimSpace(os.Getenv("GITHUB_APP_CLIENT_ID")),
		GitHubAppClientSecret:      strings.TrimSpace(os.Getenv("GITHUB_APP_CLIENT_SECRET")),
		GitHubAppPrivateKey:        LoadPEMFromEnvOrFile("GITHUB_APP_PRIVATE_KEY", "GITHUB_APP_PRIVATE_KEY_PATH"),
		WebhookPublicURL:           resolveWebhookPublicURL(),
		GitHubOAuthClientID:        os.Getenv("GITHUB_OAUTH_CLIENT_ID"),
		GitHubOAuthClientSecret:    os.Getenv("GITHUB_OAUTH_CLIENT_SECRET"),
		GitLabOAuthClientID:        os.Getenv("GITLAB_OAUTH_CLIENT_ID"),
		GitLabOAuthClientSecret:    os.Getenv("GITLAB_OAUTH_CLIENT_SECRET"),
		BitbucketOAuthClientID:     os.Getenv("BITBUCKET_OAUTH_CLIENT_ID"),
		BitbucketOAuthClientSecret: os.Getenv("BITBUCKET_OAUTH_CLIENT_SECRET"),
		GoogleOAuthClientID:        firstNonEmptyEnv("GOOGLE_OAUTH_CLIENT_ID", "API_GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_ID"),
		GoogleOAuthClientSecret:    firstNonEmptyEnv("GOOGLE_OAUTH_CLIENT_SECRET", "API_GOOGLE_CLIENT_SECRET", "GOOGLE_CLIENT_SECRET"),
		GitHubOAuthRedirectURI:     os.Getenv("GITHUB_OAUTH_REDIRECT_URI"),
		GitLabOAuthRedirectURI:     getEnvOrDefault("GITLAB_OAUTH_REDIRECT_URI", os.Getenv("GLOBAL_GITLAB_REDIRECT_URL")),
		BitbucketOAuthRedirectURI:  os.Getenv("BITBUCKET_OAUTH_REDIRECT_URI"),
		GoogleOAuthRedirectURI:     firstNonEmptyEnv("GOOGLE_OAUTH_REDIRECT_URI", "API_GOOGLE_REDIRECT_URI"),
		SMTPHost:                   smtpHost,
		SMTPPort:                   smtpPort,
		SMTPUsername:               smtpUser,
		SMTPPassword:               smtpPass,
		SMTPFrom:                   getEnvOrDefault("SMTP_FROM", "no-reply@scandrix.dev"),
		BrevoAPIKey:                brevoKey,
		BrevoSMTPHost:              brevoHost,
		BrevoSMTPPort:              brevoPort,
		BrevoSMTPUsername:          brevoUser,
		BrevoSMTPPassword:          brevoPass,
		BrevoSMTPFrom:              brevoFrom,
		RequireEmailVerification:   requireEmailVerification,
		BlockedEmailDomains:        parseCommaSeparated(os.Getenv("BLOCKED_EMAIL_DOMAINS")),
		TurnstileSecretKey:         os.Getenv("TURNSTILE_SECRET_KEY"),
		AnthropicAPIKey:            getEnvOrDefault("ANTHROPIC_API_KEY", os.Getenv("API_ANTHROPIC_API_KEY")),
		OpenAIAPIKey:               getEnvOrDefault("OPENAI_API_KEY", os.Getenv("API_OPEN_AI_API_KEY")),
		OpenAIBaseURL:              getEnvOrDefault("OPENAI_BASE_URL", getEnvOrDefault("API_OPENAI_FORCE_BASE_URL", "https://api.openai.com/v1")),
		GeminiAPIKey:               getEnvOrDefault("GEMINI_API_KEY", os.Getenv("API_GOOGLE_AI_API_KEY")),
		DeepSeekAPIKey:             getEnvOrDefault("DEEPSEEK_API_KEY", os.Getenv("API_DEEPSEEK_API_KEY")),
		OpenRouterAPIKey:           getEnvOrDefault("OPENROUTER_API_KEY", os.Getenv("API_OPEN_ROUTER_API_KEY")),
		BedrockToken:               os.Getenv("BEDROCK_BEARER_TOKEN"),
		BedrockRegion:              getEnvOrDefault("BEDROCK_REGION", "us-east-1"),
		VertexToken:                os.Getenv("VERTEX_ACCESS_TOKEN"),
		VertexProject:              os.Getenv("VERTEX_PROJECT_ID"),
		VertexLocation:             getEnvOrDefault("VERTEX_LOCATION", "us-central1"),
		VLLMEndpoint:               getEnvOrDefault("VLLM_ENDPOINT", "http://localhost:8000"),
		LocalLLMEndpoint:           os.Getenv("VLLM_ENDPOINT"),
		MoonshotAPIKey:             getEnvOrDefault("MOONSHOT_API_KEY", os.Getenv("API_MOONSHOT_API_KEY")),
		AlibabaAPIKey:              os.Getenv("ALIBABA_API_KEY"),
		MiniMaxAPIKey:              os.Getenv("MINIMAX_API_KEY"),
		XAIAPIKey:                  os.Getenv("XAI_API_KEY"),
		MistralAPIKey:              getEnvOrDefault("MISTRAL_API_KEY", os.Getenv("API_MISTRAL_API_KEY")),
		NovitaAPIKey:               getEnvOrDefault("NOVITA_API_KEY", os.Getenv("API_NOVITA_AI_API_KEY")),
		GroqAPIKey:                 getEnvOrDefault("GROQ_API_KEY", os.Getenv("API_GROQ_API_KEY")),
		CohereAPIKey:               getEnvOrDefault("COHERE_API_KEY", os.Getenv("API_COHERE_API_KEY")),
		SandboxProvider:            getEnvOrDefault("SANDBOX_PROVIDER", "auto"),
		E2BAPIKey:                  getEnvOrDefault("E2B_API_KEY", os.Getenv("API_E2B_KEY")),
		E2BDomain:                  getEnvOrDefault("E2B_DOMAIN", "e2b.dev"),
		E2BEndpoint:                getEnvOrDefault("E2B_ENDPOINT", os.Getenv("E2B_API_URL")),
		E2BTemplateID:              getEnvOrDefault("E2B_TEMPLATE_ID", os.Getenv("API_E2B_TEMPLATE_ID")),
		E2BTemplateGraphID:         getEnvOrDefault("E2B_TEMPLATE_GRAPH_ID", os.Getenv("API_E2B_TEMPLATE_GRAPH_ID")),
		E2BProxyHost:               os.Getenv("E2B_PROXY_HOST"),
		E2BProxyPort:               getEnvOrDefault("E2B_PROXY_PORT", "8388"),
		E2BProxyPassword:           os.Getenv("E2B_PROXY_PASSWORD"),
		E2BProxyMethod:             getEnvOrDefault("E2B_PROXY_METHOD", "aes-256-gcm"),
		AIModelTriage:              os.Getenv("AI_MODEL_TRIAGE"),
		AIModelLogic:               os.Getenv("AI_MODEL_LOGIC"),
		AIModelSecurity:            os.Getenv("AI_MODEL_SECURITY"),
		AIModelThreatModel:         os.Getenv("AI_MODEL_THREAT_MODEL"),
		AIModelArbiter:             os.Getenv("AI_MODEL_ARBITER"),
		AIModelSynthesizer:         os.Getenv("AI_MODEL_SYNTHESIZER"),
		AIModelDefault:             getEnvOrDefault("AI_MODEL_DEFAULT", os.Getenv("API_LLM_PROVIDER_MODEL")),
		AIModelFallback:            os.Getenv("AI_MODEL_FALLBACK"),
		RazorpayKeyID:              os.Getenv("RAZORPAY_KEY_ID"),
		RazorpayKeySecret:          os.Getenv("RAZORPAY_KEY_SECRET"),
		RazorpayWebhookSecret:      os.Getenv("RAZORPAY_WEBHOOK_SECRET"),
		BillingWebhookSecret:       getBillingWebhookSecret(),
		JiraWebhookSecret:          os.Getenv("JIRA_WEBHOOK_SECRET"),
		LinearWebhookSecret:        os.Getenv("LINEAR_WEBHOOK_SECRET"),
		SlackBotToken:              os.Getenv("SLACK_BOT_TOKEN"),
		SlackSigningSecret:         getEnvOrDefault("SLACK_SIGNING_SECRET", os.Getenv("SLACK_WEBHOOK_SECRET")),
		TeamsAppID:                 os.Getenv("TEAMS_APP_ID"),
		TeamsAppPassword:           os.Getenv("TEAMS_APP_PASSWORD"),
		TeamsWebhookSecret:         getEnvOrDefault("TEAMS_WEBHOOK_SECRET", os.Getenv("TEAMS_SIGNING_SECRET")),
		CodeManagementSecret:       os.Getenv("CODE_MANAGEMENT_SECRET"),
		CodeManagementWebhookToken: os.Getenv("CODE_MANAGEMENT_WEBHOOK_TOKEN"),
		WorkerRole:                 workerRole,
		WorkerHealthPort:           workerHealthPort,
		WorkerDrainTimeoutMs:       workerDrainTimeoutMs,
		WorkerConcurrency:          workerConcurrency,
	}

	// ═══════════════════════════════════════════════════════════════
	// 4. ENTERPRISE INTEGRITY & SECRET VALIDATION (Fail-fast security rules)
	// ═══════════════════════════════════════════════════════════════

	var validationErrors []string

	if cfg.DatabaseURL == "" && appEnv == EnvProduction {
		validationErrors = append(validationErrors, "DATABASE_URL is required (Master Rule 1.6)")
	}

	if appEnv == EnvProduction || appEnv == EnvStaging {
		// Never silently dial localhost Redis in deployed environments when REDIS_URL is unset.
		if strings.TrimSpace(os.Getenv("REDIS_URL")) == "" {
			cfg.RedisURL = ""
		}
		if strings.TrimSpace(cfg.JWTSecret) == "" && strings.TrimSpace(cfg.JWTPrivateKey) == "" {
			validationErrors = append(validationErrors, "JWT_PRIVATE_KEY (or JWT_SECRET) is required in production and staging (Master Rule 1.1 & 1.6)")
		}
		if strings.TrimSpace(cfg.RabbitMQURL) == "" {
			validationErrors = append(validationErrors, "RABBITMQ_URL is required in production and staging (Master Rule 1.6)")
		} else if strings.Contains(cfg.RabbitMQURL, "guest:guest") {
			validationErrors = append(validationErrors, "RABBITMQ_URL cannot use default 'guest:guest' credentials in production or staging (Master Rule 1.1 & 1.6)")
		}
		// Artifact storage is deliberately NOT a startup requirement (F-63).
		//
		// Primary storage is AWS S3 / Cloudflare R2 (with zstd compression),
		// with dual-rail fallback support to Supabase. Every call site degrades
		// gracefully: NewS3StorageDriver/NewDualRailStorage guards on nil,
		// and upload failures are logged as warnings without crash-looping the API.
		if appEnv == EnvProduction && strings.TrimSpace(cfg.S3Bucket) == "" && (cfg.AppwriteProjectID == "" || cfg.AppwriteAPIKey == "") {
			slog.Warn("Primary S3 artifact storage is not configured: review diff and audit-report " +
				"archival will be skipped. Set S3_BUCKET (and AWS credentials) to enable it. " +
				"No other feature depends on this.")
		}
		// Without SMTP_HOST the mailer returns ErrSMTPNotConfigured for every
		// send, so password reset and email confirmation deliver nothing while
		// appearing to succeed. That locks users out of their accounts, so it
		// is a hard startup failure rather than a warning
		// (AUDIT_REMEDIATION.md F-04).
		if strings.TrimSpace(cfg.SMTPHost) == "" {
			validationErrors = append(validationErrors,
				"SMTP_HOST is required in production and staging; without it all transactional email (password reset, email confirmation, billing) is silently discarded")
		}
		if cfg.AnthropicAPIKey == "" && cfg.OpenAIAPIKey == "" && cfg.GeminiAPIKey == "" &&
			cfg.DeepSeekAPIKey == "" && cfg.OpenRouterAPIKey == "" && cfg.BedrockToken == "" && cfg.VertexToken == "" &&
			cfg.VLLMEndpoint == "" && cfg.MistralAPIKey == "" && cfg.GroqAPIKey == "" && cfg.CohereAPIKey == "" {
			validationErrors = append(validationErrors, "At least one AI provider key or local LLM endpoint must be configured in environment variables")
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

func getEnvBoolOrDefault(key string, fallback bool) bool {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	return strings.EqualFold(val, "true") || val == "1"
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
