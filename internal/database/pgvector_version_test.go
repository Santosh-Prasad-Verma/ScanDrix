package database

import (
	"context"
	"testing"
)

func TestIsPgvectorVersionAtLeast08(t *testing.T) {
	cases := []struct {
		ver  string
		want bool
	}{
		{"", false},
		{"0.5.1", false},
		{"0.7.0", false},
		{"0.7.4", false},
		{"0.8.0", true},
		{"0.8.0-rc1", true},
		{"0.8.1", true},
		{"0.10.2", true},
		{"1.0.0", true},
		{"invalid", false},
	}
	for _, tc := range cases {
		if got := isPgvectorVersionAtLeast08(tc.ver); got != tc.want {
			t.Errorf("isPgvectorVersionAtLeast08(%q) = %v, want %v", tc.ver, got, tc.want)
		}
	}

	if SupportsHNSWIterativeScan(context.Background(), nil) {
		t.Fatal("expected nil pool to return false")
	}
	// Must be safe when pool is nil
	EnableHNSWIterativeScanTx(context.Background(), nil, nil)
}
