package store

// The claim chooses its rows ONCE, whatever the table's statistics (ADR-0025, "the claim's shape"), over REAL Postgres.
//
// THE INCIDENT. The platform's 100,000-row proof showed the cancel's sweep working and the job still never ending, because the drainer's claim sat ACTIVE in one
// transaction for 29 s, then 49 s, holding row locks on thousands of rows, so the sweep (SKIP LOCKED) skipped them for ever and no claim ever finished. The claim
// was `UPDATE ... WHERE id IN (SELECT ... ORDER BY ... FOR UPDATE SKIP LOCKED LIMIT n)`. On a table that has just been bulk-loaded and has no statistics (the
// database has not analysed it yet, which is the normal state of a job of 100,000 rows seconds after it was submitted) the planner turned that into a NESTED-LOOP
// SEMI JOIN that RE-EXECUTES the subquery for every row of the outer scan: ~100,000 executions of Limit / LockRows, each skipping the rows this transaction had
// already updated and locking ten more, so the cost is quadratic AND the statement leases far more than `n` rows. The fix is the statement's shape (a
// MATERIALIZED common table expression, evaluated once whatever the planner does; round 4 replaced it by an ARRAY(subselect) and a plan guard, see stale_stats_pg_test.go), and these tests hold it:
//
//   - TestPGClaim_ChosenOnce_OnATableWithNoStatistics_AndNeverBlocksNorIsBlockedByTheCancelSweep builds the condition (a job of 100,000 rows inserted with
//     set-based statements into a table whose autovacuum is OFF and which is never analysed, with a check that no statistic exists), and holds: (a) the claim
//     of 10 rows returns exactly 10 rows, in under 2 s, and leaves exactly 10 rows in flight; the claim and the sweep chunk each run their LockRows node ONCE, read
//     from EXPLAIN (ANALYZE), under the planner's own choices and again with it forced to prefer nested loops; (b) a claim loop running WHILE a cancel sweeps
//     neither blocks it nor is blocked, each call finishing in seconds, and afterwards the job has no ready row except the ones still leased; (c) the rows in
//     flight settle and the job is complete within a bound, with every row accounted for.
//   - TestPGClaim_Control_TheOldStatementShapeReExecutesItsSubquery is the PAIRED CONTROL: the old statement text, verbatim, on the same kind of table, under a
//     15 s statement_timeout and a planner made to prefer nested loops. It must be cancelled by the timeout, or, if the machine is fast enough to finish, its plan
//     must show LockRows executed more than once. If it does neither the fixture cannot see the hazard and the test FAILS, printing the plan.
//
// WHAT THIS DOES NOT PROVE. That a particular production database picks a bad plan for the old statement (the platform's runner did; the planner's choice depends
// on the statistics it has). What it proves is the property that matters: with the new statement the rows are chosen once, so no plan can be quadratic.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/testpg"
)

const claimRows = 100000

// oldDequeueReadySQL is the claim exactly as it was before ADR-0025's amendment (verbatim), kept here as the CONTROL: the shape whose plan, on a table with no
// statistics, re-executes the subquery once per outer row.
const oldDequeueReadySQL = `
UPDATE verify.work_items SET status='in_flight', locked_by=$2, locked_at=$3
WHERE id IN (
  SELECT w.id FROM verify.work_items w
  WHERE w.status IN ('ready','waiting_retry') AND w.not_before <= $3
    AND NOT EXISTS (SELECT 1 FROM verify.jobs j WHERE j.id = w.job_id AND j.cancelled_at IS NOT NULL)
  ORDER BY w.domain, w.not_before
  FOR UPDATE OF w SKIP LOCKED
  LIMIT $1
) AND status IN ('ready','waiting_retry')
RETURNING id, idempotency_key, COALESCE(job_id::text,''), domain, email_hash, policy_key,
          policy_version, config_fingerprint, status, attempt, not_before, addr_ciphertext,
          created_at`

// nestedLoopOnly are the planner settings that make a nested-loop semi join the only join the planner will not penalise: no hash join, no merge join, and no
// way to de-duplicate the subquery (the hash aggregate and the sort a "unique" join needs), nor to cache its rows (material). They are LOCAL to one transaction.
var nestedLoopOnly = []string{
	"SET LOCAL enable_hashjoin = off", "SET LOCAL enable_mergejoin = off", "SET LOCAL enable_hashagg = off", "SET LOCAL enable_sort = off", "SET LOCAL enable_material = off",
}

// seedUnanalysedJob builds the condition: it switches autovacuum OFF on the three tables, THEN inserts a job of n ready rows (with their job rows) with
// set-based statements, and checks that no statistic exists for work_items (so the planner has only its defaults, as it does seconds after a bulk submit).
func seedUnanalysedJob(t *testing.T, pg *PG, jobID, owner string, n int) {
	t.Helper()
	ctx := context.Background()
	for _, tbl := range []string{"verify.work_items", "verify.jobs", "verify.job_rows"} {
		if _, err := pg.Pool().Exec(ctx, `ALTER TABLE `+tbl+` SET (autovacuum_enabled = false)`); err != nil {
			t.Fatalf("switch autovacuum off on %s: %v", tbl, err)
		}
	}
	started := time.Now()
	insertBulkJob(t, pg, jobID, owner, n)
	// The precondition, read from the catalogue: no column statistic and no analyse of any kind. Without it the test would be about a table the planner knows.
	var nStats, nAnalysed int
	if err := pg.Pool().QueryRow(ctx, `SELECT count(*)::int FROM pg_stats WHERE schemaname = 'verify' AND tablename = 'work_items'`).Scan(&nStats); err != nil {
		t.Fatalf("read pg_stats: %v", err)
	}
	if err := pg.Pool().QueryRow(ctx, `SELECT count(*)::int FROM pg_stat_user_tables
		WHERE schemaname = 'verify' AND relname = 'work_items' AND (last_analyze IS NOT NULL OR last_autoanalyze IS NOT NULL)`).Scan(&nAnalysed); err != nil {
		t.Fatalf("read pg_stat_user_tables: %v", err)
	}
	if nStats != 0 || nAnalysed != 0 {
		t.Fatalf("fixture: work_items has %d column statistic(s) and analysed=%d: the table must have none (autovacuum off, never analysed)", nStats, nAnalysed)
	}
	t.Logf("fixture: %d rows inserted in %s into verify.work_items with autovacuum off and no statistics", n, time.Since(started).Round(time.Millisecond))
}

// literalSQL replaces the three parameters of a statement with literals, so EXPLAIN and the control can run it without a bind step.
func literalSQL(sql string, repl ...string) string { return strings.NewReplacer(repl...).Replace(sql) }

// lockRowsLoops runs EXPLAIN (ANALYZE, FORMAT JSON) on stmt in a transaction that is ALWAYS rolled back, with the given SET LOCALs, and returns the actual loop
// count of every LockRows node of the plan (the node that locks the rows the claim picks). One loop = the rows were chosen once.
func lockRowsLoops(t *testing.T, pg *PG, settings []string, stmt string) []int {
	t.Helper()
	ctx := context.Background()
	tx, err := pg.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // the explained statement must leave nothing behind
	for _, s := range settings {
		if _, err := tx.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var raw []byte
	if err := tx.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+stmt).Scan(&raw); err != nil {
		t.Fatalf("EXPLAIN ANALYZE: %v", err)
	}
	return parseLockRowsLoops(t, raw)
}

func parseLockRowsLoops(t *testing.T, raw []byte) []int {
	t.Helper()
	var top []map[string]any
	if err := json.Unmarshal(raw, &top); err != nil || len(top) == 0 {
		t.Fatalf("EXPLAIN JSON: %v / %d element(s)", err, len(top))
	}
	var loops []int
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		if n["Node Type"] == "LockRows" {
			f, _ := n["Actual Loops"].(float64)
			loops = append(loops, int(f))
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
	return loops
}

func TestPGClaim_ChosenOnce_OnATableWithNoStatistics_AndNeverBlocksNorIsBlockedByTheCancelSweep(t *testing.T) {
	ctx := context.Background()
	pg, err := OpenPG(ctx, testpg.Scratch(t, 0))
	if err != nil {
		t.Fatalf("OpenPG(scratch): %v", err)
	}
	t.Cleanup(pg.Close)
	const owner = "0b0f4f2a-6d3c-4c53-9f3b-1b6a2c9d7e77"
	jobID := mustV7(t, time.Now().UTC())
	seedUnanalysedJob(t, pg, jobID, owner, claimRows)
	count := func(where string) int {
		t.Helper()
		var n int
		if err := pg.Pool().QueryRow(ctx, `SELECT count(*)::int FROM verify.work_items WHERE job_id = $1 AND (`+where+`)`, jobID).Scan(&n); err != nil {
			t.Fatalf("count (%s): %v", where, err)
		}
		return n
	}

	// THE PLAN: each statement's LockRows node runs ONCE, under the planner's own choice and with the planner made to prefer nested loops. (EXPLAIN ANALYZE runs
	// the statement in a transaction that is rolled back, so the fixture is untouched.)
	claimLit := literalSQL(dequeueReadySQL, "$1", "10", "$2", "'w-explain'", "$3", "now()")
	chunkLit := literalSQL(cancelSweepChunkSQL, "$1", "'"+jobID+"'::uuid", "$2", "'cancelled_by_caller'", "$3", "5000")
	for name, stmt := range map[string]string{"the claim": claimLit, "the cancel sweep chunk": chunkLit} {
		for mode, settings := range map[string][]string{"the planner's own plan": nil, "nested loops preferred": nestedLoopOnly} {
			loops := lockRowsLoops(t, pg, settings, stmt)
			if len(loops) == 0 {
				t.Errorf("%s, %s: no LockRows node in the plan: the statement does not lock the rows it picks", name, mode)
			}
			for _, l := range loops {
				if l != 1 {
					t.Errorf("%s, %s: LockRows ran %d times, want exactly once (the rows must be chosen once, whatever the plan)", name, mode, l)
				}
			}
			t.Logf("PLAN %s, %s: LockRows loops %v", name, mode, loops)
		}
	}
	if n := count(`status IN ('ready', 'waiting_retry')`); n != claimRows {
		t.Fatalf("EXPLAIN ANALYZE changed the fixture: %d of %d rows are queued", n, claimRows)
	}

	// (a) THE CLAIM of 10 rows returns exactly 10, fast, and leaves exactly 10 in flight (the old shape could lease far more than it was asked for).
	t0 := time.Now()
	first, err := pg.DequeueReady(ctx, "w-a", 10, time.Now().UTC())
	d := time.Since(t0)
	t.Logf("CLAIM (a): %d row(s) in %s on a %d-row table with no statistics", len(first), d.Round(time.Millisecond), claimRows)
	if err != nil || len(first) != 10 {
		t.Fatalf("DequeueReady(10) = %d rows, err %v, want exactly 10", len(first), err)
	}
	if d >= 2*time.Second {
		t.Errorf("the claim of 10 rows took %s, want under 2s", d)
	}
	if n := count(`status = 'in_flight'`); n != 10 {
		t.Errorf("%d rows are in flight after a claim of 10, want exactly 10", n)
	}
	leased := map[string]string{} // work item id -> the worker that holds it
	for _, w := range first {
		if w.JobID != jobID || w.Status != "in_flight" || w.LockedBy != "w-a" || len(w.AddrCiphertext) == 0 {
			t.Fatalf("a claimed row is wrong: %+v", w)
		}
		leased[w.ID] = "w-a"
	}

	// (b) A CLAIM LOOP RUNNING WHILE A CANCEL SWEEPS: neither blocks the other. The claimer starts first and must have made three claims before the cancel begins,
	// so claims straddle the commit of cancelled_at (the ones after it find nothing to lease: the job is cancelled).
	var mu sync.Mutex
	var claimTimes []time.Duration
	var claimErr error
	stop := make(chan struct{})
	three := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			default:
			}
			started := time.Now()
			rows, err := pg.DequeueReady(ctx, "w-b", 10, time.Now().UTC())
			took := time.Since(started)
			mu.Lock()
			claimTimes = append(claimTimes, took)
			if err != nil {
				claimErr = err
			}
			for _, r := range rows {
				if prev, dup := leased[r.ID]; dup {
					claimErr = fmt.Errorf("item %s was leased twice (to %s and to w-b)", r.ID, prev)
				}
				leased[r.ID] = "w-b"
			}
			mu.Unlock()
			if n == 3 {
				close(three)
			}
			if claimErr != nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	select {
	case <-three:
	case <-time.After(60 * time.Second):
		close(stop)
		wg.Wait()
		t.Fatalf("the claimer made fewer than three claims in 60s (err %v)", claimErr)
	}

	pg.SetCancelSweep(DefaultCancelSweepBudget, DefaultCancelSweepChunk)
	cancelStart := time.Now()
	var callTimes []time.Duration
	for calls := 1; ; calls++ {
		started := time.Now()
		_, known, err := pg.CancelJob(ctx, jobID, owner)
		callTimes = append(callTimes, time.Since(started))
		if err != nil || !known {
			close(stop)
			wg.Wait()
			t.Fatalf("CancelJob call %d: known=%v err=%v", calls, known, err)
		}
		snap, _, err := pg.JobStatusSnapshot(WithUnswept(ctx), jobID, owner)
		if err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("snapshot: %v", err)
		}
		if snap.Unswept == 0 {
			break
		}
		if calls >= 40 {
			close(stop)
			wg.Wait()
			t.Fatalf("40 cancel calls and %d row(s) are still unswept: the sweep is being blocked", snap.Unswept)
		}
	}
	cancelTook := time.Since(cancelStart)
	close(stop)
	wg.Wait()

	mu.Lock()
	claims, err2 := append([]time.Duration(nil), claimTimes...), claimErr
	nLeased := len(leased)
	mu.Unlock()
	var slowestClaim, slowestCall time.Duration
	for _, c := range claims {
		if c > slowestClaim {
			slowestClaim = c
		}
	}
	for _, c := range callTimes {
		if c > slowestCall {
			slowestCall = c
		}
	}
	t.Logf("CANCEL (b): %d call(s), slowest %s, %s in all, WHILE %d claim(s) ran (slowest %s)", len(callTimes), slowestCall.Round(time.Millisecond), cancelTook.Round(time.Millisecond), len(claims), slowestClaim.Round(time.Millisecond))
	if err2 != nil {
		t.Fatalf("the concurrent claimer: %v", err2)
	}
	if slowestClaim >= 5*time.Second {
		t.Errorf("a claim running during the sweep took %s, want under 5s: the sweep is blocking the claim", slowestClaim)
	}
	if slowestCall >= 12*time.Second || cancelTook >= 60*time.Second {
		t.Errorf("the cancel took %s in all, slowest call %s: the claim is blocking the sweep", cancelTook, slowestCall)
	}
	// After both: nothing is queued, and what is in flight is exactly what the claimers hold.
	if n := count(`status IN ('ready', 'waiting_retry')`); n != 0 {
		t.Errorf("%d row(s) are still ready after the cancel and the claims finished", n)
	}
	if n := count(`status = 'in_flight'`); n != nLeased {
		t.Errorf("%d row(s) in flight, the claimers hold %d", n, nLeased)
	}
	if n := count(`status = 'cancelled' AND addr_ciphertext IS NULL AND locked_by IS NULL`); n != claimRows-nLeased {
		t.Errorf("%d row(s) cancelled and purged, want %d (every row not leased)", n, claimRows-nLeased)
	}
	rows, err := pg.Pool().Query(ctx, `SELECT id::text, locked_by FROM verify.work_items WHERE job_id = $1 AND status = 'in_flight'`, jobID)
	if err != nil {
		t.Fatalf("read the rows in flight: %v", err)
	}
	for rows.Next() {
		var id, by string
		if err := rows.Scan(&id, &by); err != nil {
			t.Fatalf("scan: %v", err)
		}
		if leased[id] != by {
			t.Errorf("item %s is held by %q in the database and by %q in the claimers' books", id, by, leased[id])
		}
	}
	rows.Close()

	// (c) THE ROWS IN FLIGHT SETTLE and the job is complete, with every row accounted for.
	settleStart := time.Now()
	now := time.Now().UTC()
	i := 0
	for id, by := range leased {
		i++
		v := rtRow(t, now, "claim.test", []byte(fmt.Sprintf("claim-hash-%d", i)))
		att := WorkItemAttemptRow{ID: mustV7(t, now), WorkItemID: id, Attempt: 1, AttemptedAt: now, NodeID: "n-claim", Reason: "accepted", Signals: map[string]any{}, LatencyMS: 5}
		if err := pg.SettleWorkItem(ctx, id, by, "settled", v, nil, att, nil); err != nil {
			t.Fatalf("settle %s: %v", id, err)
		}
	}
	snap, known, err := pg.JobStatusSnapshot(ctx, jobID, owner)
	settleTook := time.Since(settleStart)
	t.Logf("SETTLE (c): %d in-flight row(s) settled and the job read back in %s: complete=%v settled=%d cancelled=%d pending=%d", nLeased, settleTook.Round(time.Millisecond), snap.Complete, snap.Totals.Settled, snap.Totals.Cancelled, snap.Totals.Pending)
	if err != nil || !known {
		t.Fatalf("snapshot after the settles: %v known=%v", err, known)
	}
	if !snap.Complete || snap.Totals.Settled != nLeased || snap.Totals.Cancelled != claimRows-nLeased || snap.Totals.Pending != 0 || snap.Totals.Submitted != claimRows {
		t.Errorf("after the settles: %+v, want complete with settled %d, cancelled %d, pending 0, submitted %d", snap.Totals, nLeased, claimRows-nLeased, claimRows)
	}
	if settleTook >= 30*time.Second {
		t.Errorf("settling the rows in flight and completing the job took %s, want under 30s", settleTook)
	}
}

// THE PAIRED CONTROL: the old statement text, verbatim, on a table of the same kind. It must either be cancelled by a 15 s statement_timeout (the quadratic
// re-execution of its subquery) or show LockRows executed more than once. The planner is made to prefer nested loops (LOCAL to the transaction), because the
// bad plan is the planner's choice on the platform's runner and a control that depends on the planner choosing it is not a control; the plan is logged.
func TestPGClaim_Control_TheOldStatementShapeReExecutesItsSubquery(t *testing.T) {
	ctx := context.Background()
	pg, err := OpenPG(ctx, testpg.Scratch(t, 0))
	if err != nil {
		t.Fatalf("OpenPG(scratch): %v", err)
	}
	t.Cleanup(pg.Close)
	jobID := mustV7(t, time.Now().UTC())
	seedUnanalysedJob(t, pg, jobID, "0b0f4f2a-6d3c-4c53-9f3b-1b6a2c9d7e78", claimRows)

	old := literalSQL(oldDequeueReadySQL, "$1", "10", "$2", "'w-control'", "$3", "now()")
	tx, err := pg.Pool().Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // the control must leave nothing behind
	for _, s := range append([]string{"SET LOCAL statement_timeout = '15s'"}, nestedLoopOnly...) {
		if _, err := tx.Exec(ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	var plan []string
	prows, err := tx.Query(ctx, `EXPLAIN (COSTS OFF) `+old)
	if err != nil {
		t.Fatalf("EXPLAIN of the old statement: %v", err)
	}
	for prows.Next() {
		var line string
		if err := prows.Scan(&line); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan = append(plan, line)
	}
	prows.Close()
	t.Logf("CONTROL, the old statement's plan with nested loops preferred:\n  %s", strings.Join(plan, "\n  "))

	started := time.Now()
	var raw []byte
	err = tx.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+old).Scan(&raw)
	took := time.Since(started)
	switch {
	case err != nil && pgCode(err) == "57014":
		t.Logf("CONTROL: the old statement was CANCELLED by the 15 s statement_timeout after %s: it is quadratic on a table with no statistics", took.Round(time.Millisecond))
		if took < 10*time.Second {
			t.Errorf("the old statement was cancelled after only %s, before the 15 s timeout could be the cause", took)
		}
	case err != nil:
		t.Fatalf("the old statement failed for another reason: %v", err)
	default:
		loops := parseLockRowsLoops(t, raw)
		t.Logf("CONTROL: the old statement finished in %s; LockRows loops %v", took.Round(time.Millisecond), loops)
		many := false
		for _, l := range loops {
			if l > 1 {
				many = true
			}
		}
		if !many {
			t.Fatalf("the old statement ran its LockRows once (loops %v) in %s: the fixture did not reproduce the hazard, so the test above cannot see it; plan:\n  %s",
				loops, took.Round(time.Millisecond), strings.Join(plan, "\n  "))
		}
	}
}

// insertBulkJob inserts a job, n ready work items (each with a ciphertext) and the n job rows that point at them, each as ONE set-based statement (nothing here is a real
// address). It does not touch the tables' statistics or autovacuum settings: the caller decides what state the planner is in when the rows land.
func insertBulkJob(t *testing.T, pg *PG, jobID, owner string, n int) {
	t.Helper()
	for i, s := range []string{
		fmt.Sprintf(`INSERT INTO verify.jobs (id, policy_key, policy_version, status, total_count, settled_count, owner_user_id)
			VALUES ('%s'::uuid, 'cold-email', 1, 'running', %d, 0, '%s'::uuid)`, jobID, n, owner),
		fmt.Sprintf(`INSERT INTO verify.work_items
			(id, idempotency_key, job_id, domain, email_hash, policy_key, policy_version, config_fingerprint, status, attempt, not_before, addr_ciphertext, created_at)
			SELECT md5('%[1]s:' || g)::uuid, sha256(convert_to('%[1]s:' || g, 'UTF8')), '%[1]s'::uuid, 'd' || (g %% 997) || '.claim.test',
			       sha256(convert_to('h' || g, 'UTF8')), 'cold-email', 1, 'cfg_sha256:claim-shape', 'ready', 0, now() - interval '1 minute',
			       decode(repeat('ab', 48), 'hex'), now()
			FROM generate_series(0, %[2]d - 1) AS g`, jobID, n),
		fmt.Sprintf(`INSERT INTO verify.job_rows (job_id, ordinal, work_item_id)
			SELECT '%[1]s'::uuid, g, md5('%[1]s:' || g)::uuid FROM generate_series(0, %[2]d - 1) AS g`, jobID, n),
	} {
		if _, err := pg.Pool().Exec(context.Background(), s); err != nil {
			t.Fatalf("seed statement %d: %v", i+1, err)
		}
	}
}
