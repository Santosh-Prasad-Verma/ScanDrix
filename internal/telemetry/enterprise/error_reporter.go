package enterprise

import (
	"context"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

var (
	pemKeyRegex      = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	uriCredsRegex    = regexp.MustCompile(`(?i)((?:postgres(?:ql)?|rediss?|amqps?)://)([^/\s:@]*):([^/\s@]+)@`)
	awsKeyRegex      = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	bearerRegex      = regexp.MustCompile(`(?i)Bearer\s+[a-zA-Z0-9_\-\.]{16,}`)
	jwtRegex         = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{8,}\b`)
	providerKeyRegex = regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{8,}|sk_(?:live|test)_[A-Za-z0-9]{10,}|rzp_(?:live|test)_[A-Za-z0-9]{10,}|ghp_[A-Za-z0-9]{20,}|gho_[A-Za-z0-9]{20,}|glpat-[A-Za-z0-9_-]{10,}|xox[baprs]-[A-Za-z0-9-]{10,}|whsec_[A-Za-z0-9_-]{10,}|re_[A-Za-z0-9_-]{12,}|e2b_[A-Za-z0-9_-]{12,}|npm_[A-Za-z0-9]{16,}|AIza[A-Za-z0-9_-]{10,})\b`)
	secretParamRegex = regexp.MustCompile(`(?i)(password|secret|token|api_key)=([^\s&]+)`)
)

// ErrorReporter captures, sanitises, and routes exceptions to Sentry or internal audit stores.
type ErrorReporter struct {
	mu      sync.RWMutex
	reports []ErrorReport
}

// NewErrorReporter initializes the error reporter.
func NewErrorReporter() *ErrorReporter {
	return &ErrorReporter{
		reports: make([]ErrorReport, 0),
	}
}

// CaptureError records an error event, stripping any accidentally included secrets.
func (r *ErrorReporter) CaptureError(ctx context.Context, err error, extra map[string]any) *ErrorReport {
	if err == nil {
		return nil
	}

	sanitizedMessage := ScrubSecrets(err.Error())

	// Capture stack trace
	rawStack := string(debug.Stack())
	sanitizedStack := ScrubSecrets(rawStack)
	stackLines := strings.Split(sanitizedStack, "\n")

	cleanExtra := make(map[string]any)
	for k, v := range extra {
		if strVal, ok := v.(string); ok {
			cleanExtra[k] = ScrubSecrets(strVal)
		} else {
			cleanExtra[k] = v
		}
	}

	report := &ErrorReport{
		EventID:    uuid.New(),
		Timestamp:  time.Now().UTC(),
		Level:      "error",
		Message:    sanitizedMessage,
		StackTrace: stackLines,
		Tags: map[string]string{
			"runtime": "go",
		},
		Extra: cleanExtra,
	}

	r.mu.Lock()
	r.reports = append(r.reports, *report)
	r.mu.Unlock()

	return report
}

// ScrubSecrets ensures API keys, tokens, and credentials are redacted (Master Rule 1.7).
func ScrubSecrets(input string) string {
	// 1. Scrub PEM private keys & credentialed connection URIs
	res := pemKeyRegex.ReplaceAllString(input, "[REDACTED_PRIVATE_KEY]")
	res = uriCredsRegex.ReplaceAllString(res, "${1}[REDACTED]@")

	// 2. Scrub AWS keys
	res = awsKeyRegex.ReplaceAllString(res, "[REDACTED_AWS_KEY]")

	// 3. Scrub Bearer tokens & JWTs
	res = bearerRegex.ReplaceAllString(res, "Bearer [REDACTED_TOKEN]")
	res = jwtRegex.ReplaceAllString(res, "[REDACTED_TOKEN]")

	// 4. Scrub provider API keys and tokens
	res = providerKeyRegex.ReplaceAllString(res, "[REDACTED_TOKEN]")

	// 5. Scrub URI / query secrets
	res = secretParamRegex.ReplaceAllString(res, "$1=[REDACTED_VALUE]")

	return res
}

// GetReports retrieves recorded error reports for validation or dispatch.
func (r *ErrorReporter) GetReports() []ErrorReport {
	r.mu.RLock()
	defer r.mu.RUnlock()
	res := make([]ErrorReport, len(r.reports))
	copy(res, r.reports)
	return res
}
