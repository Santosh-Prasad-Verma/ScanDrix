package auth

import (
	"errors"
	"net/mail"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"

	"github.com/scandrix/backend/pkg/models"
)

var (
	// ErrInvalidEmailFormat indicates the email string does not conform to RFC 5322 syntax or exceeds RFC 5321 limits.
	ErrInvalidEmailFormat = errors.New("invalid email address format")
	// ErrDisposableEmailNotAllowed indicates the email domain is associated with a disposable/temporary inbox.
	ErrDisposableEmailNotAllowed = errors.New("disposable or temporary email addresses are not permitted")
)

// Known disposable email provider domains.
var defaultDisposableDomains = map[string]struct{}{
	"mailinator.com":         {},
	"tempmail.com":           {},
	"temp-mail.org":          {},
	"10minutemail.com":       {},
	"10minutemail.net":       {},
	"guerrillamail.com":      {},
	"guerrillamail.net":      {},
	"guerrillamail.org":      {},
	"guerrillamailblock.com": {},
	"sharklasers.com":        {},
	"throwawaymail.com":      {},
	"yopmail.com":            {},
	"yopmail.fr":             {},
	"yopmail.net":            {},
	"trashmail.com":          {},
	"trashmail.net":          {},
	"dispostable.com":        {},
	"getairmail.com":         {},
	"mohmal.com":             {},
	"fakeinbox.com":          {},
	"mytemp.email":           {},
	"crazymailing.com":       {},
	"nada.ltd":               {},
	"getnada.com":            {},
	"inboxkitten.com":        {},
	"burnermail.io":          {},
	"tempinbox.com":          {},
	"generator.email":        {},
	"emailondeck.com":        {},
	"tempail.com":            {},
}

// matchesDomain returns true if domain equals target or is a subdomain of target.
func matchesDomain(domain, target string) bool {
	cleaned := strings.TrimRight(strings.ToLower(strings.TrimSpace(target)), ".")
	if cleaned == "" {
		return false
	}
	if ascii, err := idnLookupProfile.ToASCII(cleaned); err == nil && ascii != "" {
		cleaned = strings.ToLower(strings.TrimRight(ascii, "."))
	}
	return domain == cleaned || strings.HasSuffix(domain, "."+cleaned)
}

// parseAndNormalizeEmail validates syntax, rejects control/zero-width/BIDI runes,
// applies Unicode NFKC, converts IDN domains to Punycode ASCII, rejects mixed-script
// homograph domain labels, and computes both:
//   - canonical: lowercase unique key (applying dot/+tag folding ONLY for consumer Gmail domains)
//   - display: sanitized delivery email preserving local-part case/dots for non-Gmail MTAs
func parseAndNormalizeEmail(raw string) (canonical string, display string, asciiDomain string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", ErrInvalidEmailFormat
	}
	if ContainsDangerousInvisibleOrControl(trimmed) {
		return "", "", "", ErrInvalidEmailFormat
	}

	nfkc := strings.TrimSpace(norm.NFKC.String(trimmed))
	if nfkc == "" || ContainsDangerousInvisibleOrControl(nfkc) {
		return "", "", "", ErrInvalidEmailFormat
	}

	// Strict display-name rejection: prevent email header smuggling (e.g. "Name <victim@gmail.com>" or "<victim@gmail.com>")
	if strings.ContainsAny(nfkc, "<>") {
		return "", "", "", ErrInvalidEmailFormat
	}

	origAt := strings.LastIndex(nfkc, "@")
	if origAt <= 0 || origAt >= len(nfkc)-1 {
		return "", "", "", ErrInvalidEmailFormat
	}
	origLocal := nfkc[:origAt]
	rawDomain := strings.TrimRight(strings.TrimSpace(nfkc[origAt+1:]), ".")
	if rawDomain == "" || HasMixedConfusableScript(rawDomain) {
		return "", "", "", ErrInvalidEmailFormat
	}

	// Canonicalize IDN domains to lowercase ASCII punycode before net/mail & length checks.
	punyDomain, idnErr := idnLookupProfile.ToASCII(rawDomain)
	if idnErr != nil || punyDomain == "" {
		return "", "", "", ErrInvalidEmailFormat
	}
	asciiDomain = strings.ToLower(strings.TrimRight(punyDomain, "."))
	if asciiDomain == "" || !strings.Contains(asciiDomain, ".") || strings.Contains(asciiDomain, "..") || strings.HasPrefix(asciiDomain, ".") {
		return "", "", "", ErrInvalidEmailFormat
	}

	// Also decode any punycode back to Unicode to catch pre-encoded Cyrillic/Greek xn-- homographs.
	if uniDomain, uniErr := idna.ToUnicode(asciiDomain); uniErr == nil && HasMixedConfusableScript(uniDomain) {
		return "", "", "", ErrInvalidEmailFormat
	}

	candidate := origLocal + "@" + asciiDomain
	if len(candidate) > 254 {
		return "", "", "", ErrInvalidEmailFormat
	}

	addr, mailErr := mail.ParseAddress(candidate)
	if mailErr != nil || addr.Name != "" {
		return "", "", "", ErrInvalidEmailFormat
	}

	parsedAt := strings.LastIndex(addr.Address, "@")
	if parsedAt <= 0 || parsedAt >= len(addr.Address)-1 {
		return "", "", "", ErrInvalidEmailFormat
	}
	localPart := addr.Address[:parsedAt]
	if len(localPart) > 64 || len(asciiDomain) > 255 {
		return "", "", "", ErrInvalidEmailFormat
	}
	if HasMixedConfusableScript(localPart) {
		return "", "", "", ErrInvalidEmailFormat
	}

	display = origLocal + "@" + asciiDomain

	// Canonical identity key: lowercase local-part + lowercase punycode domain.
	canonLocal := strings.ToLower(localPart)
	canonDomain := asciiDomain

	// Consumer Gmail / Googlemail only: fold googlemail -> gmail, strip +tag and dots.
	// Custom/corporate domains and non-Gmail providers are NOT dot/+ stripped.
	if canonDomain == "gmail.com" || canonDomain == "googlemail.com" {
		canonDomain = "gmail.com"
		if !strings.HasPrefix(canonLocal, `"`) {
			if plus := strings.IndexByte(canonLocal, '+'); plus > 0 {
				canonLocal = canonLocal[:plus]
			}
			canonLocal = strings.ReplaceAll(canonLocal, ".", "")
		}
		if canonLocal == "" {
			return "", "", "", ErrInvalidEmailFormat
		}
	}

	canonical = canonLocal + "@" + canonDomain
	return canonical, display, asciiDomain, nil
}

// ValidateEmailSyntax checks syntax, NFKC/ZW/BIDI/IDN/homograph rules without disposable checks
// and returns (canonicalKey, cleanDisplayEmail, err). Safe for login, reset, resend, and invites.
func ValidateEmailSyntax(email string) (canonical string, display string, err error) {
	canonical, display, _, err = parseAndNormalizeEmail(email)
	return canonical, display, err
}

// CanonicalizeEmail returns the canonical lookup/uniqueness form of an email address,
// falling back safely to lower(trim(NFKC(email))) when callers only pass a lookup key.
func CanonicalizeEmail(email string) string {
	canonical, _, _, err := parseAndNormalizeEmail(email)
	if err == nil && canonical != "" {
		return canonical
	}
	return strings.ToLower(strings.TrimSpace(norm.NFKC.String(email)))
}

// NormalizeDomainName delegates to models.NormalizeDomainName for Unicode NFKC and IDNA Punycode normalization.
func NormalizeDomainName(raw string) string {
	return models.NormalizeDomainName(raw)
}

// ValidateRegistrationEmail checks email syntax, strictly rejects display-name wrappers,
// enforces RFC 5321 length bounds, rejects zero-width/BIDI/homographs, canonicalizes IDN domains,
// blocks disposable domains, and returns the clean delivery address.
func ValidateRegistrationEmail(email string, customBlockedDomains []string) (string, error) {
	_, display, domainPart, err := parseAndNormalizeEmail(email)
	if err != nil {
		return "", err
	}

	// Check against built-in disposable list (matching root domain and subdomains)
	for disposable := range defaultDisposableDomains {
		if matchesDomain(domainPart, disposable) {
			return "", ErrDisposableEmailNotAllowed
		}
	}

	// Check against custom blocked domains
	for _, blocked := range customBlockedDomains {
		if matchesDomain(domainPart, blocked) {
			return "", ErrDisposableEmailNotAllowed
		}
	}

	return display, nil
}
