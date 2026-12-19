package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/scandrix/backend/internal/tunnel"
	"golang.org/x/net/websocket"
)

func runTunnelCmd(args []string) int {
	if len(args) == 0 || args[0] != "connect" {
		fmt.Fprintln(os.Stderr, "Usage: scandrix tunnel connect --ws-url wss://... --target-url http://... --token <sdxtun_...>")
		return 1
	}
	fs := flag.NewFlagSet("tunnel connect", flag.ContinueOnError)
	var wsURL, targetURL, token, caCertPath string
	var reconnect bool
	fs.StringVar(&wsURL, "ws-url", strings.TrimSpace(os.Getenv("SCANDRIX_TUNNEL_WS_URL")), "Gateway WSS URL (e.g. wss://api.scandrix.dev/v1/tunnel/connect)")
	fs.StringVar(&targetURL, "target-url", "", "Internal SCM/MCP HTTP base URL")
	fs.StringVar(&token, "token", strings.TrimSpace(os.Getenv("SCANDRIX_TUNNEL_TOKEN")), "Provisioned tunnel connector token")
	fs.StringVar(&caCertPath, "ca-cert", "", "Optional custom CA PEM bundle path for self-hosted gateway/target")
	fs.BoolVar(&reconnect, "reconnect", true, "Automatically reconnect with backoff when tunnel disconnects")
	if err := fs.Parse(args[1:]); err != nil || wsURL == "" || targetURL == "" || token == "" {
		fmt.Fprintln(os.Stderr, "Error: --ws-url, --target-url, and --token are required.")
		return 1
	}
	if mdm := LoadMDMPolicy(""); mdm.RequireTLS {
		if pu, pErr := url.Parse(wsURL); pErr != nil || pu.Scheme != "wss" {
			fmt.Fprintln(os.Stderr, "Error: MDM require_tls policy forbids non-wss tunnel URLs.")
			return 1
		}
	}

	httpClient, err := newHardenedHTTPClient(caCertPath, 25*time.Second)
	if err != nil {
		fmt.Fprintf(os.Stderr, "HTTP client setup failed: %v\n", err)
		return 1
	}

	cfg, err := websocket.NewConfig(wsURL, "https://scandrix.dev")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Invalid ws-url: %v\n", err)
		return 1
	}
	cfg.Header = http.Header{"Authorization": []string{"Bearer " + token}}
	if strings.TrimSpace(caCertPath) != "" {
		if pemBytes, rErr := os.ReadFile(caCertPath); rErr == nil {
			pool := x509.NewCertPool()
			if pool.AppendCertsFromPEM(pemBytes) {
				cfg.TlsConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	backoff := 2 * time.Second
	for {
		conn, dErr := websocket.DialConfig(cfg)
		if dErr != nil {
			fmt.Fprintf(os.Stderr, "Tunnel dial failed: %v\n", dErr)
			if !reconnect || ctx.Err() != nil {
				return 1
			}
			select {
			case <-ctx.Done():
				return 0
			case <-time.After(backoff):
				backoff = min(backoff*2, 30*time.Second)
				continue
			}
		}
		backoff = 2 * time.Second
		fmt.Printf("Connected ScanDrix Reverse Tunnel -> forwarding to %s\n", targetURL)
		err = tunnel.ServeConnectorLoop(ctx, conn, targetURL, httpClient)
		_ = conn.Close()
		if ctx.Err() != nil || !reconnect {
			if err != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "Tunnel exited: %v\n", err)
				return 1
			}
			return 0
		}
		fmt.Fprintf(os.Stderr, "Tunnel disconnected (%v); reconnecting...\n", err)
		select {
		case <-ctx.Done():
			return 0
		case <-time.After(backoff):
		}
	}
}
