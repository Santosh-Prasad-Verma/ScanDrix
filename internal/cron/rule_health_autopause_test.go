package cron

import (
	"testing"

	"github.com/scandrix/backend/internal/review/rulesengine"
	"github.com/stretchr/testify/assert"
)

func TestEvaluateKodusAutoPause_ExactFormulaAndExemptions(t *testing.T) {
	// 1. Noisy: triggers>=5, thumbsDown>=3, thumbsDown>thumbsUp, down/triggers>=10%.
	dec := rulesengine.EvaluateKodusAutoPause(rulesengine.AutoPauseInput{
		Triggers: 10, ThumbsUp: 1, ThumbsDown: 3, AddressedCount: 8, Severity: "MEDIUM",
	})
	assert.True(t, dec.ShouldPause)
	assert.Equal(t, "noisy", dec.Reason)

	// 2. Ignored: triggers>=5, addressedRate<=20% even without thumbs down.
	dec = rulesengine.EvaluateKodusAutoPause(rulesengine.AutoPauseInput{
		Triggers: 10, ThumbsUp: 0, ThumbsDown: 0, AddressedCount: 2, Severity: "LOW",
	})
	assert.True(t, dec.ShouldPause)
	assert.Equal(t, "ignored", dec.Reason)

	// 3. Insufficient sample (<5 triggers): never pauses.
	dec = rulesengine.EvaluateKodusAutoPause(rulesengine.AutoPauseInput{
		Triggers: 4, ThumbsUp: 0, ThumbsDown: 4, AddressedCount: 0, Severity: "MEDIUM",
	})
	assert.False(t, dec.ShouldPause)

	// 4. CRITICAL/HIGH rules never auto-pause.
	for _, sev := range []string{"CRITICAL", "HIGH"} {
		dec = rulesengine.EvaluateKodusAutoPause(rulesengine.AutoPauseInput{
			Triggers: 20, ThumbsUp: 0, ThumbsDown: 15, AddressedCount: 0, Severity: sev,
		})
		assert.False(t, dec.ShouldPause, "severity %s must be exempt", sev)
	}

	// 5. Locked centralized-config rules never auto-pause without PR.
	dec = rulesengine.EvaluateKodusAutoPause(rulesengine.AutoPauseInput{
		Triggers: 20, ThumbsUp: 0, ThumbsDown: 15, AddressedCount: 0, Severity: "MEDIUM", IsLockedConfigRule: true,
	})
	assert.False(t, dec.ShouldPause)

	// 6. Healthy rule (>20% addressed and <10% down rate).
	dec = rulesengine.EvaluateKodusAutoPause(rulesengine.AutoPauseInput{
		Triggers: 20, ThumbsUp: 6, ThumbsDown: 1, AddressedCount: 10, Severity: "MEDIUM",
	})
	assert.False(t, dec.ShouldPause)
}
