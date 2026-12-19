package olap

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestCompileNLPromptAndMonthEndSchedule(t *testing.T) {
	gb, sb, win := CompileNLPrompt("Group open PRs by author and priority for last 90 days")
	if gb != "author_git_id" || sb != "computed_priority" || win != 90 {
		t.Fatalf("unexpected compiled prompt: gb=%s sb=%s win=%d", gb, sb, win)
	}

	// Month-end 31st safely clamps to Feb 28 on non-leap year 2027 in UTC.
	day31 := 31
	from := time.Date(2027, 2, 1, 10, 0, 0, 0, time.UTC)
	next, err := NextReportRunAfter("0 9 * * *", "UTC", &day31, from)
	if err != nil {
		t.Fatalf("NextReportRunAfter: %v", err)
	}
	want := time.Date(2027, 2, 28, 9, 0, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("expected month-end clamp %v, got %v", want, next)
	}

	// Unconfigured DB + ClickHouse returns null metrics + unavailable array (never fake zeros).
	ch := NewClickHouseClientFromEnv()
	m, err := ch.QueryCockpitWindow(context.Background(), nil, uuid.New(), 30)
	if err != nil || m.SingleParentPRs != nil || len(m.Unavailable) == 0 {
		t.Fatalf("expected null metrics + unavailable reasons when unconfigured, got %+v err=%v", m, err)
	}

	// Parameterized ClickHouse query reports missing Postgres-backed IDE/CLI/Verify metrics cleanly in Unavailable.
	ws := uuid.New()
	chSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("param_ws_id") != ws.String() || r.URL.Query().Get("param_days") != "90" {
			t.Fatalf("expected parameterized ClickHouse params, got %v", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"single_parent":12,"ready_count":5,"merged_count":9}]}`))
	}))
	defer chSrv.Close()
	t.Setenv("CLICKHOUSE_URL", chSrv.URL)
	chLive := NewClickHouseClientFromEnv()
	mLive, err := chLive.QueryCockpitWindow(context.Background(), nil, ws, 90)
	if err != nil || mLive.Source != "clickhouse" || mLive.SingleParentPRs == nil || *mLive.SingleParentPRs != 12 || len(mLive.Unavailable) != 3 {
		t.Fatalf("expected parameterized clickhouse + honest unavailable entries, got %+v err=%v", mLive, err)
	}
}
