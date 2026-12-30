package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/scandrix/backend/internal/api"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/auth/oauth"
	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/llm"
	platformgithub "github.com/scandrix/backend/internal/platform/github"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/storage"
)

func firstNonEmptyDevEnv(keys ...string) string {
	for _, k := range keys {
		if val := strings.TrimSpace(os.Getenv(k)); val != "" {
			return val
		}
	}
	return ""
}

func main() {
	_ = godotenv.Load(".env")
	_ = godotenv.Load("../.env")

	for _, envKey := range []string{"APP_ENV", "ENVIRONMENT", "SCANDRIX_ENV", "GO_ENV"} {
		val := strings.ToLower(strings.TrimSpace(os.Getenv(envKey)))
		if val == "production" || val == "prod" || val == "staging" || val == "stage" {
			slog.Error("Refusing to run devserver in production/staging environment", "env_key", envKey, "value", val)
			os.Exit(1)
		}
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	port := 8080
	if rawPort := firstNonEmptyDevEnv("PORT", "API_PORT"); rawPort != "" {
		if parsed, err := strconv.Atoi(rawPort); err == nil && parsed > 0 {
			port = parsed
		}
	}
	slog.Info("Starting ScanDrix Local Verification API Server", "port", port)

	jwtSecret := firstNonEmptyDevEnv("JWT_SECRET", "API_JWT_SECRET")
	appBaseURL := strings.TrimRight(firstNonEmptyDevEnv("APP_BASE_URL"), "/")
	if appBaseURL == "" {
		appBaseURL = "http://localhost:3001"
	}

	authService, authErr := auth.NewAuthenticatorWithConfig(auth.AuthenticatorConfig{
		JWTSecret:          jwtSecret,
		PrivateKeyPEMOrRaw: os.Getenv("JWT_PRIVATE_KEY"),
		KeyID:              os.Getenv("JWT_KEY_ID"),
		PublicKeysRaw:      os.Getenv("JWT_PUBLIC_KEYS"),
		AllowLegacyHS256:   strings.EqualFold(strings.TrimSpace(os.Getenv("JWT_ALLOW_LEGACY_HS256")), "true"),
	})
	if authErr != nil {
		slog.Error("Invalid JWT signing configuration", "error", authErr)
		os.Exit(1)
	}
	streamHub := review.NewStreamHub()
	evaluator, _ := rules.NewEvaluator(rules.DefaultCatalog())
	artifactClient := storage.NewDualRailStorage(nil, nil)
	aiGateway := llm.NewGateway("", "", "", "")
	orchestrator := review.NewOrchestrator(nil, aiGateway, artifactClient, evaluator)
	orchestrator.SetSkillsDir(review.ResolveDefaultSkillsDir())
	orchestrator.SetAgentRunnerFactory(review.NewSlotAgentRunnerFactory(aiGateway))

	githubAppID := firstNonEmptyDevEnv("GITHUB_APP_ID")
	githubAppPEM := config.LoadPEMFromEnvOrFile("GITHUB_APP_PRIVATE_KEY", "GITHUB_APP_PRIVATE_KEY_PATH")
	ghTokenRotator, rotErr := platformgithub.InitAppTokenRotator(githubAppID, githubAppPEM)
	if rotErr != nil {
		slog.Warn("Failed initializing GitHub App token rotator in devserver", "error", rotErr)
	} else if ghTokenRotator != nil {
		orchestrator.SetTokenRotator(ghTokenRotator)
		slog.Info("GitHub App token rotator initialized in devserver", "app_id", githubAppID)
	}

	apiPublicURL := strings.TrimRight(firstNonEmptyDevEnv("API_PUBLIC_URL", "API_URL"), "/")
	if apiPublicURL == "" {
		apiPublicURL = fmt.Sprintf("http://localhost:%d", port)
	}
	devRedirect := func(explicit, provider string) string {
		if explicit != "" {
			return explicit
		}
		return apiPublicURL + "/api/v1/auth/oauth/" + provider + "/callback"
	}

	oauthService := oauth.NewOAuthService(
		oauth.ProviderConfig{
			ClientID:     firstNonEmptyDevEnv("GITHUB_OAUTH_CLIENT_ID"),
			ClientSecret: firstNonEmptyDevEnv("GITHUB_OAUTH_CLIENT_SECRET"),
			RedirectURI:  devRedirect(firstNonEmptyDevEnv("GITHUB_OAUTH_REDIRECT_URI"), "github"),
		},
		oauth.ProviderConfig{
			ClientID:     firstNonEmptyDevEnv("GITLAB_OAUTH_CLIENT_ID", "GLOBAL_GITLAB_CLIENT_ID"),
			ClientSecret: firstNonEmptyDevEnv("GITLAB_OAUTH_CLIENT_SECRET", "GLOBAL_GITLAB_CLIENT_SECRET"),
			RedirectURI:  devRedirect(firstNonEmptyDevEnv("GITLAB_OAUTH_REDIRECT_URI", "GLOBAL_GITLAB_REDIRECT_URL"), "gitlab"),
		},
		oauth.ProviderConfig{
			ClientID:     firstNonEmptyDevEnv("BITBUCKET_OAUTH_CLIENT_ID"),
			ClientSecret: firstNonEmptyDevEnv("BITBUCKET_OAUTH_CLIENT_SECRET"),
			RedirectURI:  devRedirect(firstNonEmptyDevEnv("BITBUCKET_OAUTH_REDIRECT_URI"), "bitbucket"),
		},
	).WithGoogle(oauth.ProviderConfig{
		ClientID:     firstNonEmptyDevEnv("GOOGLE_OAUTH_CLIENT_ID", "API_GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_ID"),
		ClientSecret: firstNonEmptyDevEnv("GOOGLE_OAUTH_CLIENT_SECRET", "API_GOOGLE_CLIENT_SECRET", "GOOGLE_CLIENT_SECRET"),
		RedirectURI:  devRedirect(firstNonEmptyDevEnv("GOOGLE_OAUTH_REDIRECT_URI", "API_GOOGLE_REDIRECT_URI"), "google"),
	})
	mockMailer := mailer.NewNoopSender()

	webhookPublicURL := firstNonEmptyDevEnv("WEBHOOK_PUBLIC_URL", "API_WEBHOOK_PUBLIC_URL")

	router := api.BuildRouter(api.RouterConfig{
		Repo:                     nil,
		AuthService:              authService,
		Orchestrator:             orchestrator,
		StreamHub:                streamHub,
		Evaluator:                evaluator,
		SCIMService:              nil,
		OAuthService:             oauthService,
		Mailer:                   mockMailer,
		AppBaseURL:               appBaseURL,
		JWTSecret:                jwtSecret,
		GitHubTokenRotator:       ghTokenRotator,
		GitHubAppClientID:        firstNonEmptyDevEnv("GITHUB_APP_CLIENT_ID"),
		GitHubAppClientSecret:    firstNonEmptyDevEnv("GITHUB_APP_CLIENT_SECRET"),
		WebhookPublicURL:         webhookPublicURL,
		GitHubWebhookSecret:      firstNonEmptyDevEnv("GITHUB_WEBHOOK_SECRET"),
	})

	server := &http.Server{
		Addr:         fmt.Sprintf(":%d", port),
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
	}

	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		slog.Error("Server error", "error", err)
	}
}
