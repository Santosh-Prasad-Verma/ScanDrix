package telemetry_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/scandrix/backend/internal/telemetry"
)

func TestMeasureHTTP_NormalizesChiRouteAndRecordsStatusClass(t *testing.T) {
	r := chi.NewRouter()
	r.Use(telemetry.MeasureHTTP)
	r.Get("/api/v1/reviews/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/reviews/123e4567-e89b-12d3-a456-426614174000", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	m := telemetry.GetMetrics()
	if got := testutil.ToFloat64(m.HTTPResponsesTotal.WithLabelValues("GET", "/api/v1/reviews/{id}", "5xx")); got < 1 {
		t.Fatalf("expected 5xx counter for normalized route pattern, got %v", got)
	}
	if got := testutil.ToFloat64(m.HTTPRequestsTotal.WithLabelValues("GET", "/api/v1/reviews/{id}", "Internal Server Error")); got < 1 {
		t.Fatalf("expected normalized HTTPRequestsTotal counter, got %v", got)
	}
}

func TestMetrics_SLORecorders(t *testing.T) {
	m := telemetry.GetMetrics()

	m.RecordOutboxRelayStats(4, 12*time.Second, 3, 1)
	if got := testutil.ToFloat64(m.OutboxPendingEvents); got != 4 {
		t.Fatalf("expected OutboxPendingEvents=4, got %v", got)
	}
	if got := testutil.ToFloat64(m.OutboxRelayLagSeconds); got != 12 {
		t.Fatalf("expected OutboxRelayLagSeconds=12, got %v", got)
	}
	if got := testutil.ToFloat64(m.OutboxEventsProcessedTotal.WithLabelValues("published")); got < 3 {
		t.Fatalf("expected published counter >= 3, got %v", got)
	}

	m.RecordLLMAttempt("openai", "gpt-5", true, "ok")
	if got := testutil.ToFloat64(m.LLMAttemptsTotal.WithLabelValues("openai", "gpt-5", "true", "ok")); got < 1 {
		t.Fatalf("expected LLM attempt fallback counter >= 1, got %v", got)
	}

	m.ObserveDBQuery("tenant_tx", 45*time.Millisecond, errors.New("boom"))
	m.UpdateDBPoolStats(3, 12)
	if got := testutil.ToFloat64(m.DBPoolAcquiredConns); got != 3 {
		t.Fatalf("expected DBPoolAcquiredConns=3, got %v", got)
	}
}

func TestGetMetrics_ConcurrentInitRaceFree(t *testing.T) {
	const workers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]*telemetry.Metrics, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx] = telemetry.GetMetrics()
		}(i)
	}
	close(start)
	wg.Wait()
	for i := 1; i < workers; i++ {
		if results[i] == nil || results[i] != results[0] {
			t.Fatalf("expected identical singleton metrics pointer across goroutines")
		}
	}
}
