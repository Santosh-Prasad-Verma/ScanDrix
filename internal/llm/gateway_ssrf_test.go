// Copyright 2026 ScanDrix AI. All rights reserved.
// Use of this source code is governed by an enterprise license.

package llm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNewGateway_BlocksPrivateAndMetadataSSRF(t *testing.T) {
	gw := NewGateway("", "test-key", "", "")
	require.NotNil(t, gw.httpClient)

	resp, err := gw.httpClient.Get("http://169.254.169.254/latest/meta-data/")
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	require.Error(t, err)
	require.Contains(t, err.Error(), "ssrf guard")
}
