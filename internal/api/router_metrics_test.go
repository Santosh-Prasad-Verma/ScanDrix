package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMetricsAuthMiddleware_ConstantTimeLengthIndependent(t *testing.T) {
	t.Setenv("METRICS_SCRAPE_TOKEN", "super-secret-scrape-token-value")
	mw := metricsAuthMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"missing auth", "", http.StatusUnauthorized},
		{"short wrong length", "Bearer x", http.StatusForbidden},
		{"same length wrong token", "Bearer super-secret-scrape-token-valuX", http.StatusForbidden},
		{"exact valid token", "Bearer super-secret-scrape-token-value", http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status=%d want=%d", rec.Code, tc.want)
			}
		})
	}
}
