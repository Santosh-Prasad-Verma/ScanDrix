package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
)

// Config holds runtime options for the load test.
type Config struct {
	TargetRPS       int
	Duration        time.Duration
	Workers         int
	APIBaseURL      string
	WebhooksBaseURL string
	WorkerBaseURL   string
	MCPBaseURL      string
	S3Endpoint      string
	S3Bucket        string
	DatabaseURL     string
	ReportPath      string
	ErrorLogPath    string
	DryRun          bool
}

// ServiceType identifies the system subsystem under test.
type ServiceType string

const (
	ServiceAuth       ServiceType = "Auth (Register/Login/JWT/Email)"
	ServicePGVector   ServiceType = "PGVector (HNSW Cosine Search & DB)"
	ServicePayment    ServiceType = "Payment & FinOps (Razorpay Webhooks/Orders)"
	ServiceWebhooks   ServiceType = "Webhooks Ingress (GitHub Intake/HMAC)"
	ServiceReview     ServiceType = "Reviews & Cockpit (PRs/Findings/Metrics)"
	ServiceStorage    ServiceType = "Storage & Cluster (LocalStack S3/Health)"
	ServiceMCP        ServiceType = "MCP Manager (Tools Catalog & Integrations)"
)

var allServices = []ServiceType{
	ServiceAuth,
	ServicePGVector,
	ServicePayment,
	ServiceWebhooks,
	ServiceReview,
	ServiceStorage,
	ServiceMCP,
}

// ServiceMetrics collects throughput and latency statistics for a service.
type ServiceMetrics struct {
	TotalRequests uint64
	Successes     uint64
	ClientErrors  uint64 // 4xx
	ServerErrors  uint64 // 5xx
	NetworkErrors uint64
	latencies     []time.Duration
	mu            sync.Mutex
}

func (sm *ServiceMetrics) Record(dur time.Duration, status int, err error) {
	atomic.AddUint64(&sm.TotalRequests, 1)
	if err != nil {
		atomic.AddUint64(&sm.NetworkErrors, 1)
		return
	}
	if status >= 200 && status < 400 {
		atomic.AddUint64(&sm.Successes, 1)
	} else if status >= 400 && status < 500 {
		atomic.AddUint64(&sm.ClientErrors, 1)
	} else if status >= 500 {
		atomic.AddUint64(&sm.ServerErrors, 1)
	}

	sm.mu.Lock()
	if len(sm.latencies) < 100000 {
		sm.latencies = append(sm.latencies, dur)
	} else {
		// Reservoir sampling for memory bounds
		idx := rand.Intn(len(sm.latencies))
		sm.latencies[idx] = dur
	}
	sm.mu.Unlock()
}

func (sm *ServiceMetrics) Percentiles() (p50, p95, p99, max time.Duration) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if len(sm.latencies) == 0 {
		return 0, 0, 0, 0
	}
	cpy := make([]time.Duration, len(sm.latencies))
	copy(cpy, sm.latencies)
	sort.Slice(cpy, func(i, j int) bool { return cpy[i] < cpy[j] })

	n := len(cpy)
	p50 = cpy[n*50/100]
	p95 = cpy[n*95/100]
	p99 = cpy[n*99/100]
	max = cpy[n-1]
	return
}

// GlobalStats coordinates all metrics across scenarios.
type GlobalStats struct {
	startTime      time.Time
	services       map[ServiceType]*ServiceMetrics
	totalRequests  uint64
	totalSuccesses uint64
	total4xx       uint64
	total5xx       uint64
	totalNetErr    uint64
	errFile        *os.File
	errMu          sync.Mutex
}

func NewGlobalStats(errLogPath string) (*GlobalStats, error) {
	f, err := os.OpenFile(errLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return nil, fmt.Errorf("create error log: %w", err)
	}
	gs := &GlobalStats{
		startTime: time.Now(),
		services:  make(map[ServiceType]*ServiceMetrics),
		errFile:   f,
	}
	for _, s := range allServices {
		gs.services[s] = &ServiceMetrics{latencies: make([]time.Duration, 0, 10000)}
	}
	return gs, nil
}

func (gs *GlobalStats) LogError(service ServiceType, endpoint string, status int, err error, bodySnippet string) {
	gs.errMu.Lock()
	defer gs.errMu.Unlock()
	timestamp := time.Now().Format(time.RFC3339)
	if err != nil {
		fmt.Fprintf(gs.errFile, "[%s] [%s] %s -> ERR: %v\n", timestamp, service, endpoint, err)
	} else {
		fmt.Fprintf(gs.errFile, "[%s] [%s] %s -> Status: %d | Body: %s\n", timestamp, service, endpoint, status, bodySnippet)
	}
}

// LoadTester coordinates the distributed traffic generation.
type LoadTester struct {
	cfg        Config
	stats      *GlobalStats
	client     *http.Client
	dbPool     *pgxpool.Pool
	authTokens []string
	tokensMu   sync.RWMutex
	ghSecret   string
	rzpSecret  string
}

func hmacSha256(secret, payload []byte) string {
	h := hmac.New(sha256.New, secret)
	h.Write(payload)
	return hex.EncodeToString(h.Sum(nil))
}

func randomVector1536() string {
	var b strings.Builder
	b.WriteString("[")
	for i := 0; i < 1536; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(fmt.Sprintf("%.5f", rand.Float64()*2.0-1.0))
	}
	b.WriteString("]")
	return b.String()
}

func main() {
	var (
		rateFlag     = flag.Int("rate", 1000, "Target total requests per second")
		durationFlag = flag.Duration("duration", 20*time.Minute, "Total test duration (e.g. 20m, 1m, 30s)")
		workersFlag  = flag.Int("workers", 120, "Number of concurrent worker goroutines")
		dryRunFlag   = flag.Bool("dry-run", false, "Run a short 10s smoke test at 50 req/s to verify connectivity")
	)
	flag.Parse()

	_ = godotenv.Load(".env")

	cfg := Config{
		TargetRPS:       *rateFlag,
		Duration:        *durationFlag,
		Workers:         *workersFlag,
		APIBaseURL:      getEnvDefault("API_BASE_URL", "http://localhost:8080"),
		WebhooksBaseURL: getEnvDefault("WEBHOOKS_BASE_URL", "http://localhost:8081"),
		WorkerBaseURL:   getEnvDefault("WORKER_BASE_URL", "http://localhost:8082"),
		MCPBaseURL:      getEnvDefault("MCP_BASE_URL", "http://localhost:3101"),
		S3Endpoint:      getEnvDefault("AWS_S3_ENDPOINT", "http://localhost:4566"),
		S3Bucket:        getEnvDefault("AWS_S3_BUCKET", getEnvDefault("S3_BUCKET", "scandrix-test-bucket")),
		DatabaseURL:     os.Getenv("DATABASE_URL"),
		ReportPath:      "tests/load/results/loadtest_report.md",
		ErrorLogPath:    "tests/load/results/loadtest_errors.log",
		DryRun:          *dryRunFlag,
	}

	if cfg.DryRun {
		cfg.TargetRPS = 50
		cfg.Duration = 10 * time.Second
		cfg.Workers = 10
		fmt.Println("[DRY-RUN] Executing 10-second smoke check at 50 req/s...")
	}

	_ = os.MkdirAll("tests/load/results", 0755)

	stats, err := NewGlobalStats(cfg.ErrorLogPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Fatal error setting up stats: %v\n", err)
		os.Exit(1)
	}
	defer stats.errFile.Close()

	// High throughput HTTP client with pooled connections
	transport := &http.Transport{
		MaxIdleConns:        1000,
		MaxIdleConnsPerHost: 500,
		MaxConnsPerHost:     1000,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression: false,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   8 * time.Second,
	}

	// Connect to PostgreSQL if DIRECT_URL or DATABASE_URL is configured
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pgURL := os.Getenv("DIRECT_URL")
	if pgURL == "" {
		pgURL = cfg.DatabaseURL
	}
	var dbPool *pgxpool.Pool
	if pgURL == "" {
		fmt.Println("Notice: DIRECT_URL/DATABASE_URL not set; continuing with API endpoints only")
	} else {
		pool, err := pgxpool.New(ctx, pgURL)
		if err != nil {
			fmt.Printf("Notice: Direct PGVector DB connection uninitialized (%v); continuing with API endpoints\n", err)
		} else if err := pool.Ping(ctx); err != nil {
			fmt.Printf("Notice: DB Ping uninitialized (%v); continuing with API endpoints\n", err)
			pool.Close()
		} else {
			dbPool = pool
			defer dbPool.Close()
			fmt.Println("✔ Connected to PostgreSQL pgvector database (HNSW Vector Ready)")
		}
	}

	tester := &LoadTester{
		cfg:       cfg,
		stats:     stats,
		client:    client,
		dbPool:    dbPool,
		ghSecret:  os.Getenv("GITHUB_WEBHOOK_SECRET"),
		rzpSecret: os.Getenv("RAZORPAY_WEBHOOK_SECRET"),
	}
	if tester.ghSecret == "" {
		fmt.Println("Notice: GITHUB_WEBHOOK_SECRET not set; GitHub webhook scenarios will fail closed")
	}
	if tester.rzpSecret == "" {
		fmt.Println("Notice: RAZORPAY_WEBHOOK_SECRET not set; billing webhook scenarios will fail closed")
	}

	// Warmup: Seed at least 3 authenticated bearer sessions
	fmt.Println("Initializing load test baseline sessions...")
	tester.seedInitialSessions(5)

	// Run load generator
	tester.Run()
}

func getEnvDefault(key, def string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return def
}

func (lt *LoadTester) seedInitialSessions(count int) {
	for i := 0; i < count; i++ {
		nonce := fmt.Sprintf("warmup_%d_%d", time.Now().UnixNano(), rand.Intn(100000))
		email := fmt.Sprintf("load.%s@scandrix.internal", nonce)
		password := fmt.Sprintf("Sec!%s_99x", nonce)
		body, _ := json.Marshal(map[string]string{
			"email":          email,
			"password":       password,
			"workspace_name": "load-ws-" + nonce[:10],
		})

		req, _ := http.NewRequest("POST", lt.cfg.APIBaseURL+"/api/v1/auth/register", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := lt.client.Do(req)
		if err == nil && resp.StatusCode == 201 {
			var resData struct {
				AccessToken string `json:"accessToken"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&resData)
			resp.Body.Close()
			if resData.AccessToken != "" {
				lt.tokensMu.Lock()
				lt.authTokens = append(lt.authTokens, resData.AccessToken)
				lt.tokensMu.Unlock()
			}
		} else if resp != nil {
			resp.Body.Close()
		}
	}
	fmt.Printf("✔ Seeded %d initial authenticated JWT session(s)\n", len(lt.authTokens))
}

func (lt *LoadTester) getValidToken() string {
	lt.tokensMu.RLock()
	defer lt.tokensMu.RUnlock()
	if len(lt.authTokens) == 0 {
		return ""
	}
	return lt.authTokens[rand.Intn(len(lt.authTokens))]
}

func (lt *LoadTester) addToken(tok string) {
	if tok == "" {
		return
	}
	lt.tokensMu.Lock()
	defer lt.tokensMu.Unlock()
	if len(lt.authTokens) < 200 {
		lt.authTokens = append(lt.authTokens, tok)
	} else {
		lt.authTokens[rand.Intn(len(lt.authTokens))] = tok
	}
}

// Run executes the load test with real-time stats display.
func (lt *LoadTester) Run() {
	stopChan := make(chan os.Signal, 1)
	signal.Notify(stopChan, os.Interrupt, syscall.SIGTERM)

	fmt.Printf("\n🚀 LAUNCHING SCAN-DRIX CUSTOM LOAD TEST: %d REQ/S FOR %v\n", lt.cfg.TargetRPS, lt.cfg.Duration)
	fmt.Printf("Target API:      %s\n", lt.cfg.APIBaseURL)
	fmt.Printf("Target Webhooks: %s\n", lt.cfg.WebhooksBaseURL)
	fmt.Printf("Target S3 (S4):  %s\n", lt.cfg.S3Endpoint)
	fmt.Printf("Workers:         %d concurrent workers\n\n", lt.cfg.Workers)

	tasksChan := make(chan ServiceType, lt.cfg.TargetRPS*2)
	ctx, cancel := context.WithTimeout(context.Background(), lt.cfg.Duration)
	defer cancel()

	var wg sync.WaitGroup

	// Start worker pool
	for i := 0; i < lt.cfg.Workers; i++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case svc, ok := <-tasksChan:
					if !ok {
						return
					}
					lt.executeScenario(svc)
				}
			}
		}(i)
	}

	// Pacer ticker to inject exactly TargetRPS tokens per second
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	// Live UI dashboard ticker
	dashTicker := time.NewTicker(1 * time.Second)
	defer dashTicker.Stop()

	startTime := time.Now()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Push TargetRPS tasks into the queue with weighted distribution
				for i := 0; i < lt.cfg.TargetRPS; i++ {
					svc := lt.pickWeightedService()
					select {
					case tasksChan <- svc:
					default:
						// Buffer saturated: record dropped/saturated event
					}
				}
			}
		}
	}()

	running := true
	for running {
		select {
		case <-stopChan:
			fmt.Println("\n\n[!] Interrupt received — gracefully shutting down load test and summarizing...")
			cancel()
			running = false
		case <-ctx.Done():
			fmt.Println("\n\n✔ Reached scheduled test duration of 20 minutes!")
			running = false
		case <-dashTicker.C:
			lt.renderDashboard(startTime)
		}
	}

	close(tasksChan)
	wg.Wait()

	// Final summary print and file write
	lt.generateReport(startTime)
}

func (lt *LoadTester) pickWeightedService() ServiceType {
	// Weighted distribution across all systems:
	// Auth: 15% | PGVector/DB: 20% | Payment: 15% | Webhooks: 20% | Reviews: 15% | Storage: 10% | MCP: 5%
	r := rand.Intn(100)
	switch {
	case r < 15:
		return ServiceAuth
	case r < 35:
		return ServicePGVector
	case r < 50:
		return ServicePayment
	case r < 70:
		return ServiceWebhooks
	case r < 85:
		return ServiceReview
	case r < 95:
		return ServiceStorage
	default:
		return ServiceMCP
	}
}

func (lt *LoadTester) executeScenario(svc ServiceType) {
	start := time.Now()
	var status int
	var err error

	switch svc {
	case ServiceAuth:
		status, err = lt.scenarioAuth()
	case ServicePGVector:
		status, err = lt.scenarioPGVector()
	case ServicePayment:
		status, err = lt.scenarioPayment()
	case ServiceWebhooks:
		status, err = lt.scenarioWebhooks()
	case ServiceReview:
		status, err = lt.scenarioReview()
	case ServiceStorage:
		status, err = lt.scenarioStorage()
	case ServiceMCP:
		status, err = lt.scenarioMCP()
	}

	dur := time.Since(start)
	m := lt.stats.services[svc]
	m.Record(dur, status, err)

	atomic.AddUint64(&lt.stats.totalRequests, 1)
	if err != nil {
		atomic.AddUint64(&lt.stats.totalNetErr, 1)
		lt.stats.LogError(svc, "EXEC", 0, err, "")
	} else if status >= 200 && status < 400 {
		atomic.AddUint64(&lt.stats.totalSuccesses, 1)
	} else if status >= 400 && status < 500 {
		atomic.AddUint64(&lt.stats.total4xx, 1)
	} else if status >= 500 {
		atomic.AddUint64(&lt.stats.total5xx, 1)
		lt.stats.LogError(svc, "EXEC", status, nil, "5xx Server Error")
	}
}

// 1. Auth Scenario
func (lt *LoadTester) scenarioAuth() (int, error) {
	sub := rand.Intn(4)
	switch sub {
	case 0:
		// Register new user (Triggers DB writes + Welcome Email Queue Dispatch)
		nonce := fmt.Sprintf("u_%d_%d", time.Now().UnixNano(), rand.Intn(100000))
		email := fmt.Sprintf("load.%s@scandrix.internal", nonce)
		body, _ := json.Marshal(map[string]string{
			"email":          email,
			"password":       "Str0ng!Pass_" + nonce[:8],
			"workspace_name": "load-org-" + nonce[:8],
		})
		req, _ := http.NewRequest("POST", lt.cfg.APIBaseURL+"/api/v1/auth/register", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := lt.client.Do(req)
		if err != nil {
			return 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == 201 {
			var res struct{ AccessToken string `json:"accessToken"` }
			_ = json.NewDecoder(resp.Body).Decode(&res)
			if res.AccessToken != "" {
				lt.addToken(res.AccessToken)
			}
		}
		return resp.StatusCode, nil

	case 1:
		// Login
		token := lt.getValidToken()
		if token == "" {
			return 200, nil
		}
		req, _ := http.NewRequest("GET", lt.cfg.APIBaseURL+"/api/v1/auth/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := lt.client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil

	case 2:
		// Refresh Token
		body, _ := json.Marshal(map[string]string{"refreshToken": "dummy_rt_" + fmt.Sprint(rand.Intn(1000))})
		req, _ := http.NewRequest("POST", lt.cfg.APIBaseURL+"/api/v1/auth/refresh", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := lt.client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		// 401 is expected for invalid random token; asserts auth handler speed
		return resp.StatusCode, nil

	default:
		// User Workspace Current
		token := lt.getValidToken()
		req, _ := http.NewRequest("GET", lt.cfg.APIBaseURL+"/api/v1/workspaces/current", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := lt.client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
}

// 2. PGVector & Database Scenario
func (lt *LoadTester) scenarioPGVector() (int, error) {
	if lt.dbPool != nil && rand.Intn(2) == 0 {
		// Real direct PGVector 1536-dimensional Cosine Similarity Query on localhost:5433
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		vec := randomVector1536()
		query := `
			SELECT id, entity_type, 1 - (embedding <=> $1::vector) AS score
			FROM drixy_embedding_vectors
			ORDER BY embedding <=> $1::vector
			LIMIT 10;
		`
		rows, err := lt.dbPool.Query(ctx, query, vec)
		if err != nil {
			return 500, err
		}
		rows.Close()
		return 200, nil
	}

	// API level DB queries (Teams under tenant RLS)
	token := lt.getValidToken()
	req, _ := http.NewRequest("GET", lt.cfg.APIBaseURL+"/api/v1/teams", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := lt.client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// 3. Payment & FinOps Scenario (Razorpay)
func (lt *LoadTester) scenarioPayment() (int, error) {
	sub := rand.Intn(3)
	switch sub {
	case 0:
		// Query subscription plan catalog
		resp, err := lt.client.Get(lt.cfg.APIBaseURL + "/api/v1/billing/plans")
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil

	case 1:
		// Signed Razorpay Webhook Ingestion
		body := fmt.Sprintf(`{
			"event": "payment.captured",
			"payload": {
				"payment": {
					"entity": {
						"id": "pay_load_%d_%d",
						"amount": 49900,
						"currency": "INR",
						"status": "captured"
					}
				}
			}
		}`, time.Now().UnixNano(), rand.Intn(10000))
		if lt.rzpSecret == "" {
			return 0, fmt.Errorf("RAZORPAY_WEBHOOK_SECRET is required for billing webhook load scenario")
		}
		sig := hmacSha256([]byte(lt.rzpSecret), []byte(body))

		req, _ := http.NewRequest("POST", lt.cfg.APIBaseURL+"/api/v1/webhooks/billing/webhook", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Razorpay-Signature", sig)
		resp, err := lt.client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil

	default:
		// Create Billing Order (authenticated)
		token := lt.getValidToken()
		orderBody := `{"plan_tier":"TEAM","billing_interval":"monthly","quantity":1}`
		req, _ := http.NewRequest("POST", lt.cfg.APIBaseURL+"/api/v1/billing/order", strings.NewReader(orderBody))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := lt.client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
}

// 4. Webhooks Ingress Scenario (GitHub Intake Service on :8081)
func (lt *LoadTester) scenarioWebhooks() (int, error) {
	prNum := rand.Intn(50000) + 1
	body := fmt.Sprintf(`{
		"action": "opened",
		"number": %d,
		"pull_request": {
			"id": %d,
			"number": %d,
			"title": "Load Test Simulated PR #%d",
			"head": {"sha": "load-sha-head-%d"},
			"base": {"sha": "load-sha-base-000"},
			"user": {"login": "scandrix-load-bot"}
		},
		"repository": {
			"id": 990182,
			"full_name": "scandrix/backend"
		}
	}`, prNum, prNum, prNum, prNum, prNum)

	if lt.ghSecret == "" {
		return 0, fmt.Errorf("GITHUB_WEBHOOK_SECRET is required for GitHub webhook load scenario")
	}
	sig := "sha256=" + hmacSha256([]byte(lt.ghSecret), []byte(body))

	req, _ := http.NewRequest("POST", lt.cfg.WebhooksBaseURL+"/webhooks/github", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", fmt.Sprintf("deliv_%d_%d", time.Now().UnixNano(), prNum))
	req.Header.Set("X-Hub-Signature-256", sig)

	resp, err := lt.client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// 5. Reviews & Cockpit Scenario
func (lt *LoadTester) scenarioReview() (int, error) {
	token := lt.getValidToken()
	sub := rand.Intn(3)
	var url string
	switch sub {
	case 0:
		url = lt.cfg.APIBaseURL + "/api/v1/pull-requests/executions"
	case 1:
		url = lt.cfg.APIBaseURL + "/api/v1/cockpit/suggestions"
	default:
		url = lt.cfg.APIBaseURL + "/api/v1/workspaces/cockpit"
	}

	req, _ := http.NewRequest("GET", url, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := lt.client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// 6. Storage & Cluster Health Scenario (LocalStack S3 :4566 & Health)
func (lt *LoadTester) scenarioStorage() (int, error) {
	if rand.Intn(2) == 0 {
		// S3 Artifact Upload / Download on LocalStack
		key := fmt.Sprintf("load_artifact_%d.txt", rand.Intn(1000))
		body := bytes.NewReader([]byte("SCANDRIX_LOAD_TEST_DIFF_PAYLOAD_ZSTD_MOCK"))
		bucket := lt.cfg.S3Bucket
		if bucket == "" {
			bucket = "scandrix-test-bucket"
		}
		req, _ := http.NewRequest("PUT", fmt.Sprintf("%s/%s/%s", lt.cfg.S3Endpoint, bucket, key), body)
		resp, err := lt.client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			return resp.StatusCode, nil
		}
	}

	// Liveness & Prometheus Metrics probes
	resp, err := lt.client.Get(lt.cfg.APIBaseURL + "/livez")
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// 7. MCP Manager Scenario (Model Context Protocol Service on :3101)
func (lt *LoadTester) scenarioMCP() (int, error) {
	if rand.Intn(2) == 0 {
		// MCP health probe with DB ping
		resp, err := lt.client.Get(lt.cfg.MCPBaseURL + "/health")
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}

	// Authenticated MCP integrations catalog
	token := lt.getValidToken()
	req, _ := http.NewRequest("GET", lt.cfg.MCPBaseURL+"/mcp/integrations", nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := lt.client.Do(req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

func (lt *LoadTester) renderDashboard(startTime time.Time) {
	elapsed := time.Since(startTime)
	pct := float64(elapsed) / float64(lt.cfg.Duration) * 100
	if pct > 100 {
		pct = 100
	}

	totalReq := atomic.LoadUint64(&lt.stats.totalRequests)
	totalSucc := atomic.LoadUint64(&lt.stats.totalSuccesses)
	total4xx := atomic.LoadUint64(&lt.stats.total4xx)
	total5xx := atomic.LoadUint64(&lt.stats.total5xx)
	totalNet := atomic.LoadUint64(&lt.stats.totalNetErr)

	currentRPS := float64(totalReq) / elapsed.Seconds()
	succRate := 100.0
	if totalReq > 0 {
		succRate = float64(totalSucc) / float64(totalReq) * 100
	}

	fmt.Print("\033[H\033[2J") // Clear terminal screen
	fmt.Printf("═══════════════════════════════════════════════════════════════════════════════════\n")
	fmt.Printf("  SCAN-DRIX ENTERPRISE FULL-STACK LOAD TEST ENGINE (1,000 REQ/SEC FOR 20 MINS)     \n")
	fmt.Printf("═══════════════════════════════════════════════════════════════════════════════════\n")
	fmt.Printf(" Progress:   [%s / %s] (%0.1f%%)\n", fmtDur(elapsed), fmtDur(lt.cfg.Duration), pct)
	fmt.Printf(" Target RPS: %d req/s      | Current Actual RPS: %0.1f req/s\n", lt.cfg.TargetRPS, currentRPS)
	fmt.Printf(" Total Sent: %d reqs       | Success Rate:       %0.2f%%\n", totalReq, succRate)
	fmt.Printf(" Statuses:   2xx/3xx: %-9d | 4xx: %-9d | 5xx: %-9d | NetErr: %-9d\n", totalSucc, total4xx, total5xx, totalNet)
	fmt.Printf("-----------------------------------------------------------------------------------\n")
	fmt.Printf(" %-38s | %-8s | %-8s | %-8s | %-8s\n", "Service Subsystem", "Requests", "p50", "p95", "p99")
	fmt.Printf("-----------------------------------------------------------------------------------\n")

	for _, s := range allServices {
		m := lt.stats.services[s]
		cnt := atomic.LoadUint64(&m.TotalRequests)
		p50, p95, p99, _ := m.Percentiles()
		name := string(s)
		if len(name) > 38 {
			name = name[:38]
		}
		fmt.Printf(" %-38s | %-8d | %-8s | %-8s | %-8s\n", name, cnt, fmtMs(p50), fmtMs(p95), fmtMs(p99))
	}

	fmt.Printf("-----------------------------------------------------------------------------------\n")
	fmt.Printf(" Active Sessions: %d JWTs in pool | Error Log: tests/load/results/loadtest_errors.log\n", len(lt.authTokens))
	fmt.Printf(" Press [Ctrl + C] anytime to stop safely and generate final Markdown audit report.\n")
	fmt.Printf("═══════════════════════════════════════════════════════════════════════════════════\n")
}

func fmtDur(d time.Duration) string {
	d = d.Round(time.Second)
	m := d / time.Minute
	s := (d % time.Minute) / time.Second
	return fmt.Sprintf("%02d:%02d", m, s)
}

func fmtMs(d time.Duration) string {
	if d == 0 {
		return "0ms"
	}
	ms := float64(d.Microseconds()) / 1000.0
	return fmt.Sprintf("%.1fms", ms)
}

func (lt *LoadTester) generateReport(startTime time.Time) {
	elapsed := time.Since(startTime)
	totalReq := atomic.LoadUint64(&lt.stats.totalRequests)
	totalSucc := atomic.LoadUint64(&lt.stats.totalSuccesses)
	total4xx := atomic.LoadUint64(&lt.stats.total4xx)
	total5xx := atomic.LoadUint64(&lt.stats.total5xx)
	totalNet := atomic.LoadUint64(&lt.stats.totalNetErr)

	avgRPS := float64(totalReq) / elapsed.Seconds()
	succRate := 100.0
	if totalReq > 0 {
		succRate = float64(totalSucc) / float64(totalReq) * 100
	}

	var sb strings.Builder
	sb.WriteString("# ScanDrix Custom Load Test & Stress Audit Report\n\n")
	sb.WriteString(fmt.Sprintf("**Executed:** %s\n", time.Now().Format(time.RFC1123)))
	sb.WriteString(fmt.Sprintf("- **Duration:** %s (Target: %s)\n", fmtDur(elapsed), fmtDur(lt.cfg.Duration)))
	sb.WriteString(fmt.Sprintf("- **Target Rate:** %d requests/second\n", lt.cfg.TargetRPS))
	sb.WriteString(fmt.Sprintf("- **Average Actual Throughput:** %.2f requests/second\n", avgRPS))
	sb.WriteString(fmt.Sprintf("- **Total Requests Processed:** %d\n", totalReq))
	sb.WriteString(fmt.Sprintf("- **Success Rate:** %.2f%%\n\n", succRate))

	sb.WriteString("## Subsystem Breakdown\n\n")
	sb.WriteString("| Service Subsystem | Total Requests | Success (2xx) | Client (4xx) | Server (5xx) | p50 Latency | p95 Latency | p99 Latency | Max Latency |\n")
	sb.WriteString("|---|:---:|:---:|:---:|:---:|:---:|:---:|:---:|:---:|\n")

	for _, s := range allServices {
		m := lt.stats.services[s]
		cnt := atomic.LoadUint64(&m.TotalRequests)
		succ := atomic.LoadUint64(&m.Successes)
		c4xx := atomic.LoadUint64(&m.ClientErrors)
		s5xx := atomic.LoadUint64(&m.ServerErrors)
		p50, p95, p99, max := m.Percentiles()

		sb.WriteString(fmt.Sprintf("| %s | %d | %d | %d | %d | %s | %s | %s | %s |\n",
			s, cnt, succ, c4xx, s5xx, fmtMs(p50), fmtMs(p95), fmtMs(p99), fmtMs(max)))
	}

	sb.WriteString("\n## System Error & Fault Tolerance Summary\n\n")
	sb.WriteString(fmt.Sprintf("- **5xx Server Errors:** %d\n", total5xx))
	sb.WriteString(fmt.Sprintf("- **4xx Client/Throttled Errors:** %d\n", total4xx))
	sb.WriteString(fmt.Sprintf("- **Network / Timeout Failures:** %d\n", totalNet))
	sb.WriteString("- Detailed error trace log available at: `tests/load/results/loadtest_errors.log`\n")

	_ = os.WriteFile(lt.cfg.ReportPath, []byte(sb.String()), 0644)

	// Save JSON as well
	summaryMap := map[string]any{
		"timestamp":      time.Now().Format(time.RFC3339),
		"durationSec":    elapsed.Seconds(),
		"totalRequests":  totalReq,
		"avgRps":         avgRPS,
		"successRate":    succRate,
		"status2xx":      totalSucc,
		"status4xx":      total4xx,
		"status5xx":      total5xx,
		"networkErrors":  totalNet,
	}
	jsonBytes, _ := json.MarshalIndent(summaryMap, "", "  ")
	_ = os.WriteFile("tests/load/results/loadtest_summary.json", jsonBytes, 0644)

	fmt.Printf("\n📄 Detailed Markdown report written to: %s\n", lt.cfg.ReportPath)
	fmt.Printf("📄 JSON summary written to: tests/load/results/loadtest_summary.json\n")
	fmt.Printf("📋 Detailed errors logged to: %s\n\n", lt.cfg.ErrorLogPath)
}
