package migrations

// migration036 lets each declared plan step run at most once. An invocation
// that runs a plan step claims it in plan_step_claim, in the transaction that
// approves the call, and the unique index refuses a second claim on the same
// step of the same plan.
//
// Existing calls that ran a step (approved, executing, succeeded or failed)
// claim it, one per step: where several already ran the same step, the one
// with the lowest invocation_id claims it and the others keep a NULL claim.
// No existing value is changed, so those duplicates stay in the record as
// they are.
//
// ponytail: on Postgres the index is built without CONCURRENTLY (migrations
// run in a transaction), so writes to invocations wait until the build
// finishes. Build it CONCURRENTLY by hand before upgrading if the table is
// large (after the backfill); IF NOT EXISTS then skips this step.
func migration036() Definition {
	return Definition{
		Version: 36,
		Name:    "036_plan_step_claim",
		Steps: []Step{
			AddColumnIfMissing("invocations", "plan_step_claim", "INTEGER", "INTEGER"),
			Raw("claim the plan steps that already ran", `
				UPDATE invocations SET plan_step_claim = plan_step_index
				WHERE plan_step_claim IS NULL
				  AND (tenant_id, invocation_id) IN (
					SELECT tenant_id, MIN(invocation_id) FROM invocations
					WHERE plan_id IS NOT NULL AND plan_step_index IS NOT NULL
					  AND status IN ('approved', 'executing', 'succeeded', 'failed')
					GROUP BY tenant_id, plan_id, plan_step_index
				  )
				  AND NOT EXISTS (
					SELECT 1 FROM invocations c
					WHERE c.tenant_id = invocations.tenant_id AND c.plan_id = invocations.plan_id
					  AND c.plan_step_claim = invocations.plan_step_index
				  )
			`),
			Raw("create plan step claim index", `
				CREATE UNIQUE INDEX IF NOT EXISTS idx_invocations_plan_step_claim
				ON invocations(tenant_id, plan_id, plan_step_claim)
				WHERE plan_step_claim IS NOT NULL
			`),
		},
	}
}
