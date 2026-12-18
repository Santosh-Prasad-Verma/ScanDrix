package controllers_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/scandrix/backend/internal/api/controllers"
	"github.com/scandrix/backend/internal/auth"
	"github.com/scandrix/backend/internal/auth/mailer"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/database"
	teammembers "github.com/scandrix/backend/internal/organization/domain/teammembers"
	"github.com/scandrix/backend/internal/organization/infrastructure/repositories"
	"github.com/scandrix/backend/pkg/models"
	"github.com/stretchr/testify/require"
)

const (
	proofJWTSecret      = "concurrency-proof-jwt-secret-32chars!"
	proofStrongPassword = "Zx9#Qm4!Kp7@Wv2$Rn5&"
)

var (
	authProofOnce         sync.Once
	authProofInitErr      error
	authProofDBName       string
	authProofSchema       string
	authProofRole         string
	authProofControlAdmin *pgxpool.Pool
	authProofAdmin        *pgxpool.Pool
	authProofPool         *pgxpool.Pool
	authProofRepo         *database.Repository
)

func TestMain(m *testing.M) {
	code := m.Run()
	if authProofPool != nil {
		authProofPool.Close()
	}
	if authProofAdmin != nil {
		authProofAdmin.Close()
	}
	if authProofControlAdmin != nil {
		ctx := context.Background()
		if authProofDBName != "" {
			_, _ = authProofControlAdmin.Exec(ctx, "DROP DATABASE IF EXISTS "+authProofDBName+" WITH (FORCE)")
		}
		if authProofRole != "" {
			_, _ = authProofControlAdmin.Exec(ctx, "DROP ROLE IF EXISTS "+authProofRole)
		}
		authProofControlAdmin.Close()
	}
	os.Exit(code)
}

func randomProofHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.ReplaceAll(uuid.NewString(), "-", "")[:n*2]
	}
	return hex.EncodeToString(b)
}

func readProofDSN() string {
	// Only run live DB concurrency proofs when an explicit opt-in test DSN is set.
	// Never read .env DIRECT_URL so local test runs cannot
	// touch staging or production databases.
	for _, k := range []string{
		"SCANDRIX_ANALYTICS_TEST_DATABASE_URL",
		"SCANDRIX_TEST_DATABASE_URL",
	} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func initAuthProofDB() {
	dsn := readProofDSN()
	if dsn == "" {
		authProofInitErr = fmt.Errorf("no test Postgres DSN available (SCANDRIX_ANALYTICS_TEST_DATABASE_URL / SCANDRIX_TEST_DATABASE_URL unset)")
		return
	}
	if err := database.ValidateSafeTestDSN(dsn); err != nil {
		authProofInitErr = err
		return
	}

	ctx := context.Background()
	controlCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		authProofInitErr = fmt.Errorf("parse control admin pool config: %w", err)
		return
	}
	controlCfg.MaxConns = 1
	controlAdmin, err := pgxpool.NewWithConfig(ctx, controlCfg)
	if err != nil {
		authProofInitErr = fmt.Errorf("connect control admin pool: %w", err)
		return
	}
	if err := controlAdmin.Ping(ctx); err != nil {
		controlAdmin.Close()
		authProofInitErr = fmt.Errorf("ping control admin pool: %w", err)
		return
	}

	suffix := randomProofHex(6)
	dbName := "authproof_" + suffix
	role := "authproof_role_" + suffix

	if _, err := controlAdmin.Exec(ctx, "CREATE DATABASE "+dbName+" ENCODING 'UTF8'"); err != nil {
		controlAdmin.Close()
		authProofInitErr = fmt.Errorf("create proof database: %w", err)
		return
	}
	if _, err := controlAdmin.Exec(ctx, fmt.Sprintf("CREATE ROLE %s WITH NOLOGIN NOSUPERUSER NOBYPASSRLS; GRANT %s TO CURRENT_USER;", role, role)); err != nil {
		_, _ = controlAdmin.Exec(ctx, "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
		controlAdmin.Close()
		authProofInitErr = fmt.Errorf("create proof role: %w", err)
		return
	}

	dbCfg := controlCfg.Copy()
	dbCfg.ConnConfig.Database = dbName
	dbCfg.MaxConns = 2
	admin, err := pgxpool.NewWithConfig(ctx, dbCfg)
	cleanupControl := func() {
		if admin != nil {
			admin.Close()
			admin = nil
		}
		_, _ = controlAdmin.Exec(ctx, "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
		_, _ = controlAdmin.Exec(ctx, "DROP ROLE IF EXISTS "+role)
		controlAdmin.Close()
	}
	if err != nil {
		cleanupControl()
		authProofInitErr = fmt.Errorf("connect proof database pool: %w", err)
		return
	}

	migrationsDir := filepath.Join("..", "..", "..", "..", "migrations")
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		cleanupControl()
		authProofInitErr = fmt.Errorf("read migrations dir: %w", err)
		return
	}
	migPattern := regexp.MustCompile(`^[0-9]+_.*\.sql$`)
	var files []string
	for _, entry := range entries {
		if entry.IsDir() || !migPattern.MatchString(entry.Name()) {
			continue
		}
		if entry.Name() == "053_supabase_security_lockdown.sql" {
			continue
		}
		files = append(files, entry.Name())
	}
	sort.Strings(files)

	setupConn, err := admin.Acquire(ctx)
	if err != nil {
		cleanupControl()
		authProofInitErr = fmt.Errorf("acquire proof setup conn: %w", err)
		return
	}
	cleanupSetupErr := func() {
		if setupConn != nil {
			setupConn.Release()
			setupConn = nil
		}
		cleanupControl()
	}

	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(migrationsDir, name))
		if err != nil {
			cleanupSetupErr()
			authProofInitErr = fmt.Errorf("read migration %s: %w", name, err)
			return
		}
		if _, err := setupConn.Exec(ctx, string(raw)); err != nil {
			cleanupSetupErr()
			authProofInitErr = fmt.Errorf("apply migration %s: %w", name, err)
			return
		}
	}

	grantSQL := fmt.Sprintf(`
		GRANT USAGE ON SCHEMA public TO %s;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO %s;
		GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO %s;
		GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO %s;
		ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %s;
		ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO %s;
	`, role, role, role, role, role, role)
	if _, err := setupConn.Exec(ctx, grantSQL); err != nil {
		cleanupSetupErr()
		authProofInitErr = fmt.Errorf("grant proof privileges: %w", err)
		return
	}
	setupConn.Release()
	setupConn = nil

	cfg := dbCfg.Copy()
	cfg.MaxConns = 6
	cfg.MinConns = 5
	cfg.AfterConnect = func(cctx context.Context, conn *pgx.Conn) error {
		if _, err := conn.Exec(cctx, fmt.Sprintf("SET ROLE %s;", role)); err != nil {
			return err
		}
		return nil
	}

	userPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		cleanupControl()
		authProofInitErr = fmt.Errorf("create proof user pool: %w", err)
		return
	}

	authProofDBName = dbName
	authProofSchema = "public"
	authProofRole = role
	authProofControlAdmin = controlAdmin
	authProofAdmin = admin
	authProofPool = userPool
	authProofRepo = database.NewRepository(database.NewClientWithPool(userPool))
}

func authProofRepository(t *testing.T) (*database.Repository, *pgxpool.Pool, *pgxpool.Pool, string) {
	t.Helper()
	authProofOnce.Do(initAuthProofDB)
	if authProofInitErr != nil {
		t.Skipf("Skipping live DB concurrency proof: %v", authProofInitErr)
	}
	require.NotNil(t, authProofRepo)
	return authProofRepo, authProofPool, authProofAdmin, authProofSchema
}

type noOpRateLimiter struct{}

func (noOpRateLimiter) Allow(context.Context, string, float64) (*limiter.RateLimitResult, error) {
	return &limiter.RateLimitResult{
		Allowed:    true,
		Remaining:  999999,
		ResetAfter: time.Minute,
	}, nil
}

type capturingAuthMailer struct {
	*mailer.NoopSender
	mu          sync.Mutex
	confirmURLs []string
}

func newCapturingAuthMailer() *capturingAuthMailer {
	return &capturingAuthMailer{NoopSender: mailer.NewNoopSender()}
}

func (m *capturingAuthMailer) SendEmailConfirmation(ctx context.Context, recipientEmail, confirmURL string) error {
	m.mu.Lock()
	m.confirmURLs = append(m.confirmURLs, confirmURL)
	m.mu.Unlock()
	return m.NoopSender.SendEmailConfirmation(ctx, recipientEmail, confirmURL)
}

func (m *capturingAuthMailer) firstConfirmToken() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.confirmURLs) == 0 {
		return ""
	}
	parsed, err := url.Parse(m.confirmURLs[0])
	if err != nil {
		return ""
	}
	return parsed.Query().Get("token")
}

func newProofAuthController(t *testing.T, repo *database.Repository, mail *capturingAuthMailer) (*controllers.AuthController, *auth.Authenticator) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	authSvc := auth.NewAuthenticator(proofJWTSecret)
	authSvc.SetRevocationChecker(func(ctx context.Context, u uuid.UUID, issuedAt int64) bool {
		revoked, err := repo.IsAccessTokenRevoked(ctx, u, issuedAt)
		if err != nil {
			return true
		}
		return revoked
	})
	ctrl := controllers.NewAuthController(authSvc, repo)
	ctrl.SetCacheClient(cache.NewClientFromRedis(rdb))
	ctrl.SetJWTSecret(proofJWTSecret)
	ctrl.SetAppBaseURL("https://app.scandrix.dev")
	ctrl.SetRequireEmailVerification(true)
	ctrl.SetMailer(mail)
	ctrl.SetRateLimiter(noOpRateLimiter{})
	ctrl.SetRegisterRateLimiter(noOpRateLimiter{})
	ctrl.SetAccountLimiter(noOpRateLimiter{})
	return ctrl, authSvc
}

func seedProofWorkspaceAndOwner(t *testing.T, repo *database.Repository, status string) (uuid.UUID, *database.UserRecord) {
	t.Helper()
	ctx := context.Background()
	nonce := uuid.NewString()[:8]
	email := fmt.Sprintf("owner-%s@scandrix-proof.test", nonce)
	hash, err := auth.HashPassword(proofStrongPassword)
	require.NoError(t, err)
	ws := &models.Workspace{
		ID:     uuid.New(),
		Slug:   "proof-org-" + nonce,
		Name:   "Proof Org " + nonce,
		Status: models.TenantStatusActive,
	}
	user, err := repo.CreateWorkspaceWithUserAndStatus(ctx, ws, email, hash, "owner", "Proof Owner", status)
	require.NoError(t, err)
	require.NotNil(t, user)
	return ws.ID, user
}

func TestConcurrencyProof_SignupRaceAndAntiEnumeration(t *testing.T) {
	repo, _, admin, schema := authProofRepository(t)
	mail := newCapturingAuthMailer()
	ctrl, _ := newProofAuthController(t, repo, mail)
	router := ctrl.Routes()

	nonce := strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	canonicalTarget := fmt.Sprintf("alicesmith%s@gmail.com", nonce)
	orgPrefix := "RaceCorp " + nonce
	variants := []string{
		fmt.Sprintf("Alice.Smith.%s@gmail.com", nonce),
		fmt.Sprintf("  alice.smith.%s+promo1@GMAIL.COM  ", nonce),
		fmt.Sprintf("a.l.i.c.e.s.m.i.t.h.%s@googlemail.com", nonce),
		fmt.Sprintf("alice.smith.%s+dup99@googlemail.com", nonce),
		fmt.Sprintf("\uff41\uff4c\uff49\uff43\uff45.smith.%s+nfkc@gmail.com", nonce),
	}

	const workers = 25
	type httpResp struct {
		code int
		body string
	}
	resps := make([]httpResp, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]string{
				"email":          variants[idx%len(variants)],
				"password":       proofStrongPassword,
				"display_name":   "Alice Smith",
				"workspace_name": fmt.Sprintf("%s %d", orgPrefix, idx),
			})
			req := httptest.NewRequest(http.MethodPost, "/register", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			<-start
			router.ServeHTTP(rec, req)
			resps[idx] = httpResp{code: rec.Code, body: strings.TrimSpace(rec.Body.String())}
		}(i)
	}
	close(start)
	wg.Wait()

	for i, r := range resps {
		require.Equal(t, http.StatusCreated, r.code, "request %d status must be 201 anti-enum response, body=%s", i, r.body)
		require.Equal(t, resps[0].body, r.body, "all %d responses must be byte-identical anti-enumeration payloads", workers)
		var decoded map[string]any
		require.NoError(t, json.Unmarshal([]byte(r.body), &decoded))
		require.Equal(t, true, decoded["requiresEmailVerification"])
		require.Nil(t, decoded["accessToken"])
	}

	ctx := context.Background()
	var userCount, wsCount int
	require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.users WHERE canonical_email = $1`, schema), canonicalTarget).Scan(&userCount))
	require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.workspaces WHERE name LIKE $1`, schema), orgPrefix+"%").Scan(&wsCount))
	require.Equal(t, 1, userCount, "strictly 1 user row may exist for %d canonical-equivalent Gmail signup requests", workers)
	require.Equal(t, 1, wsCount, "strictly 1 workspace row may survive transaction rollback on duplicate canonical_email")
}

func TestConcurrencyProof_ConfirmEmailRaceAndInactiveUser(t *testing.T) {
	repo, _, admin, schema := authProofRepository(t)

	t.Run("20 parallel POST /confirm-email yield strictly 1 200 and 19 401", func(t *testing.T) {
		mail := newCapturingAuthMailer()
		ctrl, _ := newProofAuthController(t, repo, mail)
		router := ctrl.Routes()

		nonce := strings.ReplaceAll(uuid.NewString()[:8], "-", "")
		email := fmt.Sprintf("confirm-%s@scandrix-proof.test", nonce)
		regPayload, _ := json.Marshal(map[string]string{
			"email":          email,
			"password":       proofStrongPassword,
			"display_name":   "Confirm User",
			"workspace_name": "Confirm Org " + nonce,
		})
		regReq := httptest.NewRequest(http.MethodPost, "/register", bytes.NewReader(regPayload))
		regReq.Header.Set("Content-Type", "application/json")
		regRec := httptest.NewRecorder()
		router.ServeHTTP(regRec, regReq)
		require.Equal(t, http.StatusCreated, regRec.Code)

		ctrl.WaitPendingEmails()
		token := mail.firstConfirmToken()
		require.NotEmpty(t, token, "confirmation email token must be captured")

		const workers = 20
		var okCount, rejectCount atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				body, _ := json.Marshal(map[string]string{"token": token})
				req := httptest.NewRequest(http.MethodPost, "/confirm-email", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				<-start
				router.ServeHTTP(rec, req)
				switch rec.Code {
				case http.StatusOK:
					okCount.Add(1)
				case http.StatusUnauthorized, http.StatusTooManyRequests:
					rejectCount.Add(1)
				default:
					t.Errorf("unexpected status %d: %s", rec.Code, rec.Body.String())
				}
			}()
		}
		close(start)
		wg.Wait()

		require.EqualValues(t, 1, okCount.Load(), "strictly 1 /confirm-email may succeed")
		require.EqualValues(t, workers-1, rejectCount.Load(), "19 concurrent /confirm-email replays must get 401")

		var dbStatus string
		var consumedCount int
		ctx := context.Background()
		require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(`SELECT status::text FROM %s.users WHERE canonical_email = $1`, schema), auth.CanonicalizeEmail(email)).Scan(&dbStatus))
		require.Equal(t, "active", dbStatus)
		require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.email_verification_tokens WHERE canonical_email = $1 AND consumed_at IS NOT NULL`, schema), auth.CanonicalizeEmail(email)).Scan(&consumedCount))
		require.Equal(t, 1, consumedCount)
	})

	t.Run("deactivated inactive user stays inactive on /confirm-email", func(t *testing.T) {
		mail := newCapturingAuthMailer()
		ctrl, _ := newProofAuthController(t, repo, mail)
		router := ctrl.Routes()
		ctx := context.Background()

		_, user := seedProofWorkspaceAndOwner(t, repo, "pending_email")
		rawToken, err := auth.CreateEmailConfirmationToken(user.UUID, user.Email, proofJWTSecret, time.Hour)
		require.NoError(t, err)
		require.NoError(t, repo.CreateEmailVerificationToken(ctx, user.UUID, user.Email, rawToken, time.Hour))
		require.NoError(t, repo.UpdateUserStatus(ctx, user.UUID, "inactive"))

		body, _ := json.Marshal(map[string]string{"token": rawToken})
		req := httptest.NewRequest(http.MethodPost, "/confirm-email", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code)

		var dbStatus string
		require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(`SELECT status::text FROM %s.users WHERE uuid = $1`, schema), user.UUID).Scan(&dbStatus))
		require.Equal(t, "inactive", dbStatus)
	})
}

func TestConcurrencyProof_PasswordResetRaceAndRevocation(t *testing.T) {
	repo, _, _, _ := authProofRepository(t)
	mail := newCapturingAuthMailer()
	ctrl, authSvc := newProofAuthController(t, repo, mail)
	router := ctrl.Routes()
	ctx := context.Background()

	wsID, user := seedProofWorkspaceAndOwner(t, repo, "active")

	accessToken, refreshToken, err := authSvc.GenerateTokenPairWithEmail(user.UUID, wsID, models.RoleOwner, user.Email)
	require.NoError(t, err)
	require.NoError(t, repo.CreateRefreshToken(ctx, user.UUID, refreshToken, time.Now().Add(24*time.Hour)))

	// Sleep slightly >1s? Actually iat <= revoked_before guarantees same-second OR later revocation revokes pre-existing tokens.
	resetToken, err := auth.CreatePasswordResetToken(user.UUID, user.Email, user.Password, proofJWTSecret, 15*time.Minute)
	require.NoError(t, err)

	// Precondition: old access token works before reset.
	meReq := httptest.NewRequest(http.MethodGet, "/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+accessToken)
	meRec := httptest.NewRecorder()
	router.ServeHTTP(meRec, meReq)
	require.Equal(t, http.StatusOK, meRec.Code)

	const workers = 20
	var okCount, rejectCount atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	newPass := "Updated#Pass9!Valid2$"

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload, _ := json.Marshal(map[string]string{
				"token":        resetToken,
				"new_password": fmt.Sprintf("%s%d", newPass, idx),
			})
			req := httptest.NewRequest(http.MethodPost, "/password/reset", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			<-start
			router.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusOK:
				okCount.Add(1)
			case http.StatusConflict, http.StatusBadRequest:
				// Requests reading pre-reset hash get 409 Conflict from ResetUserPassword CAS;
				// requests reading post-reset hash fail HMAC password-binding signature (400).
				rejectCount.Add(1)
			default:
				t.Errorf("unexpected reset status %d: %s", rec.Code, rec.Body.String())
			}
		}(i)
	}
	close(start)
	wg.Wait()

	require.EqualValues(t, 1, okCount.Load(), "strictly 1 /password/reset may succeed")
	require.EqualValues(t, workers-1, rejectCount.Load(), "19 concurrent /password/reset replays must be rejected (409 or 400)")

	// Pre-reset access token and refresh token must both be revoked.
	meAfterReq := httptest.NewRequest(http.MethodGet, "/me", nil)
	meAfterReq.Header.Set("Authorization", "Bearer "+accessToken)
	meAfterRec := httptest.NewRecorder()
	router.ServeHTTP(meAfterRec, meAfterReq)
	require.Equal(t, http.StatusUnauthorized, meAfterRec.Code)

	refPayload, _ := json.Marshal(map[string]string{"refresh_token": refreshToken})
	refReq := httptest.NewRequest(http.MethodPost, "/refresh", bytes.NewReader(refPayload))
	refReq.Header.Set("Content-Type", "application/json")
	refRec := httptest.NewRecorder()
	router.ServeHTTP(refRec, refReq)
	require.Equal(t, http.StatusUnauthorized, refRec.Code)
}

func TestConcurrencyProof_MFAChallengeAndBackupCodeRace(t *testing.T) {
	t.Setenv("INTEGRATION_ENCRYPTION_KEY", "proof-mfa-integration-key-32bytes!")
	repo, _, _, _ := authProofRepository(t)
	ctx := context.Background()

	t.Run("20 parallel POST /mfa/challenge with same backup code yield 1 200 and 19 401", func(t *testing.T) {
		mail := newCapturingAuthMailer()
		ctrl, authSvc := newProofAuthController(t, repo, mail)
		router := ctrl.Routes()

		wsID, user := seedProofWorkspaceAndOwner(t, repo, "active")
		secret, err := auth.GenerateTOTPSecret()
		require.NoError(t, err)
		plainCodes, hashedCodes, err := auth.GenerateBackupCodes(8)
		require.NoError(t, err)
		require.NoError(t, repo.SetPendingMFASetup(ctx, user.UUID, secret, hashedCodes))
		require.NoError(t, repo.EnableUserMFA(ctx, user.UUID))

		const workers = 20
		challengeTokens := make([]string, workers)
		for i := 0; i < workers; i++ {
			tok, err := authSvc.GenerateMFAChallengeToken(user.UUID, wsID, models.RoleOwner, user.Email)
			require.NoError(t, err)
			challengeTokens[i] = tok
		}

		var okCount, rejectCount atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				body, _ := json.Marshal(map[string]string{
					"mfaChallengeToken": challengeTokens[idx],
					"code":              plainCodes[0],
				})
				req := httptest.NewRequest(http.MethodPost, "/mfa/challenge", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				<-start
				router.ServeHTTP(rec, req)
				switch rec.Code {
				case http.StatusOK:
					okCount.Add(1)
				case http.StatusUnauthorized, http.StatusTooManyRequests:
					rejectCount.Add(1)
				default:
					t.Errorf("unexpected status %d: %s", rec.Code, rec.Body.String())
				}
			}(i)
		}
		close(start)
		wg.Wait()

		require.EqualValues(t, 1, okCount.Load(), "single-use backup code must succeed at most once")
		require.EqualValues(t, workers-1, rejectCount.Load())

		state, err := repo.GetUserMFAState(ctx, user.UUID)
		require.NoError(t, err)
		require.Len(t, state.BackupCodeHashes, len(hashedCodes)-1)
	})

	t.Run("20 parallel POST /mfa/challenge replaying same challenge JTI yield 1 200 and 19 401", func(t *testing.T) {
		mail := newCapturingAuthMailer()
		ctrl, authSvc := newProofAuthController(t, repo, mail)
		router := ctrl.Routes()

		wsID, user := seedProofWorkspaceAndOwner(t, repo, "active")
		secret, err := auth.GenerateTOTPSecret()
		require.NoError(t, err)
		_, hashedCodes, err := auth.GenerateBackupCodes(8)
		require.NoError(t, err)
		require.NoError(t, repo.SetPendingMFASetup(ctx, user.UUID, secret, hashedCodes))
		require.NoError(t, repo.EnableUserMFA(ctx, user.UUID))

		challengeTok, err := authSvc.GenerateMFAChallengeToken(user.UUID, wsID, models.RoleOwner, user.Email)
		require.NoError(t, err)
		totpCode, err := auth.GenerateTOTPCode(secret, time.Now().UTC())
		require.NoError(t, err)

		const workers = 20
		var okCount, rejectCount atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				body, _ := json.Marshal(map[string]string{
					"mfaChallengeToken": challengeTok,
					"code":              totpCode,
				})
				req := httptest.NewRequest(http.MethodPost, "/mfa/challenge", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				<-start
				router.ServeHTTP(rec, req)
				switch rec.Code {
				case http.StatusOK:
					okCount.Add(1)
				case http.StatusUnauthorized, http.StatusTooManyRequests:
					rejectCount.Add(1)
				default:
					t.Errorf("unexpected status %d: %s", rec.Code, rec.Body.String())
				}
			}()
		}
		close(start)
		wg.Wait()

		require.EqualValues(t, 1, okCount.Load(), "single MFA challenge JTI may succeed at most once")
		require.EqualValues(t, workers-1, rejectCount.Load())
	})
}

func TestConcurrencyProof_LicenseSeatsTeamMemberAndTeamDuplicateRace(t *testing.T) {
	repo, userPool, admin, schema := authProofRepository(t)
	ctx := context.Background()

	t.Run("20 parallel POST /license/assign capped at total_seats=3", func(t *testing.T) {
		wsID, owner := seedProofWorkspaceAndOwner(t, repo, "active")
		require.NoError(t, repo.ActivateLicense(ctx, wsID, "KEY-"+wsID.String()[:8], "Seat Corp", "TEAM", 3, time.Now().UTC().Add(30*24*time.Hour), []string{"automated_reviews"}))

		licRouter := controllers.NewLicenseController(repo).Routes()
		const workers = 20
		var okCount, deniedCount atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				payload, _ := json.Marshal(map[string]any{
					"users": []map[string]string{
						{"gitId": fmt.Sprintf("dev-%02d", idx), "gitTool": "github", "licenseStatus": "active"},
					},
				})
				req := httptest.NewRequest(http.MethodPost, "/assign", bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				reqCtx := context.WithValue(req.Context(), auth.WorkspaceContextKey, wsID)
				reqCtx = context.WithValue(reqCtx, auth.AccountContextKey, &models.AccountProfile{
					ID:          owner.UUID,
					WorkspaceID: wsID,
					Role:        models.RoleAdmin,
				})
				rec := httptest.NewRecorder()
				<-start
				licRouter.ServeHTTP(rec, req.WithContext(reqCtx))
				switch rec.Code {
				case http.StatusOK:
					okCount.Add(1)
				case http.StatusForbidden, http.StatusConflict:
					deniedCount.Add(1)
				default:
					t.Errorf("unexpected status %d: %s", rec.Code, rec.Body.String())
				}
			}(i)
		}
		close(start)
		wg.Wait()

		require.EqualValues(t, 3, okCount.Load(), "strictly 3 seats may be assigned")
		require.EqualValues(t, workers-3, deniedCount.Load())

		var seatRows int
		require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.license_seat_assignments WHERE workspace_id = $1 AND license_status = 'active'`, schema), wsID).Scan(&seatRows))
		require.LessOrEqual(t, seatRows, 3)
		require.Equal(t, 3, seatRows)
	})

	t.Run("total_seats=0 and expired license fail closed on POST /license/assign", func(t *testing.T) {
		wsZero, ownerZero := seedProofWorkspaceAndOwner(t, repo, "active")
		require.NoError(t, repo.ActivateLicense(ctx, wsZero, "ZERO-"+wsZero.String()[:8], "Zero Corp", "COMMUNITY", 0, time.Now().UTC().Add(30*24*time.Hour), nil))

		wsExpired, ownerExpired := seedProofWorkspaceAndOwner(t, repo, "active")
		require.NoError(t, repo.ActivateLicense(ctx, wsExpired, "EXP-"+wsExpired.String()[:8], "Expired Corp", "TEAM", 5, time.Now().UTC().Add(-60*24*time.Hour), []string{"automated_reviews"}))

		licRouter := controllers.NewLicenseController(repo).Routes()
		for _, tc := range []struct {
			name    string
			wsID    uuid.UUID
			ownerID uuid.UUID
		}{
			{"zero seats", wsZero, ownerZero.UUID},
			{"expired past grace", wsExpired, ownerExpired.UUID},
		} {
			payload, _ := json.Marshal(map[string]any{
				"users": []map[string]string{
					{"gitId": "denied-dev", "gitTool": "github", "licenseStatus": "active"},
				},
			})
			req := httptest.NewRequest(http.MethodPost, "/assign", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			reqCtx := context.WithValue(req.Context(), auth.WorkspaceContextKey, tc.wsID)
			reqCtx = context.WithValue(reqCtx, auth.AccountContextKey, &models.AccountProfile{
				ID:          tc.ownerID,
				WorkspaceID: tc.wsID,
				Role:        models.RoleAdmin,
			})
			rec := httptest.NewRecorder()
			licRouter.ServeHTTP(rec, req.WithContext(reqCtx))
			require.Equal(t, http.StatusForbidden, rec.Code, "%s must fail closed with 403, got %s", tc.name, rec.Body.String())
		}
	})

	t.Run("20 parallel PostgresTeamMemberRepository.Create capped at total_seats=3", func(t *testing.T) {
		wsID, _ := seedProofWorkspaceAndOwner(t, repo, "active")
		require.NoError(t, repo.ActivateLicense(ctx, wsID, "TM-"+wsID.String()[:8], "Member Corp", "TEAM", 3, time.Now().UTC().Add(30*24*time.Hour), []string{"automated_reviews"}))

		teamCtrl := controllers.NewTeamController(repo).Routes()
		teamPayload, _ := json.Marshal(map[string]string{"name": "Seat Race Team"})
		teamReq := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(teamPayload))
		teamReq.Header.Set("Content-Type", "application/json")
		teamCtx := auth.WithWorkspaceContext(teamReq.Context(), wsID)
		teamCtx = auth.WithAccountContext(teamCtx, &models.AccountProfile{WorkspaceID: wsID, Role: models.RoleOwner})
		teamRec := httptest.NewRecorder()
		teamCtrl.ServeHTTP(teamRec, teamReq.WithContext(teamCtx))
		require.Equal(t, http.StatusCreated, teamRec.Code, teamRec.Body.String())

		var teamID uuid.UUID
		require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(`SELECT id FROM %s.teams WHERE workspace_id = $1 LIMIT 1`, schema), wsID).Scan(&teamID))

		const workers = 20
		hash, err := auth.HashPassword(proofStrongPassword)
		require.NoError(t, err)
		users := make([]*database.UserRecord, workers)
		for i := 0; i < workers; i++ {
			u, err := repo.CreateUser(ctx, fmt.Sprintf("tm-%d-%s@scandrix-proof.test", i, wsID.String()[:6]), hash, "contributor", &wsID)
			require.NoError(t, err)
			users[i] = u
		}

		memberRepo := repositories.NewPostgresTeamMemberRepository(userPool)
		var okCount, quotaErrCount atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				u := users[idx]
				entity := teammembers.NewTeamMemberEntity(wsID, teamID, u.UUID, u.Email, fmt.Sprintf("Dev %d", idx), teammembers.RoleMember)
				<-start
				_, err := memberRepo.Create(ctx, entity)
				if err == nil {
					okCount.Add(1)
				} else if errors.Is(err, database.ErrSeatQuotaExceeded) {
					quotaErrCount.Add(1)
				} else {
					t.Errorf("unexpected error from memberRepo.Create: %v", err)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		require.EqualValues(t, 3, okCount.Load(), "strictly 3 team members may be created under total_seats=3")
		require.EqualValues(t, workers-3, quotaErrCount.Load())

		var activeMembers int
		require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.team_members tm JOIN %s.teams t ON t.id = tm.team_id WHERE t.workspace_id = $1 AND tm.status = true`, schema, schema), wsID).Scan(&activeMembers))
		require.Equal(t, 3, activeMembers)
	})

	t.Run("20 parallel POST /teams with normalized duplicate names yield 1 201 and 19 409", func(t *testing.T) {
		wsID, owner := seedProofWorkspaceAndOwner(t, repo, "active")
		teamCtrl := controllers.NewTeamController(repo).Routes()

		nameVariants := []string{
			"Platform Team",
			"  platform team  ",
			"PLATFORM\u00a0TEAM",
			"\uff30latform   Team",
			"platform   team",
		}

		const workers = 20
		var createdCount, conflictCount atomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup

		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				payload, _ := json.Marshal(map[string]string{
					"name": nameVariants[idx%len(nameVariants)],
				})
				req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				reqCtx := auth.WithWorkspaceContext(req.Context(), wsID)
				reqCtx = auth.WithAccountContext(reqCtx, &models.AccountProfile{
					ID:          owner.UUID,
					WorkspaceID: wsID,
					Role:        models.RoleOwner,
				})
				rec := httptest.NewRecorder()
				<-start
				teamCtrl.ServeHTTP(rec, req.WithContext(reqCtx))
				switch rec.Code {
				case http.StatusCreated:
					createdCount.Add(1)
				case http.StatusConflict:
					conflictCount.Add(1)
				default:
					t.Errorf("unexpected team status %d: %s", rec.Code, rec.Body.String())
				}
			}(i)
		}
		close(start)
		wg.Wait()

		require.EqualValues(t, 1, createdCount.Load(), "strictly 1 team may be created for normalized duplicate names")
		require.EqualValues(t, workers-1, conflictCount.Load(), "19 concurrent normalized duplicate teams must get 409 Conflict")

		var teamRows int
		require.NoError(t, admin.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s.teams WHERE workspace_id = $1`, schema), wsID).Scan(&teamRows))
		require.Equal(t, 1, teamRows)
	})
}
