// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

package llm

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"regexp"
	"strings"
)

// MaxProviderMessage is the maximum rune length of a provider sentence published to PR comments.
const MaxProviderMessage = 400

var (
	// Bearer / Basic authorization headers echoed back in an error body.
	bearerPattern = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[\w\-._~+/]+=*`)

	// Provider key prefixes: OpenAI, OpenRouter, Anthropic (sk-ant-), Stripe, Razorpay, webhook secrets, Groq, Cloudflare, Requesty, Mistral, Google (AIza / AQ.), AWS, GitHub, GitLab, Slack, HF, npm, PyPI.
	skPattern     = regexp.MustCompile(`\bsk-[A-Za-z0-9\-_]{8,}`)
	stripePattern = regexp.MustCompile(`\b(?:rk|pk)_(?:live|test)_[A-Za-z0-9]{10,}`)
	razorPattern  = regexp.MustCompile(`\brzp_(?:test|live)_[A-Za-z0-9]{10,}`)
	whsecPattern  = regexp.MustCompile(`\bwhsec_[A-Za-z0-9_\-]{10,}`)
	groqPattern   = regexp.MustCompile(`\bgsk_[A-Za-z0-9]{16,}`)
	cfutPattern   = regexp.MustCompile(`\bcfut_[A-Za-z0-9_\-]{16,}`)
	rqstyPattern  = regexp.MustCompile(`\brqsty-sk-[A-Za-z0-9_\-]{12,}`)
	mstrlPattern  = regexp.MustCompile(`\bmstrl_[A-Za-z0-9_\-]{12,}`)
	aqKeyPattern  = regexp.MustCompile(`\bAQ\.[A-Za-z0-9_\-\.]{16,}`)
	aizaPattern   = regexp.MustCompile(`\bAIza[A-Za-z0-9\-_]{10,}`)
	awsPattern    = regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{12,}`)
	ghPattern     = regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`)
	gitlabPattern = regexp.MustCompile(`\bglpat-[A-Za-z0-9\-_]{10,}`)
	slackPattern  = regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9\-]{10,}`)
	hfNpmPattern  = regexp.MustCompile(`\b(?:hf|npm)_[A-Za-z0-9]{16,}\b|\bpypi-[A-Za-z0-9\-_]{16,}\b`)
	pemKeyPattern = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z0-9 ]*PRIVATE KEY-----`)
	jwtPattern    = regexp.MustCompile(`\beyJ[A-Za-z0-9\-_]{10,}\.eyJ[A-Za-z0-9\-_]{10,}\.[A-Za-z0-9\-_]{8,}\b`)
	urlCredsRegex = regexp.MustCompile(`(?i)((?:https?|postgres(?:ql)?|rediss?|amqps?)://)([^/\s:@]*):([^/\s@]+)@`)

	// A key named in a JSON body or query parameter: {"api_key":"..."} / "authorization": "..."
	// Stop before closing delimiters ()[]{} so Markdown URLs/code calls stay balanced.
	namedKeyPattern = regexp.MustCompile(`(?i)("?(?:api[_-]?key|authorization|access[_-]?token|secret)"?\s*(?::=|:|=)\s*"?)([^"\s,}{\[\]()]+)`)

	whitespaceRegex = regexp.MustCompile(`\s+`)
	jsonPairRegex   = regexp.MustCompile(`"\s*:`)
)

// RedactSecrets strips credential shapes from text destined for public PR comments or external LLMs.
// It preserves field names in JSON structures (e.g. "api_key":"[redacted]") while eliminating values.
func RedactSecrets(text string) string {
	out := text
	// 1. PEM private keys (multi-line) & URL basic auth credentials
	out = pemKeyPattern.ReplaceAllString(out, "[redacted-private-key]")
	out = urlCredsRegex.ReplaceAllString(out, "${1}[redacted]@")
	// 2. Bearer / Basic headers
	out = bearerPattern.ReplaceAllString(out, "[redacted]")
	// 3. OpenAI / OpenRouter / Anthropic / Stripe / Razorpay / Webhook / Groq / Cloudflare / Requesty / Mistral / AQ keys
	out = skPattern.ReplaceAllString(out, "[redacted]")
	out = stripePattern.ReplaceAllString(out, "[redacted]")
	out = razorPattern.ReplaceAllString(out, "[redacted]")
	out = whsecPattern.ReplaceAllString(out, "[redacted]")
	out = groqPattern.ReplaceAllString(out, "[redacted]")
	out = cfutPattern.ReplaceAllString(out, "[redacted]")
	out = rqstyPattern.ReplaceAllString(out, "[redacted]")
	out = mstrlPattern.ReplaceAllString(out, "[redacted]")
	out = aqKeyPattern.ReplaceAllString(out, "[redacted]")
	// 4. Google AIza / AWS / GitHub / GitLab / Slack / HF / npm / PyPI / JWT tokens
	out = aizaPattern.ReplaceAllString(out, "[redacted]")
	out = awsPattern.ReplaceAllString(out, "[redacted]")
	out = ghPattern.ReplaceAllString(out, "[redacted]")
	out = gitlabPattern.ReplaceAllString(out, "[redacted]")
	out = slackPattern.ReplaceAllString(out, "[redacted]")
	out = hfNpmPattern.ReplaceAllString(out, "[redacted]")
	out = jwtPattern.ReplaceAllString(out, "[redacted]")
	// 5. Named key / secret fields in JSON payloads or query strings
	out = namedKeyPattern.ReplaceAllStringFunc(out, func(match string) string {
		submatches := namedKeyPattern.FindStringSubmatch(match)
		if len(submatches) > 2 {
			prefix, val := submatches[1], submatches[2]
			// Preserve runtime env-var lookup code in PR suggestions (not quoted secret literals).
			if !strings.HasSuffix(prefix, `"`) {
				lowerVal := strings.ToLower(val)
				if strings.HasPrefix(lowerVal, "os.getenv") ||
					strings.HasPrefix(lowerVal, "os.environ") ||
					strings.HasPrefix(lowerVal, "process.env") ||
					strings.HasPrefix(lowerVal, "env.") ||
					strings.HasPrefix(lowerVal, "getenv") {
					return match
				}
			}
			return prefix + "[redacted]"
		}
		return "[redacted]"
	})
	return out
}

// tidy collapses whitespace and caps text at MaxProviderMessage runes with an ellipsis.
func tidy(text string) string {
	collapsed := strings.TrimSpace(whitespaceRegex.ReplaceAllString(text, " "))
	runes := []rune(collapsed)
	if len(runes) > MaxProviderMessage {
		trimmed := strings.TrimRight(string(runes[:MaxProviderMessage]), " ")
		return trimmed + "…"
	}
	return collapsed
}

// messageIn performs depth-limited search (up to 4 levels) inside a parsed JSON object for error messages.
func messageIn(val any, depth int) string {
	if val == nil || depth > 4 {
		return ""
	}
	switch v := val.(type) {
	case string:
		trimmed := strings.TrimSpace(v)
		if len(trimmed) > 0 {
			return trimmed
		}
		return ""
	case map[string]any:
		if m, ok := v["message"]; ok {
			if found := messageIn(m, depth+1); found != "" {
				return found
			}
		}
		if e, ok := v["error"]; ok {
			if found := messageIn(e, depth+1); found != "" {
				return found
			}
		}
		if d, ok := v["detail"]; ok {
			if found := messageIn(d, depth+1); found != "" {
				return found
			}
		}
		if dat, ok := v["data"]; ok {
			if found := messageIn(dat, depth+1); found != "" {
				return found
			}
		}
	}
	return ""
}

// parsedJSON parses JSON string into any, or returns nil if invalid.
func parsedJSON(text string) any {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "{") && !strings.HasPrefix(text, "[") {
		return nil
	}
	var res any
	if err := json.Unmarshal([]byte(text), &res); err == nil {
		return res
	}
	return nil
}

// looksLikeProse verifies if a raw response body is safe to publish as explanatory prose in a public comment.
// It drops payloads, code, HTML, stack traces, and multi-line dumps.
func looksLikeProse(text string) bool {
	trimmed := strings.TrimSpace(text)
	if len(trimmed) == 0 || len(trimmed) > 200 {
		return false
	}
	// Multi-backticks indicate code blocks or snippets rather than inline identifier quotes
	if strings.Contains(trimmed, "```") {
		return false
	}
	// Structural characters indicate payload, HTML, or code rather than plain human-readable sentences
	if strings.ContainsAny(trimmed, "{}[]<>") {
		return false
	}
	// A quoted key/value pair indicates a JSON fragment
	if jsonPairRegex.MatchString(trimmed) {
		return false
	}
	// Multi-line output indicates a stack trace or log dump
	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	return len(lines) <= 2
}

func isStandardHTTPStatus(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	for code := 400; code <= 599; code++ {
		statusText := strings.ToLower(http.StatusText(code))
		if statusText != "" && (lower == statusText || lower == fmt.Sprintf("%d %s", code, statusText)) {
			return true
		}
	}
	return false
}

// ExtractProviderMessage retrieves the provider's own sentence from an error or response object.
// Returns an empty string if the provider gave no actionable message beyond standard HTTP statuses.
func ExtractProviderMessage(err any) string {
	if err == nil {
		return ""
	}

	var structuredBodies []any
	var rawBodies []string

	// Case 1: map[string]any representation (common in testing and generic adapters)
	if m, ok := err.(map[string]any); ok {
		if d, ok := m["data"]; ok {
			structuredBodies = append(structuredBodies, d)
		}
		if rb, ok := m["responseBody"].(string); ok {
			if p := parsedJSON(rb); p != nil {
				structuredBodies = append(structuredBodies, p)
			}
			rawBodies = append(rawBodies, rb)
		}
		if b, ok := m["body"]; ok {
			if bs, ok := b.(string); ok {
				if p := parsedJSON(bs); p != nil {
					structuredBodies = append(structuredBodies, p)
				}
				rawBodies = append(rawBodies, bs)
			} else {
				structuredBodies = append(structuredBodies, b)
			}
		}
	} else if errVal := reflect.ValueOf(err); errVal.IsValid() && (errVal.Kind() == reflect.Struct || (errVal.Kind() == reflect.Pointer && errVal.Elem().Kind() == reflect.Struct)) {
		// Case 2: struct with Data, ResponseBody, or Body fields
		elem := errVal
		if elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}

		if f := elem.FieldByName("Data"); f.IsValid() && f.CanInterface() {
			structuredBodies = append(structuredBodies, f.Interface())
		}
		if f := elem.FieldByName("ResponseBody"); f.IsValid() && f.Kind() == reflect.String {
			rb := f.String()
			if p := parsedJSON(rb); p != nil {
				structuredBodies = append(structuredBodies, p)
			}
			rawBodies = append(rawBodies, rb)
		}
		if f := elem.FieldByName("Body"); f.IsValid() {
			if f.Kind() == reflect.String {
				b := f.String()
				if p := parsedJSON(b); p != nil {
					structuredBodies = append(structuredBodies, p)
				}
				rawBodies = append(rawBodies, b)
			} else if f.CanInterface() {
				structuredBodies = append(structuredBodies, f.Interface())
			}
		}
	}

	// Case 3: Error interface or string with embedded JSON / provider sentence
	if e, ok := err.(error); ok {
		errMsg := e.Error()
		start := strings.Index(errMsg, "{")
		end := strings.LastIndex(errMsg, "}")
		if start != -1 && end > start {
			jsonSub := errMsg[start : end+1]
			if p := parsedJSON(jsonSub); p != nil {
				structuredBodies = append(structuredBodies, p)
			}
		}

		// Also check if there is a provider suffix after status: e.g. "status 404): ..."
		if idx := strings.LastIndex(errMsg, "): "); idx != -1 {
			rawBodies = append(rawBodies, errMsg[idx+3:])
		} else if idx := strings.LastIndex(errMsg, ": "); idx != -1 {
			rawBodies = append(rawBodies, errMsg[idx+2:])
		}
	}

	// 1. Prioritize structured JSON message (labelled as message/error/detail by provider)
	for _, body := range structuredBodies {
		if body == nil {
			continue
		}
		if found := messageIn(body, 0); found != "" {
			return tidy(RedactSecrets(found))
		}
	}

	// 2. Fall back to plain-text body if and only if it qualifies as prose
	for _, raw := range rawBodies {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" && looksLikeProse(trimmed) && !isStandardHTTPStatus(trimmed) {
			return tidy(RedactSecrets(trimmed))
		}
	}

	return ""
}

// ReviewErrorDiagnostics encapsulates facts and explanations surrounding a review execution failure.
type ReviewErrorDiagnostics struct {
	// FriendlyMessage is the high-level classified action item (always present).
	FriendlyMessage string `json:"friendly_message"`
	// Provider is the AI provider that handled the failing attempt.
	Provider string `json:"provider,omitempty"`
	// Model is the model ID that actually executed on the failed attempt.
	Model string `json:"model,omitempty"`
	// HTTPStatus is the HTTP status code returned by the provider, if any.
	HTTPStatus int `json:"http_status,omitempty"`
	// ProviderMessage is the redacted, capped sentence returned directly by the provider.
	ProviderMessage string `json:"provider_message,omitempty"`
	// AgentName specifies the failing agent when failure is attributable to one.
	AgentName string `json:"agent_name,omitempty"`
}

// BuildReviewErrorMessage formats user-facing diagnostics for PR comments and summaries.
// Format:
//
//	<Friendly Message>
//
//	<provider> · <model> · HTTP <status> · <agent>
//
//	Provider said: <Provider Message>
func BuildReviewErrorMessage(diag ReviewErrorDiagnostics) string {
	friendly := strings.TrimSpace(RedactSecrets(diag.FriendlyMessage))
	provMsg := strings.TrimSpace(RedactSecrets(diag.ProviderMessage))

	var facts []string
	if diag.Provider != "" {
		facts = append(facts, diag.Provider)
	}
	if diag.Model != "" {
		facts = append(facts, diag.Model)
	}
	if diag.HTTPStatus > 0 {
		facts = append(facts, fmt.Sprintf("HTTP %d", diag.HTTPStatus))
	}
	if diag.AgentName != "" {
		facts = append(facts, diag.AgentName)
	}

	var lines []string
	if friendly != "" {
		lines = append(lines, friendly)
	}
	if len(facts) > 0 {
		lines = append(lines, strings.Join(facts, " · "))
	}
	if provMsg != "" && !strings.Contains(friendly, provMsg) {
		lines = append(lines, fmt.Sprintf("Provider said: %s", provMsg))
	}

	return strings.Join(lines, "\n\n")
}
