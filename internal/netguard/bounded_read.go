package netguard

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	// DefaultMaxErrorBodyBytes bounds diagnostic snippets read from upstream HTTP error responses.
	DefaultMaxErrorBodyBytes int64 = 64 * 1024

	// DefaultMaxResponseBytes bounds standard JSON/REST API response bodies (16 MiB).
	DefaultMaxResponseBytes int64 = 16 * 1024 * 1024

	// DefaultMaxDiffBytes bounds large VCS patch/diff/archive payloads (32 MiB).
	DefaultMaxDiffBytes int64 = 32 * 1024 * 1024

	// DefaultMaxArtifactBytes bounds binary object/avatar transfers (50 MiB).
	DefaultMaxArtifactBytes int64 = 50 * 1024 * 1024
)

// ErrPayloadTooLarge indicates an upstream stream or payload exceeded the configured byte ceiling.
var ErrPayloadTooLarge = errors.New("payload exceeds maximum allowed size")

// ReadBodyBounded reads from r up to maxBytes cleanly, failing with ErrPayloadTooLarge if any extra byte is present.
func ReadBodyBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w (%d bytes)", ErrPayloadTooLarge, maxBytes)
	}
	return data, nil
}

// ReadErrorSnippet reads at most maxBytes from an error response body for diagnostic context.
func ReadErrorSnippet(r io.Reader, maxBytes int64) string {
	if r == nil {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = 4096
	}
	data, _ := io.ReadAll(io.LimitReader(r, maxBytes))
	return strings.TrimSpace(string(data))
}

type boundedTransport struct {
	base     http.RoundTripper
	maxBytes int64
}

func (t *boundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	resp, err := base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "text/event-stream") {
		return resp, nil
	}
	resp.Body = &boundedReadCloser{
		rc:        resp.Body,
		remaining: t.maxBytes,
		limit:     t.maxBytes,
	}
	return resp, nil
}

type boundedReadCloser struct {
	rc        io.ReadCloser
	remaining int64
	limit     int64
}

func (b *boundedReadCloser) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.rc.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("%w (%d bytes)", ErrPayloadTooLarge, b.limit)
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	toRead := len(p)
	if int64(toRead) > b.remaining {
		toRead = int(b.remaining)
	}
	n, err := b.rc.Read(p[:toRead])
	b.remaining -= int64(n)
	return n, err
}

func (b *boundedReadCloser) Close() error {
	return b.rc.Close()
}

// WrapBoundedTransport wraps an http.RoundTripper so non-SSE responses are capped at maxBytes.
func WrapBoundedTransport(rt http.RoundTripper, maxBytes int64) http.RoundTripper {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDiffBytes
	}
	if rt == nil {
		rt = http.DefaultTransport
	}
	return &boundedTransport{base: rt, maxBytes: maxBytes}
}

// ConfigureCustomCA installs pool on client's underlying *http.Transport while preserving TLS hardening.
func ConfigureCustomCA(client *http.Client, pool *x509.CertPool) bool {
	if client == nil || pool == nil {
		return false
	}
	tr := unwrapHTTPTransport(client.Transport)
	if tr == nil {
		return false
	}
	var tlsCfg *tls.Config
	if tr.TLSClientConfig != nil {
		tlsCfg = tr.TLSClientConfig.Clone()
	} else {
		tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if tlsCfg.MinVersion < tls.VersionTLS12 {
		tlsCfg.MinVersion = tls.VersionTLS12
	}
	tlsCfg.RootCAs = pool
	tr.TLSClientConfig = tlsCfg
	return true
}

func unwrapHTTPTransport(rt http.RoundTripper) *http.Transport {
	for rt != nil {
		switch typed := rt.(type) {
		case *http.Transport:
			return typed
		case *boundedTransport:
			rt = typed.base
		default:
			return nil
		}
	}
	return nil
}
