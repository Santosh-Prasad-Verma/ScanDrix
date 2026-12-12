package comments

import (
	"context"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/scandrix/backend/internal/cache/limiter"
)

const (
	DrixyCodeReviewCompletedMarker        = "## Code Review Completed! 🔥"
	DrixyCodeReviewCompletedMarkerEncoded = "## Code Review Completed! ud83dudd25" // Azure encoded emoji
	DrixyCriticalIssueCommentMarker       = "# Found critical issues please"
	DrixyStartCommandMarker               = "@drixy start"
	DefaultBotUsername                    = "drixy"
	MaxReviewDirectiveLength              = 500
)

type botCommentRegexSet struct {
	review      *regexp.Regexp
	forceReview *regexp.Regexp
	heavyReview *regexp.Regexp
	mention     *regexp.Regexp
	reviewHead  *regexp.Regexp
}

var (
	drixyReviewCommandPattern      = regexp.MustCompile(`(?i)^\s*@drixy\s+(start-review|review)(?:\s|$)`)
	drixyReviewMarkerPattern       = regexp.MustCompile(`(?i)<!--\s*drixy-codereview\s*-->`)
	drixyForceReviewCommandPattern = regexp.MustCompile(`(?i)^\s*@drixy\s+(start-review|review)\s+--?force\b`)
	drixyHeavyReviewCommandPattern = regexp.MustCompile(`(?i)^\s*@drixy\s+(?:start-review|review)\b[ \t]+(?:[^\n]*\s)?--?heavy\b`)
	drixyReviewCommandHeadPattern  = regexp.MustCompile(`(?i)^\s*@drixy\s+(?:start-review|review)\b[ \t]*(?:(?:--?force|--?heavy)\b[ \t]*)*`)
	defaultMentionPattern          = regexp.MustCompile(`(?i)@drixy\b`)
	trailingFlagRegex              = regexp.MustCompile(`(?i)\s*--?(?:heavy|force)\b`)
	exactMarkers                   = []string{
		DrixyCodeReviewCompletedMarker,
		DrixyCodeReviewCompletedMarkerEncoded,
		DrixyCriticalIssueCommentMarker,
	}
	patternMarkers = []*regexp.Regexp{
		regexp.MustCompile(`(?i)/@?drixy\s+(start(-review)?|review)\b|start-review`),
	}
	customCommentPatternCache = limiter.NewBoundedCache(limiter.BoundedCacheConfig{
		MaxEntries: 1024,
	})
)

func getBotRegexSet(botUsername string) *botCommentRegexSet {
	key := strings.ToLower(strings.TrimSpace(botUsername))
	if key == "" || key == DefaultBotUsername {
		return nil
	}
	if cached, ok := customCommentPatternCache.Get(context.Background(), key); ok {
		return cached.(*botCommentRegexSet)
	}
	q := regexp.QuoteMeta(key)
	set := &botCommentRegexSet{
		review:      regexp.MustCompile(`(?i)^\s*@` + q + `\s+(start-review|review)(?:\s|$)`),
		forceReview: regexp.MustCompile(`(?i)^\s*@` + q + `\s+(start-review|review)\s+--?force\b`),
		heavyReview: regexp.MustCompile(`(?i)^\s*@` + q + `\s+(?:start-review|review)\b[ \t]+(?:[^\n]*\s)?--?heavy\b`),
		mention:     regexp.MustCompile(`(?i)@` + q + `\b`),
		reviewHead:  regexp.MustCompile(`(?i)^\s*@` + q + `\s+(?:start-review|review)\b[ \t]*(?:(?:--?force|--?heavy)\b[ \t]*)*`),
	}
	customCommentPatternCache.Set(context.Background(), key, set, time.Hour)
	return set
}

// HasDrixyMarker checks whether a comment contains any ScanDrix completion/status markers.
func HasDrixyMarker(text string) bool {
	if text == "" {
		return false
	}
	for _, marker := range exactMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	for _, pattern := range patternMarkers {
		if pattern.MatchString(text) {
			return true
		}
	}
	return false
}

// HasReviewMarker checks if comment includes the internal drixy-codereview HTML tag.
func HasReviewMarker(text string) bool {
	if text == "" {
		return false
	}
	return drixyReviewMarkerPattern.MatchString(text)
}

// IsReviewCommand checks if comment issues a review trigger (@drixy review / @drixy start-review).
func IsReviewCommand(text, botUsername string) bool {
	if text == "" {
		return false
	}
	if drixyReviewCommandPattern.MatchString(text) {
		return true
	}
	if set := getBotRegexSet(botUsername); set != nil {
		return set.review.MatchString(text)
	}
	return false
}

// IsForceReviewCommand checks if review command carries `--force` flag.
func IsForceReviewCommand(text, botUsername string) bool {
	if text == "" {
		return false
	}
	if drixyForceReviewCommandPattern.MatchString(text) {
		return true
	}
	if set := getBotRegexSet(botUsername); set != nil {
		return set.forceReview.MatchString(text)
	}
	return false
}

// IsHeavyReviewCommand checks if review command carries `--heavy` flag for deeper analysis.
func IsHeavyReviewCommand(text, botUsername string) bool {
	if text == "" {
		return false
	}
	if drixyHeavyReviewCommandPattern.MatchString(text) {
		return true
	}
	if set := getBotRegexSet(botUsername); set != nil {
		return set.heavyReview.MatchString(text)
	}
	return false
}

// IsDrixyMentionNonReview checks if comment mentions @drixy for Git chat (not a review command).
func IsDrixyMentionNonReview(text, botUsername string) bool {
	if text == "" {
		return false
	}
	bot := strings.TrimSpace(botUsername)
	if bot == "" || strings.EqualFold(bot, DefaultBotUsername) {
		if !defaultMentionPattern.MatchString(text) {
			return false
		}
		return !IsReviewCommand(text, DefaultBotUsername)
	}
	set := getBotRegexSet(bot)
	if set == nil || !set.mention.MatchString(text) {
		return false
	}
	return !IsReviewCommand(text, bot)
}

// SanitizeReviewDirective sanitizes free-text directives to prevent prompt breakout.
func SanitizeReviewDirective(raw string) string {
	var sb strings.Builder
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || r == '<' || r == '>' {
			sb.WriteRune(' ')
		} else {
			sb.WriteRune(r)
		}
	}
	fields := strings.Fields(sb.String())
	return strings.Join(fields, " ")
}

// NormalizeReviewDirective limits length and applies sanitization.
func NormalizeReviewDirective(raw string) string {
	if raw == "" {
		return ""
	}
	clean := SanitizeReviewDirective(raw)
	if len(clean) > MaxReviewDirectiveLength {
		clean = clean[:MaxReviewDirectiveLength]
	}
	return strings.TrimSpace(clean)
}

// ParseReviewDirective extracts steering instructions after `@drixy review`.
func ParseReviewDirective(text, botUsername string) string {
	if text == "" || !IsReviewCommand(text, botUsername) {
		return ""
	}

	var headLoc []int
	if drixyReviewCommandHeadPattern.MatchString(text) {
		headLoc = drixyReviewCommandHeadPattern.FindStringIndex(text)
	} else if set := getBotRegexSet(botUsername); set != nil {
		headLoc = set.reviewHead.FindStringIndex(text)
	}

	if len(headLoc) < 2 {
		return ""
	}

	remainder := text[headLoc[1]:]
	lines := strings.Split(remainder, "\n")
	firstLine := strings.TrimSpace(lines[0])
	firstLine = strings.Trim(firstLine, `"'`+"`")
	cleaned := trailingFlagRegex.ReplaceAllString(firstLine, "")

	return NormalizeReviewDirective(cleaned)
}

// CleanAuthor removes markdown / control characters from author usernames.
func CleanAuthor(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsGraphic(r) && !unicode.IsControl(r) {
			return r
		}
		return -1
	}, name)
}
