package llm

import (
	"testing"

	"github.com/scandrix/backend/internal/llm/byok"
)

func TestNormalizeNeonAIGatewayBaseURL(t *testing.T) {
	cases := map[string]string{
		"": "",
		"https://br-winter-tree.ai.c-5.aws.neon.tech":                      "https://br-winter-tree.ai.c-5.aws.neon.tech/ai-gateway/mlflow/v1",
		"https://br-winter-tree.ai.c-5.aws.neon.tech/":                     "https://br-winter-tree.ai.c-5.aws.neon.tech/ai-gateway/mlflow/v1",
		"https://br-winter-tree.ai.c-5.aws.neon.tech/ai-gateway/openai/v1": "https://br-winter-tree.ai.c-5.aws.neon.tech/ai-gateway/mlflow/v1",
		"https://br-winter-tree.ai.c-5.aws.neon.tech/ai-gateway/mlflow/v1": "https://br-winter-tree.ai.c-5.aws.neon.tech/ai-gateway/mlflow/v1",
	}
	for in, want := range cases {
		if got := byok.NormalizeNeonAIGatewayBaseURL(in); got != want {
			t.Fatalf("NormalizeNeonAIGatewayBaseURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNeonAIGateway_TailOverflowInReviewAndChatChains(t *testing.T) {
	gw := NewGateway(
		"",
		"",
		"",
		"",
		WithMistralKeys("mk-test"),
		WithCloudflareAI("cf-acc", "cf-tok"),
		WithNeonAIGateway("https://br-demo.ai.c-5.aws.neon.tech", "neon-gw-tok", "gpt-5-mini"),
	)

	reviewSlots, err := gw.ResolveReviewSlotCandidates(ReviewRequest{IsTrial: true})
	if err != nil {
		t.Fatalf("ResolveReviewSlotCandidates failed: %v", err)
	}
	if len(reviewSlots) == 0 {
		t.Fatal("expected non-empty review candidate chain")
	}
	lastReview := reviewSlots[len(reviewSlots)-1]
	if lastReview.BaseURL != "https://br-demo.ai.c-5.aws.neon.tech/ai-gateway/mlflow/v1" || lastReview.Model != "gpt-5-mini" {
		t.Fatalf("expected Neon AI Gateway at tail of review chain, got %+v", lastReview)
	}

	chatSlots, err := gw.ResolveChatSlotCandidates("auto")
	if err != nil {
		t.Fatalf("ResolveChatSlotCandidates failed: %v", err)
	}
	if len(chatSlots) == 0 {
		t.Fatal("expected non-empty chat candidate chain")
	}
	lastChat := chatSlots[len(chatSlots)-1]
	if lastChat.BaseURL != "https://br-demo.ai.c-5.aws.neon.tech/ai-gateway/mlflow/v1" || lastChat.Model != "gpt-5-mini" {
		t.Fatalf("expected Neon AI Gateway at tail of chat chain, got %+v", lastChat)
	}
}
