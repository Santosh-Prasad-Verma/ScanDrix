package auth

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCanonicalizeAndHomographProtection(t *testing.T) {
	t.Run("gmail dots +tags and googlemail fold canonically", func(t *testing.T) {
		expected := "alice@gmail.com"
		for _, raw := range []string{
			"Alice@gmail.com",
			"  a.l.i.c.e@Gmail.com  ",
			"alice+work@googlemail.com",
			"ａｌｉｃｅ+promo@ｇｍａｉｌ．ｃｏｍ", // NFKC fullwidth
			"Alice@gmail.com.",          // trailing DNS dot
		} {
			canon, _, err := ValidateEmailSyntax(raw)
			require.NoError(t, err, "input=%q", raw)
			assert.Equal(t, expected, canon, "input=%q", raw)
		}
	})

	t.Run("non-gmail providers keep dots and plus subaddresses distinct", func(t *testing.T) {
		c1, _, err := ValidateEmailSyntax("a.b@outlook.com")
		require.NoError(t, err)
		c2, _, err := ValidateEmailSyntax("ab@outlook.com")
		require.NoError(t, err)
		assert.NotEqual(t, c1, c2)

		c3, _, err := ValidateEmailSyntax("alice+ops@acmecorp.io")
		require.NoError(t, err)
		c4, _, err := ValidateEmailSyntax("alice@acmecorp.io")
		require.NoError(t, err)
		assert.NotEqual(t, c3, c4)
	})

	t.Run("zero width BIDI control and mixed-script homographs rejected", func(t *testing.T) {
		badInputs := []string{
			"ali\u200bce@gmail.com",          // ZWSP
			"alice@gm\u200cail.com",          // ZWNJ
			"alice@gmail\uFEFF.com",          // BOM
			"alice\u202E@gmail.com",          // RLO BIDI override
			"alice\r\n@gmail.com",            // CRLF
			"alice@аррӏе.com",                // pure Cyrillic mixed/spoof? wait: test Latin+Cyrillic mixed label:
			"alice@аpple.com",                // Cyrillic а + Latin pple
			"alice@xn--pple-43d.com",         // Pre-encoded punycode Cyrillic а + Latin pple
			"аdmin@acme.com",                 // Cyrillic а + Latin dmin
		}
		for _, bad := range badInputs {
			if bad == "alice@аррӏе.com" {
				// Pure single-script Cyrillic domain passes script mixing; ensure it punycodes deterministically cleanly.
				canon, _, err := ValidateEmailSyntax(bad)
				require.NoError(t, err)
				assert.Contains(t, canon, "xn--")
				continue
			}
			_, err := ValidateRegistrationEmail(bad, nil)
			assert.ErrorIs(t, err, ErrInvalidEmailFormat, "input=%q should fail", bad)
		}
	})

	t.Run("disposable domain canonicalization stops trailing dot and fullwidth bypass", func(t *testing.T) {
		for _, disp := range []string{
			"bot@mailinator.com.",
			"bot@ｍａｉｌｉｎａｔｏｒ．ｃｏｍ",
			"bot@sub.mailinator.com.",
		} {
			_, err := ValidateRegistrationEmail(disp, nil)
			assert.ErrorIs(t, err, ErrDisposableEmailNotAllowed, "input=%q", disp)
		}
	})

	t.Run("human names and workspace slugs sanitize NFKC BIDI and homographs", func(t *testing.T) {
		clean, err := SanitizeHumanName("  Acme   R&D  Team ", 80)
		require.NoError(t, err)
		assert.Equal(t, "Acme R&D Team", clean)

		_, err = SanitizeHumanName("Acme\u200BCorp", 80)
		assert.ErrorIs(t, err, ErrInvalidTextInput)

		_, err = SanitizeHumanName("Аcme Corp", 80) // Cyrillic А + Latin cme
		assert.ErrorIs(t, err, ErrInvalidTextInput)

		assert.Equal(t, "acme-r-d-team", SlugifyWorkspaceName("  Ａｃｍｅ   R&D  Team!  "))
		assert.Equal(t, "workspace", SlugifyWorkspaceName("🚀✨"))
	})
}
