package beacon

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeBeaconRunner struct {
	execAsSystemCalls int
	queries           []string
	tableCounts       map[string]int64
	integrations      []string
}

type fakeBeaconTx struct {
	pgx.Tx
	runner *fakeBeaconRunner
}

type fakeBeaconRow struct {
	pgx.Row
	intVal int64
	strVal string
	isStr  bool
}

func (r *fakeBeaconRow) Scan(dest ...any) error {
	if r.isStr {
		*dest[0].(*string) = r.strVal
	} else {
		*dest[0].(*int64) = r.intVal
	}
	return nil
}

type fakeBeaconRows struct {
	pgx.Rows
	vals []string
	idx  int
}

func (r *fakeBeaconRows) Close()        {}
func (r *fakeBeaconRows) Err() error    { return nil }
func (r *fakeBeaconRows) Next() bool    { r.idx++; return r.idx < len(r.vals) }
func (r *fakeBeaconRows) Scan(dest ...any) error {
	*dest[0].(*string) = r.vals[r.idx]
	return nil
}

func (tx *fakeBeaconTx) QueryRow(_ context.Context, sql string, _ ...any) pgx.Row {
	tx.runner.queries = append(tx.runner.queries, sql)
	switch {
	case strings.Contains(sql, `FROM "workspaces"`):
		return &fakeBeaconRow{intVal: tx.runner.tableCounts["workspaces"]}
	case strings.Contains(sql, `FROM "teams"`):
		return &fakeBeaconRow{intVal: tx.runner.tableCounts["teams"]}
	case strings.Contains(sql, `FROM "tracked_repositories"`):
		return &fakeBeaconRow{intVal: tx.runner.tableCounts["tracked_repositories"]}
	case strings.Contains(sql, "FROM account_profiles"):
		return &fakeBeaconRow{intVal: 14}
	case strings.Contains(sql, "FROM pull_request_reviews"):
		return &fakeBeaconRow{intVal: 9}
	case strings.Contains(sql, "FROM drixy_rules"):
		return &fakeBeaconRow{intVal: 2}
	default:
		return &fakeBeaconRow{intVal: 0}
	}
}

func (tx *fakeBeaconTx) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	tx.runner.queries = append(tx.runner.queries, sql)
	return &fakeBeaconRows{vals: tx.runner.integrations, idx: -1}, nil
}

func (r *fakeBeaconRunner) ExecAsSystem(ctx context.Context, fn func(tx pgx.Tx) error) error {
	r.execAsSystemCalls++
	return fn(&fakeBeaconTx{runner: r})
}

func TestHeartbeatCollector_EnforcesTableWhitelistAndExecAsSystem(t *testing.T) {
	runner := &fakeBeaconRunner{
		tableCounts: map[string]int64{
			"workspaces":           3,
			"teams":                5,
			"tracked_repositories": 8,
		},
		integrations: []string{"github", "unknown-tool"},
	}
	collector := newHeartbeatCollectorWithRunner(runner, nil)

	// Disallowed table must reject before touching ExecAsSystem
	_, err := collector.countTable(context.Background(), `users"; DROP TABLE workspaces; --`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "disallowed heartbeat count table")
	assert.Equal(t, 0, runner.execAsSystemCalls)

	metrics, err := collector.Collect(context.Background(), CollectInput{})
	require.NoError(t, err)
	assert.Equal(t, int64(3), metrics.Usage7d.Organizations)
	assert.Equal(t, int64(5), metrics.Usage7d.Teams)
	assert.Equal(t, int64(8), metrics.Usage7d.ReposConnected)
	assert.Equal(t, int64(14), metrics.Usage7d.ActiveUsers)
	assert.Equal(t, int64(9), metrics.Usage7d.PRsReviewed)
	assert.True(t, metrics.Config.DrixyRulesEnabled)
	assert.Equal(t, []string{"github", "other"}, metrics.Config.Integrations)
	// countTable(x3) + activeUsers + integrations + prsReviewed + drixyRulesEnabled = 7 system calls
	assert.Equal(t, 7, runner.execAsSystemCalls)
}
