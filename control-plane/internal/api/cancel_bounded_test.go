package api

// The bounded cancel sweep (ADR-0025), through the real handlers, in memory: a call may answer `cancelled` while some of the job's rows have not been swept yet,
// says how many (`remaining`), the rows cannot be claimed meanwhile, and a repeat of the call carries the job to its end. The same behaviour over REAL Postgres,
// at 100,000 rows and with a stack made slow on purpose, is cancel_bulk_pg_test.go; the store-level assertions both stores meet are the last subtest of
// cancelStoreSuite (cancel_test.go).
//
// Every property has its PAIRED CONTROL in the same test: the same job on a store with no bound answers everything swept in one call.

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestCancel_ABoundedSweepAnswersRemaining_TheRowsCannotBeClaimed_AndARepeatConverges(t *testing.T) {
	srv, mem, _, st := idsServer(t, nil)
	ctx := context.Background()
	mem.SetCancelSweepLimit(3) // every cancel call sweeps at most 3 of the job's unclaimed work items

	jobID := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))["job_id"].(string) // 8 work items (a0..a7), 10 rows
	other := mustAccept(t, postBulkAs(t, srv, "bulk-key", `{"addresses":["x0@acmecorp.com","x1@acmecorp.com","x2@acmecorp.com"]}`))["job_id"].(string)

	// The first call cancels the job and sweeps 3 of 8; the answer says 5 are left and the job is not complete.
	first := cancelRaw(t, srv, "bulk-key", jobID, "cancelled")
	if first["remaining"] != float64(5) || first["complete"] != false || first["cancel_requested"] != true {
		t.Fatalf("first answer: remaining=%v complete=%v cancel_requested=%v, want 5 / false / true (%v)", first["remaining"], first["complete"], first["cancel_requested"], first)
	}
	if p := arithmeticProblems(first); len(p) != 0 {
		t.Errorf("the first answer breaks the arithmetic: %v", p)
	}
	if tot := totalsOfBody(t, first); tot["pending"] == 0 || tot["cancelled"] == 0 {
		t.Errorf("first answer totals %v: want some rows already cancelled and some still pending (a bounded sweep is half-way)", tot)
	}

	// Nothing of the job can be claimed while rows are unswept (the job is cancelled), and the control job's rows are handed out: the claim itself works.
	got, err := st.DequeueReady(ctx, "claimer", 50, idsNow)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	var fromCancelled, fromControl int
	for _, it := range got {
		switch it.JobID {
		case jobID:
			fromCancelled++
		case other:
			fromControl++
		}
	}
	if fromCancelled != 0 || fromControl != 3 {
		t.Errorf("the claim leased %d row(s) of the cancelled job (want 0) and %d of the control job (want 3)", fromCancelled, fromControl)
	}

	// The repeats: remaining falls 5 -> 2 -> 0, the outcome is already_cancelled, and the job is complete exactly when the sweep is done.
	second := cancelRaw(t, srv, "bulk-key", jobID, "already_cancelled")
	if second["remaining"] != float64(2) || second["complete"] != false {
		t.Fatalf("second answer: remaining=%v complete=%v, want 2 / false", second["remaining"], second["complete"])
	}
	third := cancelRaw(t, srv, "bulk-key", jobID, "already_cancelled")
	if third["remaining"] != float64(0) || third["complete"] != true {
		t.Fatalf("third answer: remaining=%v complete=%v, want 0 / true", third["remaining"], third["complete"])
	}
	if p := arithmeticProblems(third); len(p) != 0 {
		t.Errorf("the final answer breaks the arithmetic: %v", p)
	}
	if tot := totalsOfBody(t, third); tot["cancelled"] != 9 || tot["settled"] != 1 || tot["pending"] != 0 || tot["submitted"] != 10 {
		t.Errorf("final totals %v, want 9 rows cancelled (a1's work item answers two rows) and the malformed row settled", tot)
	}
	// A further repeat is a no-op that says the same thing.
	if fourth := cancelRaw(t, srv, "bulk-key", jobID, "already_cancelled"); fourth["remaining"] != float64(0) || string(mustJSON(t, withoutRemaining(fourth))) != string(mustJSON(t, withoutRemaining(third))) {
		t.Errorf("a further repeat changed the answer:\n%s\n%s", mustJSON(t, third), mustJSON(t, fourth))
	}

	// `remaining` belongs to the cancel's answer only: the status read of the same job has no such key (its keys are the ones it had).
	status, _ := statusOf(t, srv, "bulk-key", jobID)
	if _, has := status["remaining"]; has {
		t.Errorf("the status read carries `remaining`: %v", status)
	}
	// And the listing is the whole job once it is complete: 9 cancelled rows and the malformed row's own verdict.
	rows := walkResults(t, srv, "bulk-key", jobID, 4)
	nCancelled := 0
	for _, r := range rows {
		if r["status"] == "cancelled" {
			nCancelled++
		}
	}
	if len(rows) != 10 || nCancelled != 9 {
		t.Errorf("the listing holds %d row(s) of which %d cancelled, want 10 and 9", len(rows), nCancelled)
	}

	// PAIRED CONTROL: with no bound the same job is swept by its first call: remaining 0, complete at once.
	mem.SetCancelSweepLimit(0)
	whole := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))["job_id"].(string)
	if a := cancelRaw(t, srv, "bulk-key", whole, "cancelled"); a["remaining"] != float64(0) || a["complete"] != true {
		t.Errorf("control: an unbounded cancel answered remaining=%v complete=%v, want 0 / true", a["remaining"], a["complete"])
	}
}

// The other two outcomes carry `remaining` too, and it is 0: a job that was already complete had nothing to sweep, and a repeat after the sweep has nothing left.
func TestCancel_RemainingIsOnEveryAnswer_AndTheDescribeSchemaListsIt(t *testing.T) {
	srv, _, cipher, st := idsServer(t, nil)
	now := func() time.Time { return idsNow }

	done := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))["job_id"].(string)
	for i := 0; i < 5 && tickDrainer(t, st, cipher, &countingComputer{pgSettleComputer: pgSettleComputer{now: idsNow}}, 10, now); i++ {
	}
	complete := cancelRaw(t, srv, "bulk-key", done, "already_complete")
	live := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))["job_id"].(string)
	cancelled := cancelRaw(t, srv, "bulk-key", live, "cancelled")
	repeat := cancelRaw(t, srv, "bulk-key", live, "already_cancelled")
	for name, a := range map[string]map[string]any{"already_complete": complete, "cancelled": cancelled, "already_cancelled": repeat} {
		if a["remaining"] != float64(0) {
			t.Errorf("%s: remaining = %v, want 0 (an unbounded store sweeps everything in the call)", name, a["remaining"])
		}
	}

	// The describe document lists it, and the real cancel answer is checked against that schema the way the status read already is: every key the answer has
	// is a property of the schema, every key the schema requires is in the answer. CONTROL: the status schema has no `remaining`, and the status read has none.
	schemas := describeBodyOf(t, srv)["schemas"].(map[string]any)
	cancelSchema := schemas["job_cancel_response"].(map[string]any)
	props := cancelSchema["properties"].(map[string]any)
	if _, ok := props["remaining"]; !ok {
		t.Fatalf("describe's job_cancel_response does not list `remaining`: %v", props)
	}
	for k := range cancelled {
		if _, ok := props[k]; !ok {
			t.Errorf("the cancel answer has the key %q and describe's schema does not", k)
		}
	}
	for _, r := range cancelSchema["required"].([]any) {
		if _, ok := cancelled[r.(string)]; !ok {
			t.Errorf("describe requires %q in the cancel answer and the answer lacks it", r)
		}
	}
	if _, ok := schemas["job_status_response"].(map[string]any)["properties"].(map[string]any)["remaining"]; ok {
		t.Error("control: describe's job_status_response lists `remaining`, which only the cancel answer carries")
	}
	if rec := getAs(t, srv, "bulk-key", "/v1/jobs/"+live); rec.Code != http.StatusOK || jsonMap(t, rec.Body.Bytes())["remaining"] != nil {
		t.Errorf("control: the status read of a cancelled job carries `remaining`: %s", rec.Body.String())
	}
}

// withoutRemaining drops the key the cancel answer adds to the job status, so two answers can be compared as statuses.
func withoutRemaining(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if k != "remaining" {
			out[k] = v
		}
	}
	return out
}
