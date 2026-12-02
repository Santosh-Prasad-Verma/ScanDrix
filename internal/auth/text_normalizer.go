package auth

import (
	"errors"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

var (
	// ErrInvalidTextInput indicates control, zero-width, BIDI override, mixed-script homograph,
	// or out-of-bounds text in a security-sensitive identifier or display field.
	ErrInvalidTextInput = errors.New("input contains prohibited characters or exceeds allowed length")
)

var idnLookupProfile = idna.New(
	idna.MapForLookup(),
	idna.StrictDomainName(true),
	idna.VerifyDNSLength(true),
	idna.ValidateLabels(true),
	idna.CheckJoiners(true),
	idna.BidiRule(),
)

// IsDangerousInvisibleOrControl reports whether r is an ASCII control rune,
// BIDI directional override/isolate, zero-width joiner/non-joiner/BOM, or soft hyphen.
func IsDangerousInvisibleOrControl(r rune) bool {
	if r < 0x20 || r == 0x7f {
		return true
	}
	switch r {
	case 0x00AD, // soft hyphen
		0x034F, // combining grapheme joiner
		0x061C, // Arabic letter mark
		0x180E, // Mongolian vowel separator
		0x200B, 0x200C, 0x200D, 0x200E, 0x200F, // ZWSP, ZWNJ, ZWJ, LRM, RLM
		0x2028, 0x2029, 0x202A, 0x202B, 0x202C, 0x202D, 0x202E, // Line/Para sep & BIDI embeddings/overrides
		0x2060, 0x2061, 0x2062, 0x2063, 0x2064, // word joiner & invisible operators
		0x2066, 0x2067, 0x2068, 0x2069, // BIDI isolates
		0xFEFF: // BOM / ZWNBSP
		return true
	}
	return unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Cc, r)
}

// ContainsDangerousInvisibleOrControl reports whether s contains any control,
// zero-width, or BIDI spoofing rune.
func ContainsDangerousInvisibleOrControl(s string) bool {
	for _, r := range s {
		if IsDangerousInvisibleOrControl(r) {
			return true
		}
	}
	return false
}

// HasMixedConfusableScript reports whether any whitespace- or dot-delimited token
// mixes Latin letters with Cyrillic or Greek letters inside the same token,
// which catches classic homograph impersonation while permitting pure non-Latin names.
func HasMixedConfusableScript(s string) bool {
	tokens := strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || r == '.' || r == '-' || r == '_' || r == '@'
	})
	for _, tok := range tokens {
		var hasLatin, hasCyrillic, hasGreek bool
		for _, r := range tok {
			switch {
			case unicode.In(r, unicode.Latin):
				hasLatin = true
			case unicode.In(r, unicode.Cyrillic):
				hasCyrillic = true
			case unicode.In(r, unicode.Greek):
				hasGreek = true
			}
		}
		if hasLatin && (hasCyrillic || hasGreek) {
			return true
		}
		if hasCyrillic && hasGreek {
			return true
		}
	}
	return false
}

// SanitizeHumanName applies Unicode NFKC normalization, rejects zero-width/BIDI/control
// runes and single-token mixed-script homographs, collapses internal whitespace, and
// enforces a [1, maxRunes] rune bound.
func SanitizeHumanName(raw string, maxRunes int) (string, error) {
	if ContainsDangerousInvisibleOrControl(raw) {
		return "", ErrInvalidTextInput
	}
	nfkc := norm.NFKC.String(raw)
	if ContainsDangerousInvisibleOrControl(nfkc) {
		return "", ErrInvalidTextInput
	}
	collapsed := strings.Join(strings.Fields(nfkc), " ")
	if collapsed == "" {
		return "", ErrInvalidTextInput
	}
	if HasMixedConfusableScript(collapsed) {
		return "", ErrInvalidTextInput
	}
	if maxRunes > 0 && len([]rune(collapsed)) > maxRunes {
		return "", ErrInvalidTextInput
	}
	return collapsed, nil
}

// NormalizeHeaderSafeText cleans user strings inserted into plain-text email Subject headers
// without HTML entity escaping (preventing `&amp;` artifacts while blocking CRLF/BIDI injection).
func NormalizeHeaderSafeText(raw string, maxRunes int) string {
	nfkc := norm.NFKC.String(raw)
	var b strings.Builder
	b.Grow(len(nfkc))
	for _, r := range nfkc {
		if IsDangerousInvisibleOrControl(r) || r == '\r' || r == '\n' {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	collapsed := strings.Join(strings.Fields(b.String()), " ")
	if maxRunes > 0 {
		runes := []rune(collapsed)
		if len(runes) > maxRunes {
			collapsed = string(runes[:maxRunes])
		}
	}
	return collapsed
}

// SlugifyWorkspaceName builds a URL-safe lowercase ASCII slug prefix from an arbitrary
// workspace name via NFKC normalization and ASCII transliteration.
func SlugifyWorkspaceName(raw string) string {
	nfkc := norm.NFKC.String(raw)
	var b strings.Builder
	b.Grow(len(nfkc))
	lastHyphen := true
	for _, r := range nfkc {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastHyphen = false
		} else if !lastHyphen {
			b.WriteByte('-')
			lastHyphen = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "workspace"
	}
	return slug
}
