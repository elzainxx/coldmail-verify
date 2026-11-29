package store

// plan_guard.go — statements that do not depend on the table statistics (ADR-0025, amendment 3).
//
// THE HAZARD, which has now been found three times. Postgres plans from statistics, and the statistics of a work-queue table are wrong exactly when it matters: a job of
// 100,000 rows is bulk-inserted into a table the database last analysed when it was nearly empty, and autovacuum does not analyse it again for a minute. Every statement that
// joins a small set to a big table, or two big tables to each other, is then planned for a world that is not there, and the planner will happily choose a NESTED LOOP whose inner
// side is a SEQUENTIAL SCAN: once per row of the outer side. Round 2 met it as `IN (SELECT ... LIMIT ... FOR UPDATE)` re-run per row; round 4 met it again in
// `UPDATE ... FROM picked`: one chunk of 5,000 rows ran for more than 45 s on one CPU while the same statement, a few seconds after autoanalyze, took 144 ms. The role this module
// runs as does not own the tables, so it cannot ANALYZE them; and a fix that waits for statistics is not a fix.
//
// THE RULE. A statement that joins a picked set to its table, or a read that joins big tables, must not depend on statistics. Two things, together, make that so:
//
//  1. SHAPE: no join between the picked set and the table. The rows are picked in an uncorrelated ARRAY(subselect), which Postgres evaluates ONCE (an InitPlan), and the
//     table is reached through `id = ANY(that array)`: a primary-key lookup per id, or at worst one pass, never a scan per picked row.
//  2. THE GUARD: for the transaction the statement runs in, no sequential scan and no hash or merge join (`enable_seqscan`, `enable_hashjoin`, `enable_mergejoin` off, local).
//     The planner is left with nested loops that PROBE an index, so whatever the statistics say, a join
//     of a picked or selected set to a table reaches the table through its index (primary key, job index), and its cost depends on the size of the set, never on the size of the
//     table it is joined to (a hash join of a 100,000-row job against a table of hundreds of millions of rows scans the table; a probe per row does not). The settings are local to the transaction and user-settable (no
//     privilege); they never make a statement fail, they only stop the planner choosing a scan or a build it believes is free. Where no index exists the planner still scans.
//
// guarded runs fn in a transaction with the guard on: write transactions commit, read-only ones are rolled back (they have nothing to commit).

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// planGuardSQL is the guard (see the header), in one round trip (set_config with is_local = true is SET LOCAL). The tests run the old statements WITHOUT it as the control.
const planGuardSQL = `SELECT set_config('enable_seqscan', 'off', true), set_config('enable_hashjoin', 'off', true), set_config('enable_mergejoin', 'off', true)`

// guarded runs fn in a transaction whose plans are guarded against stale statistics. write=false opens it READ ONLY and rolls it back at the end.
func (p *PG) guarded(ctx context.Context, write bool, fn func(tx pgx.Tx) error) error {
	opts := pgx.TxOptions{}
	if !write {
		opts.AccessMode = pgx.ReadOnly
	}
	tx, err := p.pool.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("store: begin: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // after a commit this is a no-op; a read-only transaction has nothing to commit
	if _, err := tx.Exec(ctx, planGuardSQL); err != nil {
		return fmt.Errorf("store: plan guard: %w", err)
	}
	if err := fn(tx); err != nil {
		return err // fn's own error, unwrapped: callers test it with errors.Is (pgx.ErrNoRows)
	}
	if !write {
		return nil
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: commit: %w", err)
	}
	return nil
}
