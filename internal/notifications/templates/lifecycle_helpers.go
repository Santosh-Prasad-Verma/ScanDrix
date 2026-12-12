package templates

import (
	"html"
	"net/url"
	"strings"
	"time"
)

func safeDisplayName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "there"
	}
	return html.EscapeString(trimmed)
}

func safeOrgName(org string) string {
	trimmed := strings.TrimSpace(org)
	if trimmed == "" {
		return "your workspace"
	}
	return html.EscapeString(trimmed)
}

func safeFormatUTC(t time.Time) string {
	if t.IsZero() {
		return "Just now"
	}
	return html.EscapeString(t.UTC().Format("Jan 2, 2006 at 15:04 UTC"))
}

func safeActionURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https", "http":
		return parsed.String()
	default:
		return ""
	}
}
