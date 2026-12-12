package config

import (
	"os"
	"strings"
)

// ExperimentalFlags centralizes runtime feature flags for optional R&D pipelines
// under internal/scandrix/* and multi-agent specialist review.
//
// All experimental flags default to false so production deployments must opt in
// explicitly via environment variables.
type ExperimentalFlags struct {
	ProofOfFix        bool `json:"proof_of_fix"`
	RiskVector        bool `json:"risk_vector"`
	DAG               bool `json:"dag"`
	SecurityTwin      bool `json:"security_twin"`
	MultiAgentReview  bool `json:"multi_agent_review"`
	AgenticReview     bool `json:"agentic_review"`
	AgentcoreVerifier bool `json:"agentcore_verifier"`
	BehaviorLLM       bool `json:"behavior_llm"`
}

// LoadExperimentalFlags reads centralized experimental feature flags from the environment.
func LoadExperimentalFlags() ExperimentalFlags {
	multiAgent := getEnvBoolOrDefault("SCANDRIX_FEATURE_MULTI_AGENT_REVIEW", false) ||
		strings.EqualFold(strings.TrimSpace(os.Getenv("API_AGENT_REVIEW_ENABLED")), "true")
	agentic := getEnvBoolOrDefault("SCANDRIX_AGENTCORE_REVIEW_ENABLED", false) ||
		getEnvBoolOrDefault("SCANDRIX_FEATURE_AGENTIC_REVIEW", false)
	agenticVerifier := getEnvBoolOrDefault("SCANDRIX_AGENTCORE_ENABLE_VERIFIER", true)
	behaviorLLM := getEnvBoolOrDefault("SCANDRIX_BEHAVIOR_LLM_ENABLED", false) ||
		getEnvBoolOrDefault("SCANDRIX_FEATURE_BEHAVIOR_LLM", false)

	return ExperimentalFlags{
		ProofOfFix:        getEnvBoolOrDefault("SCANDRIX_FEATURE_PROOF_OF_FIX", false),
		RiskVector:        getEnvBoolOrDefault("SCANDRIX_FEATURE_RISK_VECTOR", false),
		DAG:               getEnvBoolOrDefault("SCANDRIX_FEATURE_DAG", false),
		SecurityTwin:      getEnvBoolOrDefault("SCANDRIX_FEATURE_SECURITY_TWIN", false),
		MultiAgentReview:  multiAgent,
		AgenticReview:     agentic,
		AgentcoreVerifier: agenticVerifier,
		BehaviorLLM:       behaviorLLM,
	}
}

// AsMap returns canonical wire-safe boolean flags keyed for API capabilities payloads.
func (f ExperimentalFlags) AsMap() map[string]bool {
	return map[string]bool{
		"proof_of_fix":       f.ProofOfFix,
		"risk_vector":        f.RiskVector,
		"dag":                f.DAG,
		"security_twin":      f.SecurityTwin,
		"multi_agent_review": f.MultiAgentReview,
		"agentic_review":     f.AgenticReview,
		"agentcore_verifier": f.AgentcoreVerifier,
		"behavior_llm":       f.BehaviorLLM,
	}
}
