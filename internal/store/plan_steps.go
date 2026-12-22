package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	sq "github.com/Masterminds/squirrel"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/validmind/atryum/internal/invocation"
)

// ClaimPlanStep reserves inv's plan step (inv.PlanID, inv.PlanStepIndex) for
// inv. A step is reserved once: the unique index on plan_step_claim refuses
// a second invocation for the same step with invocation.ErrPlanStepTaken,
// whichever transaction commits first. Under SERIALIZABLE, Postgres can
// refuse the loser with a serialization failure (40001) instead of the
// duplicate key; that also means another call claimed the step and is
// refused the same way, as UpdateResultFrom treats a 40001 as a lost race.
// Claiming again for the same invocation is a no-op. It joins the
// transaction ctx carries (see WithTx); on Postgres a refusal aborts that
// transaction, so the caller must roll back.
func (r *InvocationRepo) ClaimPlanStep(ctx context.Context, inv invocation.Invocation) error {
	if inv.PlanID == nil || inv.PlanStepIndex == nil {
		return fmt.Errorf("invocation %s has no plan step to claim", inv.InvocationID)
	}
	query, args, err := r.sb.Update("invocations").
		Set("plan_id", *inv.PlanID).
		Set("plan_step_index", *inv.PlanStepIndex).
		Set("plan_step_claim", *inv.PlanStepIndex).
		Where(sq.Eq{"invocation_id": inv.InvocationID}).
		ToSql()
	if err != nil {
		return err
	}
	res, err := conn(ctx, r.db).ExecContext(ctx, query, args...)
	if isUniqueViolation(err) || isSerializationFailure(err) {
		return fmt.Errorf("plan %s step %d: %w", *inv.PlanID, *inv.PlanStepIndex+1, invocation.ErrPlanStepTaken)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// HighestClaimedPlanStep returns the highest plan step any invocation has
// claimed for planID, and whether there is one.
func (r *InvocationRepo) HighestClaimedPlanStep(ctx context.Context, planID string) (int, bool, error) {
	query, args, err := r.sb.Select("MAX(plan_step_claim)").
		From("invocations").
		Where(sq.Eq{"plan_id": planID}).
		ToSql()
	if err != nil {
		return 0, false, err
	}
	var highest sql.NullInt64
	if err := conn(ctx, r.db).QueryRowContext(ctx, query, args...).Scan(&highest); err != nil {
		return 0, false, err
	}
	return int(highest.Int64), highest.Valid, nil
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	if pgErr := (*pgconn.PgError)(nil); errors.As(err, &pgErr) {
		return pgErr.Code == "23505"
	}
	if sqErr := (*sqlite.Error)(nil); errors.As(err, &sqErr) {
		return sqErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
	}
	return false
}

func isSerializationFailure(err error) bool {
	pgErr := (*pgconn.PgError)(nil)
	return errors.As(err, &pgErr) && pgErr.Code == "40001"
}
