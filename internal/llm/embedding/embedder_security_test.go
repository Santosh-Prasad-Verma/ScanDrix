// Copyright 2026 ScanDrix AI. All rights reserved.
// Use of this source code is governed by an enterprise license.

package embedding_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/scandrix/backend/internal/llm/embedding"
	"github.com/scandrix/backend/internal/llm/providers/kernel"
	"github.com/stretchr/testify/require"
)

func TestOpenAIEmbedder_BlocksPrivateAndMetadataSSRF(t *testing.T) {
	embedder := embedding.NewOpenAIEmbedder("test-api-key", "http://169.254.169.254/latest", "text-embedding-3-small", nil)
	_, err := embedder.EmbedText(context.Background(), "hello world")
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked unsafe embedding URL")
}

func TestOpenAIEmbedder_RejectsOversizedResponseBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[0.1],"pad":"` + strings.Repeat("A", int(kernel.MaxEmbeddingResponseBytes)+1024) + `"}]}`))
	}))
	defer srv.Close()

	embedder := embedding.NewOpenAIEmbedder("test-api-key", srv.URL, "text-embedding-3-small", srv.Client())
	_, err := embedder.EmbedText(context.Background(), "hello world")
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds")
}
