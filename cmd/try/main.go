package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	scandrixMiddleware "github.com/scandrix/backend/internal/api/middleware"
	"github.com/scandrix/backend/internal/cache"
	"github.com/scandrix/backend/internal/cache/limiter"
	"github.com/scandrix/backend/internal/rules"
	"github.com/scandrix/backend/internal/try"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	port := 8082
	slog.Info("Starting ScanDrix Public Try PR Review Service", "port", port)

	evaluator, err := rules.NewEvaluator(rules.DefaultCatalog())
	if err != nil {
		slog.Error("Failed initializing default rules", "error", err)
		os.Exit(1)
	}

	ctx := context.Background()
	rateLimiter := try.NewRateLimiter(2, 1*time.Hour)
	rateLimiter.SetFailClosed(limiter.DistributedRequired())
	featuredRegistry := try.NewFeaturedRegistry()
	publicService := try.NewPublicReviewService(rateLimiter, featuredRegistry, evaluator)

	if redisURL := strings.TrimSpace(os.Getenv("REDIS_URL")); redisURL != "" {
		cacheClient, rcErr := cache.NewClient(ctx, redisURL)
		if rcErr != nil {
			slog.Warn("Redis connection failed for Try PR service", "error", rcErr)
		} else {
			defer cacheClient.Close()
			publicService.SetCacheClient(cacheClient.Raw())
			slog.Info("Redis distributed rate limiting attached to Try PR service")
		}
	} else if limiter.DistributedRequired() {
		slog.Error("REDIS_URL not configured in distributed environment; /public/review-pr will fail closed")
	}

	r := buildTryRouter(scandrixMiddleware.DefaultCORSConfig(), publicService, featuredRegistry)

	server := &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           r,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("Try playground server failed", "error", err)
			os.Exit(1)
		}
	}()

	<-sigCtx.Done()
	slog.Info("Shutting down Try playground server gracefully...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = server.Shutdown(shutdownCtx)
	publicService.Stop()
}

func buildTryRouter(
	corsCfg scandrixMiddleware.CORSConfig,
	publicService *try.PublicReviewService,
	featuredRegistry *try.FeaturedRegistry,
) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(scandrixMiddleware.RequestBodyLimit(1 << 20))
	r.Use(scandrixMiddleware.SecurityHeaders)
	r.Use(scandrixMiddleware.CORS(corsCfg))
	r.Use(middleware.Timeout(30 * time.Second))

	// Embedded Web Playground UI
	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		html := `<!DOCTYPE html>
<html lang="en">
<head>
    <meta charset="UTF-8">
    <title>Try ScanDrix — Live Public PR & Diff Code Review Playground</title>
    <style>
        body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, sans-serif; background: #0b0f19; color: #f8fafc; margin: 0; padding: 40px; }
        .container { max-width: 900px; margin: 0 auto; background: #131b2e; padding: 36px; border-radius: 16px; border: 1px solid #1e293b; box-shadow: 0 20px 40px rgba(0,0,0,0.6); }
        h1 { color: #38bdf8; margin-top: 0; font-size: 28px; }
        p { color: #94a3b8; line-height: 1.5; }
        .tabs { display: flex; gap: 12px; margin-bottom: 20px; border-bottom: 1px solid #334155; padding-bottom: 12px; }
        .tab-btn { background: transparent; border: none; color: #94a3b8; font-size: 15px; font-weight: 600; cursor: pointer; padding: 8px 16px; border-radius: 6px; }
        .tab-btn.active { background: #0284c7; color: white; }
        input[type="text"] { width: 100%; background: #0b0f19; color: #e2e8f0; border: 1px solid #334155; border-radius: 8px; padding: 14px; font-size: 15px; box-sizing: border-box; margin-bottom: 12px; }
        textarea { width: 100%; height: 220px; background: #0b0f19; color: #e2e8f0; border: 1px solid #334155; border-radius: 8px; padding: 14px; font-family: monospace; font-size: 14px; box-sizing: border-box; }
        button.submit-btn { background: #0284c7; color: white; border: none; padding: 14px 28px; border-radius: 8px; font-size: 15px; font-weight: bold; cursor: pointer; margin-top: 12px; transition: background 0.2s; }
        button.submit-btn:hover { background: #0369a1; }
        #results { margin-top: 24px; padding: 20px; background: #0b0f19; border: 1px solid #1e293b; border-radius: 10px; white-space: pre-wrap; font-family: monospace; font-size: 13px; display: none; }
        .card-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 16px; margin-top: 16px; }
        .card { background: #0b0f19; border: 1px solid #334155; border-radius: 8px; padding: 16px; cursor: pointer; transition: border-color 0.2s; }
        .card:hover { border-color: #38bdf8; }
        .card-title { font-weight: bold; color: #38bdf8; margin-bottom: 6px; }
        .card-desc { font-size: 13px; color: #94a3b8; }
    </style>
</head>
<body>
    <div class="container">
        <h1>🛡️ ScanDrix Public Assurance Engine</h1>
        <p>Review any public GitHub Pull Request or paste a unified diff for real-time automated security analysis.</p>

        <div class="tabs">
            <button class="tab-btn active" onclick="setMode('pr')">GitHub PR URL</button>
            <button class="tab-btn" onclick="setMode('featured')">Featured PRs</button>
        </div>

        <div id="prSection">
            <input type="text" id="prUrlInput" placeholder="https://github.com/owner/repo/pull/123" value="https://github.com/facebook/react/pull/24589" />
            <button class="submit-btn" onclick="reviewPublicPR()">Review Public Pull Request</button>
        </div>

        <div id="featuredSection" style="display:none;">
            <div class="card-grid" id="featuredGrid"></div>
        </div>

        <div id="results"></div>
    </div>

    <script>
        var mode = 'pr';
        function setMode(m) {
            mode = m;
            document.querySelectorAll('.tab-btn').forEach(function(b, idx) {
                b.classList.toggle('active', (m === 'pr' && idx === 0) || (m === 'featured' && idx === 1));
            });
            document.getElementById('prSection').style.display = m === 'pr' ? 'block' : 'none';
            document.getElementById('featuredSection').style.display = m === 'featured' ? 'block' : 'none';
            if (m === 'featured') loadFeatured();
        }

        function loadFeatured() {
            fetch('/public/featured-reviews')
                .then(function(res) { return res.json(); })
                .then(function(data) {
                    var grid = document.getElementById('featuredGrid');
                    grid.textContent = '';
                    (data.items || []).forEach(function(i) {
                        var card = document.createElement('div');
                        card.className = 'card';
                        card.addEventListener('click', function() { loadFeaturedDetail(i.slug); });
                        var title = document.createElement('div');
                        title.className = 'card-title';
                        title.textContent = i.pr.owner + '/' + i.pr.repo + ' #' + i.pr.prNumber;
                        var desc = document.createElement('div');
                        desc.className = 'card-desc';
                        desc.textContent = i.highlight || i.pr.title;
                        var meta = document.createElement('div');
                        meta.style.marginTop = '8px';
                        meta.style.color = '#ef4444';
                        meta.style.fontWeight = 'bold';
                        meta.style.fontSize = '12px';
                        meta.textContent = i.issuesCount + ' defect(s) detected';
                        card.appendChild(title);
                        card.appendChild(desc);
                        card.appendChild(meta);
                        grid.appendChild(card);
                    });
                });
        }

        function loadFeaturedDetail(slug) {
            var resDiv = document.getElementById('results');
            resDiv.style.display = 'block';
            resDiv.innerText = 'Loading snapshot...';
            fetch('/public/featured-reviews/' + slug)
                .then(function(res) { return res.json(); })
                .then(function(data) {
                    resDiv.innerText = JSON.stringify(data, null, 2);
                });
        }

        function reviewPublicPR() {
            var prUrl = document.getElementById('prUrlInput').value;
            var resDiv = document.getElementById('results');
            resDiv.style.display = 'block';
            resDiv.innerText = 'Scraping and analyzing public pull request...';

            var fp = localStorage.getItem('scandrix_fp');
            if (!fp) {
                fp = 'fp-' + Math.random().toString(36).substring(2, 15);
                localStorage.setItem('scandrix_fp', fp);
            }

            fetch('/public/review-pr', {
                method: 'POST',
                headers: {'Content-Type': 'application/json'},
                body: JSON.stringify({ prUrl: prUrl, fingerprint: fp })
            })
            .then(function(resp) {
                return resp.json().then(function(data) {
                    if (!resp.ok) {
                        resDiv.innerText = 'Error: ' + JSON.stringify(data, null, 2);
                        return;
                    }

                    var jobId = data.jobId;
                    resDiv.innerText = 'Queued (Job ' + jobId + '). Polling for results...\n' + JSON.stringify(data.pr, null, 2);
                    var pollInterval = setInterval(function() {
                        fetch('/public/review/jobs/' + jobId + '?omit=payload')
                            .then(function(pResp) { return pResp.json(); })
                            .then(function(pData) {
                                if (pData.status === 'COMPLETED' || pData.status === 'FAILED') {
                                    clearInterval(pollInterval);
                                    resDiv.innerText = JSON.stringify(pData, null, 2);
                                }
                            });
                    }, 1500);
                });
            })
            .catch(function(e) {
                resDiv.innerText = 'Request error: ' + e.message;
            });
        }
    </script>
</body>
</html>`
		_, _ = w.Write([]byte(html))
	})

	// Public API Endpoints

	// 1. GET /public/featured-reviews
	r.Get("/public/featured-reviews", func(w http.ResponseWriter, r *http.Request) {
		summaries := featuredRegistry.ListSummaries()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": summaries,
		})
	})

	// 2. GET /public/featured-reviews/{slug}
	r.Get("/public/featured-reviews/{slug}", func(w http.ResponseWriter, r *http.Request) {
		slug := chi.URLParam(r, "slug")
		detail, ok := featuredRegistry.GetDetail(slug)
		if !ok {
			http.Error(w, `{"error":"featured review not found"}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(detail)
	})

	// 3. POST /public/review-pr
	r.Post("/public/review-pr", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var req try.EnqueueRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, `{"code":"invalid_request","message":"invalid json payload"}`, http.StatusBadRequest)
			return
		}
		clientIP := scandrixMiddleware.ExtractClientIP(r)
		if clientIP == "" {
			http.Error(w, `{"code":"invalid_request","message":"client address could not be determined"}`, http.StatusBadRequest)
			return
		}
		req.Fingerprint = clientIP

		res, err := publicService.EnqueueReview(r.Context(), req)
		if err != nil {
			errStr := err.Error()
			code := "upstream_error"
			status := http.StatusBadRequest
			msg := errStr

			if strings.HasPrefix(errStr, "rate_limiter_unavailable") {
				code = "service_unavailable"
				status = http.StatusServiceUnavailable
				w.Header().Set("Retry-After", "5")
			} else if strings.HasPrefix(errStr, "rate_limited") {
				code = "rate_limited"
				status = http.StatusTooManyRequests
			} else if strings.HasPrefix(errStr, "too_large") {
				code = "too_large"
			} else if strings.HasPrefix(errStr, "requires_auth") {
				code = "requires_auth"
			} else if strings.HasPrefix(errStr, "invalid_url") {
				code = "invalid_url"
			} else if strings.HasPrefix(errStr, "invalid_diff") {
				code = "invalid_diff"
			} else {
				slog.Warn("Try review request failed", "error", errStr)
				msg = "Failed processing public pull request review"
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"code":    code,
				"message": msg,
			})
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_ = json.NewEncoder(w).Encode(res)
	})

	// 4. GET /public/review/jobs/{jobId}
	r.Get("/public/review/jobs/{jobId}", func(w http.ResponseWriter, r *http.Request) {
		rawID := chi.URLParam(r, "jobId")
		jobID, err := uuid.Parse(rawID)
		if err != nil {
			http.Error(w, `{"code":"invalid_job_id","message":"malformed job UUID"}`, http.StatusBadRequest)
			return
		}

		omitPayload := r.URL.Query().Get("omit") == "payload"
		job, ok := publicService.GetJob(jobID, omitPayload)
		if !ok {
			http.Error(w, `{"code":"not_found","message":"job not found"}`, http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(job)
	})

	return r
}
