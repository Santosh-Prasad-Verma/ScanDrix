package main

import (
	"context"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/scandrix/backend/internal/sandbox/enclave"
)

func main() {
	healthCheck := flag.Bool("healthcheck", false, "probe local clone-enclave /health endpoint and exit")
	flag.Parse()

	addr := strings.TrimSpace(os.Getenv("CLONE_ENCLAVE_ADDR"))
	if addr == "" {
		addr = ":8091"
	}
	if *healthCheck {
		target := addr
		if strings.HasPrefix(target, ":") {
			target = "127.0.0.1" + target
		}
		_, portStr, err := net.SplitHostPort(target)
		port, pErr := strconv.Atoi(portStr)
		if err != nil || pErr != nil || port < 1 || port > 65535 {
			os.Exit(1)
		}
		healthURL := url.URL{
			Scheme: "http",
			Host:   net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
			Path:   "/health",
		}
		client := &http.Client{Timeout: 3 * time.Second}
		resp, err := client.Get(healthURL.String()) // #nosec G704 -- loopback-only self-healthcheck with validated port
		if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		_ = resp.Body.Close()
		os.Exit(0)
	}
	sharedSecret := strings.TrimSpace(os.Getenv("CLONE_ENCLAVE_SHARED_SECRET"))
	if sharedSecret == "" {
		slog.Error("CLONE_ENCLAVE_SHARED_SECRET is required; failing closed instead of booting unauthenticated clone enclave")
		os.Exit(1)
	}
	proxyURL := strings.TrimSpace(os.Getenv("CLONE_ENCLAVE_PROXY_URL"))

	exec := enclave.NewExecutor(enclave.ExecutorConfig{
		EgressProxyURL: proxyURL,
	})
	srv := &http.Server{
		Addr:              addr,
		Handler:           enclave.NewHTTPHandler(exec, sharedSecret),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      3 * time.Minute,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		slog.Info("Starting secretless ScanDrix clone enclave", "addr", addr, "proxy_configured", proxyURL != "")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("clone-enclave HTTP listener error", "error", err)
			os.Exit(1)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}
