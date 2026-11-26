package vocab

import (
	"sort"
	"testing"
)

// The words of a cancelled row are pinned, and they are NOT in the verdict vocabularies: a verdict is never `cancelled` (ADR-0023). If a later change put
// them in `statuses` / `reasons`, the verdict guards (ValidStatus / ValidReason, hence verdict.Response.Valid) would start accepting a sync answer that says
// "cancelled", and the CHECK constraints that mirror those sets on the LOG and the cache would have to accept it too (TestVocabMirrorsTheDatabaseCheckConstraints
// would then fail on a database that, correctly, still refuses it).
func TestCancelledIsNotAVerdict(t *testing.T) {
	if StatusCancelled != "cancelled" || ReasonCancelledByCaller != "cancelled_by_caller" {
		t.Fatalf("the cancelled words moved: %q / %q", StatusCancelled, ReasonCancelledByCaller)
	}
	if ValidStatus(Status(StatusCancelled)) {
		t.Error("`cancelled` is a verdict status: a verdict is never cancelled (the LOG's CHECK must keep refusing it)")
	}
	if ValidReason(Reason(ReasonCancelledByCaller)) {
		t.Error("`cancelled_by_caller` is a verdict reason: a verdict is never cancelled (the LOG's CHECK must keep refusing it)")
	}
	for _, s := range Statuses() {
		if string(s) == StatusCancelled {
			t.Errorf("Statuses() lists %s", s)
		}
	}
	for _, r := range Reasons() {
		if string(r) == ReasonCancelledByCaller {
			t.Errorf("Reasons() lists %s", r)
		}
	}
	// And the composability rule has no row for it: nothing may pair `cancelled` with any recommendation as a verdict.
	for _, rec := range Recommendations() {
		if ComposabilityOK(Status(StatusCancelled), rec) {
			t.Errorf("ComposabilityOK accepts cancelled with %s", rec)
		}
	}
	// CONTROL: the guards do accept the four real statuses, so the assertions above are not vacuous.
	for _, s := range Statuses() {
		if !ValidStatus(s) {
			t.Errorf("control: the guard rejects the real status %s", s)
		}
	}
}

func TestNonVerdictWordsAndCancelOutcomesAreTheDeclaredOnes(t *testing.T) {
	if got := NonVerdictStatuses(); len(got) != 1 || got[0] != "cancelled" {
		t.Errorf("NonVerdictStatuses = %v", got)
	}
	if got := NonVerdictReasons(); len(got) != 1 || got[0] != "cancelled_by_caller" {
		t.Errorf("NonVerdictReasons = %v", got)
	}
	var outs []string
	for _, o := range CancelOutcomes() {
		outs = append(outs, string(o))
	}
	sort.Strings(outs)
	if len(outs) != 3 || outs[0] != "already_cancelled" || outs[1] != "already_complete" || outs[2] != "cancelled" {
		t.Errorf("CancelOutcomes = %v, want already_cancelled, already_complete, cancelled", outs)
	}
	// Each call returns a fresh slice: a caller that edits it (describe's controls do) cannot change what the next call sees.
	a := NonVerdictStatuses()
	a[0] = "tampered"
	if NonVerdictStatuses()[0] != "cancelled" {
		t.Error("NonVerdictStatuses hands out a shared slice")
	}
}

// The work-item status list is the database CHECK's (compared on Postgres by TestVocabMirror_WorkItemStatuses in internal/store): six words, sorted, the
// five the queue always had and `cancelled`.
func TestWorkItemStatusesAreTheSixWords(t *testing.T) {
	want := []string{"cancelled", "dead", "in_flight", "ready", "settled", "waiting_retry"}
	got := WorkItemStatuses()
	if len(got) != len(want) {
		t.Fatalf("WorkItemStatuses = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("WorkItemStatuses = %v, want %v", got, want)
			break
		}
	}
}
