package license

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

type trialTestStore struct {
	lic *StoredLicense
	err error
}

func (s trialTestStore) GetActiveLicense(_ context.Context, _ uuid.UUID) (*StoredLicense, error) {
	return s.lic, s.err
}

func TestTrialEntitlementUnlocksTeamWithoutEnterpriseFeatures(t *testing.T) {
	store := trialTestStore{
		lic: &StoredLicense{
			Tier:      string(TierTeam),
			Features:  TrialTeamFeatures(),
			MaxSeats:  0,
			ExpiresAt: time.Now().UTC().Add(14 * 24 * time.Hour),
			IsTrial:   true,
		},
	}
	resolver := NewResolver(nil, store)
	ent := resolver.Resolve(context.Background(), uuid.New())

	if !ent.Valid || !ent.IsTrial || ent.Tier != TierTeam {
		t.Fatalf("expected valid trial TEAM entitlement, got %+v", ent)
	}
	for _, want := range []FeatureFlag{
		FeatureDORAMetrics,
		FeatureCustomRules,
		FeatureMultiAgentDeliberation,
		FeatureBYOK,
	} {
		if !ent.Allows(want) {
			t.Fatalf("trial must unlock %s", want)
		}
	}
	for _, deny := range []FeatureFlag{
		FeatureSSOSAML,
		FeatureSCIM,
		FeatureAuditWarehouse,
		FeatureAirGapped,
	} {
		if ent.Allows(deny) {
			t.Fatalf("trial must NOT unlock Enterprise-only %s", deny)
		}
	}
	if MaxCustomRulesForPlan(ent.Tier, ent.IsTrial) != 0 {
		t.Fatal("active trial must grant unlimited custom rules")
	}
	if MaxCustomRulesForPlan(TierCommunity, false) != FreeRuleLimit {
		t.Fatalf("Community must enforce %d custom rules limit", FreeRuleLimit)
	}
}
