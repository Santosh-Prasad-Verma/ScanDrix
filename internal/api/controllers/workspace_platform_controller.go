package controllers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/billing/ledger"
	"github.com/scandrix/backend/internal/billing/stripe"
	"github.com/scandrix/backend/internal/database"
	"github.com/scandrix/backend/internal/platform/domain/commands"
	"github.com/scandrix/backend/internal/review"
	"github.com/scandrix/backend/internal/review/configengine"
	"github.com/scandrix/backend/internal/review/docdiscovery"
	"github.com/scandrix/backend/internal/review/gates"
	"github.com/scandrix/backend/internal/review/verifier"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/sandbox/environments"
	"github.com/scandrix/backend/pkg/models"
)

// WorkspacePlatformController exposes HTTP routes for workspace configuration, knowledge bases,
// cross-repo guidelines, Stripe billing, credit ledger operations, and coding environments.
type WorkspacePlatformController struct {
	db                    *database.Client
	configStore           *configengine.PostgresConfigStore
	knowledgeStore        *docdiscovery.PostgresKnowledgeRepoStore
	guidelineSvc          *rules.CrossRepoGuidelineService
	ledgerSvc             *ledger.Service
	stripeClient          *stripe.Client
	stripeWebhookSecret   string
	stripeCatalog         map[string]stripe.PriceSpec
	appBaseURL            string
	stripeEvtMu           sync.Mutex
	processedStripeEvents map[string]bool
}

// NewWorkspacePlatformController initializes the workspace platform controller from DB & env-backed clients.
func NewWorkspacePlatformController(repo *database.Repository) *WorkspacePlatformController {
	var dbClient *database.Client
	if repo != nil {
		dbClient = repo.Client()
	}
	var cfgStore *configengine.PostgresConfigStore
	var kbStore *docdiscovery.PostgresKnowledgeRepoStore
	var gSvc *rules.CrossRepoGuidelineService
	var ledgerSvc *ledger.Service
	if dbClient != nil {
		cfgStore = configengine.NewPostgresConfigStore(dbClient)
		kbStore = docdiscovery.NewPostgresKnowledgeRepoStore(dbClient)
		gSvc = rules.NewCrossRepoGuidelineService(nil, nil, rules.NewPostgresGuidelinePreferenceStore(dbClient))
		ledgerSvc = ledger.NewService(ledger.NewPostgresLedgerStore(dbClient), ledger.NewOutboxNotifier(dbClient))
	}
	appBase := strings.TrimSpace(os.Getenv("APP_BASE_URL"))
	if appBase == "" {
		appBase = strings.TrimSpace(os.Getenv("FRONTEND_URL"))
	}
	return &WorkspacePlatformController{
		db:                    dbClient,
		configStore:           cfgStore,
		knowledgeStore:        kbStore,
		guidelineSvc:          gSvc,
		ledgerSvc:             ledgerSvc,
		stripeClient:          stripe.NewClient(strings.TrimSpace(os.Getenv("STRIPE_SECRET_KEY"))),
		stripeWebhookSecret:   strings.TrimSpace(os.Getenv("STRIPE_WEBHOOK_SECRET")),
		stripeCatalog:         stripe.LoadPriceCatalogFromEnv(),
		appBaseURL:            appBase,
		processedStripeEvents: make(map[string]bool),
	}
}

// WithStripeOverrides configures Stripe client and webhook secret explicitly (primarily for tests).
func (c *WorkspacePlatformController) WithStripeOverrides(client *stripe.Client, webhookSecret string) *WorkspacePlatformController {
	c.stripeClient = client
	c.stripeWebhookSecret = strings.TrimSpace(webhookSecret)
	return c
}

// WithStripePriceCatalog overrides the allowed Stripe price catalog (primarily for tests).
func (c *WorkspacePlatformController) WithStripePriceCatalog(catalog map[string]stripe.PriceSpec) *WorkspacePlatformController {
	c.stripeCatalog = catalog
	return c
}

// WithAppBaseURL overrides the allowed redirect origin for Stripe Checkout URLs (primarily for tests).
func (c *WorkspacePlatformController) WithAppBaseURL(baseURL string) *WorkspacePlatformController {
	c.appBaseURL = strings.TrimSpace(baseURL)
	return c
}

// WithLedgerService injects a custom credit ledger service (primarily for tests).
func (c *WorkspacePlatformController) WithLedgerService(svc *ledger.Service) *WorkspacePlatformController {
	c.ledgerSvc = svc
	return c
}

// WithGuidelineService injects a custom cross-repo guideline service (primarily for tests).
func (c *WorkspacePlatformController) WithGuidelineService(svc *rules.CrossRepoGuidelineService) *WorkspacePlatformController {
	c.guidelineSvc = svc
	return c
}

// MountReadRoutes binds Wave 1 read routes protected by read RBAC policies.
func (c *WorkspacePlatformController) MountReadRoutes(r chi.Router) {
	r.Get("/platform/config/sparse/{repoId}", c.HandleGetSparseUIConfig)
	r.Get("/platform/config/snapshots", c.HandleListConfigSnapshots)
	r.Get("/platform/knowledge/chunks/search", c.HandleSearchKnowledgeChunks)
	r.Get("/platform/coding-environments", c.HandleListCodingEnvironments)
	r.Get("/platform/reviews/walkthrough", c.HandleGetWalkthroughDocument)
	r.Get("/platform/reviews/tracked-findings", c.HandleListTrackedFindings)
	r.Get("/platform/reviews/slop", c.HandleGetSlopAssessment)
	r.Get("/platform/reviews/risk-approval", c.HandleGetRiskAndApproval)
	r.Get("/platform/reviews/formal-verifications", c.HandleListFormalVerifications)
}

// MountWriteRoutes binds Wave 1 mutating routes protected by update/manage RBAC policies.
func (c *WorkspacePlatformController) MountWriteRoutes(r chi.Router) {
	r.Patch("/platform/config/sparse", c.HandleSaveSparseUIConfig)
	r.Put("/platform/config/workspace-lock", c.HandleSaveWorkspaceLock)
	r.Post("/platform/knowledge/repositories", c.HandleIngestKnowledgeRepository)
	r.Post("/platform/guidelines/opt-out", c.HandleSoftOptOutGuideline)
	r.Delete("/platform/guidelines", c.HandleHardEraseGuideline)
	r.Put("/platform/coding-environments", c.HandleUpsertCodingEnvironment)
	r.Post("/platform/reviews/tracked-findings", c.HandleUpsertTrackedFinding)
	r.Post("/platform/reviews/check-overrides", c.HandleUpsertCheckOverride)
}

// MountBillingReadRoutes mounts ledger read endpoints protected by ActionRead on ResourceBilling.
func (c *WorkspacePlatformController) MountBillingReadRoutes(r chi.Router) {
	r.Get("/ledger/balance", c.HandleGetLedgerBalance)
	r.Get("/billing/stripe/catalog", c.HandleGetStripeCatalog)
}

// MountBillingManageRoutes mounts Stripe billing endpoints protected by Owner-only ActionManage on ResourceBilling.
func (c *WorkspacePlatformController) MountBillingManageRoutes(r chi.Router) {
	r.Post("/billing/stripe/checkout", c.HandleCreateStripeCheckout)
	r.Post("/billing/stripe/invoice", c.HandleCreateStripePOInvoice)
}

func (c *WorkspacePlatformController) HandleSaveSparseUIConfig(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.configStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "config store unavailable", nil)
		return
	}
	var body struct {
		RepositoryID string                           `json:"repositoryId"`
		Patch        configengine.SparseUIConfigPatch `json:"patch"`
	}
	if !decodeBoundedJSON(w, r, &body, 256<<10) {
		return
	}
	repoID, err := uuid.Parse(strings.TrimSpace(body.RepositoryID))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repositoryId is required", err)
		return
	}
	merged, err := c.configStore.SaveSparseUIConfig(r.Context(), wsID, repoID, profile.ID, body.Patch)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving sparse repository config", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"patch": merged})
}

func (c *WorkspacePlatformController) HandleGetSparseUIConfig(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.configStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "config store unavailable", nil)
		return
	}
	repoID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "repoId")))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "valid repoId is required", err)
		return
	}
	patch, err := c.configStore.LoadSparseUIConfig(r.Context(), wsID, repoID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading sparse repository config", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"patch": patch})
}

func (c *WorkspacePlatformController) HandleSaveWorkspaceLock(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	var lock configengine.LockedPolicySettings
	if !decodeBoundedJSON(w, r, &lock, 256<<10) {
		return
	}
	cfgJSON, _ := json.Marshal(lock.Config)
	keysJSON, _ := json.Marshal(lock.LockedKeys)
	if err := c.db.SaveWorkspaceConfigLock(r.Context(), wsID, profile.ID, cfgJSON, keysJSON, lock.EnforceProtectedBranch, nonEmptyOrDefault(lock.ProtectedBranch, "main")); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving workspace config lock", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"locked": lock})
}

func (c *WorkspacePlatformController) HandleListConfigSnapshots(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	limit := parseBoundedInt(r.URL.Query().Get("limit"), 20, 1, 100)
	items, err := c.db.ListReviewConfigSnapshots(r.Context(), wsID, limit)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying config snapshots", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"snapshots": items})
}

func (c *WorkspacePlatformController) HandleIngestKnowledgeRepository(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.knowledgeStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "knowledge store unavailable", nil)
		return
	}
	var body struct {
		RepoSlug  string `json:"repoSlug"`
		Provider  string `json:"provider"`
		Branch    string `json:"branch"`
		IsPrivate bool   `json:"isPrivate"`
		Files     []struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		} `json:"files"`
	}
	if !decodeBoundedJSON(w, r, &body, 12<<20) {
		return
	}
	if strings.TrimSpace(body.RepoSlug) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "repoSlug is required", nil)
		return
	}
	srcFiles := make([]docdiscovery.KnowledgeSourceFile, 0, len(body.Files))
	for _, f := range body.Files {
		srcFiles = append(srcFiles, docdiscovery.KnowledgeSourceFile{Path: f.Path, Content: []byte(f.Content)})
	}
	batch := docdiscovery.IngestKnowledgeFiles(srcFiles, body.IsPrivate)
	repoID, err := c.knowledgeStore.UpsertRepositoryAndChunks(r.Context(), docdiscovery.KnowledgeRepositoryRecord{
		WorkspaceID: wsID,
		RepoSlug:    strings.TrimSpace(body.RepoSlug),
		Provider:    nonEmptyOrDefault(body.Provider, "github"),
		Branch:      nonEmptyOrDefault(body.Branch, "main"),
		IsPrivate:   body.IsPrivate,
	}, batch)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed indexing knowledge repository", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"knowledgeRepositoryId": repoID,
		"filesIndexed":          batch.FilesIndexed,
		"totalBytes":            batch.TotalBytes,
		"chunksCount":           len(batch.Chunks),
		"skippedFiles":          batch.SkippedFiles,
	})
}

func (c *WorkspacePlatformController) HandleSearchKnowledgeChunks(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.knowledgeStore == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "knowledge store unavailable", nil)
		return
	}
	targetPublic := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("targetRepoPublic")), "true")
	term := r.URL.Query().Get("q")
	limit := parseBoundedInt(r.URL.Query().Get("limit"), 20, 1, 50)
	chunks, err := c.knowledgeStore.QueryKnowledgeChunks(r.Context(), wsID, docdiscovery.KnowledgeChunkQuery{
		TargetRepoIsPublic: targetPublic,
		Term:               term,
		Limit:              limit,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed searching knowledge chunks", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"chunks": chunks, "targetRepoPublic": targetPublic})
}

func (c *WorkspacePlatformController) HandleSoftOptOutGuideline(w http.ResponseWriter, r *http.Request) {
	c.handleGuidelineRemoval(w, r, rules.GuidelineSoftOptOut)
}

func (c *WorkspacePlatformController) HandleHardEraseGuideline(w http.ResponseWriter, r *http.Request) {
	c.handleGuidelineRemoval(w, r, rules.GuidelineHardErase)
}

func (c *WorkspacePlatformController) handleGuidelineRemoval(w http.ResponseWriter, r *http.Request, mode rules.GuidelineRemovalMode) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.guidelineSvc == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "guideline service unavailable", nil)
		return
	}
	var body struct {
		SourceRepo string `json:"sourceRepo"`
		FilePath   string `json:"filePath"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	if strings.TrimSpace(body.SourceRepo) == "" || strings.TrimSpace(body.FilePath) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "sourceRepo and filePath are required", nil)
		return
	}
	if err := c.guidelineSvc.ApplyRemoval(r.Context(), wsID, profile.ID, strings.TrimSpace(body.SourceRepo), strings.TrimSpace(body.FilePath), mode); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed applying guideline preference", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"status": "ok", "mode": mode})
}

func (c *WorkspacePlatformController) validateAllowedRedirectURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || !u.IsAbs() || u.User != nil || u.Host == "" {
		return false
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return false
	}
	base := strings.TrimSpace(c.appBaseURL)
	if base == "" {
		base = "https://app.scandrix.dev"
	}
	allowed, err := url.Parse(base)
	if err != nil || allowed.Host == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, allowed.Scheme) && strings.EqualFold(u.Host, allowed.Host)
}

func (c *WorkspacePlatformController) resolveWorkspaceStripeCustomerID(r *http.Request, wsID uuid.UUID) (string, error) {
	if c.db == nil {
		return "", nil
	}
	return c.db.ResolveWorkspaceStripeCustomerID(r.Context(), wsID)
}

func (c *WorkspacePlatformController) HandleGetStripeCatalog(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	prices := make([]stripe.PriceSpec, 0, len(c.stripeCatalog))
	for _, spec := range c.stripeCatalog {
		if spec.PriceID != "" && spec.CreditsPerUnit > 0 {
			prices = append(prices, spec)
		}
	}
	sort.Slice(prices, func(i, j int) bool {
		return prices[i].PriceID < prices[j].PriceID
	})
	customerID, _ := c.resolveWorkspaceStripeCustomerID(r, wsID)
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"stripe_configured":   c.stripeClient.Configured(),
		"inr_provider":        "razorpay",
		"currencies":          []string{"usd", "eur"},
		"prices":              prices,
		"has_stripe_customer": customerID != "",
	})
}

func (c *WorkspacePlatformController) HandleCreateStripeCheckout(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if !c.stripeClient.Configured() {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Stripe client unavailable (STRIPE_SECRET_KEY not configured)", nil)
		return
	}
	var body struct {
		PriceID             string `json:"priceId"`
		Currency            string `json:"currency"`
		Quantity            int64  `json:"quantity"`
		SuccessURL          string `json:"successUrl"`
		CancelURL           string `json:"cancelUrl"`
		PurchaseOrderNumber string `json:"purchaseOrderNumber"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	priceID := strings.TrimSpace(body.PriceID)
	if priceID == "" || strings.TrimSpace(body.SuccessURL) == "" || strings.TrimSpace(body.CancelURL) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "priceId, successUrl, and cancelUrl are required", nil)
		return
	}
	spec, allowed := c.stripeCatalog[priceID]
	if !allowed || spec.CreditsPerUnit <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "unsupported or unconfigured Stripe priceId", nil)
		return
	}
	if !c.validateAllowedRedirectURL(body.SuccessURL) || !c.validateAllowedRedirectURL(body.CancelURL) {
		writeJSONError(w, r, http.StatusBadRequest, "successUrl and cancelUrl must match the configured application origin", nil)
		return
	}
	qty := body.Quantity
	if qty <= 0 {
		qty = 1
	}
	if qty > 10000 {
		writeJSONError(w, r, http.StatusBadRequest, "quantity exceeds maximum seat limit", nil)
		return
	}
	if spec.CreditsPerUnit > math.MaxInt64/qty {
		writeJSONError(w, r, http.StatusBadRequest, "calculated credit total overflows supported range", nil)
		return
	}
	customerID, err := c.resolveWorkspaceStripeCustomerID(r, wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed resolving workspace Stripe customer", err)
		return
	}
	currency := nonEmptyOrDefault(spec.Currency, nonEmptyOrDefault(body.Currency, "usd"))
	sess, err := c.stripeClient.CreateCheckoutSession(r.Context(), stripe.CheckoutSessionRequest{
		CustomerID:          customerID,
		WorkspaceID:         wsID.String(),
		PriceID:             priceID,
		Currency:            currency,
		Quantity:            qty,
		Credits:             spec.CreditsPerUnit * qty,
		Mode:                spec.Mode,
		SuccessURL:          strings.TrimSpace(body.SuccessURL),
		CancelURL:           strings.TrimSpace(body.CancelURL),
		PurchaseOrderNumber: strings.TrimSpace(body.PurchaseOrderNumber),
	})
	if err != nil {
		status := http.StatusBadGateway
		msg := "failed creating Stripe checkout session"
		if strings.Contains(err.Error(), "STRIPE_SECRET_KEY") || strings.Contains(err.Error(), "stripe test credentials") || strings.Contains(err.Error(), "stripe live credentials") {
			status = http.StatusServiceUnavailable
			msg = "Stripe billing provider is not properly configured"
		}
		writeJSONError(w, r, status, msg, err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"session": sess})
}

func (c *WorkspacePlatformController) HandleCreateStripePOInvoice(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if !c.stripeClient.Configured() {
		writeJSONError(w, r, http.StatusServiceUnavailable, "Stripe client unavailable (STRIPE_SECRET_KEY not configured)", nil)
		return
	}
	var body struct {
		PriceID             string `json:"priceId"`
		Quantity            int64  `json:"quantity"`
		CustomerID          string `json:"customerId"`
		Currency            string `json:"currency"`
		DaysUntilDue        int    `json:"daysUntilDue"`
		PurchaseOrderNumber string `json:"purchaseOrderNumber"`
		Description         string `json:"description"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	priceID := strings.TrimSpace(body.PriceID)
	spec, allowed := c.stripeCatalog[priceID]
	if !allowed || spec.AmountCentsPerUnit <= 0 || spec.CreditsPerUnit <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "unsupported or unconfigured Stripe priceId for PO invoice", nil)
		return
	}
	qty := body.Quantity
	if qty <= 0 {
		qty = 1
	}
	if qty > 10000 {
		writeJSONError(w, r, http.StatusBadRequest, "quantity exceeds maximum seat limit", nil)
		return
	}
	if body.DaysUntilDue != 0 && (body.DaysUntilDue < 1 || body.DaysUntilDue > 90) {
		writeJSONError(w, r, http.StatusBadRequest, "daysUntilDue must be between 1 and 90", nil)
		return
	}
	if spec.AmountCentsPerUnit > math.MaxInt64/qty || spec.CreditsPerUnit > math.MaxInt64/qty {
		writeJSONError(w, r, http.StatusBadRequest, "calculated invoice total overflows supported range", nil)
		return
	}
	customerID, err := c.resolveWorkspaceStripeCustomerID(r, wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed resolving workspace Stripe customer", err)
		return
	}
	if c.db != nil {
		if customerID == "" {
			writeJSONError(w, r, http.StatusUnprocessableEntity, "workspace does not have a verified Stripe customer record", nil)
			return
		}
	} else if customerID == "" {
		customerID = strings.TrimSpace(body.CustomerID)
	}
	if customerID == "" {
		writeJSONError(w, r, http.StatusBadRequest, "Stripe customer is required for PO invoice", nil)
		return
	}
	amountCents := spec.AmountCentsPerUnit * qty
	credits := spec.CreditsPerUnit * qty
	currency := nonEmptyOrDefault(spec.Currency, nonEmptyOrDefault(body.Currency, "usd"))
	inv, err := c.stripeClient.CreateAnnualPOInvoice(r.Context(), stripe.AnnualInvoiceRequest{
		CustomerID:          customerID,
		WorkspaceID:         wsID.String(),
		PriceID:             priceID,
		Quantity:            qty,
		Credits:             credits,
		Currency:            currency,
		AmountCents:         amountCents,
		DaysUntilDue:        body.DaysUntilDue,
		PurchaseOrderNumber: strings.TrimSpace(body.PurchaseOrderNumber),
		Description:         strings.TrimSpace(body.Description),
	})
	if err != nil {
		status := http.StatusBadGateway
		msg := "failed creating Stripe invoice"
		if strings.Contains(err.Error(), "STRIPE_SECRET_KEY") || strings.Contains(err.Error(), "stripe test credentials") || strings.Contains(err.Error(), "stripe live credentials") {
			status = http.StatusServiceUnavailable
			msg = "Stripe billing provider is not properly configured"
		}
		writeJSONError(w, r, status, msg, err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"invoice": inv})
}

// HandleStripeWebhook verifies Stripe-Signature, atomically records webhook delivery and credits workspace ledger balances.
func (c *WorkspacePlatformController) HandleStripeWebhook(w http.ResponseWriter, r *http.Request) {
	if c.stripeWebhookSecret == "" {
		writeJSONError(w, r, http.StatusServiceUnavailable, "STRIPE_WEBHOOK_SECRET is not configured", nil)
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "failed reading webhook body", err)
		return
	}
	sigHeader := r.Header.Get("Stripe-Signature")
	if !stripe.VerifyWebhookSignature(rawBody, sigHeader, c.stripeWebhookSecret, 5*time.Minute, time.Now()) {
		writeJSONError(w, r, http.StatusUnauthorized, "invalid Stripe-Signature", nil)
		return
	}

	var evt struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			Object struct {
				ID            string            `json:"id"`
				PaymentStatus string            `json:"payment_status"`
				Status        string            `json:"status"`
				AmountPaid    int64             `json:"amount_paid"`
				AmountDue     int64             `json:"amount_due"`
				Customer      string            `json:"customer"`
				Currency      string            `json:"currency"`
				Metadata      map[string]string `json:"metadata"`
			} `json:"object"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawBody, &evt); err != nil || strings.TrimSpace(evt.ID) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "malformed Stripe webhook payload", err)
		return
	}

	obj := evt.Data.Object
	wsID, _ := uuid.Parse(strings.TrimSpace(obj.Metadata["workspace_id"]))

	if evt.Type == "checkout.session.completed" && !strings.EqualFold(strings.TrimSpace(obj.PaymentStatus), "paid") {
		writePlatformJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": "payment_not_paid"})
		return
	}

	if evt.Type == "invoice.paid" {
		if !strings.EqualFold(strings.TrimSpace(obj.Status), "paid") {
			writePlatformJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": "invoice_not_paid"})
			return
		}
		if obj.AmountDue <= 0 || obj.AmountPaid <= 0 || obj.AmountPaid < obj.AmountDue {
			writePlatformJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": "invoice_underpaid"})
			return
		}
		if c.db != nil && wsID != uuid.Nil {
			boundCust, cErr := c.db.ResolveWorkspaceStripeCustomerID(r.Context(), wsID)
			if cErr != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "failed verifying workspace Stripe customer binding", cErr)
				return
			}
			if boundCust != "" && !strings.EqualFold(strings.TrimSpace(obj.Customer), boundCust) {
				slog.Warn("stripe.invoice_paid.customer_mismatch",
					"event_id", evt.ID, "workspace_id", wsID, "expected_customer", boundCust, "received_customer", obj.Customer)
				writeJSONError(w, r, http.StatusBadRequest, "Stripe customer mismatch for workspace", nil)
				return
			}
		}
	}

	isCreditEvent := evt.Type == "checkout.session.completed" ||
		evt.Type == "checkout.session.async_payment_succeeded" ||
		evt.Type == "invoice.paid"

	isLifecycleAlertEvent := evt.Type == "invoice.payment_failed" ||
		evt.Type == "charge.refunded" ||
		evt.Type == "charge.dispute.created" ||
		evt.Type == "customer.subscription.deleted"

	var grantUnits int64
	if isCreditEvent {
		if wsID == uuid.Nil {
			writeJSONError(w, r, http.StatusBadRequest, "missing workspace_id in Stripe webhook metadata", nil)
			return
		}
		if c.ledgerSvc == nil {
			writeJSONError(w, r, http.StatusServiceUnavailable, "credit ledger unavailable", nil)
			return
		}
		grantUnits, err = c.resolveStripeWebhookCredits(obj.Metadata)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "missing or invalid verified credit entitlement in Stripe webhook", err)
			return
		}
	}

	grantReq := ledger.GrantRequest{
		WorkspaceID:      wsID,
		IdempotencyKey:   "stripe:" + evt.ID,
		Credits:          grantUnits,
		MonthlyAllowance: grantUnits,
		Metadata:         map[string]any{"event_type": evt.Type, "stripe_event_id": evt.ID},
	}

	handleLifecycleInTx := func(tx pgx.Tx) error {
		if !isLifecycleAlertEvent {
			return nil
		}
		slog.Warn("stripe.webhook.lifecycle_event",
			"event_id", evt.ID, "event_type", evt.Type, "workspace_id", wsID, "object_id", obj.ID, "customer", obj.Customer)
		if wsID == uuid.Nil {
			// TODO: resolve workspace_id from Stripe customer/charge mapping table once added to schema.
			slog.Error("stripe.webhook.lifecycle_missing_workspace",
				"event_id", evt.ID, "event_type", evt.Type, "object_id", obj.ID, "customer", obj.Customer)
			return nil
		}
		auditMeta, _ := json.Marshal(map[string]any{
			"stripe_event_id": evt.ID,
			"event_type":      evt.Type,
			"object_id":       obj.ID,
			"customer":        obj.Customer,
		})
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO audit_logs (id, workspace_id, actor_email, action, target_type, target_id, metadata, created_at)
			VALUES ($1, $2, 'system:stripe', $3, 'workspace', $4, $5::jsonb, NOW())
		`, uuid.New(), wsID, "billing.stripe."+evt.Type, wsID.String(), string(auditMeta)); err != nil {
			return err
		}
		switch evt.Type {
		case "invoice.payment_failed":
			_, err := tx.Exec(r.Context(), `
				UPDATE organization_licenses
				SET dunning_state = 'past_due', updated_at = NOW()
				WHERE workspace_id = $1
			`, wsID)
			return err
		case "customer.subscription.deleted":
			if obj.ID != "" {
				if _, err := tx.Exec(r.Context(), `
					UPDATE billing_subscriptions
					SET status = 'cancelled', cancelled_at = NOW(), updated_at = NOW()
					WHERE workspace_id = $1 AND subscription_id = $2
				`, wsID, obj.ID); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(r.Context(), `
				UPDATE organization_licenses
				SET plan_tier = 'COMMUNITY', total_seats = 0, dunning_state = 'cancelled', updated_at = NOW()
				WHERE workspace_id = $1
			`, wsID); err != nil {
				return err
			}
			_, err := tx.Exec(r.Context(), `
				UPDATE organization_billing_seats
				SET tier = 'COMMUNITY', max_seats = 0, updated_at = NOW()
				WHERE workspace_id = $1
			`, wsID)
			return err
		case "charge.dispute.created":
			// Freeze workspace credit balance and downgrade entitlement on chargeback/dispute.
			if _, err := tx.Exec(r.Context(), `
				UPDATE organization_licenses
				SET plan_tier = 'COMMUNITY', total_seats = 0, dunning_state = 'suspended', updated_at = NOW()
				WHERE workspace_id = $1
			`, wsID); err != nil {
				return err
			}
			if _, err := tx.Exec(r.Context(), `
				UPDATE organization_billing_seats
				SET tier = 'COMMUNITY', max_seats = 0, updated_at = NOW()
				WHERE workspace_id = $1
			`, wsID); err != nil {
				return err
			}
			_, err := tx.Exec(r.Context(), `
				UPDATE workspace_credit_balances
				SET available_credits = 0, updated_at = NOW()
				WHERE workspace_id = $1
			`, wsID)
			return err
		case "charge.refunded":
			// TODO: wire exact Stripe charge->credit_ledger_entries clawback once stripe_charge_id mapping is added.
			slog.Error("stripe.webhook.charge_refunded_requires_reconciliation",
				"event_id", evt.ID, "workspace_id", wsID, "charge_id", obj.ID)
			return nil
		}
		return nil
	}

	if c.db != nil {
		if _, isPg := c.ledgerSvc.Store().(*ledger.PostgresLedgerStore); isPg {
			deduped, err := c.db.TryRecordStripeWebhookAndRun(r.Context(), evt.ID, evt.Type, wsID, func(tx pgx.Tx) error {
				if isCreditEvent {
					_, _, gErr := ledger.GrantInTx(r.Context(), tx, grantReq)
					return gErr
				}
				return handleLifecycleInTx(tx)
			})
			if err != nil {
				writeJSONError(w, r, http.StatusInternalServerError, "failed processing Stripe webhook atomically", err)
				return
			}
			if deduped {
				writePlatformJSON(w, http.StatusOK, map[string]any{"received": true, "deduplicated": true})
				return
			}
			writePlatformJSON(w, http.StatusOK, map[string]any{"received": true})
			return
		}

		// Non-Postgres store with DB client (test harness): rollback event row if GrantCredits fails.
		inserted, err := c.db.TryRecordStripeWebhookEvent(r.Context(), evt.ID, evt.Type, wsID)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed recording Stripe webhook delivery", err)
			return
		}
		if !inserted {
			writePlatformJSON(w, http.StatusOK, map[string]any{"received": true, "deduplicated": true})
			return
		}
		if isCreditEvent {
			if _, gErr := c.ledgerSvc.GrantCredits(r.Context(), grantReq); gErr != nil {
				_ = c.db.DeleteStripeWebhookEvent(r.Context(), evt.ID)
				writeJSONError(w, r, http.StatusInternalServerError, "failed granting Stripe credits", gErr)
				return
			}
		} else if isLifecycleAlertEvent {
			if lcErr := c.db.ExecAsSystem(r.Context(), handleLifecycleInTx); lcErr != nil {
				_ = c.db.DeleteStripeWebhookEvent(r.Context(), evt.ID)
				writeJSONError(w, r, http.StatusInternalServerError, "failed applying Stripe lifecycle webhook", lcErr)
				return
			}
		}
		writePlatformJSON(w, http.StatusOK, map[string]any{"received": true})
		return
	}

	c.stripeEvtMu.Lock()
	alreadyProcessed := c.processedStripeEvents[evt.ID]
	c.stripeEvtMu.Unlock()
	if alreadyProcessed {
		writePlatformJSON(w, http.StatusOK, map[string]any{"received": true, "deduplicated": true})
		return
	}
	if isCreditEvent {
		if _, err := c.ledgerSvc.GrantCredits(r.Context(), grantReq); err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed granting Stripe credits", err)
			return
		}
	} else if isLifecycleAlertEvent {
		// Fail closed instead of silently returning 200 when no DB is attached to record/revoke lifecycle state.
		slog.Error("stripe.webhook.lifecycle_no_db",
			"event_id", evt.ID, "event_type", evt.Type, "workspace_id", wsID, "object_id", obj.ID)
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable to process Stripe lifecycle event", nil)
		return
	}
	c.stripeEvtMu.Lock()
	c.processedStripeEvents[evt.ID] = true
	c.stripeEvtMu.Unlock()
	writePlatformJSON(w, http.StatusOK, map[string]any{"received": true})
}

func (c *WorkspacePlatformController) resolveStripeWebhookCredits(metadata map[string]string) (int64, error) {
	priceID := strings.TrimSpace(metadata["price_id"])
	if priceID == "" {
		return 0, errors.New("missing Stripe price_id in webhook metadata")
	}
	spec, ok := c.stripeCatalog[priceID]
	if !ok || spec.CreditsPerUnit <= 0 {
		return 0, fmt.Errorf("unknown or unconfigured Stripe price_id %q", priceID)
	}
	qty := int64(1)
	if rawQty := strings.TrimSpace(metadata["quantity"]); rawQty != "" {
		parsedQty, err := strconv.ParseInt(rawQty, 10, 64)
		if err != nil || parsedQty <= 0 || parsedQty > 10000 {
			return 0, errors.New("invalid Stripe quantity metadata")
		}
		qty = parsedQty
	}
	if spec.CreditsPerUnit > math.MaxInt64/qty {
		return 0, errors.New("Stripe credit grant overflow")
	}
	return spec.CreditsPerUnit * qty, nil
}

func (c *WorkspacePlatformController) HandleGetLedgerBalance(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	bal := ledger.BalanceSnapshot{WorkspaceID: wsID}
	avail, res, monthly, a75, a90, err := c.db.GetWorkspaceCreditBalanceSnapshot(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed querying ledger balance", err)
		return
	}
	bal.AvailableCredits = avail
	bal.ReservedCredits = res
	bal.MonthlyAllowance = monthly
	bal.Alert75SentPeriod = a75
	bal.Alert90SentPeriod = a90
	writePlatformJSON(w, http.StatusOK, map[string]any{"balance": bal})
}

func (c *WorkspacePlatformController) HandleUpsertCodingEnvironment(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	var spec environments.EnvironmentSpec
	if !decodeBoundedJSON(w, r, &spec, 128<<10) {
		return
	}
	if strings.TrimSpace(spec.Name) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "environment name is required", nil)
		return
	}
	spec.WorkspaceID = wsID
	if spec.Provider == "" {
		spec.Provider = "e2b"
	}
	if spec.BaseBranch == "" {
		spec.BaseBranch = "main"
	}
	if spec.SnapshotStatus == "" {
		spec.SnapshotStatus = "pending"
	}
	if err := environments.NewPostgresEnvironmentStore(c.db).SaveSnapshotState(r.Context(), spec); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving coding environment", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"environment": spec})
}

func (c *WorkspacePlatformController) HandleListCodingEnvironments(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	rows, err := c.db.ListWorkspaceCodingEnvironments(r.Context(), wsID)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing coding environments", err)
		return
	}
	envs := make([]environments.EnvironmentSpec, 0, len(rows))
	for _, row := range rows {
		ports := make([]environments.PortProbe, 0, len(row.Ports))
		for _, p := range row.Ports {
			ports = append(ports, environments.PortProbe{
				Name:     p.Name,
				Host:     p.Host,
				Port:     p.Port,
				HTTPPath: p.HTTPPath,
			})
		}
		envs = append(envs, environments.EnvironmentSpec{
			ID:                  row.ID,
			WorkspaceID:         row.WorkspaceID,
			RepositoryID:        row.RepositoryID,
			Name:                row.Name,
			Provider:            row.Provider,
			BaseBranch:          row.BaseBranch,
			SetupCommands:       row.SetupCommands,
			StartupCommands:     row.StartupCommands,
			SnapshotID:          row.SnapshotID,
			SnapshotHash:        row.SnapshotHash,
			SnapshotStatus:      row.SnapshotStatus,
			Ports:               ports,
			ReadinessTimeoutSec: row.ReadinessTimeoutSec,
		})
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"environments": envs})
}

func requireWorkspaceAndActor(w http.ResponseWriter, r *http.Request) (uuid.UUID, models.AccountProfile, bool) {
	wsID, err := auth.WorkspaceFromContext(r.Context())
	if err != nil || wsID == uuid.Nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing workspace context", err)
		return uuid.Nil, models.AccountProfile{}, false
	}
	profile, ok := auth.AccountProfileFromContext(r.Context())
	if !ok || profile == nil {
		writeJSONError(w, r, http.StatusUnauthorized, "missing authenticated actor", nil)
		return uuid.Nil, models.AccountProfile{}, false
	}
	return wsID, *profile, true
}

func decodeBoundedJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) bool {
	if r.Body == nil {
		writeJSONError(w, r, http.StatusBadRequest, "request body is required", nil)
		return false
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "failed reading body", err)
		return false
	}
	if int64(len(raw)) > maxBytes {
		writeJSONError(w, r, http.StatusRequestEntityTooLarge, "request body too large", nil)
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		writeJSONError(w, r, http.StatusBadRequest, "invalid JSON payload", err)
		return false
	}
	return true
}

func writePlatformJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func parseBoundedInt(raw string, def, minVal, maxVal int) int {
	v, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return def
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func nonEmptyOrDefault(val, def string) string {
	if t := strings.TrimSpace(val); t != "" {
		return t
	}
	return def
}

func nullableUUIDStr(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

func parseRepoAndPRQuery(w http.ResponseWriter, r *http.Request) (string, int, bool) {
	repoNS := strings.TrimSpace(r.URL.Query().Get("repo"))
	prNum, err := strconv.Atoi(strings.TrimSpace(r.URL.Query().Get("pr")))
	if repoNS == "" || err != nil || prNum <= 0 {
		writeJSONError(w, r, http.StatusBadRequest, "valid repo and positive integer pr query parameters are required", err)
		return "", 0, false
	}
	return repoNS, prNum, true
}

func (c *WorkspacePlatformController) HandleGetWalkthroughDocument(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoNS, prNum, ok := parseRepoAndPRQuery(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	doc, err := review.NewPostgresWalkthroughStore(c.db).GetWalkthroughDocument(r.Context(), wsID, repoNS, prNum)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading walkthrough document", err)
		return
	}
	if doc == nil {
		writePlatformJSON(w, http.StatusOK, map[string]any{"walkthrough": nil, "unavailable": []string{"walkthrough_document:insufficient_data"}})
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"walkthrough": doc})
}

func (c *WorkspacePlatformController) HandleListTrackedFindings(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoNS, prNum, ok := parseRepoAndPRQuery(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	items, err := commands.NewPostgresTrackedFindingsStore(c.db).ListTracked(r.Context(), wsID, repoNS, prNum)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing tracked findings", err)
		return
	}
	if items == nil {
		items = []commands.TrackedFindingRecord{}
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"trackedFindings": items})
}

func (c *WorkspacePlatformController) HandleUpsertTrackedFinding(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	var body struct {
		RepoNamespace      string `json:"repoNamespace"`
		PullNumber         int    `json:"pullNumber"`
		Action             string `json:"action"` // "track" | "fixed"
		FindingFingerprint string `json:"findingFingerprint"`
		FindingID          string `json:"findingId"`
		FilePath           string `json:"filePath"`
		LineNumber         int    `json:"lineNumber"`
		Title              string `json:"title"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	if strings.TrimSpace(body.RepoNamespace) == "" || body.PullNumber <= 0 || strings.TrimSpace(body.FindingFingerprint) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "repoNamespace, pullNumber, and findingFingerprint are required", nil)
		return
	}
	store := commands.NewPostgresTrackedFindingsStore(c.db)
	if strings.EqualFold(strings.TrimSpace(body.Action), "fixed") {
		saved, err := store.MarkFixed(r.Context(), wsID, body.RepoNamespace, body.PullNumber, body.FindingFingerprint, profile.Email)
		if err != nil {
			writeJSONError(w, r, http.StatusInternalServerError, "failed marking finding fixed", err)
			return
		}
		writePlatformJSON(w, http.StatusOK, map[string]any{"trackedFinding": saved})
		return
	}
	saved, err := store.UpsertTracked(r.Context(), commands.TrackedFindingRecord{
		WorkspaceID:        wsID,
		RepoNamespace:      body.RepoNamespace,
		PullNumber:         body.PullNumber,
		FindingFingerprint: body.FindingFingerprint,
		FindingID:          body.FindingID,
		FilePath:           body.FilePath,
		LineNumber:         body.LineNumber,
		Title:              body.Title,
		Status:             "tracked",
		TrackedBy:          profile.Email,
	})
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed tracking finding", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"trackedFinding": saved})
}

func (c *WorkspacePlatformController) HandleGetSlopAssessment(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoNS, prNum, ok := parseRepoAndPRQuery(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	res, err := review.NewPostgresSlopStore(c.db).GetLatestForPR(r.Context(), wsID, repoNS, prNum)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading slop assessment", err)
		return
	}
	if res == nil {
		writePlatformJSON(w, http.StatusOK, map[string]any{"assessment": nil, "unavailable": []string{"slop_assessment:insufficient_data"}})
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"assessment": res})
}

func (c *WorkspacePlatformController) HandleGetRiskAndApproval(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoNS, prNum, ok := parseRepoAndPRQuery(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	risk, app, err := review.NewPostgresMergeRiskApprovalStore(c.db).GetLatestRiskAndApproval(r.Context(), wsID, repoNS, prNum)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed loading merge risk and approval state", err)
		return
	}
	var unavail []string
	if risk == nil {
		unavail = append(unavail, "merge_risk:insufficient_data")
	}
	if app == nil {
		unavail = append(unavail, "approval_state:insufficient_data")
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{
		"riskAssessment": risk,
		"approvalState":  app,
		"unavailable":    unavail,
	})
}

func (c *WorkspacePlatformController) HandleUpsertCheckOverride(w http.ResponseWriter, r *http.Request) {
	wsID, profile, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	var body struct {
		RepoNamespace  string `json:"repoNamespace"`
		PullNumber     int    `json:"pullNumber"`
		CheckName      string `json:"checkName"`
		OverrideStatus string `json:"overrideStatus"`
		Reason         string `json:"reason"`
		HeadSHA        string `json:"headSha"`
	}
	if !decodeBoundedJSON(w, r, &body, 64<<10) {
		return
	}
	if strings.TrimSpace(body.RepoNamespace) == "" || body.PullNumber <= 0 || strings.TrimSpace(body.CheckName) == "" {
		writeJSONError(w, r, http.StatusBadRequest, "repoNamespace, pullNumber, and checkName are required", nil)
		return
	}
	ov := gates.CustomCheckOverride{
		WorkspaceID:    wsID,
		RepoNamespace:  body.RepoNamespace,
		PullNumber:     body.PullNumber,
		CheckName:      body.CheckName,
		OverrideStatus: body.OverrideStatus,
		Reason:         body.Reason,
		Actor:          profile.Email,
		HeadSHA:        body.HeadSHA,
	}
	if err := gates.NewPostgresCheckOverrideStore(c.db).UpsertOverride(r.Context(), ov); err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed saving custom check override", err)
		return
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"override": ov})
}

func (c *WorkspacePlatformController) HandleListFormalVerifications(w http.ResponseWriter, r *http.Request) {
	wsID, _, ok := requireWorkspaceAndActor(w, r)
	if !ok {
		return
	}
	repoNS, prNum, ok := parseRepoAndPRQuery(w, r)
	if !ok {
		return
	}
	if c.db == nil {
		writeJSONError(w, r, http.StatusServiceUnavailable, "database unavailable", nil)
		return
	}
	rows, err := c.db.ListFormalVerificationRows(r.Context(), wsID, repoNS, prNum)
	if err != nil {
		writeJSONError(w, r, http.StatusInternalServerError, "failed listing formal verifications", err)
		return
	}
	runs := make([]verifier.FormalVerificationRun, 0, len(rows))
	for _, row := range rows {
		sigs := make([]verifier.FormalTriggerSignal, 0, len(row.TriggerSignals))
		for _, s := range row.TriggerSignals {
			sigs = append(sigs, verifier.FormalTriggerSignal{
				Category: s.Category,
				Pattern:  s.Pattern,
				FilePath: s.FilePath,
				Line:     s.Line,
			})
		}
		runs = append(runs, verifier.FormalVerificationRun{
			ID:             row.ID,
			WorkspaceID:    row.WorkspaceID,
			ReviewID:       row.ReviewID,
			RepoNamespace:  row.RepoNamespace,
			PullNumber:     row.PullNumber,
			HeadSHA:        row.HeadSHA,
			FilePath:       row.FilePath,
			VerifierEngine: verifier.FormalEngine(row.VerifierEngine),
			TriggerSignals: sigs,
			SpecSnippet:    row.SpecSnippet,
			Status:         verifier.FormalStatus(row.Status),
			Reason:         row.Reason,
			TimeoutMS:      row.TimeoutMS,
			DurationMS:     row.DurationMS,
			CreatedAt:      row.CreatedAt,
		})
	}
	writePlatformJSON(w, http.StatusOK, map[string]any{"runs": runs})
}
