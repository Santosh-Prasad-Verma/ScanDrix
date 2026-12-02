package middleware

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
)

const compressMinBytes = 512

// Compress enables streaming HTTP gzip response compression for compressible payloads
// while preserving http.Flusher and bypassing Server-Sent Events (SSE) and binary formats.
func Compress(level int) func(http.Handler) http.Handler {
	if level < gzip.HuffmanOnly || level > gzip.BestCompression {
		level = gzip.DefaultCompression
	}

	pool := sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, level)
			return w
		},
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !acceptsGzip(r) || shouldSkipCompressPath(r) {
				next.ServeHTTP(w, r)
				return
			}

			w.Header().Add("Vary", "Accept-Encoding")
			crw := &compressResponseWriter{
				ResponseWriter: w,
				pool:           &pool,
			}
			defer crw.Close()

			next.ServeHTTP(crw, r)
		})
	}
}

func acceptsGzip(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return false
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip")
}

func shouldSkipCompressPath(r *http.Request) bool {
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
		return true
	}
	p := r.URL.Path
	return strings.HasSuffix(p, "/stream") || strings.HasSuffix(p, "/executions/events")
}

func isUncompressibleContentType(ct string) bool {
	lower := strings.ToLower(strings.TrimSpace(ct))
	if lower == "" {
		return false
	}
	if strings.HasPrefix(lower, "text/event-stream") ||
		strings.HasPrefix(lower, "image/") ||
		strings.HasPrefix(lower, "video/") ||
		strings.HasPrefix(lower, "audio/") ||
		strings.HasPrefix(lower, "application/pdf") ||
		strings.HasPrefix(lower, "application/zip") ||
		strings.HasPrefix(lower, "application/gzip") ||
		strings.HasPrefix(lower, "application/octet-stream") {
		return true
	}
	return false
}

type compressResponseWriter struct {
	http.ResponseWriter
	pool        *sync.Pool
	gz          *gzip.Writer
	buf         bytes.Buffer
	statusCode  int
	wroteHeader bool
	decided     bool
	useGzip     bool
}

func (c *compressResponseWriter) WriteHeader(code int) {
	if c.wroteHeader {
		return
	}
	c.statusCode = code
	c.wroteHeader = true
	if c.shouldBypassNow() {
		c.decided = true
		c.useGzip = false
		c.ResponseWriter.WriteHeader(code)
	}
}

func (c *compressResponseWriter) shouldBypassNow() bool {
	if c.statusCode > 0 && (c.statusCode < 200 || c.statusCode == http.StatusNoContent || c.statusCode == http.StatusNotModified) {
		return true
	}
	if c.Header().Get("Content-Encoding") != "" {
		return true
	}
	return isUncompressibleContentType(c.Header().Get("Content-Type"))
}

func (c *compressResponseWriter) startGzip() {
	c.decided = true
	c.useGzip = true
	c.Header().Del("Content-Length")
	c.Header().Set("Content-Encoding", "gzip")
	if c.wroteHeader {
		c.ResponseWriter.WriteHeader(c.statusCode)
	} else {
		c.statusCode = http.StatusOK
		c.wroteHeader = true
	}
	gz := c.pool.Get().(*gzip.Writer)
	gz.Reset(c.ResponseWriter)
	c.gz = gz
}

func (c *compressResponseWriter) flushRawBuffer() error {
	c.decided = true
	c.useGzip = false
	if c.wroteHeader {
		c.ResponseWriter.WriteHeader(c.statusCode)
	}
	if c.buf.Len() == 0 {
		return nil
	}
	_, err := c.ResponseWriter.Write(c.buf.Bytes())
	c.buf.Reset()
	return err
}

func (c *compressResponseWriter) Write(p []byte) (int, error) {
	if !c.wroteHeader {
		c.statusCode = http.StatusOK
		c.wroteHeader = true
	}

	if c.decided {
		if c.useGzip {
			return c.gz.Write(p)
		}
		return c.ResponseWriter.Write(p)
	}

	if c.shouldBypassNow() {
		if err := c.flushRawBuffer(); err != nil {
			return 0, err
		}
		return c.ResponseWriter.Write(p)
	}

	c.buf.Write(p)
	if c.buf.Len() >= compressMinBytes {
		c.startGzip()
		if c.buf.Len() > 0 {
			if _, err := c.gz.Write(c.buf.Bytes()); err != nil {
				c.buf.Reset()
				return 0, err
			}
			c.buf.Reset()
		}
	}
	return len(p), nil
}

func (c *compressResponseWriter) Flush() {
	if !c.decided {
		if c.shouldBypassNow() || c.buf.Len() < compressMinBytes {
			_ = c.flushRawBuffer()
		} else {
			c.startGzip()
			if c.buf.Len() > 0 {
				_, _ = c.gz.Write(c.buf.Bytes())
				c.buf.Reset()
			}
		}
	}
	if c.gz != nil {
		_ = c.gz.Flush()
	}
	if fl, ok := c.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (c *compressResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := c.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, fmt.Errorf("underlying ResponseWriter does not implement http.Hijacker")
}

func (c *compressResponseWriter) Unwrap() http.ResponseWriter {
	return c.ResponseWriter
}

func (c *compressResponseWriter) Close() {
	if !c.decided {
		_ = c.flushRawBuffer()
		return
	}
	if c.gz != nil {
		_ = c.gz.Close()
		c.gz.Reset(io.Discard)
		c.pool.Put(c.gz)
		c.gz = nil
	}
}
