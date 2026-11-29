package api

// Cancelling a bulk job: POST /v1/jobs/{id}/cancel (owner ruling C2; migration 0020; ADR-0023; Docs/api-contract.md "Cancelling a job").
//
// This file holds what runs everywhere, on the in-memory store, through the real handlers and the real queue code, and the STORE-LEVEL SUITE that the
// Postgres tests (cancel_pg_test.go) re-run over a real database, so the two stores are held to one set of assertions:
//
//   - the totals arithmetic (submitted = settled + cancelled + pending; a complete job: submitted = settled + cancelled) and the listing, row by row;
//   - idempotency (a repeat is a 200 no-op; a cancel of a finished job says so and writes nothing) and tenancy (another caller's job is the same 404 as an
//     absent one, and is left untouched);
//   - the result element of a cancelled row (the Door-1 keys, status cancelled, no verdict, no address);
//   - nothing resurrects a cancelled item: the claim never leases it, a requeue or a lease reclaim of an item of a cancelled job ends it cancelled, a
//     holder of a stale lease cannot settle it, and the drainer's gate stops a leased item whose probe has not begun;
//   - the existing response shapes are unchanged apart from the additions.
//
// Every property has its PAIRED CONTROL in the same test: the same sequence on a job that is NOT cancelled, ending the other way.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/idgen"
	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/queue"
	"github.com/coldmail-verify/control-plane/internal/store"
)

// ── helpers ──────────────────────────────────────────────────────────────────────────────────────────────────────────────────

// doAs performs an authenticated request with any method and returns the recorder.
func doAs(t *testing.T, srv *Server, method, bearer, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func cancelAs(t *testing.T, srv *Server, bearer, jobID string) *httptest.ResponseRecorder {
	t.Helper()
	return doAs(t, srv, http.MethodPost, bearer, "/v1/jobs/"+jobID+"/cancel")
}

// mustCancel is cancelRaw without the cancel route's own `remaining` key (ADR-0025): the answer is the job's status plus cancel_outcome, and most of the
// assertions in this package compare it, key for key, with a status read. The key is checked to be present and a non-negative number before it is dropped;
// the tests that care about its value use cancelRaw.
func mustCancel(t *testing.T, srv *Server, bearer, jobID, wantOutcome string) map[string]any {
	t.Helper()
	body := cancelRaw(t, srv, bearer, jobID, wantOutcome)
	if n, ok := body["remaining"].(float64); !ok || n < 0 {
		t.Fatalf("the cancel answer has no non-negative `remaining`: %v", body["remaining"])
	}
	delete(body, "remaining")
	return body
}

// cancelRaw is POST /v1/jobs/{id}/cancel as a 200 with the outcome asserted, and the WHOLE answer returned (`remaining` included).
func cancelRaw(t *testing.T, srv *Server, bearer, jobID, wantOutcome string) map[string]any {
	t.Helper()
	rec := cancelAs(t, srv, bearer, jobID)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel: want 200, got %d: %s", rec.Code, rec.Body.String())
	}
	body := jsonMap(t, rec.Body.Bytes())
	if body["cancel_outcome"] != wantOutcome {
		t.Fatalf("cancel_outcome = %v, want %s (%s)", body["cancel_outcome"], wantOutcome, rec.Body.String())
	}
	return body
}

// statusOf reads GET /v1/jobs/{id} and returns the body and the totals as numbers.
func statusOf(t *testing.T, srv *Server, bearer, jobID string) (map[string]any, map[string]int) {
	t.Helper()
	rec := getAs(t, srv, bearer, "/v1/jobs/"+jobID)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: %d %s", rec.Code, rec.Body.String())
	}
	body := jsonMap(t, rec.Body.Bytes())
	return body, totalsOfBody(t, body)
}

func totalsOfBody(t *testing.T, body map[string]any) map[string]int {
	t.Helper()
	raw, ok := body["totals"].(map[string]any)
	if !ok {
		t.Fatalf("no totals object: %v", body)
	}
	out := map[string]int{}
	for _, k := range []string{"submitted", "settled", "pending", "duplicates", "malformed", "cancelled"} {
		v, ok := raw[k].(float64)
		if !ok {
			t.Fatalf("totals.%s is missing or not a number: %v", k, raw)
		}
		out[k] = int(v)
	}
	return out
}

// arithmeticProblems states the contract's identities over a status body: the totals, the counts block and the two agreeing, and the by_status sum.
func arithmeticProblems(body map[string]any) []string {
	var p []string
	tot, _ := body["totals"].(map[string]any)
	cnt, _ := body["counts"].(map[string]any)
	n := func(m map[string]any, k string) int { f, _ := m[k].(float64); return int(f) }
	if n(tot, "submitted") != n(tot, "settled")+n(tot, "cancelled")+n(tot, "pending") {
		p = append(p, fmt.Sprintf("totals: submitted %d != settled %d + cancelled %d + pending %d", n(tot, "submitted"), n(tot, "settled"), n(tot, "cancelled"), n(tot, "pending")))
	}
	if n(cnt, "total") != n(cnt, "settled")+n(cnt, "cancelled")+n(cnt, "pending") {
		p = append(p, fmt.Sprintf("counts: total %d != settled %d + cancelled %d + pending %d", n(cnt, "total"), n(cnt, "settled"), n(cnt, "cancelled"), n(cnt, "pending")))
	}
	for _, k := range []string{"settled", "pending", "cancelled"} {
		if n(tot, k) != n(cnt, k) {
			p = append(p, fmt.Sprintf("totals.%s %d != counts.%s %d", k, n(tot, k), k, n(cnt, k)))
		}
	}
	if n(tot, "submitted") != n(cnt, "total") {
		p = append(p, fmt.Sprintf("totals.submitted %d != counts.total %d", n(tot, "submitted"), n(cnt, "total")))
	}
	by, _ := tot["by_status"].(map[string]any)
	sum := 0
	for _, v := range by {
		f, _ := v.(float64)
		sum += int(f)
	}
	if sum != n(tot, "settled") {
		p = append(p, fmt.Sprintf("sum(by_status) %d != settled %d", sum, n(tot, "settled")))
	}
	if complete, _ := body["complete"].(bool); complete {
		if n(tot, "pending") != 0 {
			p = append(p, fmt.Sprintf("a complete job has pending %d", n(tot, "pending")))
		}
		if n(tot, "submitted") != n(tot, "settled")+n(tot, "cancelled") {
			p = append(p, fmt.Sprintf("a complete job: submitted %d != settled %d + cancelled %d", n(tot, "submitted"), n(tot, "settled"), n(tot, "cancelled")))
		}
	}
	return p
}

// countingComputer settles every check as pgSettleComputer does and records the addresses it was asked to check, in order.
type countingComputer struct {
	pgSettleComputer
	mu       sync.Mutex
	computed []string
	// onCall, when set, runs INSIDE the n-th ComputeForQueue call (1-based), i.e. while that item's probe is "in flight".
	onCall   func(n int)
	callsSeq int
}

func (c *countingComputer) ComputeForQueue(ctx context.Context, raw string, def *policy.Definition, jobID string) (orchestrator.QueueOutcome, error) {
	c.mu.Lock()
	c.computed = append(c.computed, raw)
	c.callsSeq++
	n, hook := c.callsSeq, c.onCall
	c.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return c.pgSettleComputer.ComputeForQueue(ctx, raw, def, jobID)
}

func (c *countingComputer) calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.computed...)
}

// tickDrainer runs ONE drainer tick over st (it leases up to batch items and drains them one after another).
func tickDrainer(t *testing.T, st store.Store, cipher *queue.AddrCipher, comp queue.Computer, batch int, now func() time.Time) bool {
	t.Helper()
	dr, err := queue.NewDrainer(queue.Deps{
		Store: st, Compute: comp, Policy: fixedPolicy{}, Cipher: cipher,
		Backoff:  queue.Backoff{Base: time.Minute, Factor: 2, Cap: time.Hour, RateWait: time.Second},
		Now:      now,
		WorkerID: "cancel-suite-drainer", LeaseTTL: time.Minute, MaxSMTPDeadline: 10 * time.Second,
		MaxAttempts: 3, MaxRetryAge: time.Hour, BatchSize: batch, ReclaimEvery: time.Hour,
	})
	if err != nil {
		t.Fatalf("drainer: %v", err)
	}
	return dr.TickOnce(context.Background())
}

// cancelBody is a job of 10 rows: 8 distinct addresses (a0..a7), row 8 a duplicate of a1 (it shares a1's check) and row 9 a malformed address.
func cancelBody() string {
	var rows []string
	for i := 0; i < 8; i++ {
		rows = append(rows, fmt.Sprintf(`{"item_id":"r%d","address":"a%d@acmecorp.com"}`, i, i))
	}
	rows = append(rows, `{"item_id":"r8","address":"A1@AcmeCorp.com"}`, `{"item_id":"r9","address":"not an address"}`)
	return `{"caller_ref":"platform-cancel-1","items":[` + strings.Join(rows, ",") + `]}`
}

// ── the arithmetic, the listing, idempotency, tenancy ───────────────────────────────────────────────────────────────────────

// addrsOf decrypts the plaintext of leased items with the cipher the enqueuer sealed them under, to learn WHICH address each lease is: the order the
// queue leases items in is not the submission order (UUIDv7 ids minted inside one millisecond are in random order), so a test must learn it, not assume it.
func addrsOf(t *testing.T, cipher *queue.AddrCipher, items []store.WorkItemRow) []string {
	t.Helper()
	out := make([]string, len(items))
	for i, it := range items {
		a, err := cipher.Open(it.AddrCiphertext, []byte(it.ID))
		if err != nil {
			t.Fatalf("opening a leased item's address: %v", err)
		}
		out[i] = a
	}
	return out
}

// cancelRows is how many INPUT ROWS the addresses answer in cancelBody(): one each, and a1 answers two (row 8 repeats it and shares its check).
func cancelRows(addrs []string) int {
	n := len(addrs)
	for _, a := range addrs {
		if a == "a1@acmecorp.com" {
			n++
		}
	}
	return n
}

// A job with some rows settled, some leased (in flight) and the rest waiting is cancelled: the waiting rows become cancelled, the leased ones finish and
// settle, nothing more is ever checked, and at every moment submitted = settled + cancelled + pending. The listing serves every row once, in order, the
// cancelled ones with no verdict. The PAIRED CONTROL is the same job never cancelled: every row settles and cancelled stays 0.
func TestCancel_TotalsArithmetic_TheListing_AndNothingIsCheckedAfterwards(t *testing.T) {
	srv, _, cipher, st := idsServer(t, nil)
	acc := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))
	jobID := acc["job_id"].(string)
	comp := &countingComputer{pgSettleComputer: pgSettleComputer{now: idsNow}}
	now := func() time.Time { return idsNow }

	// Three checks run, through the real drainer.
	if !tickDrainer(t, st, cipher, comp, 3, now) {
		t.Fatal("the drainer found no work")
	}
	processed := comp.calls()
	// Two more are LEASED to a worker and not finished: in flight when the cancel arrives.
	leased, err := st.DequeueReady(context.Background(), "node-worker", 2, idsNow)
	if err != nil || len(leased) != 2 {
		t.Fatalf("leasing two in-flight items: %v / %d item(s)", err, len(leased))
	}
	inFlight := addrsOf(t, cipher, leased)
	var unclaimed []string
	seen := map[string]bool{}
	for _, a := range append(append([]string(nil), processed...), inFlight...) {
		seen[a] = true
	}
	for i := 0; i < 8; i++ {
		if a := fmt.Sprintf("a%d@acmecorp.com", i); !seen[a] {
			unclaimed = append(unclaimed, a)
		}
	}
	if len(processed) != 3 || len(unclaimed) != 3 {
		t.Fatalf("fixture: processed %v, in flight %v, unclaimed %v", processed, inFlight, unclaimed)
	}
	// Rows: 0..7 are a0..a7, row 8 repeats a1 (it shares a1's check, so it is settled / pending / cancelled with it), row 9 is malformed (settled from the
	// start). The expectations are in ROWS and are computed from which addresses landed where.
	wantSettled, wantPending, wantCancelled := cancelRows(processed)+1, cancelRows(inFlight), cancelRows(unclaimed)

	before, _ := statusOf(t, srv, "bulk-key", jobID)
	if before["cancel_requested"] != false {
		t.Fatalf("a job never cancelled reports cancel_requested=%v", before["cancel_requested"])
	}
	body := mustCancel(t, srv, "bulk-key", jobID, "cancelled")
	if p := arithmeticProblems(body); len(p) != 0 {
		t.Fatalf("right after the cancel: %v", p)
	}
	tot := totalsOfBody(t, body)
	if tot["submitted"] != 10 || tot["settled"] != wantSettled || tot["cancelled"] != wantCancelled || tot["pending"] != wantPending {
		t.Fatalf("totals after the cancel = %v, want submitted 10 settled %d cancelled %d pending %d", tot, wantSettled, wantCancelled, wantPending)
	}
	if body["complete"] != false || body["cancel_requested"] != true {
		t.Fatalf("with two items still in flight the job is not complete, and cancel was requested: complete=%v cancel_requested=%v", body["complete"], body["cancel_requested"])
	}

	// Nothing more is checked: the drainer finds nothing to lease (the two in flight belong to node-worker; the rest are cancelled).
	if tickDrainer(t, st, cipher, comp, 10, now) {
		t.Error("the drainer leased something after the cancel: a cancelled item was handed out")
	}
	if got := comp.calls(); len(got) != 3 {
		t.Errorf("checks run = %v, want exactly the 3 that ran before the cancel", got)
	}

	// The two in-flight items FINISH and settle normally (their results are reported once, as ever).
	for _, it := range leased {
		out, _ := pgSettleComputer{now: idsNow}.ComputeForQueue(context.Background(), "", nil, "")
		if err := st.SettleWorkItem(context.Background(), it.ID, "node-worker", "settled", out.Row, nil, store.WorkItemAttemptRow{}, nil); err != nil {
			t.Fatalf("an in-flight item must settle after the cancel: %v", err)
		}
	}
	done, doneTot := statusOf(t, srv, "bulk-key", jobID)
	if done["complete"] != true || doneTot["pending"] != 0 || doneTot["settled"] != wantSettled+wantPending || doneTot["cancelled"] != wantCancelled || doneTot["submitted"] != 10 {
		t.Fatalf("after the in-flight items settled: complete=%v totals=%v, want complete, settled %d cancelled %d pending 0 submitted 10", done["complete"], doneTot, wantSettled+wantPending, wantCancelled)
	}
	if p := arithmeticProblems(done); len(p) != 0 {
		t.Fatalf("complete: %v", p)
	}

	// THE LISTING: every row once, in ordinal order; the cancelled rows are exactly the rows of the unclaimed addresses and carry no verdict.
	cancelledOrdinals := map[int]bool{}
	for _, a := range unclaimed {
		var n int
		if _, err := fmt.Sscanf(a, "a%d@", &n); err != nil {
			t.Fatalf("fixture address %q: %v", a, err)
		}
		cancelledOrdinals[n] = true
		if a == "a1@acmecorp.com" {
			cancelledOrdinals[8] = true
		}
	}
	for _, limit := range []int{1, 3, 4, 100} {
		rows := walkResults(t, srv, "bulk-key", jobID, limit)
		if len(rows) != 10 {
			t.Fatalf("limit %d: %d element(s), want 10 (a complete listing holds every row)", limit, len(rows))
		}
		nCancelled, nVerdict := 0, 0
		for i, r := range rows {
			if ordinalOf(t, r) != i {
				t.Fatalf("limit %d: element %d has ordinal %v", limit, i, r["ordinal"])
			}
			if got := r["status"] == "cancelled"; got != cancelledOrdinals[i] {
				t.Errorf("limit %d: row %d cancelled=%v, want %v (only the unclaimed addresses' rows are cancelled)", limit, i, got, cancelledOrdinals[i])
			}
			if r["status"] == "cancelled" {
				nCancelled++
			} else {
				nVerdict++
			}
		}
		if nCancelled != doneTot["cancelled"] || nVerdict != doneTot["settled"] {
			t.Errorf("limit %d: the listing holds %d cancelled and %d verdict row(s); totals say %d / %d", limit, nCancelled, nVerdict, doneTot["cancelled"], doneTot["settled"])
		}
	}

	// A second cancel of the (now complete) job changes nothing and says it was already cancelled.
	again := mustCancel(t, srv, "bulk-key", jobID, "already_cancelled")
	delete(again, "cancel_outcome")
	if string(mustJSON(t, again)) != string(mustJSON(t, done)) {
		t.Errorf("a repeated cancel changed the job's state:\nfirst : %s\nrepeat: %s", mustJSON(t, done), mustJSON(t, again))
	}

	// PAIRED CONTROL: the same job NEVER cancelled ends with every row settled, cancelled 0.
	ctlAcc := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))
	ctlID := ctlAcc["job_id"].(string)
	ctl := &countingComputer{pgSettleComputer: pgSettleComputer{now: idsNow}}
	for i := 0; i < 5 && tickDrainer(t, st, cipher, ctl, 3, now); i++ {
	}
	cs, ctlTot := statusOf(t, srv, "bulk-key", ctlID)
	if cs["complete"] != true || ctlTot["settled"] != 10 || ctlTot["cancelled"] != 0 || ctlTot["pending"] != 0 || cs["cancel_requested"] != false {
		t.Fatalf("control: an uncancelled job must end with every row settled: complete=%v totals=%v", cs["complete"], ctlTot)
	}
	if got := len(ctl.calls()); got != 8 {
		t.Errorf("control: %d checks run, want 8 (one per distinct address)", got)
	}
}

// The element of a cancelled row: every Door-1 key (so a consumer that parses a verdict parses it), status and reason of its own, confidence 0, the neutral
// recommendation, no address anywhere, the work item's own domain and policy. Its key set equals that of a settled element, so an old client keeps working.
func TestCancel_TheResultElementOfACancelledRow(t *testing.T) {
	srv, _, cipher, st := idsServer(t, nil)
	acc := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))
	jobID := acc["job_id"].(string)
	comp := &countingComputer{pgSettleComputer: pgSettleComputer{now: idsNow}}
	tickDrainer(t, st, cipher, comp, 2, func() time.Time { return idsNow }) // two checks settle; which two is the queue's order, not ours
	mustCancel(t, srv, "bulk-key", jobID, "cancelled")

	rows := walkResults(t, srv, "bulk-key", jobID, 100)
	if len(rows) != 10 {
		t.Fatalf("%d element(s), want 10 (every row is final once the job is cancelled with nothing in flight)", len(rows))
	}
	// One cancelled element and one settled (verdict) element, both WITHOUT duplicate_of so that their key sets are comparable.
	var settled, cancelled map[string]any
	for _, r := range rows {
		if _, isDup := r["duplicate_of"]; isDup {
			continue
		}
		if r["status"] == "cancelled" && cancelled == nil {
			cancelled = r
		}
		if r["status"] != "cancelled" && r["reason"] != "invalid_syntax" && settled == nil {
			settled = r
		}
	}
	if cancelled == nil || settled == nil {
		t.Fatalf("fixture: need a cancelled and a settled element, got %d rows", len(rows))
	}
	keys := func(m map[string]any) string {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		return strings.Join(ks, ",")
	}
	// Same keys as a settled element (both carry an item_id here), so a client coded to the verdict object sees the shape it knows.
	if keys(cancelled) != keys(settled) {
		t.Errorf("a cancelled element's keys differ from a settled one's:\ncancelled: %s\nsettled  : %s", keys(cancelled), keys(settled))
	}
	for _, k := range door1Keys {
		if _, ok := cancelled[k]; !ok {
			t.Errorf("the cancelled element lacks the Door-1 key %q", k)
		}
	}
	def, _ := policy.ColdEmailDefinition()
	meta, _ := cancelled["meta"].(map[string]any)
	switch {
	case cancelled["api_version"] != "v1", cancelled["status"] != "cancelled", cancelled["reason"] != "cancelled_by_caller":
		t.Errorf("api_version/status/reason = %v/%v/%v", cancelled["api_version"], cancelled["status"], cancelled["reason"])
	case cancelled["confidence"] != float64(0), cancelled["recommendation"] != "review":
		t.Errorf("confidence/recommendation = %v/%v, want 0/review", cancelled["confidence"], cancelled["recommendation"])
	case cancelled["email"] != "", cancelled["domain"] != "acmecorp.com":
		t.Errorf("email/domain = %q/%q, want blank/acmecorp.com (the work item's own domain; no plaintext survives a cancel)", cancelled["email"], cancelled["domain"])
	case cancelled["raw"] != nil:
		t.Errorf("raw = %v, want null (no engine was consulted)", cancelled["raw"])
	case meta["policy"] != def.Key || meta["policy_version"] != float64(def.Version) || meta["from_cache"] != false:
		t.Errorf("meta = %v, want the policy %s v%d and from_cache false", meta, def.Key, def.Version)
	}
	if f, _ := cancelled["flags"].(map[string]any); len(f) != 0 {
		t.Errorf("flags = %v, want {}", cancelled["flags"])
	}
	if s, _ := cancelled["signals"].(map[string]any); len(s) != 0 {
		t.Errorf("signals = %v, want {}", cancelled["signals"])
	}
	// No address, anywhere in the listing (Door 3): neither as submitted nor normalised.
	raw := string(mustJSON(t, rows))
	for i := 0; i < 8; i++ {
		if strings.Contains(strings.ToLower(raw), fmt.Sprintf("a%d@acmecorp.com", i)) {
			t.Errorf("the listing carries the address of row %d", i)
		}
	}
	// Row 8 repeats row 1 and shares its check, so it always has row 1's outcome (both settled, or both cancelled) and keeps its duplicate_of.
	if rows[8]["duplicate_of"] != float64(1) || rows[8]["status"] != rows[1]["status"] {
		t.Errorf("row 8 (a repeat of row 1) = %v, row 1 = %v: a repeat shares its first row's outcome and keeps duplicate_of 1", rows[8], rows[1])
	}
	// A duplicate of a CANCELLED row is cancelled with it: a job where the repeat shares a cancelled check.
	acc2 := mustAccept(t, postBulkAs(t, srv, "bulk-key", `{"items":[{"item_id":"x0","address":"dup@acmecorp.com"},{"item_id":"x1","address":"Dup@acmecorp.com"}]}`))
	id2 := acc2["job_id"].(string)
	mustCancel(t, srv, "bulk-key", id2, "cancelled")
	got := walkResults(t, srv, "bulk-key", id2, 100)
	if len(got) != 2 || got[0]["status"] != "cancelled" || got[1]["status"] != "cancelled" || got[1]["duplicate_of"] != float64(0) {
		t.Errorf("a repeated address whose one check was cancelled: both rows are cancelled, the second still saying duplicate_of 0: %v", got)
	}
	if _, tot := statusOf(t, srv, "bulk-key", id2); tot["cancelled"] != 2 || tot["submitted"] != 2 || tot["settled"] != 0 || tot["pending"] != 0 {
		t.Errorf("totals counts ROWS: both rows of the cancelled check are cancelled: %v", tot)
	}
	// CONTROL: an element of an uncancelled job has the verdict status words, never the cancelled ones.
	if settled["status"] == "cancelled" || settled["reason"] == "cancelled_by_caller" {
		t.Errorf("control: a settled element must carry a verdict, got %v/%v", settled["status"], settled["reason"])
	}
}

// Idempotency: a repeat is a 200 that changes nothing (the same state), and a cancel of a job that had already finished is a 200 that says so and writes
// NOTHING (the job is not marked cancelled, so GET still says cancel_requested=false).
func TestCancel_IsIdempotent_AndACancelOfAFinishedJobSaysSoAndWritesNothing(t *testing.T) {
	srv, _, cipher, st := idsServer(t, nil)
	now := func() time.Time { return idsNow }

	// (1) A repeat while items are still waiting.
	acc := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))
	jobID := acc["job_id"].(string)
	first := mustCancel(t, srv, "bulk-key", jobID, "cancelled")
	second := mustCancel(t, srv, "bulk-key", jobID, "already_cancelled")
	third := mustCancel(t, srv, "bulk-key", jobID, "already_cancelled")
	for _, b := range []map[string]any{first, second, third} {
		delete(b, "cancel_outcome")
	}
	if string(mustJSON(t, first)) != string(mustJSON(t, second)) || string(mustJSON(t, second)) != string(mustJSON(t, third)) {
		t.Errorf("repeated cancels must describe the same state:\n%s\n%s\n%s", mustJSON(t, first), mustJSON(t, second), mustJSON(t, third))
	}
	if first["complete"] != true || first["cancel_requested"] != true {
		t.Errorf("with nothing leased every row is final at once: complete=%v cancel_requested=%v", first["complete"], first["cancel_requested"])
	}

	// (2) A cancel of a job that finished by itself: already_complete, nothing written.
	acc2 := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))
	id2 := acc2["job_id"].(string)
	for i := 0; i < 5 && tickDrainer(t, st, cipher, &countingComputer{pgSettleComputer: pgSettleComputer{now: idsNow}}, 10, now); i++ {
	}
	finishedBefore, _ := statusOf(t, srv, "bulk-key", id2)
	if finishedBefore["complete"] != true {
		t.Fatalf("fixture: the job must be complete before the cancel: %v", finishedBefore)
	}
	body := mustCancel(t, srv, "bulk-key", id2, "already_complete")
	delete(body, "cancel_outcome")
	if body["cancel_requested"] != false {
		t.Errorf("a cancel of a finished job must not mark it cancelled: cancel_requested = %v", body["cancel_requested"])
	}
	finishedAfter, tot := statusOf(t, srv, "bulk-key", id2)
	if string(mustJSON(t, finishedBefore)) != string(mustJSON(t, finishedAfter)) || string(mustJSON(t, body)) != string(mustJSON(t, finishedAfter)) {
		t.Errorf("a cancel of a finished job changed something:\nbefore: %s\nanswer: %s\nafter : %s", mustJSON(t, finishedBefore), mustJSON(t, body), mustJSON(t, finishedAfter))
	}
	if tot["cancelled"] != 0 || tot["settled"] != 10 {
		t.Errorf("totals of the finished job = %v, want settled 10 cancelled 0", tot)
	}
	// And repeating it is the same no-op.
	mustCancel(t, srv, "bulk-key", id2, "already_complete")
}

// Tenancy: a job of another caller is indistinguishable from a missing one (the same 404, byte for byte but the request id), is left untouched, and a
// request without a valid per-caller key is a 401. Cancel is not blocked by kill-switch Rung 4 (it takes no work and produces no verdict).
func TestCancel_AnotherCallersJobIsTheSame404_AndIsLeftUntouched(t *testing.T) {
	srv, mem, _, _ := idsServer(t, nil)
	acc := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))
	jobID := acc["job_id"].(string)

	absent := cancelAs(t, srv, "bulk-key-b", "019fd000-0000-7000-8000-0000000000ff")
	foreign := cancelAs(t, srv, "bulk-key-b", jobID)
	requireEnvelope(t, absent, codeNotFound, http.StatusNotFound)
	requireEnvelope(t, foreign, codeNotFound, http.StatusNotFound)
	if string(normalizeErrRequestID(t, absent.Body.Bytes())) != string(normalizeErrRequestID(t, foreign.Body.Bytes())) {
		t.Errorf("another caller's job and an absent one must answer identically:\nabsent : %s\nforeign: %s", absent.Body.String(), foreign.Body.String())
	}
	// Untouched: the owner still sees nothing cancelled and every item still waiting.
	st, tot := statusOf(t, srv, "bulk-key", jobID)
	if st["cancel_requested"] != false || tot["cancelled"] != 0 || tot["pending"] != 9 {
		t.Errorf("another caller's cancel reached the job: cancel_requested=%v totals=%v", st["cancel_requested"], tot)
	}
	for _, w := range mem.WorkItemsForJob(jobID) {
		if w.Status != "ready" {
			t.Errorf("work item %s is %s after another caller's cancel, want ready", w.ID, w.Status)
		}
	}
	// CONTROL: the owner's own cancel works.
	mustCancel(t, srv, "bulk-key", jobID, "cancelled")

	requireEnvelope(t, cancelAs(t, srv, "", jobID), codeUnauthenticated, http.StatusUnauthorized)
	requireEnvelope(t, cancelAs(t, srv, "not-a-key", jobID), codeUnauthenticated, http.StatusUnauthorized)

	// Rung 4: the cancel is served at both sub-modes, and reports processing_paused as every job answer does.
	for _, mode := range []config.FrontDoorMode{config.FrontDoorDefer, config.FrontDoorReject} {
		acc := mustAccept(t, postBulkAs(t, srv, "bulk-key", `{"addresses":["p@acmecorp.com"]}`)) // accepted while serving
		srv.cfg.KillSwitch.FrontDoor = mode
		body := mustCancel(t, srv, "bulk-key", acc["job_id"].(string), "cancelled")
		if body["processing_paused"] != true {
			t.Errorf("rung 4 %s: processing_paused = %v, want true", mode, body["processing_paused"])
		}
		srv.cfg.KillSwitch.FrontDoor = config.FrontDoorServing
	}
}

// A server whose job store cannot cancel (a read-only fake) answers the route 503 `unavailable`, never an empty 200: it must not appear to cancel.
func TestCancel_AReadOnlyJobStoreIs503(t *testing.T) {
	jobs := &stagedJobs{rows: nil}
	srv := stagedResultsServer(t, jobs)
	rec := cancelAs(t, srv, "results-key", stagedJobID)
	requireEnvelope(t, rec, codeUnavailable, http.StatusServiceUnavailable)
}

// The existing response shapes are UNCHANGED apart from the additions: the status body's keys and values for a job never cancelled are exactly what they
// were plus {cancel_requested:false, counts.cancelled:0, totals.cancelled:0}; the results elements are the verdict object plus ordinal/item_id/duplicate_of.
func TestCancel_ExistingShapesAreUnchangedApartFromTheAdditions(t *testing.T) {
	srv, _, cipher, st := idsServer(t, nil)
	acc := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))
	jobID := acc["job_id"].(string)
	for i := 0; i < 5 && tickDrainer(t, st, cipher, &countingComputer{pgSettleComputer: pgSettleComputer{now: idsNow}}, 10, func() time.Time { return idsNow }); i++ {
	}
	body, _ := statusOf(t, srv, "bulk-key", jobID)

	// The additions, removed, leave exactly the document an old client was written against.
	if body["cancel_requested"] != false {
		t.Errorf("cancel_requested = %v", body["cancel_requested"])
	}
	delete(body, "cancel_requested")
	counts := body["counts"].(map[string]any)
	totals := body["totals"].(map[string]any)
	if counts["cancelled"] != float64(0) || totals["cancelled"] != float64(0) {
		t.Errorf("a job never cancelled has counts.cancelled / totals.cancelled = %v / %v, want 0 / 0", counts["cancelled"], totals["cancelled"])
	}
	delete(counts, "cancelled")
	delete(totals, "cancelled")
	keys := func(m map[string]any) string {
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		return strings.Join(ks, ",")
	}
	if got, want := keys(body), "caller_ref,complete,counts,job_id,processing_paused,status,totals"; got != want {
		t.Errorf("status keys = %s, want %s", got, want)
	}
	if got, want := keys(counts), "pending,settled,total"; got != want {
		t.Errorf("counts keys = %s, want %s", got, want)
	}
	if got, want := keys(totals), "by_status,duplicates,malformed,pending,settled,submitted"; got != want {
		t.Errorf("totals keys = %s, want %s", got, want)
	}
	if body["status"] != "complete" || body["complete"] != true || body["caller_ref"] != "platform-cancel-1" || body["processing_paused"] != false {
		t.Errorf("status values changed: %v", body)
	}
	if counts["total"] != float64(10) || counts["settled"] != float64(10) || counts["pending"] != float64(0) {
		t.Errorf("counts values changed: %v", counts)
	}
	if totals["submitted"] != float64(10) || totals["settled"] != float64(10) || totals["pending"] != float64(0) || totals["duplicates"] != float64(1) || totals["malformed"] != float64(1) {
		t.Errorf("totals values changed: %v", totals)
	}
	// Results: the Door-1 keys, byte for byte as before, plus ordinal and item_id (+ duplicate_of on the repeat).
	rows := walkResults(t, srv, "bulk-key", jobID, 100)
	want := append(append([]string(nil), door1Keys...), "ordinal", "item_id")
	sort.Strings(want)
	for i, r := range rows {
		w := want
		if i == 8 {
			w = append(append([]string(nil), want...), "duplicate_of")
			sort.Strings(w)
		}
		if got := keys(r); got != strings.Join(w, ",") {
			t.Errorf("result %d keys = %s, want %s", i, got, strings.Join(w, ","))
		}
		if r["status"] == "cancelled" {
			t.Errorf("result %d of a never-cancelled job is cancelled", i)
		}
	}
	// The 202 of the submit is the byte-for-byte shape pinned by TestBulkIdempotency_NoHeaderIsTodaysBehaviour_ByteForByte; its keys are unchanged here too.
	if got, want := keys(acc), "counts,job_id,malformed_rows,malformed_rows_truncated,processing_paused,status"; got != want {
		t.Errorf("202 keys = %s, want %s", got, want)
	}
}

// ── the store-level suite, over BOTH stores ─────────────────────────────────────────────────────────────────────────────────

// cancelEnv is what the suite needs of a store: a queue.Enqueuer to submit through, the job owner, a clock, and the stores' own Store interface.
type cancelEnv struct {
	st     store.Store
	enq    *queue.Enqueuer
	cipher *queue.AddrCipher
	owner  string
	now    func() time.Time
	// bound makes every later CancelJob call of the store sweep at most n unclaimed items and then answer (ADR-0025): the in-memory limit on MemStore, one chunk
	// of n rows with no time budget on Postgres. It is how the suite builds the state a bounded sweep leaves behind (a cancelled job that still holds
	// unclaimed rows) without depending on how fast a machine is.
	bound func(n int)
}

func (e cancelEnv) submit(t *testing.T, n int) (jobID string) {
	t.Helper()
	def, err := policy.ColdEmailDefinition()
	if err != nil {
		t.Fatalf("policy: %v", err)
	}
	tag := fmt.Sprintf("%d", e.now().UnixNano())
	addrs := make([]string, n)
	for i := range addrs {
		addrs[i] = fmt.Sprintf("s%d-%s@acmecorp.com", i, tag)
	}
	res, err := e.enq.SubmitBulk(context.Background(), addrs, def, "ref-suite", e.owner)
	if err != nil {
		t.Fatalf("SubmitBulk: %v", err)
	}
	return res.JobID
}

func (e cancelEnv) totals(t *testing.T, jobID string) store.JobTotals {
	t.Helper()
	snap, known, err := e.st.JobStatusSnapshot(context.Background(), jobID, e.owner)
	if err != nil || !known {
		t.Fatalf("snapshot: %v known=%v", err, known)
	}
	return snap.Totals
}

func (e cancelEnv) complete(t *testing.T, jobID string) bool {
	t.Helper()
	snap, _, err := e.st.JobStatusSnapshot(context.Background(), jobID, e.owner)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return snap.Complete
}

func (e cancelEnv) item(t *testing.T, id string) store.WorkItemRow {
	t.Helper()
	w, known, err := e.st.GetWorkItem(context.Background(), id)
	if err != nil || !known {
		t.Fatalf("GetWorkItem(%s): %v known=%v", id, err, known)
	}
	return w
}

func (e cancelEnv) cancel(t *testing.T, jobID string) string {
	t.Helper()
	out, known, err := e.st.CancelJob(context.Background(), jobID, e.owner)
	if err != nil || !known {
		t.Fatalf("CancelJob: %v known=%v", err, known)
	}
	return string(out)
}

// cancelStoreSuite is the set of assertions every store must meet. newEnv builds a fresh, empty environment per subtest.
func cancelStoreSuite(t *testing.T, newEnv func(t *testing.T) cancelEnv) {
	ctx := context.Background()
	attempt := store.WorkItemAttemptRow{}
	verdict := func(e cancelEnv) store.VerificationRow {
		out, _ := pgSettleComputer{now: e.now()}.ComputeForQueue(ctx, "", nil, "")
		return out.Row
	}

	t.Run("cancel moves only the unclaimed items; leased items stay leased, finish and settle", func(t *testing.T) {
		e := newEnv(t)
		jobID := e.submit(t, 6)
		leased, err := e.st.DequeueReady(ctx, "w1", 2, e.now())
		if err != nil || len(leased) != 2 {
			t.Fatalf("lease: %v / %d", err, len(leased))
		}
		if got := e.cancel(t, jobID); got != "cancelled" {
			t.Fatalf("outcome = %s, want cancelled", got)
		}
		tot := e.totals(t, jobID)
		if tot.Submitted != 6 || tot.Cancelled != 4 || tot.Settled != 0 || tot.Pending != 2 || e.complete(t, jobID) {
			t.Fatalf("totals after the cancel = %+v complete=%v, want submitted 6 cancelled 4 pending 2 (the two leased), not complete", tot, e.complete(t, jobID))
		}
		for _, it := range leased {
			w := e.item(t, it.ID)
			if w.Status != "in_flight" || w.LockedBy != "w1" || len(w.AddrCiphertext) == 0 {
				t.Errorf("a leased item must be left alone by the cancel: %+v", w)
			}
			if err := e.st.SettleWorkItem(ctx, it.ID, "w1", "settled", verdict(e), nil, attempt, nil); err != nil {
				t.Fatalf("an in-flight item must settle after the cancel: %v", err)
			}
		}
		tot = e.totals(t, jobID)
		if tot.Settled != 2 || tot.Cancelled != 4 || tot.Pending != 0 || tot.Submitted != tot.Settled+tot.Cancelled || !e.complete(t, jobID) {
			t.Fatalf("after the in-flight items settled: %+v complete=%v, want settled 2 cancelled 4 pending 0 complete", tot, e.complete(t, jobID))
		}
		// The cancelled items hold no plaintext and no lease, and say why.
		cancelled := 0
		page, _, err := e.st.ListJobResults(ctx, jobID, e.owner, "", 100)
		if err != nil {
			t.Fatalf("ListJobResults: %v", err)
		}
		for _, r := range page {
			if !r.Cancelled {
				continue
			}
			cancelled++
			w := e.item(t, r.WorkItemID)
			if w.Status != "cancelled" || len(w.AddrCiphertext) != 0 || w.LockedBy != "" || w.LastReason != "cancelled_by_caller" || r.Verdict.Domain != "acmecorp.com" {
				t.Errorf("a cancelled item must be terminal, free of plaintext and lease: %+v (result domain %q)", w, r.Verdict.Domain)
			}
		}
		if cancelled != 4 || len(page) != 6 {
			t.Errorf("the listing serves %d cancelled of %d row(s), want 4 of 6", cancelled, len(page))
		}
	})

	t.Run("nothing resurrects a cancelled item: claim, requeue, reclaim, stale settle, gate", func(t *testing.T) {
		e := newEnv(t)
		jobID := e.submit(t, 5)
		leased, err := e.st.DequeueReady(ctx, "w1", 3, e.now())
		if err != nil || len(leased) != 3 {
			t.Fatalf("lease: %v / %d", err, len(leased))
		}
		e.cancel(t, jobID)
		due := e.now().Add(-time.Minute)

		// (1) A requeue of an in-flight item of the cancelled job ends it cancelled: a retry is a new probe, and no probe starts after the cancel.
		if err := e.st.RequeueWorkItem(ctx, leased[0].ID, "w1", due, "greylisted", true, attempt); err != nil {
			t.Fatalf("requeue: %v", err)
		}
		if w := e.item(t, leased[0].ID); w.Status != "cancelled" || len(w.AddrCiphertext) != 0 {
			t.Errorf("a requeued item of a cancelled job must end cancelled and purged, got %s (ciphertext %d bytes)", w.Status, len(w.AddrCiphertext))
		}
		// (2) A lease reclaim of an expired lease ends it cancelled too.
		if n, err := e.st.ReclaimExpiredLeases(ctx, time.Minute, e.now().Add(10*time.Minute)); err != nil || n != 2 {
			t.Fatalf("reclaim: %v reclaimed %d, want the two other leases", err, n)
		}
		for _, it := range leased[1:] {
			if w := e.item(t, it.ID); w.Status != "cancelled" {
				t.Errorf("a reclaimed item of a cancelled job must end cancelled, got %s", w.Status)
			}
		}
		// (3) The claim never leases any of them (nor the swept ones): nothing of the job is left to hand out.
		if got, err := e.st.DequeueReady(ctx, "w2", 50, e.now().Add(time.Hour)); err != nil || len(got) != 0 {
			t.Errorf("the claim leased %d item(s) of a cancelled job (err %v)", len(got), err)
		}
		// (4) A holder of a stale lease cannot turn any of them back into a result or into work.
		for _, it := range leased {
			if err := e.st.SettleWorkItem(ctx, it.ID, "w1", "settled", verdict(e), nil, attempt, nil); !errors.Is(err, store.ErrLeaseLost) {
				t.Errorf("a stale holder settling a cancelled item got %v, want ErrLeaseLost", err)
			}
			if err := e.st.RequeueWorkItem(ctx, it.ID, "w1", due, "greylisted", true, attempt); !errors.Is(err, store.ErrLeaseLost) {
				t.Errorf("a stale holder requeueing a cancelled item got %v, want ErrLeaseLost", err)
			}
		}
		// The whole job is final, every row cancelled, nothing was ever settled and nothing is owed.
		tot := e.totals(t, jobID)
		if !e.complete(t, jobID) || tot.Cancelled != 5 || tot.Settled != 0 || tot.Pending != 0 || tot.Submitted != 5 {
			t.Errorf("totals = %+v complete=%v, want all 5 rows cancelled and the job complete", tot, e.complete(t, jobID))
		}

		// PAIRED CONTROL: the SAME sequence on a job that is not cancelled returns the items to the queue, which is what the cancel prevented.
		ctl := e.submit(t, 3)
		cl, err := e.st.DequeueReady(ctx, "w1", 3, e.now())
		if err != nil || len(cl) != 3 {
			t.Fatalf("control lease: %v / %d", err, len(cl))
		}
		if err := e.st.RequeueWorkItem(ctx, cl[0].ID, "w1", due, "greylisted", true, attempt); err != nil {
			t.Fatalf("control requeue: %v", err)
		}
		if w := e.item(t, cl[0].ID); w.Status != "waiting_retry" || len(w.AddrCiphertext) == 0 {
			t.Errorf("control: an uncancelled requeue must be waiting_retry with its plaintext, got %s", w.Status)
		}
		if n, err := e.st.ReclaimExpiredLeases(ctx, time.Minute, e.now().Add(10*time.Minute)); err != nil || n != 2 {
			t.Fatalf("control reclaim: %v / %d", err, n)
		}
		again, err := e.st.DequeueReady(ctx, "w2", 50, e.now().Add(time.Hour))
		if err != nil || len(again) != 3 {
			t.Errorf("control: the uncancelled job's 3 items must be leasable again, got %d (err %v)", len(again), err)
		}
		_ = ctl
	})

	t.Run("a straggler (work added to a cancelled job) is never leased, and a repeated cancel converges it", func(t *testing.T) {
		// The protocol leaves no work behind in a cancelled job; this builds the one state it must still survive (an item that is ready in a job already
		// cancelled) through the store's own API, to show the claim's job-level exclusion and the repeat's sweep each do their part.
		e := newEnv(t)
		jobID := e.submit(t, 2)
		e.cancel(t, jobID)
		straggler := store.WorkItemRow{ID: mustUUIDv7(t, e.now()), IdempotencyKey: []byte("straggler-" + jobID), JobID: jobID, Domain: "acmecorp.com",
			EmailHash: []byte("straggler-hash"), PolicyKey: "cold-email", PolicyVersion: 1, ConfigFingerprint: "cfg-suite", Status: "ready",
			NotBefore: e.now().Add(-time.Minute), AddrCiphertext: []byte("ct-straggler")}
		if _, dup, err := e.st.EnqueueWorkItem(ctx, straggler); err != nil || dup {
			t.Fatalf("enqueue the straggler: dup=%v err=%v", dup, err)
		}
		if got, err := e.st.DequeueReady(ctx, "w1", 50, e.now().Add(time.Hour)); err != nil || len(got) != 0 {
			t.Fatalf("the claim leased %d item(s) (err %v): an item of a cancelled job must never be leased, even one that is ready", len(got), err)
		}
		if e.complete(t, jobID) {
			t.Error("a job holding a ready item is not complete")
		}
		if got := e.cancel(t, jobID); got != "already_cancelled" {
			t.Errorf("the repeat answered %s, want already_cancelled", got)
		}
		if w := e.item(t, straggler.ID); w.Status != "cancelled" || len(w.AddrCiphertext) != 0 {
			t.Errorf("the repeated cancel must converge the straggler, got %s (ciphertext %d bytes)", w.Status, len(w.AddrCiphertext))
		}
		if !e.complete(t, jobID) {
			t.Error("after the repeat the job must be complete")
		}
	})

	t.Run("the drainer's gate: a leased item whose probe has not begun is cancelled, not probed", func(t *testing.T) {
		e := newEnv(t)
		jobID := e.submit(t, 5)
		comp := &countingComputer{pgSettleComputer: pgSettleComputer{now: e.now()}}
		// The cancel arrives WHILE the second item's probe is in flight: that probe finishes and settles; the three leased behind it are not probed.
		comp.onCall = func(n int) {
			if n == 2 {
				if got := e.cancel(t, jobID); got != "cancelled" {
					t.Errorf("the mid-batch cancel answered %s", got)
				}
			}
		}
		if !tickDrainer(t, e.st, e.cipher, comp, 5, e.now) {
			t.Fatal("the drainer found no work")
		}
		if got := comp.calls(); len(got) != 2 {
			t.Fatalf("%d probe(s) started (%v); exactly the 2 begun before the cancel committed may run", len(got), got)
		}
		tot := e.totals(t, jobID)
		if tot.Settled != 2 || tot.Cancelled != 3 || tot.Pending != 0 || tot.Submitted != 5 || !e.complete(t, jobID) {
			t.Fatalf("totals = %+v complete=%v, want settled 2 (the probes that began) cancelled 3 (leased behind them, gated) pending 0", tot, e.complete(t, jobID))
		}
		// A further tick finds nothing and probes nothing.
		if tickDrainer(t, e.st, e.cipher, comp, 5, e.now) || len(comp.calls()) != 2 {
			t.Errorf("a tick after the cancel did work: %d probe(s) in all", len(comp.calls()))
		}

		// PAIRED CONTROL: the same batch with no cancel probes every item.
		ctl := e.submit(t, 5)
		cc := &countingComputer{pgSettleComputer: pgSettleComputer{now: e.now()}}
		tickDrainer(t, e.st, e.cipher, cc, 5, e.now)
		if got := cc.calls(); len(got) != 5 {
			t.Errorf("control: an uncancelled batch must probe all 5, probed %d", len(got))
		}
		if tot := e.totals(t, ctl); tot.Settled != 5 || tot.Cancelled != 0 {
			t.Errorf("control: totals %+v, want settled 5 cancelled 0", tot)
		}
	})

	t.Run("ReleaseCancelledWorkItem touches only an item leased to the caller whose job is cancelled", func(t *testing.T) {
		e := newEnv(t)
		jobID := e.submit(t, 3)
		leased, _ := e.st.DequeueReady(ctx, "w1", 3, e.now())
		if len(leased) != 3 {
			t.Fatalf("lease: %d", len(leased))
		}
		// Not cancelled: nothing is released, whoever asks.
		if rel, err := e.st.ReleaseCancelledWorkItem(ctx, leased[0].ID, "w1"); err != nil || rel {
			t.Errorf("an item of an UNCANCELLED job was released (%v, %v)", rel, err)
		}
		e.cancel(t, jobID)
		// Cancelled, but another worker's lease: untouched.
		if rel, err := e.st.ReleaseCancelledWorkItem(ctx, leased[0].ID, "someone-else"); err != nil || rel {
			t.Errorf("an item leased to ANOTHER worker was released (%v, %v)", rel, err)
		}
		if w := e.item(t, leased[0].ID); w.Status != "in_flight" {
			t.Errorf("status %s after a refused release, want in_flight", w.Status)
		}
		// Cancelled and ours: released, once.
		if rel, err := e.st.ReleaseCancelledWorkItem(ctx, leased[0].ID, "w1"); err != nil || !rel {
			t.Errorf("the lease holder's release of an item of a cancelled job = (%v, %v), want true", rel, err)
		}
		if rel, err := e.st.ReleaseCancelledWorkItem(ctx, leased[0].ID, "w1"); err != nil || rel {
			t.Errorf("a second release of the same item = (%v, %v), want false (it is no longer in flight)", rel, err)
		}
		if w := e.item(t, leased[0].ID); w.Status != "cancelled" || len(w.AddrCiphertext) != 0 || w.LockedBy != "" {
			t.Errorf("a released item must be cancelled, purged and unleased: %+v", w)
		}
		// An unknown item is not an error.
		if rel, err := e.st.ReleaseCancelledWorkItem(ctx, "019fd000-0000-7000-8000-0000000000ee", "w1"); err != nil || rel {
			t.Errorf("an unknown item = (%v, %v), want (false, nil)", rel, err)
		}
	})

	t.Run("outcomes: cancelled, already_cancelled, already_complete; an unknown or foreign job is not known", func(t *testing.T) {
		e := newEnv(t)
		// already_complete: every item settled first.
		done := e.submit(t, 2)
		cc := &countingComputer{pgSettleComputer: pgSettleComputer{now: e.now()}}
		tickDrainer(t, e.st, e.cipher, cc, 5, e.now)
		if got := e.cancel(t, done); got != "already_complete" {
			t.Errorf("a finished job: outcome %s, want already_complete", got)
		}
		snap, _, _ := e.st.JobStatusSnapshot(ctx, done, e.owner)
		if !snap.Job.CancelledAt.IsZero() {
			t.Error("a cancel of a finished job must not mark it cancelled")
		}
		// cancelled, then already_cancelled (twice).
		live := e.submit(t, 2)
		for i, want := range []string{"cancelled", "already_cancelled", "already_cancelled"} {
			if got := e.cancel(t, live); got != want {
				t.Errorf("cancel #%d: outcome %s, want %s", i+1, got, want)
			}
		}
		if snap, _, _ := e.st.JobStatusSnapshot(ctx, live, e.owner); snap.Job.CancelledAt.IsZero() {
			t.Error("a cancelled job must carry its CancelledAt")
		}
		// not known: another owner, an empty owner, an unknown id.
		for name, c := range map[string]struct{ job, owner string }{
			"another owner": {live, "99999999-9999-4999-8999-999999999999"},
			"no owner":      {live, ""},
			"unknown job":   {"019fd000-0000-7000-8000-0000000000dd", e.owner},
		} {
			if out, known, err := e.st.CancelJob(ctx, c.job, c.owner); err != nil || known || out != "" {
				t.Errorf("%s: CancelJob = (%q, %v, %v), want (\"\", false, nil)", name, out, known, err)
			}
		}
	})

	t.Run("a bounded sweep leaves rows for the next call and for the maintenance sweep, and nothing can claim them meanwhile (ADR-0025)", func(t *testing.T) {
		e := newEnv(t)
		sweeper, ok := e.st.(store.CancelSweeper)
		if !ok {
			t.Fatalf("%T is not a store.CancelSweeper", e.st)
		}
		snap := func(jobID string) store.JobSnapshot {
			t.Helper()
			s, known, err := e.st.JobStatusSnapshot(store.WithUnswept(ctx), jobID, e.owner)
			if err != nil || !known {
				t.Fatalf("snapshot: %v known=%v", err, known)
			}
			return s
		}

		// 10 rows, two of them leased (in flight) when the cancel arrives, so 8 are unclaimed. Every cancel call sweeps at most 4.
		e.bound(4)
		jobID := e.submit(t, 10)
		leased, err := e.st.DequeueReady(ctx, "w1", 2, e.now())
		if err != nil || len(leased) != 2 {
			t.Fatalf("lease: %v / %d", err, len(leased))
		}
		// A job nobody cancels, for the controls below.
		ctl := e.submit(t, 5)

		// (1) The first call cancels the job and moves 4 of the 8 unclaimed rows; the other 4 are reported, not hidden, and the job is not complete.
		if got := e.cancel(t, jobID); got != "cancelled" {
			t.Fatalf("outcome = %s, want cancelled", got)
		}
		s := snap(jobID)
		if s.Job.CancelledAt.IsZero() || s.Unswept != 4 || s.Totals.Cancelled != 4 || s.Totals.Pending != 6 || s.Totals.Settled != 0 || s.Totals.Submitted != 10 || s.Complete {
			t.Fatalf("after the first bounded call: %+v, want cancelled_at set, unswept 4, cancelled 4, pending 6 (4 unswept + 2 in flight), not complete", s)
		}
		// (2) The unswept rows cannot be claimed: the job is cancelled. (CONTROL: the job nobody cancelled hands out its rows.)
		got, err := e.st.DequeueReady(ctx, "w2", 100, e.now().Add(time.Hour))
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		nCtl := 0
		for _, it := range got {
			switch it.JobID {
			case jobID:
				t.Errorf("the claim leased item %s of a cancelled job that still held unswept rows", it.ID)
			case ctl:
				nCtl++
			}
		}
		if nCtl != 5 {
			t.Errorf("control: the claim leased %d of the uncancelled job's 5 rows, want all 5 (so the empty result above is the cancel's doing)", nCtl)
		}
		// (3) The repeat takes 4 more and says it was already cancelled; the job still waits for its two in-flight rows, not for the sweep.
		if got := e.cancel(t, jobID); got != "already_cancelled" {
			t.Fatalf("the repeat answered %s, want already_cancelled", got)
		}
		if s := snap(jobID); s.Unswept != 0 || s.Totals.Cancelled != 8 || s.Totals.Pending != 2 || s.Complete {
			t.Fatalf("after the repeat: %+v, want unswept 0, cancelled 8, pending 2 (in flight), not complete", s)
		}
		// (4) The rows in flight when the cancel arrived are left alone by every sweep and settle normally; then the job is complete.
		for _, it := range leased {
			if w := e.item(t, it.ID); w.Status != "in_flight" || len(w.AddrCiphertext) == 0 {
				t.Errorf("a leased item must be left alone by a bounded sweep: %s with %d bytes of ciphertext", w.Status, len(w.AddrCiphertext))
			}
			if err := e.st.SettleWorkItem(ctx, it.ID, "w1", "settled", verdict(e), nil, attempt, nil); err != nil {
				t.Fatalf("an in-flight item must settle after a bounded sweep: %v", err)
			}
		}
		if s := snap(jobID); !s.Complete || s.Totals.Settled != 2 || s.Totals.Cancelled != 8 || s.Totals.Pending != 0 {
			t.Fatalf("at the end: %+v, want complete with settled 2 and cancelled 8", s)
		}

		// (5) The maintenance sweep finishes a cancel nobody repeats: a second job, one bounded call, then NO repeat.
		cut := e.submit(t, 10)
		if got := e.cancel(t, cut); got != "cancelled" || snap(cut).Unswept != 6 {
			t.Fatalf("second job: outcome %s unswept %d, want cancelled with 6 left", got, snap(cut).Unswept)
		}
		n, err := sweeper.SweepCancelledJobs(ctx, time.Minute)
		if err != nil || n != 6 {
			t.Fatalf("SweepCancelledJobs = %d, %v, want the 6 unswept rows", n, err)
		}
		if s := snap(cut); s.Unswept != 0 || s.Totals.Cancelled != 10 || !s.Complete {
			t.Fatalf("after the maintenance sweep: %+v, want unswept 0, cancelled 10, complete", s)
		}
		// CONTROL: it touched nothing else. The job nobody cancelled still holds its rows (leased above by the claim, so: in flight, never cancelled), and a
		// second pass has nothing to do.
		if s := snap(ctl); !s.Job.CancelledAt.IsZero() || s.Totals.Cancelled != 0 || s.Unswept != 0 || s.Totals.Pending != 5 {
			t.Errorf("control: the uncancelled job = %+v, want untouched (not cancelled, nothing cancelled, 5 pending)", s)
		}
		if n, err := sweeper.SweepCancelledJobs(ctx, time.Minute); err != nil || n != 0 {
			t.Errorf("a second pass moved %d row(s) (err %v), want 0", n, err)
		}

		// (6) CONTROL for the bound itself: with no bound one call sweeps everything, so the leftovers above are the bound's doing.
		e.bound(0)
		whole := e.submit(t, 10)
		if got := e.cancel(t, whole); got != "cancelled" {
			t.Fatalf("unbounded cancel: %s", got)
		}
		if s := snap(whole); s.Unswept != 0 || s.Totals.Cancelled != 10 || !s.Complete {
			t.Errorf("control: an unbounded cancel left %+v, want everything swept", s)
		}
	})
}

// memCancelEnv is the suite's in-memory environment.
func memCancelEnv(t *testing.T) cancelEnv {
	t.Helper()
	now := func() time.Time { return idsNow }
	mem := store.NewMem(now)
	cipher, err := queue.NewAddrCipher(key32(5))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	enq := &queue.Enqueuer{Store: mem, Hasher: mustHasher(t), Cipher: cipher, ConfigFingerprint: "cfg-suite", Now: now}
	return cancelEnv{st: mem, enq: enq, cipher: cipher, owner: bulkOwner, now: now, bound: mem.SetCancelSweepLimit}
}

func TestCancel_StoreSuite_InMemory(t *testing.T) { cancelStoreSuite(t, memCancelEnv) }

// ── the drainer's gate, end to end through the HTTP handler (in memory) ──────────────────────────────────────────────────────

// The same mid-batch cancel, but made through POST /v1/jobs/{id}/cancel by the real handler while a probe is in flight, then read back through the status
// and results routes: the HTTP arithmetic holds at the moment of the cancel and after, and exactly the probes begun before it are in the listing as verdicts.
func TestCancel_AMidBatchCancelThroughHTTP_StopsEveryProbeThatHasNotBegun(t *testing.T) {
	srv, _, cipher, st := idsServer(t, nil)
	acc := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))
	jobID := acc["job_id"].(string)
	var mid map[string]any
	comp := &countingComputer{pgSettleComputer: pgSettleComputer{now: idsNow}}
	comp.onCall = func(n int) {
		if n == 3 { // while the third address is being probed
			mid = mustCancel(t, srv, "bulk-key", jobID, "cancelled")
		}
	}
	if !tickDrainer(t, st, cipher, comp, 8, func() time.Time { return idsNow }) {
		t.Fatal("no work")
	}
	probed := comp.calls()
	if len(probed) != 3 {
		t.Fatalf("%d probes began (%v), want 3 (the cancel committed during the third)", len(probed), probed)
	}
	// At the moment of the cancel the drainer had leased all 8 items, so the cancel's own sweep found nothing unclaimed: it answered cancelled with
	// nothing yet cancelled, and the arithmetic held in that answer.
	if mid == nil {
		t.Fatal("the cancel never ran")
	}
	if p := arithmeticProblems(mid); len(p) != 0 {
		t.Errorf("at the moment of the cancel: %v", p)
	}
	if tot := totalsOfBody(t, mid); tot["cancelled"] != 0 {
		t.Errorf("at the moment of the cancel every item was already leased, so nothing was unclaimed: %v", tot)
	}
	// After the batch: the 3 probes that began settled; the 5 leased behind them were gated and cancelled. In ROWS (a1 answers two rows).
	var behind []string
	began := map[string]bool{}
	for _, a := range probed {
		began[a] = true
	}
	for i := 0; i < 8; i++ {
		if a := fmt.Sprintf("a%d@acmecorp.com", i); !began[a] {
			behind = append(behind, a)
		}
	}
	done, tot := statusOf(t, srv, "bulk-key", jobID)
	wantSettled, wantCancelled := cancelRows(probed)+1, cancelRows(behind) // +1: the malformed row
	if done["complete"] != true || tot["cancelled"] != wantCancelled || tot["settled"] != wantSettled || tot["submitted"] != 10 {
		t.Fatalf("after the batch: complete=%v totals=%v, want complete, settled %d (the probes that began) cancelled %d (leased behind them)", done["complete"], tot, wantSettled, wantCancelled)
	}
	if p := arithmeticProblems(done); len(p) != 0 {
		t.Errorf("after: %v", p)
	}
}

// mustUUIDv7 mints a work-item / row id the way the queue does.
func mustUUIDv7(t *testing.T, at time.Time) string {
	t.Helper()
	id, err := idgen.NewV7String(at)
	if err != nil {
		t.Fatalf("idgen: %v", err)
	}
	return id
}
