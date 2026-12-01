// Copyright 2026 ScanDrix AI. All rights reserved.
// Use of this source code is governed by an enterprise license.

package kernel

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadBoundedBody_AllowsExactLimitAndRejectsOversize(t *testing.T) {
	exact := bytes.Repeat([]byte("a"), 16)
	got, err := ReadBoundedBody(bytes.NewReader(exact), 16)
	require.NoError(t, err)
	require.Equal(t, exact, got)

	oversize := strings.NewReader(strings.Repeat("b", 17))
	_, err = ReadBoundedBody(oversize, 16)
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds 16 byte limit")
}
