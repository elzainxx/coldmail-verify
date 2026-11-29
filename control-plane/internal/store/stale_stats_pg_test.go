package store

// Every statement a big job runs stays linear when the table statistics are STALE (ADR-0025, amendment 3), over REAL Postgres.
//
// THE INCIDENT, round 4. The platform's end-to-end proof named the cause of a cancel call that lasted 45 s: the chunk statement `WITH picked AS MATERIALIZED (...) UPDATE ...
// FROM picked WHERE w.id = picked.id` was running on ONE CPU, in one transaction, for 45 s, holding 5,000 row locks, while the SAME statement run by the maintenance loop a few
// seconds later (after autovacuum had analysed the table) took 144 ms. The table had been analysed while it held a handful of rows, and was then bulk-loaded with 100,000: the
// statistics said "a few rows on one page", the planner chose how to join the picked set to the table for THAT world, and the join cost one pass over the table per picked row.
// The role this module runs as does not own the tables, so it cannot ANALYZE them: the statements have to be right whatever the statistics say. They now are, by shape (the picked
// ids are an ARRAY(subselect), evaluated once, and the table is reached through `id = ANY(array)`: no join for the planner to get wrong) and by the plan guard (plan_guard.go:
// no sequential scan, no hash or merge join, for the statements' transaction).
//
// THIS TEST STARTS FROM THE CONDITION, which the earlier ones did not: they used a table that had NEVER been analysed (default estimates, a sane plan). Here the tables are
// analysed while they hold a handful of rows, autovacuum is switched OFF for them, THEN 100,000 rows are inserted with set-based statements and nothing analyses them again.
// The connections the store under test uses carry a 10 s statement_timeout, so a statement that goes quadratic is CANCELLED and fails the test with SQLSTATE 57014 instead of
// hanging it; and every duration is logged.
//
//   - TestPGStaleStats_EveryStatementOfABigJobStaysLinear: the plans have no sequential scan of a big table and no hash or merge join, and the claim of 10, the status snapshot,
//     the completion check, a results page, the sweep chunk of 5,000, the maintenance sweep and the settle each finish within a bound, from a table the planner knows nothing about.
//   - TestPGStaleStats_Control_TheOldChunkStatementIsQuadratic: the PAIRED CONTROL. The chunk statement of the previous round, verbatim, under a 15 s statement_timeout on the SAME
//     kind of table, with the planner kept from choosing an index (see the test: the plan that bit the platform's runner is the planner's choice, and a control that depends on the
//     planner choosing it is not a control). It must be cancelled by the timeout, or, if the machine is fast enough to finish, its plan must show a scan executed thousands of times.
//
// WHAT THIS DOES NOT PROVE. That any particular database picks the bad plan for the old statement on its own: the planner's choice depends on the statistics it has. It proves the
// property that matters: with the new statements no statistics make a job's statements anything but linear.

import (
	"context"
	"encoding/json"

	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coldmail-verify/control-plane/internal/testpg"
)

// oldSweepChunkSQL is the cancel sweep's chunk statement exactly as the previous round shipped it (verbatim), kept here as the CONTROL: the rows are chosen once in a
// MATERIALIZED CTE, and HOW that set is joined to the table is left to the planner.
const oldSweepChunkSQL = `
WITH picked AS MATERIALIZED (
  SELECT w.id FROM verify.work_items w
  WHERE w.job_id = $1 AND w.status IN ('ready', 'waiting_retry')
  FOR UPDATE OF w SKIP LOCKED
  LIMIT $3
)
UPDATE verify.work_items w
SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL, locked_by = NULL, locked_at = NULL, last_reason = $2
FROM picked
WHERE w.id = picked.id AND w.status IN ('ready', 'waiting_retry')`

// staleFixture builds the condition and returns the store under test, the big job and its owner. The tables are analysed while they hold a handful of rows (two small jobs and
// three LOG rows), autovacuum is switched off for them, and THEN n rows are inserted; nothing analyses them again. When statementTimeout is not "", the database's
// statement_timeout is set to it BEFORE the returned store's pool is opened, so every statement the store under test runs is bounded by it (the seeding runs on a pool opened
// earlier, which the setting does not reach).
func staleFixture(t *testing.T, n int, statementTimeout string) (pg *PG, jobID, owner string) {
	t.Helper()
	ctx := context.Background()
	dsn := testpg.Scratch(t, 0)
	owner = "0b0f4f2a-6d3c-4c53-9f3b-1b6a2c9d7e99"
	now := time.Now().UTC()

	seed, err := OpenPG(ctx, dsn)
	if err != nil {
		t.Fatalf("OpenPG(seed): %v", err)
	}
	defer seed.Close()
	for i := 0; i < 2; i++ {
		insertBulkJob(t, seed, mustV7(t, now), owner, 8)
	}
	// Those earlier jobs are FINISHED (as an earlier stage's jobs are): the analyse then records a table whose rows are all `cancelled`, which is the worst picture of the queue
	// the planner can have of the job that is about to arrive, and they are not claimable by the test.
	if _, err := seed.Pool().Exec(ctx, `UPDATE verify.work_items SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL`); err != nil {
		t.Fatalf("finish the earlier jobs: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := seed.AppendVerification(ctx, rtRow(t, now, "stale.test", []byte(fmt.Sprintf("stale-hash-%d", i))), nil); err != nil {
			t.Fatalf("AppendVerification: %v", err)
		}
	}
	tables := []string{"verify.work_items", "verify.job_rows", "verify.verifications", "verify.jobs"}
	if _, err := seed.Pool().Exec(ctx, `ANALYZE `+strings.Join(tables, ", ")); err != nil {
		t.Fatalf("ANALYZE the nearly empty tables: %v", err)
	}
	for _, tbl := range tables {
		if _, err := seed.Pool().Exec(ctx, `ALTER TABLE `+tbl+` SET (autovacuum_enabled = false)`); err != nil {
			t.Fatalf("switch autovacuum off on %s: %v", tbl, err)
		}
	}
	jobID = mustV7(t, now)
	started := time.Now()
	insertBulkJob(t, seed, jobID, owner, n)

	// The preconditions, read from the catalogue: analysed (statistics exist) while the table held a handful of rows; autovacuum off; and the data really there.
	var reltuples float32
	var relpages int32
	var pages int64
	var stats int
	var off bool
	if err := seed.Pool().QueryRow(ctx, `SELECT reltuples, relpages, pg_relation_size(oid) / 8192, 'autovacuum_enabled=false' = ANY(reloptions)
		FROM pg_class WHERE oid = 'verify.work_items'::regclass`).Scan(&reltuples, &relpages, &pages, &off); err != nil {
		t.Fatalf("read pg_class: %v", err)
	}
	if err := seed.Pool().QueryRow(ctx, `SELECT count(*)::int FROM pg_stats WHERE schemaname = 'verify' AND tablename = 'work_items'`).Scan(&stats); err != nil {
		t.Fatalf("read pg_stats: %v", err)
	}
	if reltuples > 1000 || relpages > 10 || pages < 300 || stats == 0 || !off {
		t.Fatalf("fixture: pg_class says %v tuples on %d page(s), the table holds %d page(s), %d column statistic(s), autovacuum off=%v: want a table analysed while tiny (<= 1000 tuples, <= 10 pages), "+
			"statistics present, autovacuum off, and the %d rows inserted afterwards", reltuples, relpages, pages, stats, off, n)
	}
	t.Logf("fixture: work_items analysed at %v tuples on %d page(s) (%d column statistics); %d rows then inserted in %s: the table is now %d pages; autovacuum off",
		reltuples, relpages, stats, n, time.Since(started).Round(time.Millisecond), pages)

	if statementTimeout != "" {
		var db string
		if err := seed.Pool().QueryRow(ctx, `SELECT current_database()`).Scan(&db); err != nil {
			t.Fatalf("current_database: %v", err)
		}
		if _, err := seed.Pool().Exec(ctx, `ALTER DATABASE `+pgx.Identifier{db}.Sanitize()+` SET statement_timeout = '`+statementTimeout+`'`); err != nil {
			t.Fatalf("ALTER DATABASE SET statement_timeout: %v", err)
		}
	}
	pg, err = OpenPG(ctx, dsn)
	if err != nil {
		t.Fatalf("OpenPG(under test): %v", err)
	}
	t.Cleanup(pg.Close)
	if statementTimeout != "" {
		var got string
		if err := pg.Pool().QueryRow(ctx, `SHOW statement_timeout`).Scan(&got); err != nil || got != statementTimeout {
			t.Fatalf("the store under test runs with statement_timeout = %q (err %v), want %q", got, err, statementTimeout)
		}
	}
	return pg, jobID, owner
}

// explainNodes runs EXPLAIN (FORMAT JSON) of stmt in a transaction with the given SET statements (rolled back) and returns every plan node as (type, relation).
func explainNodes(t *testing.T, pg *PG, settings []string, stmt string) (nodes [][2]string, raw []byte) {
	t.Helper()
	ctx := context.Background()
	tx, err := pg.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // EXPLAIN changes nothing
	for _, s := range settings {
		if _, err := tx.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if err := tx.QueryRow(ctx, `EXPLAIN (FORMAT JSON) `+stmt).Scan(&raw); err != nil {
		t.Fatalf("EXPLAIN: %v", err)
	}
	var top []map[string]any
	if err := json.Unmarshal(raw, &top); err != nil || len(top) == 0 {
		t.Fatalf("EXPLAIN JSON: %v", err)
	}
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		typ, _ := n["Node Type"].(string)
		rel, _ := n["Relation Name"].(string)
		nodes = append(nodes, [2]string{typ, rel})
		if kids, ok := n["Plans"].([]any); ok {
			for _, k := range kids {
				if m, ok := k.(map[string]any); ok {
					walk(m)
				}
			}
		}
	}
	plan, _ := top[0]["Plan"].(map[string]any)
	walk(plan)
	return nodes, raw
}

// timed runs fn, logs how long it took and fails if it took longer than bound (the database's own statement_timeout is the hard stop underneath).
func timed(t *testing.T, name string, bound time.Duration, fn func() error) time.Duration {
	t.Helper()
	started := time.Now()
	err := fn()
	took := time.Since(started)
	t.Logf("STALE %-52s %8s (bound %s)", name, took.Round(time.Millisecond), bound)
	if err != nil {
		if pgCode(err) == "57014" {
			t.Errorf("%s was CANCELLED by the 10 s statement_timeout: it is not linear on a table with stale statistics: %v", name, err)
		} else {
			t.Errorf("%s: %v", name, err)
		}
	}
	if took >= bound {
		t.Errorf("%s took %s, want under %s", name, took, bound)
	}
	return took
}

func TestPGStaleStats_EveryStatementOfABigJobStaysLinear(t *testing.T) {
	ctx := context.Background()
	pg, jobID, owner := staleFixture(t, claimRows, "10s")

	// THE PLANS: with the guard on, a job's statements reach the big tables through an index and join by probing: no sequential scan of work_items, job_rows or verifications, and
	// no hash or merge join, whatever the statistics say. (Structural and deterministic: it does not depend on how fast the machine is.)
	guard := []string{"SELECT set_config('enable_seqscan', 'off', true), set_config('enable_hashjoin', 'off', true), set_config('enable_mergejoin', 'off', true)"}
	snapshotLit := literalSQL(statusSnapshotSQL, "$1", "'"+jobID+"'::uuid", "$2", "'"+owner+"'::uuid", "$3", "'valid'", "$4", "'invalid'", "$5", "'risky'", "$6", "'unknown'", "$7", "true")
	for name, stmt := range map[string]string{
		"the claim":           literalSQL(dequeueReadySQL, "$1", "10", "$2", "'w-plan'", "$3", "now()"),
		"the sweep chunk":     literalSQL(cancelSweepChunkSQL, "$1", "'"+jobID+"'::uuid", "$2", "'cancelled_by_caller'", "$3", "5000"),
		"the status snapshot": snapshotLit,
	} {
		nodes, raw := explainNodes(t, pg, guard, stmt)
		for _, n := range nodes {
			big := n[1] == "work_items" || n[1] == "job_rows" || n[1] == "verifications"
			switch {
			case n[0] == "Seq Scan" && big:
				t.Errorf("%s: the plan scans %s sequentially under the guard:\n%s", name, n[1], raw)
			case n[0] == "Hash Join" || n[0] == "Merge Join":
				t.Errorf("%s: the plan contains a %s under the guard:\n%s", name, n[0], raw)
			}
		}
		t.Logf("PLAN %s under the guard: %d node(s), no sequential scan of a big table, no hash or merge join", name, len(nodes))
	}
	// CONTROL: the same sweep statement WITHOUT the guard and with the planner's index scans taken away has exactly the sequential scan the guard exists to prevent (so the
	// assertion above can fail).
	{
		nodes, _ := explainNodes(t, pg, []string{"SET LOCAL enable_indexscan = off", "SET LOCAL enable_bitmapscan = off"}, literalSQL(cancelSweepChunkSQL, "$1", "'"+jobID+"'::uuid", "$2", "'x'", "$3", "5000"))
		seq := false
		for _, n := range nodes {
			if n[0] == "Seq Scan" && n[1] == "work_items" {
				seq = true
			}
		}
		if !seq {
			t.Error("control: with no index scan available the plan must fall back to a sequential scan of work_items")
		}
	}

	// THE STATEMENTS, one after the other, each timed.
	var claimed []WorkItemRow
	timed(t, "the claim of 10 rows", 2*time.Second, func() error {
		var err error
		claimed, err = pg.DequeueReady(ctx, "w-stale", 10, time.Now().UTC())
		if err == nil && len(claimed) != 10 {
			err = fmt.Errorf("claimed %d rows, want exactly 10", len(claimed))
		}
		return err
	})
	timed(t, "the status snapshot of a 100,000-row job", 5*time.Second, func() error {
		snap, known, err := pg.JobStatusSnapshot(WithUnswept(ctx), jobID, owner)
		if err == nil && (!known || snap.Totals.Submitted != claimRows || snap.Totals.Pending != claimRows || snap.Complete) {
			err = fmt.Errorf("snapshot = %+v known=%v", snap.Totals, known)
		}
		return err
	})
	timed(t, "the completion check (JobCompletion)", 5*time.Second, func() error {
		complete, total, settled, err := pg.JobCompletion(ctx, jobID, owner)
		if err == nil && (complete || total != claimRows || settled != 0) {
			err = fmt.Errorf("complete=%v total=%d settled=%d", complete, total, settled)
		}
		return err
	})
	timed(t, "a results page, no row decided yet (walks the job)", 5*time.Second, func() error {
		page, _, err := pg.ListJobResults(ctx, jobID, owner, "", 1000)
		if err == nil && len(page) != 0 {
			err = fmt.Errorf("%d row(s) served before any is decided", len(page))
		}
		return err
	})

	pg.SetCancelSweep(0, 5000) // no time budget: exactly one chunk of 5,000 rows
	timed(t, "the cancel, one sweep chunk of 5,000 rows", 5*time.Second, func() error {
		out, known, err := pg.CancelJob(ctx, jobID, owner)
		if err == nil && (!known || out != "cancelled") {
			err = fmt.Errorf("CancelJob = %q known=%v", out, known)
		}
		return err
	})
	timed(t, "the status snapshot after the chunk (unswept counted)", 5*time.Second, func() error {
		snap, _, err := pg.JobStatusSnapshot(WithUnswept(ctx), jobID, owner)
		if err == nil && (snap.Totals.Cancelled != 5000 || snap.Unswept != claimRows-10-5000) {
			err = fmt.Errorf("cancelled %d unswept %d, want 5000 and %d", snap.Totals.Cancelled, snap.Unswept, claimRows-10-5000)
		}
		return err
	})
	timed(t, "a results page with 5,000 cancelled rows spread through", 5*time.Second, func() error {
		page, _, err := pg.ListJobResults(ctx, jobID, owner, "", 1000)
		if err == nil && len(page) != 1000 {
			err = fmt.Errorf("%d row(s), want a full page of 1000", len(page))
		}
		return err
	})
	pg.SetCancelSweep(DefaultCancelSweepBudget, DefaultCancelSweepChunk)
	timed(t, "the maintenance sweep of the other 94,990 rows", 20*time.Second, func() error {
		// A call stops at its time budget, so a slow machine takes more than one: sum them (each is bounded by the statement_timeout underneath).
		swept := 0
		for call := 0; call < 6 && swept < claimRows-10-5000; call++ {
			n, err := pg.SweepCancelledJobs(ctx, DefaultCancelSweepBudget)
			if err != nil {
				return err
			}
			swept += n
		}
		if swept != claimRows-10-5000 {
			return fmt.Errorf("swept %d rows, want %d", swept, claimRows-10-5000)
		}
		return nil
	})

	// The rows in flight settle and the job is complete.
	now := time.Now().UTC()
	timed(t, "settling the 10 rows in flight", 5*time.Second, func() error {
		for i, w := range claimed {
			v := rtRow(t, now, "stale.test", []byte(fmt.Sprintf("stale-settle-%d", i)))
			att := WorkItemAttemptRow{ID: mustV7(t, now), WorkItemID: w.ID, Attempt: 1, AttemptedAt: now, NodeID: "n-stale", Reason: "accepted", Signals: map[string]any{}, LatencyMS: 5}
			if err := pg.SettleWorkItem(ctx, w.ID, "w-stale", "settled", v, nil, att, nil); err != nil {
				return err
			}
		}
		return nil
	})
	timed(t, "the status snapshot of the finished job", 5*time.Second, func() error {
		snap, _, err := pg.JobStatusSnapshot(WithUnswept(ctx), jobID, owner)
		if err == nil && (!snap.Complete || snap.Totals.Settled != 10 || snap.Totals.Cancelled != claimRows-10 || snap.Totals.Pending != 0 || snap.Unswept != 0) {
			err = fmt.Errorf("snapshot = %+v complete=%v unswept=%d", snap.Totals, snap.Complete, snap.Unswept)
		}
		return err
	})
	timed(t, "the first results page of the finished job", 3*time.Second, func() error {
		page, next, err := pg.ListJobResults(ctx, jobID, owner, "", 1000)
		if err == nil && (len(page) != 1000 || next == "") {
			err = fmt.Errorf("%d row(s), next %q", len(page), next)
		}
		return err
	})
	timed(t, "the LAST results page of the finished job", 3*time.Second, func() error {
		page, next, err := pg.ListJobResults(ctx, jobID, owner, FormatResultsCursor(claimRows-1001), 1000)
		if err == nil && (len(page) != 1000 || next != "") {
			err = fmt.Errorf("%d row(s), next %q", len(page), next)
		}
		return err
	})
}

// THE PAIRED CONTROL: the previous round's chunk statement, verbatim, on a table of the same kind. Under a 15 s statement_timeout it must be CANCELLED (SQLSTATE 57014); on a
// machine fast enough to finish, its plan must show a scan executed thousands of times (the quadratic shape). The planner is kept from choosing an index scan, a bitmap scan, a
// hash join or a merge join (SET LOCAL, this transaction only): the bad plan on the platform's runner was the planner's own choice from the statistics, this test cannot know what the
// planner on its runner would choose, and a control that depends on the planner choosing the bad plan is not a control. What it takes away is exactly what the new statements' plan
// guard takes away (and an index), so it shows what the statement costs once the planner has only nested loops over sequential scans. The planner's own choice on the stale
// statistics is logged (EXPLAIN without ANALYZE) so a reader can see it.
func TestPGStaleStats_Control_TheOldChunkStatementIsQuadratic(t *testing.T) {
	ctx := context.Background()
	pg, jobID, _ := staleFixture(t, claimRows, "") // no database-wide timeout: the control sets its own, local to its transaction

	stmt := literalSQL(oldSweepChunkSQL, "$1", "'"+jobID+"'::uuid", "$2", "'cancelled_by_caller'", "$3", "5000")
	own, _ := explainNodes(t, pg, nil, stmt)
	var ownTypes []string
	for _, n := range own {
		ownTypes = append(ownTypes, strings.TrimSpace(n[0]+" "+n[1]))
	}
	t.Logf("CONTROL: the planner's OWN plan for the old chunk statement on the stale statistics: %s", strings.Join(ownTypes, " > "))

	tx, err := pg.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // the control must leave nothing behind
	for _, s := range []string{
		"SET LOCAL statement_timeout = '15s'",
		"SET LOCAL enable_hashjoin = off", "SET LOCAL enable_mergejoin = off", "SET LOCAL enable_indexscan = off", "SET LOCAL enable_bitmapscan = off",
	} {
		if _, err := tx.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	started := time.Now()
	var raw []byte
	err = tx.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+stmt).Scan(&raw)
	took := time.Since(started)
	switch {
	case err != nil && pgCode(err) == "57014":
		t.Logf("CONTROL: the old chunk statement was CANCELLED by the 15 s statement_timeout after %s: it is quadratic once the planner joins the picked set to the table with nested loops", took.Round(time.Millisecond))
		if took < 10*time.Second {
			t.Errorf("the old statement was cancelled after only %s, before the 15 s timeout could be the cause", took)
		}
	case err != nil:
		t.Fatalf("the old statement failed for another reason (SQLSTATE %q): %v", pgCode(err), err)
	default:
		var top []map[string]any
		if json.Unmarshal(raw, &top) != nil || len(top) == 0 {
			t.Fatalf("EXPLAIN JSON of the old statement is unreadable")
		}
		var maxLoops float64
		var walk func(n map[string]any)
		walk = func(n map[string]any) {
			if typ, _ := n["Node Type"].(string); typ == "Seq Scan" || typ == "CTE Scan" {
				if l, _ := n["Actual Loops"].(float64); l > maxLoops {
					maxLoops = l
				}
			}
			if kids, ok := n["Plans"].([]any); ok {
				for _, k := range kids {
					if m, ok := k.(map[string]any); ok {
						walk(m)
					}
				}
			}
		}
		plan, _ := top[0]["Plan"].(map[string]any)
		walk(plan)
		t.Logf("CONTROL: the old chunk statement finished in %s; the most any scan node was executed: %v times", took.Round(time.Millisecond), maxLoops)
		if maxLoops < 1000 {
			t.Fatalf("the old statement finished in %s and no scan ran more than %v times: the fixture did not reproduce the quadratic plan, so the test above cannot see it; own plan: %s",
				took.Round(time.Millisecond), maxLoops, strings.Join(ownTypes, " > "))
		}
	}
}
