package license_test

import (
	"testing"

	"github.com/scandrix/backend/internal/enterprise/license"
)

func TestCanAccessModelPolicy(t *testing.T) {
	tests := []struct {
		name      string
		tier      license.LicenseTier
		modelID   string
		hasBYOK   bool
		wantAllow bool
	}{
		// Community (Free) Tests
		{"Free tier trial model allowed", license.TierCommunity, "gemini-2.5-flash-lite", false, true},
		{"Free tier trial model 2 allowed", license.TierCommunity, "minimax/minimax-m3:free", false, true},
		{"Free tier trial model glm-5.3-flash allowed", license.TierCommunity, "glm-5.3-flash", false, true},
		{"Free tier trial model zai/glm-5.3-flash allowed", license.TierCommunity, "zai/glm-5.3-flash", false, true},
		{"Free tier sonnet blocked without BYOK", license.TierCommunity, "claude-sonnet-5", false, false},
		{"Free tier opus blocked without BYOK", license.TierCommunity, "claude-opus-5", false, false},
		{"Free tier gpt terra blocked without BYOK", license.TierCommunity, "gpt-5.6-terra", false, false},
		{"Free tier sonnet ALLOWED with BYOK", license.TierCommunity, "claude-sonnet-5", true, true},
		{"Free tier opus ALLOWED with BYOK", license.TierCommunity, "claude-opus-5", true, true},

		// Legacy Developer Tier normalizes onto Team Tier
		{"Developer alias normalizes to Team sonnet allowed", license.TierDeveloper, "claude-sonnet-5", false, true},
		{"Developer alias normalizes to Team opus blocked without BYOK", license.TierDeveloper, "claude-opus-5", false, false},
		{"Developer alias opus ALLOWED with BYOK", license.TierDeveloper, "claude-opus-5", true, true},

		// Pro / Team Tier Tests
		{"Pro tier sonnet 5 allowed", license.TierTeam, "claude-sonnet-5", false, true},
		{"Pro tier gpt-5.6-terra allowed", license.TierTeam, "gpt-5.6-terra", false, true},
		{"Pro tier gemini-3.7-flash allowed", license.TierTeam, "gemini-3.7-flash", false, true},
		{"Pro tier qwen3.8-max allowed", license.TierTeam, "qwen3.8-max", false, true},
		{"Pro tier claude-opus-5 blocked without BYOK", license.TierTeam, "claude-opus-5", false, false},
		{"Pro tier claude-opus-5 ALLOWED with BYOK", license.TierTeam, "claude-opus-5", true, true},

		// Enterprise Tier Tests
		{"Enterprise tier claude-opus-5 allowed", license.TierEnterprise, "claude-opus-5", false, true},
		{"Enterprise tier gpt-5.6-sol allowed", license.TierEnterprise, "gpt-5.6-sol", false, true},
		{"Enterprise tier sonnet 5 allowed", license.TierEnterprise, "claude-sonnet-5", false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			allowed, reason := license.CanAccessModel(tt.tier, tt.modelID, tt.hasBYOK)
			if allowed != tt.wantAllow {
				t.Fatalf("CanAccessModel(%s, %s, %v) = %v; want %v (reason: %s)",
					tt.tier, tt.modelID, tt.hasBYOK, allowed, tt.wantAllow, reason)
			}
		})
	}
}

func TestPlanQuotas(t *testing.T) {
	qFree := license.GetPlanQuota(license.TierCommunity)
	if qFree.MonthlyTokens != 0 || qFree.MaxSeats != 0 || qFree.MaxRepositories != 0 || !qFree.BYOKAllowed {
		t.Fatalf("unexpected free quota: %+v", qFree)
	}
	if license.MaxCustomRulesForPlan(license.TierCommunity, false) != 10 {
		t.Fatalf("expected 10 rule cap on free plan")
	}
	if license.MaxPluginsForPlan(license.TierCommunity, false) != 3 {
		t.Fatalf("expected 3 plugin cap on free plan")
	}

	qTeam := license.GetPlanQuota(license.TierTeam)
	if qTeam.MonthlyTokens != 0 || qTeam.MaxSeats != 1 || !qTeam.PriorityQueueing || !qTeam.AdvancedRulesAllowed {
		t.Fatalf("unexpected team quota: %+v", qTeam)
	}
	if license.MaxCustomRulesForPlan(license.TierTeam, false) != 0 {
		t.Fatalf("expected unlimited rules on team plan")
	}

	qEnt := license.GetPlanQuota(license.TierEnterprise)
	if qEnt.MonthlyTokens != 0 || qEnt.MaxSeats != 0 || !qEnt.PriorityQueueing {
		t.Fatalf("unexpected enterprise quota: %+v", qEnt)
	}
	if !license.IsEnterprisePlan(license.TierEnterprise) || license.IsEnterprisePlan(license.TierTeam) {
		t.Fatalf("enterprise plan guard mismatch")
	}
}

func TestGetAllocatedModelsList(t *testing.T) {
	freeModels := license.GetAllocatedModelsList(license.TierCommunity)
	hasGLM := false
	hasOxAlpha := false
	for _, m := range freeModels {
		if m == "glm-5.3-flash" {
			hasGLM = true
		}
		if m == "stealth/ox-alpha" {
			hasOxAlpha = true
		}
	}
	if !hasGLM {
		t.Fatalf("expected glm-5.3-flash in free tier allocated models, got: %v", freeModels)
	}
	if hasOxAlpha {
		t.Fatalf("stealth/ox-alpha should not be in free tier allocated models")
	}

	devModels := license.GetAllocatedModelsList(license.TierDeveloper)
	if len(devModels) == 0 {
		t.Fatalf("expected non-empty developer models list")
	}

	teamModels := license.GetAllocatedModelsList(license.TierTeam)
	if len(teamModels) == 0 {
		t.Fatalf("expected non-empty team models list")
	}

	entModels := license.GetAllocatedModelsList(license.TierEnterprise)
	if len(entModels) == 0 {
		t.Fatalf("expected non-empty enterprise models list")
	}
}
