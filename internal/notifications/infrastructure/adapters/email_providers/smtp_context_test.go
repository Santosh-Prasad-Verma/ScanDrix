package email_providers

import (
	"bufio"
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSmtpEmailProvider_HonorsContextCancellationAndDeadlines(t *testing.T) {
	// Start an unresponsive black-hole TCP listener that accepts but never greets (220).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold socket open silently until closed by test cleanup / deadline.
			defer func(conn net.Conn) { _ = conn.Close() }(c)
		}
	}()

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	provider := NewSmtpEmailProvider(SmtpConfig{
		Host: "127.0.0.1",
		Port: port,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	start := time.Now()
	sendErr := provider.Send(ctx, EmailMessage{
		From:    "no-reply@scandrix.dev",
		To:      "user@example.com",
		Subject: "Deadline test",
		HTML:    "<p>hello</p>",
	})
	elapsed := time.Since(start)

	if sendErr == nil {
		t.Fatal("expected unresponsive SMTP server to fail when context times out")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("expected SMTP Send to abort promptly on 120ms deadline, took %v", elapsed)
	}
}

func TestSmtpEmailProvider_DeliversAgainstMockSMTP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer ln.Close()

	receivedData := make(chan string, 1)
	go func() {
		c, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer c.Close()

		w := bufio.NewWriter(c)
		r := bufio.NewReader(c)
		writeLine := func(line string) {
			_, _ = w.WriteString(line + "\r\n")
			_ = w.Flush()
		}
		writeLine("220 localhost ESMTP")

		inData := false
		var body strings.Builder
		for {
			line, readErr := r.ReadString('\n')
			if readErr != nil {
				return
			}
			trimmed := strings.TrimRight(line, "\r\n")
			if inData {
				if trimmed == "." {
					receivedData <- body.String()
					writeLine("250 OK queued")
					inData = false
					continue
				}
				body.WriteString(trimmed + "\n")
				continue
			}

			upper := strings.ToUpper(trimmed)
			switch {
			case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
				writeLine("250-localhost")
				writeLine("250 SIZE 1048576")
			case strings.HasPrefix(upper, "MAIL FROM:"), strings.HasPrefix(upper, "RCPT TO:"):
				writeLine("250 OK")
			case upper == "DATA":
				inData = true
				writeLine("354 End data with <CR><LF>.<CR><LF>")
			case upper == "QUIT":
				writeLine("221 Bye")
				return
			default:
				writeLine("250 OK")
			}
		}
	}()

	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	provider := NewSmtpEmailProvider(SmtpConfig{
		Host: "127.0.0.1",
		Port: port,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	if err := provider.Send(ctx, EmailMessage{
		From:    "ScanDrix <no-reply@scandrix.dev>",
		To:      "dev@acme.test",
		Subject: "Verification Code",
		HTML:    "<p>Code: 123456</p>",
	}); err != nil {
		t.Fatalf("expected mock SMTP Send to succeed, got %v", err)
	}

	got := <-receivedData
	if !strings.Contains(got, "Subject: Verification Code") || !strings.Contains(got, "Code: 123456") {
		t.Fatalf("unexpected SMTP body: %q", got)
	}
}
