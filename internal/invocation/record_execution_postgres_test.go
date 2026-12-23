package invocation_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/validmind/atryum/internal/invocation"
	"github.com/validmind/atryum/internal/invocation/policy"
	"github.com/validmind/atryum/internal/store"
)

// On Postgres, concurrent reports race on separate connections and row
// locks: still exactly one outcome is recorded.
func TestPostgresRecordExecutionConcurrentReportsRecordOneOutcome(t *testing.T) {
	upstream, _ := fakeMCP(t)
	_, replica := postgresReplicas(t, upstream.URL)
	checkConcurrentRecordExecution(t, func(t *testing.T) (*invocation.Service, *gatedRepo) {
		_, db := replica()
		gate := newGatedRepo(store.NewInvocationRepoWithDialect(db, store.DialectPostgres))
		svc := invocation.NewService(gate, store.NewEventRepoWithDialect(db, store.DialectPostgres), nil, nil, policy.AlwaysApproveProvider{}, 5*time.Second, nil, nil, nil, nil)
		svc.SetTx(func(ctx context.Context, fn func(context.Context, *sql.Tx) error) error {
			return store.InTx(ctx, db, fn)
		})
		return svc, gate
	})
}
