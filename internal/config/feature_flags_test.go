package config

import "testing"

func TestLoadExperimentalFlags_DefaultsAndOverrides(t *testing.T) {
	for _, key := range []string{
		"SCANDRIX_FEATURE_PROOF_OF_FIX",
		"SCANDRIX_FEATURE_RISK_VECTOR",
		"SCANDRIX_FEATURE_DAG",
		"SCANDRIX_FEATURE_SECURITY_TWIN",
		"SCANDRIX_FEATURE_MULTI_AGENT_REVIEW",
		"API_AGENT_REVIEW_ENABLED",
		"SCANDRIX_AGENTCORE_REVIEW_ENABLED",
		"SCANDRIX_FEATURE_AGENTIC_REVIEW",
		"SCANDRIX_AGENTCORE_ENABLE_VERIFIER",
		"SCANDRIX_BEHAVIOR_LLM_ENABLED",
		"SCANDRIX_FEATURE_BEHAVIOR_LLM",
	} {
		t.Setenv(key, "")
	}

	defaults := LoadExperimentalFlags()
	if defaults.ProofOfFix || defaults.RiskVector || defaults.DAG || defaults.SecurityTwin || defaults.MultiAgentReview || defaults.AgenticReview || defaults.BehaviorLLM {
		t.Fatalf("expected experimental flags to default false, got %+v", defaults)
	}
	if !defaults.AgentcoreVerifier {
		t.Fatalf("expected AgentcoreVerifier to default true, got %+v", defaults)
	}

	t.Setenv("SCANDRIX_FEATURE_PROOF_OF_FIX", "true")
	t.Setenv("SCANDRIX_FEATURE_DAG", "1")
	t.Setenv("API_AGENT_REVIEW_ENABLED", "true")

	loaded := LoadExperimentalFlags()
	if !loaded.ProofOfFix || !loaded.DAG || !loaded.MultiAgentReview {
		t.Fatalf("expected overridden flags to be true, got %+v", loaded)
	}
	if loaded.RiskVector || loaded.SecurityTwin {
		t.Fatalf("expected unconfigured flags to remain false, got %+v", loaded)
	}

	m := loaded.AsMap()
	if !m["proof_of_fix"] || !m["dag"] || !m["multi_agent_review"] || m["risk_vector"] || m["security_twin"] {
		t.Fatalf("unexpected flag map: %#v", m)
	}
}
