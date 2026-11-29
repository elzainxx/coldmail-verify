package api

// Cancelling a job of 100,000 rows, over REAL Postgres, through the HTTP handler, with the caller's own request timeout (Phase 8 chunk A1; ADR-0025).
//
// THE INCIDENT. The platform repeats POST /v1/jobs/{id}/cancel at every tick until the job is complete, and gives every attempt 15 s. Until ADR-0025 the
// cancel was ONE transaction holding ONE UPDATE of every unclaimed row. A job of 10,240 rows finished inside the attempt; a job of 50,000 or 100,000 rows did
// not: the platform's timeout cancelled the request, the database cancelled the statement, the transaction rolled back (the cancelled_at it had set too), and
// the next tick started the same sweep again, for ever. The job stayed `cancelling` for 15 minutes with no result recorded.
//
// WHAT THESE TESTS HOLD. All three run in throwaway databases (testpg.Scratch), build the job with set-based INSERTs (never 100,000 round trips) and talk to
// the real handler, the real PG store and its real SQL, with a request context that expires like the platform's does:
//
//   - TestPGCancel_AHundredThousandRowJob_IsCancelledInTime_AndEverythingReadsBackFast: at natural speed. The call answers inside the bound (12 s), what it did
//     not sweep is NAMED (`remaining`), repeats converge, the status route says complete with cancelled = 100,000, the database holds no plaintext and no
//     lease for any row, and the results listing, walked in pages of 1,000 from the first page, serves every row exactly once with every page fast. Every
//     duration is logged, so the runner shows the real numbers.
//   - TestPGCancel_ASlowStack_NeverLosesProgress_AndConvergesByRepetition: the same job on a stack made slow ON PURPOSE, so the property does not depend on
//     how fast the runner is. A trigger that exists only in the test's scratch database makes every swept row cost about 100 us on average (a 1 ms sleep on
//     every tenth row), which is the order of the real stack's per-row cost. Under that slowness the bounded sweep still answers within its budget, still
//     makes progress on every call, a request that is CUT OFF mid-sweep keeps the chunks it had committed, and repeats converge.
//   - TestPGCancel_Control_TheSingleStatementSweepLosesEverythingWhenTheRequestTimesOut: the PAIRED CONTROL. The pre-ADR-0025 algorithm (one transaction, one
//     UPDATE over every unclaimed row, as the old CancelJob ran it) under the same slowness and a request deadline: the deadline cancels the statement, the
//     transaction rolls back, and NOTHING is left: no cancelled row and not even cancelled_at. That is the incident, reproduced, and it shows the slow-stack
//     test above CAN go red: with the old algorithm in place of the store's, its first assertion cannot hold.
//
// WHAT THIS DOES NOT PROVE. Every figure logged is the CI runner's, not the production stack's. The slow-stack test fixes the per-row cost by construction
// instead of measuring a real disk; it proves the shape (bounded answer, durable progress, convergence) and not a number for a particular deployment.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/testpg"
)

const (
	hundredK = 100000
	// platformTimeout is the per-attempt timeout of the platform's module client (PLATFORM_MODULE_TIMEOUT_MS, default 15000).
	platformTimeout = 15 * time.Second
	// answerBound is what the natural-speed test requires of ONE call: well inside the platform's timeout.
	answerBound = 12 * time.Second
	// convergeBound is the target of the brief: a cancel of a 100,000-row job is terminal, end to end, within a minute.
	convergeBound = 60 * time.Second
	// pageBound is what every results page may take on the runner. The platform needs every page well under a second; the bound is looser on purpose (a shared
	// runner) and the real figures are logged.
	pageBound = 3 * time.Second
)

// bulkCancelEnv is one scratch database holding one job of n unclaimed rows, a per-caller key for its owner and a Server over the real PG store.
type bulkCancelEnv struct {
	pg     *store.PG
	srv    *Server
	jobID  string
	bearer string
}

func newBulkCancelEnv(t *testing.T, n int) *bulkCancelEnv {
	t.Helper()
	dsn := testpg.Scratch(t, 0)
	pg, err := store.OpenPG(context.Background(), dsn)
	if err != nil {
		t.Fatalf("OpenPG(scratch): %v", err)
	}
	t.Cleanup(pg.Close)
	const owner = "0b0f4f2a-6d3c-4c53-9f3b-1b6a2c9d7e44"
	bearer := "bulk-cancel-" + time.Now().UTC().Format("150405.000000000")
	seedTenantKey(t, pg, bearer, "caller_bulk_cancel", owner)
	srv, _ := tenancyServer(t, pg, time.Now().UTC())
	jobID := mustUUIDv7(t, time.Now().UTC())
	took := seedBulkJob(t, pg, jobID, owner, n)
	t.Logf("fixture: a job of %d unclaimed rows built with 3 set-based statements in %s", n, took.Round(time.Millisecond))
	return &bulkCancelEnv{pg: pg, srv: srv, jobID: jobID, bearer: bearer}
}

// seedBulkJob inserts a job, n `ready` work items (each with a ciphertext, so the purge is observable) and the n job rows that point at them, each as ONE
// statement. The ids are md5(job:ordinal) read as a uuid, so the work items and the rows agree without a join; nothing here is a real address.
func seedBulkJob(t *testing.T, pg *store.PG, jobID, owner string, n int) time.Duration {
	t.Helper()
	start := time.Now()
	stmts := []string{
		fmt.Sprintf(`INSERT INTO verify.jobs (id, policy_key, policy_version, status, total_count, settled_count, owner_user_id)
			VALUES ('%s'::uuid, 'cold-email', 1, 'running', %d, 0, '%s'::uuid)`, jobID, n, owner),
		fmt.Sprintf(`INSERT INTO verify.work_items
			(id, idempotency_key, job_id, domain, email_hash, policy_key, policy_version, config_fingerprint, status, attempt, not_before, addr_ciphertext, created_at)
			SELECT md5('%[1]s:' || g)::uuid, sha256(convert_to('%[1]s:' || g, 'UTF8')), '%[1]s'::uuid, 'd' || (g %% 997) || '.bulk.test',
			       sha256(convert_to('h' || g, 'UTF8')), 'cold-email', 1, 'cfg_sha256:bulk-cancel', 'ready', 0, now() - interval '1 minute',
			       decode(repeat('ab', 48), 'hex'), now()
			FROM generate_series(0, %[2]d - 1) AS g`, jobID, n),
		fmt.Sprintf(`INSERT INTO verify.job_rows (job_id, ordinal, work_item_id)
			SELECT '%[1]s'::uuid, g, md5('%[1]s:' || g)::uuid FROM generate_series(0, %[2]d - 1) AS g`, jobID, n),
	}
	for i, s := range stmts {
		if _, err := pg.Pool().Exec(context.Background(), s); err != nil {
			t.Fatalf("seed statement %d: %v", i+1, err)
		}
	}
	return time.Since(start)
}

// count is the number of the job's work items matching a predicate, read with the superuser connection (the predicate is a literal of the test, never input).
func (b *bulkCancelEnv) count(t *testing.T, where string) int {
	t.Helper()
	var n int
	if err := b.pg.Pool().QueryRow(context.Background(),
		`SELECT count(*)::int FROM verify.work_items WHERE job_id = $1 AND (`+where+`)`, b.jobID).Scan(&n); err != nil {
		t.Fatalf("count (%s): %v", where, err)
	}
	return n
}

// cancel is POST /v1/jobs/{id}/cancel through the real handler with a request context that expires after `timeout`, as the platform's does. It returns the
// status code, the decoded body (an error envelope is JSON too) and how long the handler took.
func (b *bulkCancelEnv) cancel(timeout time.Duration) (int, map[string]any, time.Duration) {
	ctx, stop := context.WithTimeout(context.Background(), timeout)
	defer stop()
	req := httptest.NewRequest(http.MethodPost, "/v1/jobs/"+b.jobID+"/cancel", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+b.bearer)
	rec := httptest.NewRecorder()
	start := time.Now()
	b.srv.Handler().ServeHTTP(rec, req)
	took := time.Since(start)
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body, took
}

func intOf(v any) int { f, _ := v.(float64); return int(f) }

// durationsSummary renders first / median / 95th / max / sum of a list of durations for the log.
func durationsSummary(ds []time.Duration) string {
	if len(ds) == 0 {
		return "none"
	}
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	var sum time.Duration
	for _, d := range ds {
		sum += d
	}
	r := func(d time.Duration) time.Duration { return d.Round(100 * time.Microsecond) }
	return fmt.Sprintf("first %s, last %s, median %s, p95 %s, max %s, sum %s over %d", r(ds[0]), r(ds[len(ds)-1]), r(s[len(s)/2]), r(s[len(s)*95/100]), r(s[len(s)-1]), r(sum), len(ds))
}

// ── at natural speed ────────────────────────────────────────────────────────────────────────────────────────────────────────

func TestPGCancel_AHundredThousandRowJob_IsCancelledInTime_AndEverythingReadsBackFast(t *testing.T) {
	b := newBulkCancelEnv(t, hundredK)

	// The fixture is what it says: every row is ready and holds its ciphertext, nothing is cancelled. (So "cancelled" below is the cancel's doing.)
	if n := b.count(t, `status = 'ready' AND addr_ciphertext IS NOT NULL AND locked_by IS NULL`); n != hundredK {
		t.Fatalf("fixture: %d of %d rows are ready with a ciphertext", n, hundredK)
	}
	if n := b.count(t, `status = 'cancelled'`); n != 0 {
		t.Fatalf("fixture: %d rows are already cancelled", n)
	}

	// THE CALL, with the platform's own timeout. Whatever the runner's speed, one call must answer well inside it.
	began := time.Now()
	code, body, took := b.cancel(platformTimeout)
	remaining := intOf(body["remaining"])
	swept := b.count(t, `status = 'cancelled'`)
	t.Logf("CANCEL call 1: HTTP %d, outcome %v, took %s (bound %s, platform timeout %s), remaining %d, swept so far %d of %d",
		code, body["cancel_outcome"], took.Round(time.Millisecond), answerBound, platformTimeout, remaining, swept, hundredK)
	if code != http.StatusOK || body["cancel_outcome"] != "cancelled" {
		t.Fatalf("the first call: HTTP %d outcome %v (%v), want 200 cancelled", code, body["cancel_outcome"], body)
	}
	if took >= answerBound {
		t.Errorf("one cancel call took %s, want under %s: the answer must arrive while the platform is still listening (its timeout is %s)", took, answerBound, platformTimeout)
	}
	// Every row is cancelled, or the answer says what remains: nothing is silently left.
	if swept+remaining != hundredK {
		t.Errorf("swept %d + remaining %d != %d: rows are unaccounted for", swept, remaining, hundredK)
	}
	if body["cancel_requested"] != true {
		t.Errorf("cancel_requested = %v after the call, want true (cancelled_at is committed first)", body["cancel_requested"])
	}

	// REPEATS, as the platform does at every tick: each answers in time, says already_cancelled, and the remainder falls until it is zero.
	calls, slowest := 1, took
	for remaining > 0 {
		if calls >= 40 {
			t.Fatalf("40 calls and %d rows are still unswept", remaining)
		}
		calls++
		code, body, took = b.cancel(platformTimeout)
		next := intOf(body["remaining"])
		t.Logf("CANCEL call %d: HTTP %d, outcome %v, took %s, remaining %d -> %d", calls, code, body["cancel_outcome"], took.Round(time.Millisecond), remaining, next)
		if code != http.StatusOK || body["cancel_outcome"] != "already_cancelled" {
			t.Fatalf("call %d: HTTP %d outcome %v (%v), want 200 already_cancelled", calls, code, body["cancel_outcome"], body)
		}
		if took >= answerBound {
			t.Errorf("call %d took %s, want under %s", calls, took, answerBound)
		}
		if next >= remaining {
			t.Fatalf("call %d made no progress: remaining %d -> %d", calls, remaining, next)
		}
		if took > slowest {
			slowest = took
		}
		remaining = next
	}
	total := time.Since(began)
	t.Logf("CANCEL converged: %d call(s), slowest %s, %s from the first call to the last (bound %s)", calls, slowest.Round(time.Millisecond), total.Round(time.Millisecond), convergeBound)
	if total >= convergeBound {
		t.Errorf("the cancel took %s from the first call to the last, want under %s", total, convergeBound)
	}

	// THE STATUS ROUTE says complete, with every row cancelled and none settled, and its arithmetic holds.
	t1 := time.Now()
	statusRec := getAs(t, b.srv, b.bearer, "/v1/jobs/"+b.jobID)
	t.Logf("STATUS read of the cancelled 100,000-row job took %s", time.Since(t1).Round(time.Millisecond))
	if statusRec.Code != http.StatusOK {
		t.Fatalf("status: %d %s", statusRec.Code, statusRec.Body.String())
	}
	st := jsonMap(t, statusRec.Body.Bytes())
	tot := totalsOfBody(t, st)
	if st["complete"] != true || st["cancel_requested"] != true || tot["cancelled"] != hundredK || tot["settled"] != 0 || tot["pending"] != 0 || tot["submitted"] != hundredK {
		t.Errorf("status: complete=%v cancel_requested=%v totals=%v, want complete, cancel_requested, cancelled %d, settled 0, pending 0", st["complete"], st["cancel_requested"], tot, hundredK)
	}
	if p := arithmeticProblems(st); len(p) != 0 {
		t.Errorf("the status arithmetic: %v", p)
	}
	if intOf(st["counts"].(map[string]any)["cancelled"]) != hundredK {
		t.Errorf("counts.cancelled = %v, want %d", st["counts"].(map[string]any)["cancelled"], hundredK)
	}

	// THE DATABASE: every row cancelled, free of plaintext and of any lease, and saying why.
	for what, where := range map[string]string{
		"cancelled":             `status = 'cancelled'`,
		"purged and unleased":   `status = 'cancelled' AND addr_ciphertext IS NULL AND locked_by IS NULL AND locked_at IS NULL`,
		"stamped and explained": `status = 'cancelled' AND settled_at IS NOT NULL AND last_reason = 'cancelled_by_caller'`,
	} {
		if n := b.count(t, where); n != hundredK {
			t.Errorf("rows %s: %d of %d", what, n, hundredK)
		}
	}
	if n := b.count(t, `status IN ('ready', 'waiting_retry', 'in_flight')`); n != 0 {
		t.Errorf("%d rows are still in the queue after the cancel converged", n)
	}

	// THE LISTING, walked the way the platform walks it: pages of 1,000 from the first page, following next_cursor. Every row once, every page fast.
	seen := make([]bool, hundredK)
	var pageTimes []time.Duration
	cursor, rows := "", 0
	for page := 0; ; page++ {
		if page > 200 {
			t.Fatal("the results walk did not end")
		}
		path := "/v1/jobs/" + b.jobID + "/results?limit=1000"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		t2 := time.Now()
		rec := getAs(t, b.srv, b.bearer, path)
		d := time.Since(t2)
		pageTimes = append(pageTimes, d)
		if rec.Code != http.StatusOK {
			t.Fatalf("results page %d: %d %s", page, rec.Code, rec.Body.String())
		}
		var pg struct {
			Results []struct {
				Ordinal int    `json:"ordinal"`
				Status  string `json:"status"`
				Reason  string `json:"reason"`
			} `json:"results"`
			NextCursor string `json:"next_cursor"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &pg); err != nil {
			t.Fatalf("results page %d is not JSON: %v", page, err)
		}
		for _, r := range pg.Results {
			if r.Ordinal < 0 || r.Ordinal >= hundredK || seen[r.Ordinal] {
				t.Fatalf("results page %d: ordinal %d is out of range or served twice", page, r.Ordinal)
			}
			seen[r.Ordinal] = true
			if r.Status != "cancelled" || r.Reason != "cancelled_by_caller" {
				t.Fatalf("results page %d: ordinal %d is %s/%s, want cancelled/cancelled_by_caller", page, r.Ordinal, r.Status, r.Reason)
			}
			rows++
		}
		if d >= pageBound {
			t.Errorf("results page %d took %s, want under %s", page, d, pageBound)
		}
		if pg.NextCursor == "" {
			break
		}
		cursor = pg.NextCursor
	}
	t.Logf("RESULTS walk: %d page(s) of up to 1000, %d row(s); page times: %s (bound %s per page)", len(pageTimes), rows, durationsSummary(pageTimes), pageBound)
	if rows != hundredK || len(pageTimes) != hundredK/1000 {
		t.Errorf("the walk served %d row(s) in %d page(s), want %d in %d", rows, len(pageTimes), hundredK, hundredK/1000)
	}
	for i, s := range seen {
		if !s {
			t.Fatalf("ordinal %d was never served", i)
		}
	}
}

// ── on a stack made slow on purpose ─────────────────────────────────────────────────────────────────────────────────────────

// installSlowSweep makes every row the sweep moves to `cancelled` cost real time, in THIS scratch database only: a BEFORE UPDATE trigger that fires for exactly
// that transition and sleeps 1 ms on every tenth row (Postgres sleeps in whole milliseconds, so a per-row sleep of a fraction of one is not possible; one in ten
// averages about 100 us a row, the order of magnitude of a slow real disk with three index entries and a WAL record per row). Sweeping 100,000 rows therefore
// takes at least ten seconds of sleep, whatever the runner's CPU does, and a chunk of 5,000 about half a second.
func installSlowSweep(t *testing.T, pg *store.PG) {
	t.Helper()
	for _, stmt := range []string{
		`CREATE SEQUENCE verify.slow_sweep_seq`,
		`CREATE FUNCTION verify.slow_sweep() RETURNS trigger LANGUAGE plpgsql AS $fn$
		 BEGIN
		   IF nextval('verify.slow_sweep_seq') % 10 = 0 THEN PERFORM pg_sleep(0.001); END IF;
		   RETURN NEW;
		 END $fn$`,
		`CREATE TRIGGER slow_sweep BEFORE UPDATE ON verify.work_items FOR EACH ROW
		 WHEN (NEW.status = 'cancelled' AND OLD.status IN ('ready', 'waiting_retry')) EXECUTE FUNCTION verify.slow_sweep()`,
	} {
		if _, err := pg.Pool().Exec(context.Background(), stmt); err != nil {
			t.Fatalf("install the slow-sweep trigger: %v", err)
		}
	}
}

func TestPGCancel_ASlowStack_NeverLosesProgress_AndConvergesByRepetition(t *testing.T) {
	b := newBulkCancelEnv(t, hundredK)
	installSlowSweep(t, b.pg)
	const attempt = 6 * time.Second // the caller's timeout in this scaled-down scenario (the platform's is 15 s, the budget below stands in for the 8 s default)

	// (1) A call with the budget and chunk of the slow scenario: it answers inside the caller's timeout, having made progress, and says what is left.
	b.pg.SetCancelSweep(2*time.Second, store.DefaultCancelSweepChunk)
	began := time.Now()
	code, body, took := b.cancel(attempt)
	remaining := intOf(body["remaining"])
	t.Logf("SLOW call 1: HTTP %d, outcome %v, took %s (caller's timeout %s, budget 2s), remaining %d of %d", code, body["cancel_outcome"], took.Round(time.Millisecond), attempt, remaining, hundredK)
	if code != http.StatusOK || body["cancel_outcome"] != "cancelled" {
		t.Fatalf("the first call: HTTP %d outcome %v (%v), want 200 cancelled", code, body["cancel_outcome"], body)
	}
	if remaining <= 0 || remaining >= hundredK {
		t.Fatalf("remaining = %d: on a slow stack the first call must have swept some rows (progress) and not all (the budget bounds it), of %d", remaining, hundredK)
	}
	if swept := b.count(t, `status = 'cancelled'`); swept != hundredK-remaining {
		t.Errorf("the database holds %d cancelled rows, the answer says %d remain of %d", swept, remaining, hundredK)
	}
	if took >= attempt {
		t.Errorf("the call took %s, which is not inside the caller's timeout %s", took, attempt)
	}

	// (2) A call CUT OFF mid-sweep (the caller gives up after 1 s, long before the sweep could end): it fails, and every chunk that had committed stays.
	// Small chunks make the cut land between chunks whatever the machine's speed; the answer is an error because the caller is gone.
	before := b.count(t, `status = 'cancelled'`)
	b.pg.SetCancelSweep(2*time.Second, 1000)
	code, body, took = b.cancel(1 * time.Second)
	after := b.count(t, `status = 'cancelled'`)
	t.Logf("SLOW call 2 (cut off after 1s): HTTP %d, took %s, cancelled rows %d -> %d", code, took.Round(time.Millisecond), before, after)
	if code == http.StatusOK {
		t.Errorf("a call that outlived its caller's timeout answered 200 (%v): the sweep of the remaining %d rows cannot have finished in 1 s on this stack", body, remaining)
	}
	if after <= before {
		t.Errorf("the cut-off call left %d cancelled rows, it started with %d: the chunks it had committed were lost (the incident)", after, before)
	}
	if !b.cancelledAtSet(t) {
		t.Error("jobs.cancelled_at is not set after the calls: it must be committed first and never rolled back")
	}

	// (3) Repeats converge: each answers inside the caller's timeout, says already_cancelled, makes progress, and the whole takes a bounded number of calls.
	b.pg.SetCancelSweep(2*time.Second, store.DefaultCancelSweepChunk)
	remaining = hundredK - b.count(t, `status = 'cancelled'`)
	calls := 2
	for remaining > 0 {
		if calls >= 40 {
			t.Fatalf("40 calls and %d rows are still unswept", remaining)
		}
		calls++
		code, body, took = b.cancel(attempt)
		next := intOf(body["remaining"])
		t.Logf("SLOW call %d: HTTP %d, outcome %v, took %s, remaining %d -> %d", calls, code, body["cancel_outcome"], took.Round(time.Millisecond), remaining, next)
		if code != http.StatusOK || body["cancel_outcome"] != "already_cancelled" {
			t.Fatalf("call %d: HTTP %d outcome %v (%v), want 200 already_cancelled", calls, code, body["cancel_outcome"], body)
		}
		if took >= attempt {
			t.Errorf("call %d took %s, not inside the caller's timeout %s", calls, took, attempt)
		}
		if next >= remaining {
			t.Fatalf("call %d made no progress: remaining %d -> %d", calls, remaining, next)
		}
		remaining = next
	}
	t.Logf("SLOW cancel converged: %d call(s), %s from the first call to the last", calls, time.Since(began).Round(time.Millisecond))

	st, tot := statusOf(t, b.srv, b.bearer, b.jobID)
	if st["complete"] != true || tot["cancelled"] != hundredK || tot["pending"] != 0 || tot["settled"] != 0 {
		t.Errorf("after the repeats: complete=%v totals=%v, want complete with %d cancelled", st["complete"], tot, hundredK)
	}
	if n := b.count(t, `status = 'cancelled' AND addr_ciphertext IS NULL AND locked_by IS NULL`); n != hundredK {
		t.Errorf("%d of %d rows are cancelled and purged", n, hundredK)
	}
}

// THE PAIRED CONTROL of the test above: the algorithm that ran before ADR-0025, replayed under the same slowness and a request deadline, keeps NOTHING.
// It runs the old CancelJob's statements in the old shape: a transaction that locks the job row, sets cancelled_at and sweeps every unclaimed row with ONE
// UPDATE, committing at the end. The deadline (3 s, far less than the ten seconds of sleep the statement needs) cancels the statement; the rollback takes the
// whole transaction, cancelled_at included. If this control ever passed its assertions with the store's own CancelJob in its place, the slow-stack test
// would be vacuous; with the old shape it cannot be, because the first thing it asserts (progress after a call) is false here.
func TestPGCancel_Control_TheSingleStatementSweepLosesEverythingWhenTheRequestTimesOut(t *testing.T) {
	b := newBulkCancelEnv(t, hundredK)
	installSlowSweep(t, b.pg)

	legacy := func(ctx context.Context) error {
		tx, err := b.pg.Pool().Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(context.Background()) //nolint:errcheck // after a cancelled statement the connection may already be gone
		if _, err := tx.Exec(ctx, `SELECT cancelled_at IS NOT NULL FROM verify.jobs WHERE id = $1 FOR UPDATE`, b.jobID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE verify.jobs SET cancelled_at = now() WHERE id = $1`, b.jobID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE verify.work_items SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL, locked_by = NULL, locked_at = NULL, last_reason = 'cancelled_by_caller'
			 WHERE job_id = $1 AND status IN ('ready', 'waiting_retry')`, b.jobID); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}

	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	start := time.Now()
	err := legacy(ctx)
	took := time.Since(start)
	t.Logf("CONTROL (the old single-statement sweep, 3s request deadline): err=%v after %s; cancelled rows %d, cancelled_at set: %v",
		err != nil, took.Round(time.Millisecond), b.count(t, `status = 'cancelled'`), b.cancelledAtSet(t))
	if err == nil || ctx.Err() == nil {
		t.Fatalf("the old sweep finished inside a 3 s deadline (err %v, deadline passed: %v): the slow stack is not slow, so the slow-stack test proves nothing", err, ctx.Err() != nil)
	}
	if took < 2*time.Second {
		t.Fatalf("the old sweep failed after %s, before the deadline: it did not fail because of the deadline", took)
	}
	if n := b.count(t, `status = 'cancelled'`); n != 0 {
		t.Errorf("%d rows are cancelled after the old sweep was cut off: the rollback should have taken them all", n)
	}
	if b.cancelledAtSet(t) {
		t.Error("jobs.cancelled_at survived the rollback")
	}
	if n := b.count(t, `status = 'ready' AND addr_ciphertext IS NOT NULL`); n != hundredK {
		t.Errorf("%d of %d rows are untouched after the rollback", n, hundredK)
	}

	// And the store's own CancelJob, on the same database under the same slowness and a deadline shorter than the old sweep needs, keeps what it did.
	b.pg.SetCancelSweep(2*time.Second, 1000)
	code, _, _ := b.cancel(1500 * time.Millisecond)
	kept := b.count(t, `status = 'cancelled'`)
	t.Logf("CONTROL, the store's CancelJob on the same job: HTTP %d, cancelled rows kept %d, cancelled_at set: %v", code, kept, b.cancelledAtSet(t))
	if kept == 0 || !b.cancelledAtSet(t) {
		t.Errorf("the bounded sweep kept %d rows (cancelled_at set: %v) under the deadline that wiped the old one out", kept, b.cancelledAtSet(t))
	}
}

func (b *bulkCancelEnv) cancelledAtSet(t *testing.T) bool {
	t.Helper()
	var set bool
	if err := b.pg.Pool().QueryRow(context.Background(), `SELECT cancelled_at IS NOT NULL FROM verify.jobs WHERE id = $1`, b.jobID).Scan(&set); err != nil {
		t.Fatalf("read cancelled_at: %v", err)
	}
	return set
}
