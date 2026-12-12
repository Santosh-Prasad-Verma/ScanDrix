package netguard

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadBodyBounded_ExactLimitAndOversize(t *testing.T) {
	exact, err := ReadBodyBounded(strings.NewReader("12345"), 5)
	if err != nil {
		t.Fatalf("expected exact limit to pass, got %v", err)
	}
	if string(exact) != "12345" {
		t.Fatalf("unexpected body %q", string(exact))
	}

	_, err = ReadBodyBounded(strings.NewReader("123456"), 5)
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("expected ErrPayloadTooLarge on 6/5 bytes, got %v", err)
	}
}

func TestReadErrorSnippet_TruncatesCleanly(t *testing.T) {
	got := ReadErrorSnippet(strings.NewReader("  "+strings.Repeat("x", 100)+"  "), 10)
	if len(got) != 8 { // 2 leading spaces + 8 'x' trimmed = 8
		t.Fatalf("expected capped trimmed snippet length 8, got %d (%q)", len(got), got)
	}
}

func TestWrapBoundedTransport_EnforcesCapAndSkipsSSE(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sse" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: 1234567890abcdef\n\n"))
			return
		}
		if r.URL.Path == "/exact" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("1234567890"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("12345678901"))
	}))
	defer srv.Close()

	client := NewClient(5, Options{
		AllowHTTPLoopback: true,
		MaxResponseBytes:  10,
	})

	respExact, err := client.Get(srv.URL + "/exact")
	if err != nil {
		t.Fatalf("get /exact: %v", err)
	}
	dataExact, err := io.ReadAll(respExact.Body)
	respExact.Body.Close()
	if err != nil || string(dataExact) != "1234567890" {
		t.Fatalf("expected exact body without error, got err=%v data=%q", err, string(dataExact))
	}

	respOver, err := client.Get(srv.URL + "/over")
	if err != nil {
		t.Fatalf("get /over: %v", err)
	}
	_, err = io.ReadAll(respOver.Body)
	respOver.Body.Close()
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("expected ErrPayloadTooLarge from transport wrapper, got %v", err)
	}

	respSSE, err := client.Get(srv.URL + "/sse")
	if err != nil {
		t.Fatalf("get /sse: %v", err)
	}
	dataSSE, err := io.ReadAll(respSSE.Body)
	respSSE.Body.Close()
	if err != nil || !strings.Contains(string(dataSSE), "1234567890abcdef") {
		t.Fatalf("expected SSE stream to bypass byte cap, got err=%v data=%q", err, string(dataSSE))
	}
}

func TestConfigureCustomCA_ClonesTLSConfigAndEnforcesMinTLS12(t *testing.T) {
	origTLS := &tls.Config{
		MinVersion:         tls.VersionTLS10,
		InsecureSkipVerify: false,
		ServerName:         "git.internal.example",
	}
	client := &http.Client{
		Transport: WrapBoundedTransport(&http.Transport{
			TLSClientConfig: origTLS,
		}, 1024),
	}

	pool := x509.NewCertPool()
	if !ConfigureCustomCA(client, pool) {
		t.Fatal("expected ConfigureCustomCA to succeed through boundedTransport")
	}
	tr := unwrapHTTPTransport(client.Transport)
	if tr == nil || tr.TLSClientConfig == nil {
		t.Fatal("expected unwrapped HTTP transport TLSClientConfig")
	}
	if tr.TLSClientConfig == origTLS {
		t.Fatal("expected ConfigureCustomCA to clone TLSClientConfig instead of mutating shared pointer")
	}
	if tr.TLSClientConfig.ServerName != "git.internal.example" {
		t.Fatalf("expected cloned ServerName preserved, got %q", tr.TLSClientConfig.ServerName)
	}
	if tr.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Fatalf("expected MinVersion raised to TLS 1.2, got %v", tr.TLSClientConfig.MinVersion)
	}
	if tr.TLSClientConfig.RootCAs != pool {
		t.Fatal("expected custom CA pool applied")
	}
}
