package llm

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/scandrix/backend/internal/llm/byok"
	"github.com/stretchr/testify/require"
)

func TestEnforceSovereigntyPolicy_PinsRegionAndBlocksMismatch(t *testing.T) {
	// 1. Auto-pins empty AWSRegion and empty VertexLocation to pinned jurisdiction.
	bedrockEmptyRegion := &byok.NormalizedModel{
		Provider:       byok.ProviderAmazonBedrock,
		Model:          "anthropic.claude-3-5-sonnet-20241022-v2:0",
		AWSBearerToken: "bedrock-tok",
	}
	euPolicy := &SovereigntyPolicy{
		Region:     "eu-central-1",
		StrictGDPR: true,
	}
	require.NoError(t, EnforceSovereigntyPolicy(bedrockEmptyRegion, euPolicy))
	require.Equal(t, "eu-central-1", bedrockEmptyRegion.AWSRegion)

	vertexEmptyLoc := &byok.NormalizedModel{
		Provider: byok.ProviderGoogleVertex,
		Model:    "gemini-2.5-pro",
		APIKey:   "vertex-sa-json",
	}
	require.NoError(t, EnforceSovereigntyPolicy(vertexEmptyLoc, euPolicy))
	require.Equal(t, "europe-west3", vertexEmptyLoc.VertexLocation)

	// 2. Rejects mismatched US Bedrock region when workspace is pinned to eu-central-1.
	bedrockUS := &byok.NormalizedModel{
		Provider:       byok.ProviderAmazonBedrock,
		AWSRegion:      "us-east-1",
		AWSBearerToken: "bedrock-tok",
	}
	err := EnforceSovereigntyPolicy(bedrockUS, euPolicy)
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "region")

	// 3. Rejects non-EU Vertex location when strictGdpr is true.
	vertexUS := &byok.NormalizedModel{
		Provider:       byok.ProviderGoogleVertex,
		VertexLocation: "us-central1",
		APIKey:         "vertex-sa-json",
	}
	err = EnforceSovereigntyPolicy(vertexUS, euPolicy)
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "gdpr")

	// 4. Rejects public internet SaaS providers when privateVpcOnly is true or strictGdpr locks EU.
	publicOpenAI := &byok.NormalizedModel{
		Provider: byok.ProviderOpenAI,
		Model:    "gpt-4o",
		APIKey:   "sk-test",
	}
	err = EnforceSovereigntyPolicy(publicOpenAI, &SovereigntyPolicy{
		Region:         "us-east-1",
		PrivateVPCOnly: true,
	})
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "vpc")
}

func TestGatewayAnalyzeDiff_BlocksNonCompliantSovereigntyPolicy(t *testing.T) {
	gw := NewGateway("", "sk-public-openai", "", "")
	req := ReviewRequest{
		WorkspaceID: uuid.New(),
		PullTitle:   "Update auth",
		DiffContent: "diff --git a/a.go b/a.go\n+package main\n",
		Sovereignty: &SovereigntyPolicy{
			Region:         "eu-central-1",
			StrictGDPR:     true,
			PrivateVPCOnly: true,
		},
	}

	_, err := gw.AnalyzeDiff(context.Background(), req)
	require.Error(t, err)
	require.Contains(t, strings.ToLower(err.Error()), "sovereignty")
}
