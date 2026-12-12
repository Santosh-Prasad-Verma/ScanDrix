package mailer

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	CategoryOnboarding       = "onboarding"
	CategoryTrialReminders   = "trial_reminders"
	CategoryBillingReminders = "billing_reminders"
	CategoryUsageAlerts      = "usage_alerts"
	CategoryMarketing        = "marketing"
)

// UnsubscribeStore resolves whether a recipient opted out of a non-security category.
type UnsubscribeStore interface {
	IsEmailCategoryUnsubscribed(ctx context.Context, email, category string) (bool, error)
}

// NonEssentialCategories returns the user-toggleable notification categories.
// Security/transactional emails (password reset, verification, invites, payment receipts/failures)
// cannot be suppressed via promotional unsubscribe links.
func NonEssentialCategories() []string {
	return []string{
		CategoryOnboarding,
		CategoryTrialReminders,
		CategoryBillingReminders,
		CategoryUsageAlerts,
		CategoryMarketing,
	}
}

// IsValidUnsubscribeCategory reports whether category is a recognized non-security email category.
func IsValidUnsubscribeCategory(category string) bool {
	clean := strings.ToLower(strings.TrimSpace(category))
	if clean == "all" {
		return true
	}
	for _, c := range NonEssentialCategories() {
		if c == clean {
			return true
		}
	}
	return false
}

type unsubscribePayload struct {
	Email    string `json:"e"`
	Category string `json:"c"`
	IssuedAt int64  `json:"iat"`
	Expires  int64  `json:"exp"`
}

// CreateUnsubscribeToken mints an HMAC-SHA256 signed one-click unsubscribe token valid for 90 days.
func CreateUnsubscribeToken(email, category, secret string, now time.Time) (string, error) {
	cleanEmail := strings.ToLower(strings.TrimSpace(email))
	cleanCat := strings.ToLower(strings.TrimSpace(category))
	if cleanEmail == "" || !IsValidUnsubscribeCategory(cleanCat) {
		return "", errors.New("valid email and unsubscribe category required")
	}
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("unsubscribe signing secret required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	rawJSON, err := json.Marshal(unsubscribePayload{
		Email:    cleanEmail,
		Category: cleanCat,
		IssuedAt: now.Unix(),
		Expires:  now.Add(90 * 24 * time.Hour).Unix(),
	})
	if err != nil {
		return "", err
	}

	bodyEnc := base64.RawURLEncoding.EncodeToString(rawJSON)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(bodyEnc))
	sigEnc := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return bodyEnc + "." + sigEnc, nil
}

// VerifyUnsubscribeToken validates an HMAC-SHA256 unsubscribe token and returns email + category.
func VerifyUnsubscribeToken(token, secret string) (string, string, error) {
	if strings.TrimSpace(secret) == "" {
		return "", "", errors.New("unsubscribe verification unavailable")
	}
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", errors.New("invalid unsubscribe token format")
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0]))
	expectedSig := mac.Sum(nil)

	providedSig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(providedSig, expectedSig) {
		return "", "", errors.New("invalid unsubscribe token signature")
	}

	rawJSON, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", errors.New("invalid unsubscribe payload encoding")
	}
	var payload unsubscribePayload
	if err := json.Unmarshal(rawJSON, &payload); err != nil {
		return "", "", errors.New("invalid unsubscribe payload")
	}
	if payload.Expires > 0 && time.Now().UTC().Unix() > payload.Expires {
		return "", "", errors.New("unsubscribe token expired")
	}
	cleanEmail := strings.ToLower(strings.TrimSpace(payload.Email))
	cleanCat := strings.ToLower(strings.TrimSpace(payload.Category))
	if cleanEmail == "" || !IsValidUnsubscribeCategory(cleanCat) {
		return "", "", errors.New("invalid unsubscribe token claims")
	}
	return cleanEmail, cleanCat, nil
}

func buildOneClickUnsubscribeURL(baseURL, email, category, secret string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" || strings.TrimSpace(secret) == "" || category == "" {
		return ""
	}
	tok, err := CreateUnsubscribeToken(email, category, secret, time.Now().UTC())
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s/api/v1/email/unsubscribe?token=%s", base, url.QueryEscape(tok))
}
