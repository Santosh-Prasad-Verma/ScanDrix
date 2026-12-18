package byok

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
)

const (
	// DefaultMistralTrialModel is the primary managed Mistral model for 14-day free trial reviews.
	DefaultMistralTrialModel = "mistral-medium-latest"
	// DefaultGeminiTrialModel is the primary managed Gemini model verified on live keys.
	DefaultGeminiTrialModel = "gemini-4-hydrogen"
)

// CredentialFingerprint returns a non-reversible short digest for credential deduplication
// and health tracking without ever logging raw API key material.
func CredentialFingerprint(apiKey string) string {
	trimmed := strings.TrimSpace(apiKey)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:8])
}

// EnvProviderKeys carries explicit env/gateway keys so candidate resolution works
// both from process environment variables and Gateway options.
type EnvProviderKeys struct {
	MistralKey           string
	MistralKeys          []string
	GeminiKey            string
	GeminiKeys           []string
	GroqKey              string
	GroqKeys             []string
	OpenRouterKey        string
	OpenRouterKeys       []string
	OpenRouterChatModel  string
	OpenAIKey            string
	OpenAIURL            string
	DeepSeekKey          string
	CohereKey            string
	CohereKeys           []string
	CohereChatModel      string
	RequestyKeys         []string
	RequestyBaseURL      string
	RequestyModel        string
	CloudflareAITokens   []string
	CloudflareAccountID  string
	CloudflareAIBaseURL  string
	CloudflareAIModel    string
	NeonAIGatewayBaseURL string
	NeonAIGatewayToken   string
	NeonAIGatewayModel   string
	AnthropicKey         string
	DefaultModel         string
	TrialModel           string
	FallbackChain        []string
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// LoadEnvProviderKeys inspects process env vars (merged with optional overrides)
// without ever embedding secrets in code.
func LoadEnvProviderKeys(overrides EnvProviderKeys) EnvProviderKeys {
	firstOrEmpty := func(list []string) string {
		if len(list) > 0 {
			return list[0]
		}
		return ""
	}

	mistralKeys := MergeKeyLists(
		append([]string{overrides.MistralKey}, append(overrides.MistralKeys,
			os.Getenv("API_MISTRAL_API_KEY"),
			os.Getenv("MISTRAL_API_KEY"),
			os.Getenv("MISTRAL_API_KEYS"),
		)...)...,
	)
	geminiKeys := MergeKeyLists(
		append([]string{overrides.GeminiKey}, append(overrides.GeminiKeys,
			os.Getenv("API_GOOGLE_AI_API_KEY"),
			os.Getenv("GOOGLE_GENERATIVE_AI_API_KEY"),
			os.Getenv("GEMINI_API_KEY"),
			os.Getenv("GEMINI_API_KEYS"),
		)...)...,
	)
	groqKeys := MergeKeyLists(
		append([]string{overrides.GroqKey}, append(overrides.GroqKeys,
			os.Getenv("API_GROQ_API_KEY"),
			os.Getenv("GROQ_API_KEY"),
			os.Getenv("GROQ_API_KEYS"),
		)...)...,
	)
	openRouterKeys := MergeKeyLists(
		append([]string{overrides.OpenRouterKey}, append(overrides.OpenRouterKeys,
			os.Getenv("API_OPEN_ROUTER_API_KEY"),
			os.Getenv("API_OPENROUTER_API_KEY"),
			os.Getenv("OPENROUTER_API_KEY"),
			os.Getenv("OPENROUTER_API_KEYS"),
		)...)...,
	)
	rawOpenAIKey := firstNonEmptyStr(
		overrides.OpenAIKey,
		os.Getenv("API_OPEN_AI_API_KEY"),
		os.Getenv("API_OPENAI_API_KEY"),
		os.Getenv("OPENAI_API_KEY"),
	)
	// If OPENAI_API_KEY holds an OpenRouter key (sk-or-*), keep direct OpenAI separate.
	directOpenAIKey := rawOpenAIKey
	if strings.HasPrefix(rawOpenAIKey, "sk-or-") {
		openRouterKeys = MergeKeyLists(append(openRouterKeys, rawOpenAIKey)...)
		directOpenAIKey = ""
	}
	deepSeekKey := firstNonEmptyStr(
		overrides.DeepSeekKey,
		os.Getenv("API_DEEPSEEK_API_KEY"),
		os.Getenv("DEEPSEEK_API_KEY"),
	)
	cohereKeys := MergeKeyLists(
		append([]string{overrides.CohereKey}, append(overrides.CohereKeys,
			os.Getenv("API_COHERE_API_KEY"),
			os.Getenv("COHERE_API_KEY"),
			os.Getenv("COHERE_API_KEYS"),
		)...)...,
	)
	requestyKeys := MergeKeyLists(
		append(append([]string{}, overrides.RequestyKeys...),
			os.Getenv("REQUESTY_API_KEY"),
			os.Getenv("REQUESTY_API_KEYS"),
		)...,
	)
	cloudflareTokens := MergeKeyLists(
		append(append([]string{}, overrides.CloudflareAITokens...),
			os.Getenv("CLOUDFLARE_AI_API_TOKEN"),
			os.Getenv("CLOUDFLARE_AI_API_TOKENS"),
		)...,
	)
	anthropicKey := firstNonEmptyStr(
		overrides.AnthropicKey,
		os.Getenv("API_ANTHROPIC_API_KEY"),
		os.Getenv("ANTHROPIC_API_KEY"),
	)

	defaultModel := firstNonEmptyStr(
		overrides.DefaultModel,
		os.Getenv("API_LLM_PROVIDER_MODEL"),
		os.Getenv("AI_MODEL_DEFAULT"),
		os.Getenv("SCANDRIX_DEFAULT_MODEL"),
	)
	trialModel := firstNonEmptyStr(
		overrides.TrialModel,
		os.Getenv("TRIAL_PRIMARY_MODEL"),
		os.Getenv("AI_MODEL_TRIAL"),
	)

	var fallbackChain []string
	if rawChain := strings.TrimSpace(os.Getenv("AI_LLM_FALLBACK_CHAIN")); rawChain != "" {
		for _, part := range strings.Split(rawChain, ",") {
			if m := strings.TrimSpace(part); m != "" {
				fallbackChain = append(fallbackChain, m)
			}
		}
	}
	if fb := strings.TrimSpace(os.Getenv("AI_MODEL_FALLBACK")); fb != "" {
		fallbackChain = append(fallbackChain, fb)
	}
	for _, extra := range overrides.FallbackChain {
		if m := strings.TrimSpace(extra); m != "" {
			fallbackChain = append(fallbackChain, m)
		}
	}

	return EnvProviderKeys{
		MistralKey:           firstOrEmpty(mistralKeys),
		MistralKeys:          mistralKeys,
		GeminiKey:            firstOrEmpty(geminiKeys),
		GeminiKeys:           geminiKeys,
		GroqKey:              firstOrEmpty(groqKeys),
		GroqKeys:             groqKeys,
		OpenRouterKey:        firstOrEmpty(openRouterKeys),
		OpenRouterKeys:       openRouterKeys,
		OpenRouterChatModel:  firstNonEmptyStr(overrides.OpenRouterChatModel, os.Getenv("OPENROUTER_CHAT_MODEL")),
		OpenAIKey:            directOpenAIKey,
		OpenAIURL:            firstNonEmptyStr(overrides.OpenAIURL, os.Getenv("API_OPENAI_FORCE_BASE_URL"), os.Getenv("OPENAI_BASE_URL")),
		DeepSeekKey:          deepSeekKey,
		CohereKey:            firstOrEmpty(cohereKeys),
		CohereKeys:           cohereKeys,
		CohereChatModel:      firstNonEmptyStr(overrides.CohereChatModel, os.Getenv("COHERE_CHAT_MODEL")),
		RequestyKeys:         requestyKeys,
		RequestyBaseURL:      firstNonEmptyStr(overrides.RequestyBaseURL, os.Getenv("REQUESTY_BASE_URL"), "https://router.requesty.ai/v1"),
		RequestyModel:        firstNonEmptyStr(overrides.RequestyModel, os.Getenv("REQUESTY_MODEL"), "nvidia/nemotron-3-ultra-550b-a55b"),
		CloudflareAITokens:   cloudflareTokens,
		CloudflareAccountID:  firstNonEmptyStr(overrides.CloudflareAccountID, os.Getenv("CLOUDFLARE_AI_ACCOUNT_ID"), os.Getenv("CLOUDFLARE_ACCOUNT_ID")),
		CloudflareAIBaseURL:  firstNonEmptyStr(overrides.CloudflareAIBaseURL, os.Getenv("CLOUDFLARE_AI_BASE_URL"), "https://api.cloudflare.com/client/v4/accounts"),
		CloudflareAIModel:    firstNonEmptyStr(overrides.CloudflareAIModel, os.Getenv("CLOUDFLARE_AI_MODEL"), "@cf/meta/llama-3.3-70b-instruct-fp8-fast"),
		NeonAIGatewayBaseURL: NormalizeNeonAIGatewayBaseURL(firstNonEmptyStr(overrides.NeonAIGatewayBaseURL, os.Getenv("NEON_AI_GATEWAY_BASE_URL"))),
		NeonAIGatewayToken:   firstNonEmptyStr(overrides.NeonAIGatewayToken, os.Getenv("NEON_AI_GATEWAY_TOKEN")),
		NeonAIGatewayModel:   firstNonEmptyStr(overrides.NeonAIGatewayModel, os.Getenv("NEON_AI_GATEWAY_MODEL"), "gpt-5-mini"),
		AnthropicKey:         anthropicKey,
		DefaultModel:         defaultModel,
		TrialModel:           trialModel,
		FallbackChain:        fallbackChain,
	}
}

func (k EnvProviderKeys) effectiveMistralKeys() []string {
	return MergeKeyLists(append([]string{k.MistralKey}, k.MistralKeys...)...)
}
func (k EnvProviderKeys) effectiveGeminiKeys() []string {
	return MergeKeyLists(append([]string{k.GeminiKey}, k.GeminiKeys...)...)
}
func (k EnvProviderKeys) effectiveGroqKeys() []string {
	return MergeKeyLists(append([]string{k.GroqKey}, k.GroqKeys...)...)
}
func (k EnvProviderKeys) effectiveOpenRouterKeys() []string {
	return MergeKeyLists(append([]string{k.OpenRouterKey}, k.OpenRouterKeys...)...)
}
func (k EnvProviderKeys) effectiveCohereKeys() []string {
	return MergeKeyLists(append([]string{k.CohereKey}, k.CohereKeys...)...)
}

// ResolveManagedCandidateForModel converts a model identifier into the primary runnable
// NormalizedModel slot using configured provider credentials from keys/env. Returns nil
// when no valid credential backs that provider.
func ResolveManagedCandidateForModel(keys EnvProviderKeys, modelID string) *NormalizedModel {
	slots := ResolveManagedCandidatesForModel(keys, modelID)
	if len(slots) == 0 {
		return nil
	}
	return slots[0]
}

// ResolveManagedCandidatesForModel converts a model identifier into runnable NormalizedModel
// slots ordered across every configured key for that provider.
func ResolveManagedCandidatesForModel(keys EnvProviderKeys, modelID string) []*NormalizedModel {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" || strings.EqualFold(modelID, "auto") {
		return nil
	}
	lower := strings.ToLower(modelID)

	buildOpenAICompat := func(keyList []string, baseURL, targetModel string, prov BYOKProvider) []*NormalizedModel {
		if len(keyList) == 0 {
			return nil
		}
		out := make([]*NormalizedModel, 0, len(keyList))
		for _, k := range keyList {
			out = append(out, &NormalizedModel{
				Provider: prov,
				Model:    targetModel,
				APIKey:   k,
				BaseURL:  baseURL,
			})
		}
		return out
	}

	// Explicit vendor/model format
	if strings.Contains(modelID, "/") {
		if strings.HasPrefix(lower, "groq/") {
			groqBase := firstNonEmptyStr(os.Getenv("API_GROQ_BASE_URL"), "https://api.groq.com/openai/v1")
			return buildOpenAICompat(keys.effectiveGroqKeys(), groqBase, strings.TrimPrefix(modelID, "groq/"), ProviderOpenAICompatible)
		}
		if strings.HasPrefix(lower, "requesty/") {
			reqBase := firstNonEmptyStr(keys.RequestyBaseURL, "https://router.requesty.ai/v1")
			return buildOpenAICompat(keys.RequestyKeys, reqBase, strings.TrimPrefix(modelID, "requesty/"), ProviderOpenAICompatible)
		}
		if strings.HasPrefix(lower, "cloudflare/") {
			cfTokens := keys.CloudflareAITokens
			if len(cfTokens) == 0 || strings.TrimSpace(keys.CloudflareAccountID) == "" {
				return nil
			}
			cfRoot := strings.TrimRight(firstNonEmptyStr(keys.CloudflareAIBaseURL, "https://api.cloudflare.com/client/v4/accounts"), "/")
			cfBase := cfRoot + "/" + strings.TrimSpace(keys.CloudflareAccountID) + "/ai/v1"
			return buildOpenAICompat(cfTokens, cfBase, strings.TrimPrefix(modelID, "cloudflare/"), ProviderOpenAICompatible)
		}
		if strings.HasPrefix(lower, "neon/") {
			neonBase := NormalizeNeonAIGatewayBaseURL(keys.NeonAIGatewayBaseURL)
			neonToken := strings.TrimSpace(keys.NeonAIGatewayToken)
			if neonBase == "" || neonToken == "" {
				return nil
			}
			return []*NormalizedModel{{
				Provider: ProviderOpenAICompatible,
				Model:    strings.TrimPrefix(modelID, "neon/"),
				APIKey:   neonToken,
				BaseURL:  neonBase,
			}}
		}
		if strings.HasPrefix(lower, "accounts/fireworks/models/") {
			fwKey := firstNonEmptyStr(os.Getenv("API_FIREWORKS_API_KEY"), os.Getenv("FIREWORKS_API_KEY"))
			if fwKey == "" {
				return nil
			}
			fwBase := firstNonEmptyStr(os.Getenv("API_FIREWORKS_BASE_URL"), "https://api.fireworks.ai/inference/v1")
			return []*NormalizedModel{{
				Provider: ProviderOpenAICompatible,
				Model:    modelID,
				APIKey:   fwKey,
				BaseURL:  fwBase,
			}}
		}
		orKeys := keys.effectiveOpenRouterKeys()
		coKeys := keys.effectiveCohereKeys()
		if strings.HasPrefix(lower, "cohere/") && len(coKeys) > 0 && len(orKeys) == 0 {
			cohereBase := firstNonEmptyStr(os.Getenv("API_COHERE_BASE_URL"), "https://api.cohere.ai/compatibility/v1")
			return buildOpenAICompat(coKeys, cohereBase, strings.TrimPrefix(modelID, "cohere/"), ProviderOpenAICompatible)
		}
		if len(orKeys) > 0 {
			return buildOpenAICompat(orKeys, "https://openrouter.ai/api/v1", modelID, ProviderOpenRouter)
		}
		return nil
	}

	mistralKeys := keys.effectiveMistralKeys()
	geminiKeys := keys.effectiveGeminiKeys()
	groqKeys := keys.effectiveGroqKeys()
	orKeys := keys.effectiveOpenRouterKeys()
	cohereKeys := keys.effectiveCohereKeys()

	switch {
	case strings.HasPrefix(lower, "mistral") || strings.HasPrefix(lower, "codestral") || strings.HasPrefix(lower, "devstral") || strings.HasPrefix(lower, "ministral") || strings.HasPrefix(lower, "magistral") || strings.HasPrefix(lower, "pixtral"):
		if len(mistralKeys) > 0 {
			mistralBase := firstNonEmptyStr(os.Getenv("API_MISTRAL_BASE_URL"), "https://api.mistral.ai/v1")
			return buildOpenAICompat(mistralKeys, mistralBase, modelID, ProviderOpenAICompatible)
		}
		if len(orKeys) > 0 {
			return buildOpenAICompat(orKeys, "https://openrouter.ai/api/v1", "mistralai/"+modelID, ProviderOpenRouter)
		}
		return nil

	case strings.HasPrefix(lower, "gemini") || (strings.HasPrefix(lower, "gemma-4") && len(geminiKeys) > 0):
		if len(geminiKeys) > 0 {
			out := make([]*NormalizedModel, 0, len(geminiKeys))
			for _, gk := range geminiKeys {
				out = append(out, &NormalizedModel{
					Provider: ProviderGoogleGemini,
					Model:    modelID,
					APIKey:   gk,
				})
			}
			return out
		}
		if len(orKeys) > 0 {
			return buildOpenAICompat(orKeys, "https://openrouter.ai/api/v1", "google/"+modelID, ProviderOpenRouter)
		}
		return nil

	case strings.HasPrefix(lower, "llama") || strings.HasPrefix(lower, "mixtral") || strings.HasPrefix(lower, "gemma") || strings.HasPrefix(lower, "qwen"):
		if len(groqKeys) > 0 {
			groqBase := firstNonEmptyStr(os.Getenv("API_GROQ_BASE_URL"), "https://api.groq.com/openai/v1")
			return buildOpenAICompat(groqKeys, groqBase, modelID, ProviderOpenAICompatible)
		}
		return nil

	case strings.HasPrefix(lower, "command") || strings.HasPrefix(lower, "c4ai"):
		if len(cohereKeys) > 0 {
			cohereBase := firstNonEmptyStr(os.Getenv("API_COHERE_BASE_URL"), "https://api.cohere.ai/compatibility/v1")
			return buildOpenAICompat(cohereKeys, cohereBase, modelID, ProviderOpenAICompatible)
		}
		return nil

	case strings.HasPrefix(lower, "deepseek"):
		if keys.DeepSeekKey != "" {
			dsBase := firstNonEmptyStr(os.Getenv("API_DEEPSEEK_BASE_URL"), "https://api.deepseek.com/v1")
			if strings.Contains(strings.ToLower(dsBase), "openrouter.ai") {
				dsBase = "https://api.deepseek.com/v1"
			}
			return []*NormalizedModel{{
				Provider: ProviderOpenAICompatible,
				Model:    modelID,
				APIKey:   keys.DeepSeekKey,
				BaseURL:  dsBase,
			}}
		}
		if len(orKeys) > 0 {
			return buildOpenAICompat(orKeys, "https://openrouter.ai/api/v1", "deepseek/"+modelID, ProviderOpenRouter)
		}
		return nil

	case strings.HasPrefix(lower, "claude"):
		if keys.AnthropicKey != "" {
			return []*NormalizedModel{{
				Provider: ProviderAnthropic,
				Model:    modelID,
				APIKey:   keys.AnthropicKey,
			}}
		}
		if len(orKeys) > 0 {
			return buildOpenAICompat(orKeys, "https://openrouter.ai/api/v1", "anthropic/"+modelID, ProviderOpenRouter)
		}
		return nil

	case strings.HasPrefix(lower, "gpt-") || strings.HasPrefix(lower, "o1") || strings.HasPrefix(lower, "o3") || strings.HasPrefix(lower, "o4"):
		if keys.OpenAIKey != "" {
			return []*NormalizedModel{{
				Provider: ProviderOpenAI,
				Model:    modelID,
				APIKey:   keys.OpenAIKey,
				BaseURL:  "https://api.openai.com/v1",
			}}
		}
		if len(orKeys) > 0 {
			return buildOpenAICompat(orKeys, "https://openrouter.ai/api/v1", "openai/"+modelID, ProviderOpenRouter)
		}
		return nil
	}

	return nil
}

func appendDedupCandidateSlots(seen map[string]struct{}, dst []*NormalizedModel, slots ...*NormalizedModel) []*NormalizedModel {
	for _, slot := range slots {
		if slot == nil || !IsBYOKSlotConfigured(slot) {
			continue
		}
		dedupKey := strings.ToLower(
			string(slot.Provider) + "|" +
				strings.TrimRight(slot.BaseURL, "/") + "|" +
				slot.Model + "|" +
				CredentialFingerprint(slot.APIKey),
		)
		if _, ok := seen[dedupKey]; ok {
			continue
		}
		seen[dedupKey] = struct{}{}
		dst = append(dst, slot)
	}
	return dst
}

// BuildManagedCandidateChain constructs a deduplicated, ordered list of runnable
// managed model slots across all configured keys and providers.
// For code review, strict provider failover order is:
//
//	Mistral (all Mistral keys) -> Gemini (all Gemini keys) -> Groq (all Groq keys)
//	-> OpenRouter / OpenAI / DeepSeek / Cohere / Requesty backups.
func BuildManagedCandidateChain(keys EnvProviderKeys, reqModel string, preferMistralFirst bool) []*NormalizedModel {
	var rawModels []string

	explicitModel := strings.TrimSpace(reqModel)
	if explicitModel != "" && !strings.EqualFold(explicitModel, "auto") {
		rawModels = append(rawModels, explicitModel)
	}

	mistralPrimary := firstNonEmptyStr(keys.TrialModel, DefaultMistralTrialModel)
	mistralModels := []string{mistralPrimary, "codestral-latest", "magistral-medium-latest", "mistral-small-latest"}

	// Tier 1: Mistral (all Mistral keys)
	if len(keys.effectiveMistralKeys()) > 0 && (preferMistralFirst || explicitModel == "" || strings.EqualFold(explicitModel, "auto")) {
		rawModels = append(rawModels, mistralModels...)
	}

	// Tier 2: Gemini (all Gemini keys — live-verified free-tier models first)
	if len(keys.effectiveGeminiKeys()) > 0 {
		rawModels = append(rawModels, DefaultGeminiTrialModel, "gemini-3.8-flash", "gemini-flash-latest", "gemini-flash-lite-latest")
	}

	// Tier 3: Groq (all Groq keys)
	if len(keys.effectiveGroqKeys()) > 0 {
		rawModels = append(rawModels, "groq/openai/gpt-oss-120b", "groq/qwen/qwen3.8-27b", "groq/openai/gpt-oss-20b")
	}

	// If explicitModel overrode order and preferMistralFirst wasn't set above, keep Mistral right after explicitModel
	if len(keys.effectiveMistralKeys()) > 0 {
		rawModels = append(rawModels, mistralModels...)
	}

	// Tier 4: Final backups (DefaultModel / FallbackChain / OpenRouter / OpenAI / DeepSeek / Cohere / Requesty)
	if keys.DefaultModel != "" {
		rawModels = append(rawModels, keys.DefaultModel)
	}
	rawModels = append(rawModels, keys.FallbackChain...)
	rawModels = append(rawModels,
		"nvidia/nemotron-3-ultra-550b-a55b:free",
		"openai/gpt-oss-120b:free",
		"gpt-4o-mini",
		"deepseek-chat",
		"command-a-03-2025",
	)
	if len(keys.RequestyKeys) > 0 {
		rawModels = append(rawModels, "requesty/"+firstNonEmptyStr(keys.RequestyModel, "nvidia/nemotron-3-ultra-550b-a55b"))
	}
	if keys.NeonAIGatewayBaseURL != "" && keys.NeonAIGatewayToken != "" {
		rawModels = append(rawModels, "neon/"+firstNonEmptyStr(keys.NeonAIGatewayModel, "gpt-5-mini"))
	}

	seen := make(map[string]struct{}, len(rawModels)*2)
	candidates := make([]*NormalizedModel, 0, len(rawModels)*2)

	for _, m := range rawModels {
		slots := ResolveManagedCandidatesForModel(keys, m)
		candidates = appendDedupCandidateSlots(seen, candidates, slots...)
	}

	return candidates
}

// BuildChatCandidateChain constructs the ordered failover chain for live & support chat:
// Cloudflare Workers AI -> OpenRouter (nvidia/nemotron-3-ultra-550b-a55b:free) -> Requesty -> Cohere
// followed by code-review backups (Mistral -> Gemini -> Groq) as a last-resort safety net.
func BuildChatCandidateChain(keys EnvProviderKeys, explicitModel string) []*NormalizedModel {
	var rawModels []string
	if m := strings.TrimSpace(explicitModel); m != "" && !strings.EqualFold(m, "auto") {
		rawModels = append(rawModels, m)
	}
	rawModels = append(rawModels,
		"cloudflare/"+firstNonEmptyStr(keys.CloudflareAIModel, "@cf/meta/llama-3.3-70b-instruct-fp8-fast"),
		"cloudflare/@cf/openai/gpt-oss-120b",
		firstNonEmptyStr(keys.OpenRouterChatModel, "nvidia/nemotron-3-ultra-550b-a55b:free"),
		"requesty/"+firstNonEmptyStr(keys.RequestyModel, "nvidia/nemotron-3-ultra-550b-a55b"),
		firstNonEmptyStr(keys.CohereChatModel, "command-a-03-2025"),
	)

	seen := make(map[string]struct{}, 16)
	candidates := make([]*NormalizedModel, 0, 16)
	for _, m := range rawModels {
		candidates = appendDedupCandidateSlots(seen, candidates, ResolveManagedCandidatesForModel(keys, m)...)
	}
	for _, slot := range BuildManagedCandidateChain(keys, "", true) {
		candidates = appendDedupCandidateSlots(seen, candidates, slot)
	}
	if keys.NeonAIGatewayBaseURL != "" && keys.NeonAIGatewayToken != "" {
		candidates = appendDedupCandidateSlots(seen, candidates, ResolveManagedCandidatesForModel(keys, "neon/"+firstNonEmptyStr(keys.NeonAIGatewayModel, "gpt-5-mini"))...)
	}
	return candidates
}

// NormalizeNeonAIGatewayBaseURL maps NEON_AI_GATEWAY_BASE_URL onto Neon's OpenAI Chat Completions
// MLflow dialect (`/ai-gateway/mlflow/v1`), rewriting `/openai/v1` suffixes cleanly when supplied.
func NormalizeNeonAIGatewayBaseURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasSuffix(lower, "/ai-gateway/mlflow/v1"):
		return trimmed
	case strings.HasSuffix(lower, "/ai-gateway/openai/v1"):
		return trimmed[:len(trimmed)-len("/openai/v1")] + "/mlflow/v1"
	case strings.HasSuffix(lower, "/openai/v1"):
		return trimmed[:len(trimmed)-len("/openai/v1")] + "/mlflow/v1"
	case strings.Contains(lower, "/ai-gateway/"):
		return trimmed
	default:
		return trimmed + "/ai-gateway/mlflow/v1"
	}
}
