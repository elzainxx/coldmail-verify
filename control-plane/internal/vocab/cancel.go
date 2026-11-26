package vocab

import "sort"

// This file: the vocabulary of CANCELLING a bulk job (POST /v1/jobs/{id}/cancel, ADR-0023), declared once beside the frozen verdict enums so that
// GET /v1/describe can publish it FROM THESE CONSTANTS and a test can compare the work-item CHECK that mirrors it.
//
// WHAT A CANCELLED ROW IS, AND WHY IT IS NOT IN THE VERDICT VOCABULARIES. A row of a cancelled job whose check had not started when the cancel
// committed is answered by NO verdict: nothing was checked, nothing is logged (the LOG holds verdicts; Door 2), nothing is cached, nothing is
// charged. Its result element still carries the Door-1 keys, so a consumer that parses a verdict parses it unchanged, with status "cancelled" and
// reason "cancelled_by_caller" (Door 4 / Door 1: a consumer treats an unrecognised status as `unknown` and an unrecognised reason as opaque).
//
// "cancelled" is therefore deliberately NOT a member of Statuses() / the `statuses` set, and "cancelled_by_caller" is not a member of Reasons():
// those two are what `verifications` and `cache` store, and their CHECK constraints mirror them (TestVocabMirrorsTheDatabaseCheckConstraints).
// A verdict can never be "cancelled", and keeping the words out of those sets is what keeps the database refusing a LOG row that says so, and what
// keeps verdict.Response.Valid() refusing a sync answer that says so. The words live here, as the vocabulary of a non-verdict outcome, additive-only
// like every other: never renamed, removed or repurposed.

// The status and reason words of a result element that carries no verdict because its job was cancelled before the check began.
const (
	// StatusCancelled is the `status` of such a result element, and the `status` of the work item behind it (work_items.status, migration 0020).
	StatusCancelled = "cancelled"
	// ReasonCancelledByCaller is the `reason` of such a result element (and the operational work_items.last_reason of the item).
	ReasonCancelledByCaller = "cancelled_by_caller"
)

// NonVerdictStatuses returns the `status` words a result element may carry INSTEAD of a verdict status (today only "cancelled").
func NonVerdictStatuses() []string { return []string{StatusCancelled} }

// NonVerdictReasons returns the `reason` words that go with NonVerdictStatuses (today only "cancelled_by_caller").
func NonVerdictReasons() []string { return []string{ReasonCancelledByCaller} }

// CancelOutcome is what POST /v1/jobs/{id}/cancel reports it did (the `cancel_outcome` key of its answer). Three words, all a 200:
//
//   - CancelCancelled:        this call cancelled the job (every row not yet claimed became cancelled; rows already leased or in flight finish);
//   - CancelAlreadyCancelled: the job was already cancelled by an earlier call; nothing changed (a repeat is never an error);
//   - CancelAlreadyComplete:  the job had already finished (every row final) before this call, so there was nothing to cancel; nothing changed and
//     the job is NOT marked cancelled.
type CancelOutcome string

const (
	CancelCancelled        CancelOutcome = "cancelled"
	CancelAlreadyCancelled CancelOutcome = "already_cancelled"
	CancelAlreadyComplete  CancelOutcome = "already_complete"
)

// CancelOutcomes returns every legal cancel outcome in declaration order.
func CancelOutcomes() []CancelOutcome {
	return []CancelOutcome{CancelCancelled, CancelAlreadyCancelled, CancelAlreadyComplete}
}

// WorkItemStatuses returns every legal work_items.status, sorted. The database CHECK (migration 0009, valid_work_item_status, widened by 0020)
// names exactly these; TestVocabMirror_WorkItemStatuses compares them on Postgres. They are OPERATIONAL (the queue's lifecycle, never in a
// response), except that StatusCancelled is also the status word of a cancelled result element.
func WorkItemStatuses() []string {
	out := []string{"ready", "in_flight", "waiting_retry", "settled", "dead", StatusCancelled}
	sort.Strings(out)
	return out
}
