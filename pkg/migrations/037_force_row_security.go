package migrations

import (
	"database/sql"
	"fmt"
)

// migration037 forces row-level security on every tenant table, so a table's
// owner is bound by the tenant policy like any other login (migration 034
// only enabled it, which binds everyone but the owner). A superuser or a
// BYPASSRLS role still skips it: Postgres has no way to bind those.
//
// Migrations run as the owner and may need every tenant's rows (a backfill,
// say), so each table also gets a policy for its owner alone that admits
// every row while app.migrating is on. The migration runner turns it on in
// each migration's transaction; nothing else does. A login that isn't the
// owner (or a member of it) never matches that policy, so setting
// app.migrating gains it nothing.
//
// A tenant table added later needs the same three statements.
func migration037() Definition {
	return Definition{
		Version: 37,
		Name:    "037_force_row_security",
		Steps: []Step{Custom("force row-level security on tenant tables", func(tx *sql.Tx, usePostgres bool) error {
			if !usePostgres {
				return nil // SQLite has no row-level security
			}
			for _, table := range tenantTables {
				if err := forceRowSecurity(tx, table); err != nil {
					return err
				}
			}
			return nil
		})},
	}
}

// forceRowSecurity forces row-level security on table and gives its owner the
// migrate policy (see migration037). The table must already have row-level
// security enabled and its tenant policy. Postgres only.
func forceRowSecurity(tx *sql.Tx, table string) error {
	var owner string
	if err := tx.QueryRow(`SELECT quote_ident(pg_get_userbyid(relowner)) FROM pg_class WHERE oid = to_regclass($1)`, table).Scan(&owner); err != nil {
		return fmt.Errorf("%s: owner: %w", table, err)
	}
	for _, q := range []string{
		fmt.Sprintf(`ALTER TABLE %s FORCE ROW LEVEL SECURITY`, table),
		fmt.Sprintf(`DROP POLICY IF EXISTS migrate ON %s`, table),
		fmt.Sprintf(`CREATE POLICY migrate ON %s TO %s USING (current_setting('app.migrating', true) = 'on') WITH CHECK (current_setting('app.migrating', true) = 'on')`, table, owner),
	} {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("%s: force row-level security: %w", table, err)
		}
	}
	return nil
}
