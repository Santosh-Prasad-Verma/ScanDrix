package ingestion

import "strings"

// IsBotAuthor reports whether a webhook sender login belongs to a bot account.
func IsBotAuthor(sender string) bool {
	s := strings.ToLower(strings.TrimSpace(sender))
	if s == "" {
		return false
	}
	return strings.HasSuffix(s, "[bot]") ||
		s == "scandrix" ||
		s == "scandrix-ai" ||
		s == "scandrix-code-review" ||
		s == "drixy"
}

// IsReviewTriggerComment reports whether a human PR comment explicitly asks
// ScanDrix / Drixy to run or re-run a pull request review (e.g. "@scandrix review",
// "@scandrix full review", "@drixy review"). Bot comments and sticky markers are ignored
// to prevent self-triggering loops.
func IsReviewTriggerComment(body, sender string) bool {
	if IsBotAuthor(sender) {
		return false
	}
	if strings.Contains(body, "<!-- scandrix-review") {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(body))
	if lower == "" {
		return false
	}
	triggers := []string{
		"@scandrix review",
		"@scandrix full review",
		"@scandrix re-review",
		"@scandrix rescan",
		"@scandrix-code-review review",
		"@scandrix-code-review full review",
		"@drixy review",
		"@drixy full review",
		"/scandrix review",
		"/review",
	}
	for _, t := range triggers {
		if strings.Contains(lower, t) {
			return true
		}
	}
	return false
}
