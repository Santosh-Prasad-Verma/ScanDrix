package main

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/scandrix/backend/internal/config"
	"github.com/scandrix/backend/internal/sandbox"
	"github.com/scandrix/backend/internal/sandbox/failover"
	"github.com/scandrix/backend/internal/storage"
)

// runFailoverProbe exercises the real Neon Object Storage avatar fallback path
// and verifies configured sandbox provider endpoints without leaking credentials.
func runFailoverProbe() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config for probe: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	fmt.Println("\n[PROBE] Testing Avatar Storage -> Neon Object Storage Primary...")
	neonPrimary := storage.BuildAvatarStorage(storage.AvatarStorageConfig{
		NeonStorageBucket:          cfg.NeonStorageBucket,
		NeonStorageEndpoint:        cfg.NeonStorageEndpoint,
		NeonStorageRegion:          cfg.NeonStorageRegion,
		NeonStorageAccessKeyID:     cfg.NeonStorageAccessKeyID,
		NeonStorageSecretAccessKey: cfg.NeonStorageSecretAccessKey,
		NeonStorageUseCase:         cfg.NeonStorageUseCase,
	})
	if neonPrimary == nil {
		fmt.Println("  SKIP: Neon Object Storage credentials are not configured.")
	} else {
		samplePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 'P', 'R', 'O', 'B', 'E'}
		key := fmt.Sprintf("probe-avatar-%d.png", time.Now().UnixNano())

		uploadedID, upErr := neonPrimary.UploadArtifact(ctx, cfg.AvatarBucket, key, "avatar.png", bytes.NewReader(samplePNG))
		if upErr != nil {
			return fmt.Errorf("neon avatar storage upload failed: %w", upErr)
		}
		got, dlErr := neonPrimary.DownloadArtifact(ctx, cfg.AvatarBucket, key)
		if dlErr != nil || !bytes.Equal(got, samplePNG) {
			_ = neonPrimary.DeleteArtifact(ctx, cfg.AvatarBucket, key)
			return fmt.Errorf("neon avatar storage download verification failed: err=%v bytes=%d", dlErr, len(got))
		}
		if delErr := neonPrimary.DeleteArtifact(ctx, cfg.AvatarBucket, key); delErr != nil {
			return fmt.Errorf("neon avatar storage delete failed: %w", delErr)
		}
		fmt.Printf("  OK: Primary upload (%s) -> Neon bucket=%q -> download (%dB exact match) -> deleted cleanly.\n",
			uploadedID, cfg.NeonStorageBucket, len(got))
	}

	fmt.Println("[PROBE] Checking Ordered Sandbox Failover Chain...")
	provider := sandbox.NewSandboxProviderFromConfig(cfg)
	if fp, ok := provider.(*failover.FailoverProvider); ok {
		fmt.Printf("  OK: Active failover order = %v\n", fp.SlotOrder())
	} else {
		fmt.Printf("  OK: Provider = %T (available=%v)\n", provider, provider.IsAvailable())
	}

	client := &http.Client{Timeout: 10 * time.Second}
	checkGet := func(label, targetURL string, headers map[string]string) {
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if reqErr != nil {
			fmt.Printf("  WARN: %s request error: %v\n", label, reqErr)
			return
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, doErr := client.Do(req)
		if doErr != nil {
			fmt.Printf("  WARN: %s network error: %v\n", label, doErr)
			return
		}
		_ = resp.Body.Close()
		fmt.Printf("  OK: %s -> HTTP %d\n", label, resp.StatusCode)
	}

	if cfg.E2BAPIKey != "" {
		ep := strings.TrimRight(cfg.E2BEndpoint, "/")
		if ep == "" {
			ep = "https://api.e2b.dev"
		}
		checkGet("e2b-primary", ep+"/sandboxes", map[string]string{"X-API-Key": cfg.E2BAPIKey})
	}
	if cfg.E2BFallbackAPIKey != "" {
		ep := strings.TrimRight(cfg.E2BFallbackEndpoint, "/")
		if ep == "" {
			ep = "https://api.e2b.dev"
		}
		checkGet("e2b-fallback", ep+"/sandboxes", map[string]string{"X-API-Key": cfg.E2BFallbackAPIKey})
	}
	if !cfg.VercelSandboxEnabled || cfg.VercelToken == "" {
		fmt.Printf("  INFO: vercel standby (VERCEL_SANDBOX_ENABLED=%v, token_set=%v)\n", cfg.VercelSandboxEnabled, cfg.VercelToken != "")
	} else {
		vercelURL := "https://api.vercel.com/v1/sandboxes"
		var qp []string
		if cfg.VercelTeamID != "" {
			qp = append(qp, "teamId="+cfg.VercelTeamID)
		} else if cfg.VercelAccountSlug != "" {
			qp = append(qp, "slug="+cfg.VercelAccountSlug)
		}
		if cfg.VercelProjectID != "" {
			qp = append(qp, "project="+cfg.VercelProjectID)
		}
		if len(qp) > 0 {
			vercelURL += "?" + strings.Join(qp, "&")
		}
		checkGet("vercel-sandbox", vercelURL, map[string]string{"Authorization": "Bearer " + cfg.VercelToken})
	}
	if cfg.InstaboxAPIKey == "" {
		fmt.Printf("  INFO: instabox standby (INSTABOX_API_KEY not set)\n")
	} else {
		ibURL := strings.TrimRight(cfg.InstaboxAPIURL, "/")
		ibURL = strings.TrimSuffix(ibURL, "/v1")
		if ibURL == "" {
			ibURL = "https://api.instabox.sh"
		}
		checkGet("instabox", ibURL+"/v1/machines?limit=1", map[string]string{"Authorization": "Bearer " + cfg.InstaboxAPIKey})
	}
	if cfg.SandscaleAPIKey == "" {
		fmt.Printf("  INFO: sandscale standby (SANDSCALE_API_KEY not set)\n")
	} else {
		scURL := strings.TrimRight(cfg.SandscaleAPIURL, "/")
		scURL = strings.TrimSuffix(scURL, "/api/v1/sandbox")
		scURL = strings.TrimSuffix(scURL, "/api/v1")
		if scURL == "" {
			scURL = "https://api.sandscale.dev"
		}
		checkGet("sandscale", scURL+"/api/v1/sandbox/instances?limit=1", map[string]string{"Authorization": "Bearer " + cfg.SandscaleAPIKey})
	}

	return nil
}
