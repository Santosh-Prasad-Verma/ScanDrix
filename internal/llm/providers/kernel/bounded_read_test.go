// Copyright (c) 2026 ScanDrix AI.
// Licensed under the GNU Affero General Public License v3.0 (AGPL-3.0).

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
