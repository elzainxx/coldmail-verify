package api

// Cancelling a 100,000-row job in THE SHAPE OF THE REAL STACK, over real Postgres (Phase 8 chunk A1, round 3; ADR-0025, "the numbers").
//
// WHAT ROUND 3 FOUND. With the claim fixed, the platform's end-to-end proof passed but only just: the cancel step took 52 s of which ONE call to POST /v1/jobs/{id}/cancel
// lasted 45 s (the module's sweep budget is 8 s), the sweep ran at about 2,400 rows a second where the CI test of cancel_bulk_pg_test.go does 40,000, and the platform's
// per-attempt timeout was only just above the call. The CI test was too clean: an idle database, a job built by direct SQL, nothing else running. The real stack has
//
//   - a job created through the REAL keyed bulk path (POST /v1/verify/bulk with an Idempotency-Key: the front door, the sealing of 100,000 addresses, one transaction
//     of RecordKeyedJob), whose rows were written seconds earlier and have neither statistics nor hint bits;
//   - autovacuum running (it is left ON here, and nothing calls ANALYZE);
//   - a REAL drainer, claiming with the production batch of 10 and checking each item (here a fixture that takes 20 ms), so rows are leased, settled and gated while the
//     sweep runs;
//   - the platform reading GET /v1/jobs/{id} every second for the whole life of the job, each read a join over the job's 100,000 rows;
//   - the platform repeating the cancel at every tick (200 ms) until the job is complete, with a client timeout (45 s here).
//
// This test builds all of it and logs every duration, so the next runner run names where the time goes; its assertions are the targets: ONE call answers within its budget
// plus one chunk (12 s), and the job is `cancelled` and COMPLETE within 25 s of the first call. The line the store writes for every call (cancel: job=... mark_ms=...
// sweep_ms=... snapshot_ms=... pool=...) is printed with the numbers, so a slow run reads straight from the log.
//
// WHAT THIS DOES NOT PROVE. That the numbers on the platform's runner follow: a CI database on a free runner is not that stack. It proves the shape holds when everything
// the real stack does at once is done at once, and it makes the rest a reading of logged numbers rather than a guess.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/queue"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/testpg"
)

const (
	// realShapeTimeout is the client timeout of the cancel call in the real stack (the platform's per-attempt floor).
	realShapeTimeout = 45 * time.Second
	// realShapeBound is the target: the job is cancelled and complete within this of the first cancel call.
	realShapeBound = 25 * time.Second
	// realShapeTick is how often the platform repeats the cancel (PLATFORM_JOB_TICK_MS in its harness).
	realShapeTick = 200 * time.Millisecond
)

// paceComputer is a verifier that takes `delay` per item and settles it valid, so the drainer is busy for the whole life of the job as the real one is.
type paceComputer struct {
	pgSettleComputer
	delay time.Duration
}

func (c paceComputer) ComputeForQueue(ctx context.Context, raw string, def *policy.Definition, jobID string) (orchestrator.QueueOutcome, error) {
	select {
	case <-time.After(c.delay):
	case <-ctx.Done():
	}
	return c.pgSettleComputer.ComputeForQueue(ctx, raw, def, jobID)
}

func realShapeBody(n int) string {
	var b strings.Builder
	b.Grow(n * 40)
	b.WriteString(`{"caller_ref":"real-shape","addresses":[`)
	for i := 0; i < n; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `"u%d@d%d.example.com"`, i, i%5000)
	}
	b.WriteString(`]}`)
	return b.String()
}

func TestPGCancel_TheRealShape_AKeyedBulkJobWithADrainerAndAPoller_IsCancelledAndCompleteInTime(t *testing.T) {
	lines := captureCancelLog(t)
	ctx := context.Background()
	b := &bulkCancelEnv{}
	{
		dsn := testpg.Scratch(t, 0) // autovacuum is left at its default (ON) and nothing analyses the tables
		pg, err := store.OpenPG(ctx, dsn)
		if err != nil {
			t.Fatalf("OpenPG(scratch): %v", err)
		}
		t.Cleanup(pg.Close)
		const owner = "0b0f4f2a-6d3c-4c53-9f3b-1b6a2c9d7e88"
		b.pg = pg
		b.bearer = "real-shape-" + time.Now().UTC().Format("150405.000000000")
		seedTenantKey(t, pg, b.bearer, "caller_real_shape", owner)
	}
	srv, cipher := tenancyServer(t, b.pg, time.Now().UTC())
	b.srv = srv

	// (1) THE JOB, through the real keyed bulk path.
	body := realShapeBody(hundredK)
	req := httptest.NewRequest(http.MethodPost, "/v1/verify/bulk", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+b.bearer)
	req.Header.Set("Idempotency-Key", "real-shape-"+time.Now().UTC().Format("150405.000000000"))
	rec := httptest.NewRecorder()
	submitted := time.Now()
	srv.Handler().ServeHTTP(rec, req)
	submitTook := time.Since(submitted)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", rec.Code, truncate(rec.Body.String(), 300))
	}
	b.jobID, _ = jsonMap(t, rec.Body.Bytes())["job_id"].(string)
	if b.jobID == "" {
		t.Fatalf("submit: no job_id in %s", truncate(rec.Body.String(), 300))
	}
	t.Logf("REAL SHAPE: a job of %d rows submitted through POST /v1/verify/bulk (keyed) in %s", hundredK, submitTook.Round(time.Millisecond))

	// (2) THE DRAINER, with the production batch of 10 and a verifier that takes 20 ms an item; and (3) THE POLLER, once a second.
	dr, err := queue.NewDrainer(queue.Deps{
		Store: b.pg, Compute: paceComputer{pgSettleComputer: pgSettleComputer{now: time.Now().UTC()}, delay: 20 * time.Millisecond}, Policy: fixedPolicy{}, Cipher: cipher,
		Backoff: queue.Backoff{Base: time.Minute, Factor: 2, Cap: time.Hour, RateWait: time.Second},
		Now:     time.Now, WorkerID: "real-shape-drainer", LeaseTTL: 65 * time.Second, MaxSMTPDeadline: 60 * time.Second,
		MaxAttempts: 3, MaxRetryAge: time.Hour, BatchSize: 10, IdlePoll: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("drainer: %v", err)
	}
	bg, stopBG := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); dr.Run(bg) }()
	var pollMu sync.Mutex
	var pollTimes []time.Duration
	var pollBad []string
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-bg.Done():
				return
			case <-tick.C:
			}
			preq := httptest.NewRequest(http.MethodGet, "/v1/jobs/"+b.jobID, nil)
			preq.Header.Set("Authorization", "Bearer "+b.bearer)
			prec := httptest.NewRecorder()
			started := time.Now()
			srv.Handler().ServeHTTP(prec, preq)
			took := time.Since(started)
			pollMu.Lock()
			pollTimes = append(pollTimes, took)
			if prec.Code != http.StatusOK {
				pollBad = append(pollBad, fmt.Sprintf("HTTP %d after %s", prec.Code, took))
			}
			pollMu.Unlock()
		}
	}()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			stopBG()
			wg.Wait()
		}
	}
	defer stop()

	// The cancel arrives after the drainer has settled some rows, as it does in the platform's run (it saw 140).
	deadline := time.Now().Add(90 * time.Second)
	for b.count(t, `status = 'settled'`) < 100 {
		if time.Now().After(deadline) {
			t.Fatalf("the drainer settled only %d row(s) in 90s", b.count(t, `status = 'settled'`))
		}
		time.Sleep(200 * time.Millisecond)
	}
	var lastAnalyze, lastAutoanalyze, modSince any
	_ = b.pg.Pool().QueryRow(ctx, `SELECT last_analyze, last_autoanalyze, n_mod_since_analyze FROM pg_stat_user_tables WHERE schemaname = 'verify' AND relname = 'work_items'`).
		Scan(&lastAnalyze, &lastAutoanalyze, &modSince)
	t.Logf("REAL SHAPE: at the cancel, %d row(s) settled, %d in flight; work_items last_analyze=%v last_autoanalyze=%v n_mod_since_analyze=%v (autovacuum on, nothing analysed by hand)",
		b.count(t, `status = 'settled'`), b.count(t, `status = 'in_flight'`), lastAnalyze, lastAutoanalyze, modSince)

	// (4) THE CANCEL, through the handler with the platform's client timeout, repeated at its tick until the job is complete.
	began := time.Now()
	var callTimes []time.Duration
	var complete bool
	var final map[string]any
	for calls := 1; ; calls++ {
		if time.Since(began) > 60*time.Second {
			t.Fatalf("the job is not complete 60s after the first cancel call (%d call(s))", calls-1)
		}
		code, resp, took := b.cancel(realShapeTimeout)
		callTimes = append(callTimes, took)
		t.Logf("REAL SHAPE cancel call %d: HTTP %d outcome %v took %s remaining %v complete %v (%.1fs since the first call)",
			calls, code, resp["cancel_outcome"], took.Round(time.Millisecond), resp["remaining"], resp["complete"], time.Since(began).Seconds())
		if code != http.StatusOK {
			t.Fatalf("cancel call %d: HTTP %d %v", calls, code, resp)
		}
		if took >= answerBound {
			t.Errorf("cancel call %d took %s: one call must answer within its budget plus one chunk (under %s)", calls, took, answerBound)
		}
		if complete, _ = resp["complete"].(bool); complete {
			final = resp
			break
		}
		time.Sleep(realShapeTick)
	}
	total := time.Since(began)
	t.Logf("REAL SHAPE: cancelled and COMPLETE %s after the first call (target %s); %d call(s): %s", total.Round(time.Millisecond), realShapeBound, len(callTimes), durationsSummary(callTimes))
	if total >= realShapeBound {
		t.Errorf("the job was complete %s after the first cancel call, want under %s", total, realShapeBound)
	}
	if final["cancel_requested"] != true {
		t.Errorf("cancel_requested = %v on the final answer", final["cancel_requested"])
	}

	// (5) THE LISTING, walked as the platform walks it (pages of 1,000), with the poller and the drainer still running.
	seen := make([]bool, hundredK)
	var pageTimes []time.Duration
	cursor, rows := "", 0
	for page := 0; page <= 200; page++ {
		path := "/v1/jobs/" + b.jobID + "/results?limit=1000"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		started := time.Now()
		prec := getAs(t, srv, b.bearer, path)
		pageTimes = append(pageTimes, time.Since(started))
		if prec.Code != http.StatusOK {
			t.Fatalf("results page %d: %d", page, prec.Code)
		}
		var pg struct {
			Results []struct {
				Ordinal int `json:"ordinal"`
			} `json:"results"`
			NextCursor string `json:"next_cursor"`
		}
		if err := json.Unmarshal(prec.Body.Bytes(), &pg); err != nil {
			t.Fatalf("results page %d: %v", page, err)
		}
		for _, r := range pg.Results {
			if r.Ordinal < 0 || r.Ordinal >= hundredK || seen[r.Ordinal] {
				t.Fatalf("results page %d: ordinal %d out of range or served twice", page, r.Ordinal)
			}
			seen[r.Ordinal] = true
			rows++
		}
		if pg.NextCursor == "" {
			break
		}
		cursor = pg.NextCursor
	}
	t.Logf("REAL SHAPE: results walk of %d row(s) in %d page(s): %s", rows, len(pageTimes), durationsSummary(pageTimes))
	if rows != hundredK {
		t.Errorf("the listing served %d row(s), want %d", rows, hundredK)
	}

	stop()
	pollMu.Lock()
	t.Logf("REAL SHAPE: %d status poll(s) during the run: %s", len(pollTimes), durationsSummary(pollTimes))
	if len(pollBad) != 0 {
		t.Errorf("status polls that were not 200: %v", pollBad)
	}
	pollMu.Unlock()

	// Where the time went, as the store told it (one line per call: mark, lock, sweep, chunks, slowest chunk, answer's read, the pool).
	for _, l := range lines() {
		t.Log(l)
	}

	// THE END STATE: every row is final and accounted for, nothing is left in the queue.
	settled, cancelled := b.count(t, `status IN ('settled', 'dead')`), b.count(t, `status = 'cancelled'`)
	if settled+cancelled != hundredK || b.count(t, `status IN ('ready', 'waiting_retry', 'in_flight')`) != 0 {
		t.Errorf("settled %d + cancelled %d != %d, or rows are still queued", settled, cancelled, hundredK)
	}
	if n := b.count(t, `status = 'cancelled' AND (addr_ciphertext IS NOT NULL OR locked_by IS NOT NULL)`); n != 0 {
		t.Errorf("%d cancelled row(s) still hold plaintext or a lease", n)
	}
	st, tot := statusOf(t, srv, b.bearer, b.jobID)
	if st["complete"] != true || tot["submitted"] != hundredK || tot["pending"] != 0 || tot["settled"]+tot["cancelled"] != hundredK {
		t.Errorf("final status: complete=%v totals=%v", st["complete"], tot)
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}
