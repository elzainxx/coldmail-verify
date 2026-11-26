# ADR-0023 — Cancel a bulk job (`POST /v1/jobs/{id}/cancel`) and say whether a vendor answer can happen (`vendor_fallback` in `describe`)

- **Status:** ACCEPTED (2026-11-26) — ruled by the owner as two additions to module 1 for the platform's use (rulings C2 and C3).
- **Kind:** additive API and behaviour changes. **No door is reopened**: Door 1 gains a route, response keys and a result element in the verdict object's shape;
  Door 2 (the LOG) is not touched (a cancelled row has no verdict, so nothing is logged for it); Door 3 is strengthened (a cancelled item's plaintext is purged in
  the cancelling transaction); Door 4 gains **no** member of `status` / `reason` / `recommendation` (the new words live in vocabularies of their own, below);
  Door 5 is untouched.
- **Deciders:** owner.
- **Governs:** `control-plane/migrations/0020_cancel_bulk_job.sql` · `internal/vocab/cancel.go` · `internal/store` (`CancelJob`, `ReleaseCancelledWorkItem`,
  `DequeueReady`, `RequeueWorkItem`, `ReclaimExpiredLeases`, `JobStatusSnapshot`, `ListJobResults`; `postgres_cancel.go`, `mem_cancel.go`) · `internal/queue/drainer.go`
  (the gate) · `internal/api` (`handleJobCancel`, `jobStatusBody`, `describe.go`) · `internal/external/gate.go` · `internal/config` (`VendorGate`) ·
  `internal/policy` (`ExternalGateFacts`) · `cmd/control-plane` (`buildExternalWith`).

---

## Context

Until now module 1 had **no cancel**: the platform refused to cancel a running verification job, because a job it could not stop kept probing (and charging) for as
long as it had work. And the platform could not tell, before it priced a job, whether the vendor tier (ZeroBounce) could answer at all in the deployment it was
about to use: whether to reserve the vendor unit's price was a guess.

## Decision

### C2 — cancel

1. **`POST /v1/jobs/{id}/cancel`** (authenticated with a per-caller key, scoped to the owner exactly like the two job reads, `404` for another caller's job
   identical to an absent one, `400` for a non-UUID id, **idempotent**). It answers `200` with the job's status (one consistent snapshot) and
   `cancel_outcome` ∈ `cancelled` / `already_cancelled` / `already_complete`. A cancel of a job that had already finished writes nothing and does not mark
   the job cancelled.
2. **Semantics.** Rows whose work item is not yet claimed (`ready`, `waiting_retry`) become **`cancelled`**: a new terminal work-item status (migration `0020`
   widens the `valid_work_item_status` CHECK by one value), **free** (no verdict, no LOG row, no cache row, no vendor call), plaintext purged. Rows already
   leased or in flight finish and settle as always. A retry of an in-flight item (a requeue, or a lease reclaim) ends `cancelled` for a cancelled job instead of
   returning to the queue.
3. **No probe starts after the cancel committed.** The claim excludes a cancelled job's items **in the statement that leases** (status, and the job's
   `cancelled_at`); the drainer leases a *batch* and works it item by item, so it asks the store immediately before each probe whether the item's job was
   cancelled (`ReleaseCancelledWorkItem`, one statement) and, if so, ends the item `cancelled` without probing it. A probe whose gate passed before the commit is in
   flight and finishes. The interleavings of a cancel with a claim, a requeue and a reclaim are ordered by the **job row** (the cancel holds it exclusively;
   requeue and reclaim read `cancelled_at` under a share lock after moving their items): `internal/store/postgres_cancel.go` states the protocol and
   `TestPGCancel_*` races each pair over many rounds.
4. **The arithmetic.** `totals` and `counts` gain `cancelled` (rows); `pending = submitted − settled − cancelled`;
   **`submitted = settled + cancelled + pending`** always and **`submitted = settled + cancelled`** once the job is complete (every row final, cancelled included).
   `settled` stays "rows with a verdict", so the platform's charge is `settled` and never `cancelled`. `by_status` keeps its four keys and counts settled rows only.
5. **The result element of a cancelled row** is the Door-1 verdict object's shape with `status: "cancelled"`, `reason: "cancelled_by_caller"`, `confidence: 0`,
   the neutral `recommendation: "review"` (a legal value, not an assessment), no address, the work item's own `domain` and policy. **The words are not added to
   the verdict vocabularies**: `vocab.Statuses()` / `Reasons()`, `verdict.Response.Valid()` and the CHECKs on `verifications` and `cache` are untouched, so a
   verdict can never be `cancelled` and the append-only log keeps refusing a row that says so. They are published in `describe` as `non_verdict_status`
   and `non_verdict_reason`.
6. `GET /v1/jobs/{id}` gains `cancel_requested` (a boolean derived from `jobs.cancelled_at`, **not** a fifth job `status`: the job statuses are a closed persisted
   set, the same reasoning as `processing_paused`).

### C3 — vendor reachability

7. **`GET /v1/describe` gains `vendor_fallback: {"reachable": bool}`**, true only when every switch the external-fallback stage requires is on **at this moment**,
   computed **per request**, from **one predicate**: `external.Gate` (`internal/external/gate.go`), derived in one place from the configuration and the environment
   (`config.Config.VendorGate`). `buildExternal` wires the stage from `Gate.Wirable()` (and logs the closed switches by name), `Gate.Reachable()` (plus the daily
   cap, which `Decide` enforces from the same dial) is what the stage can do, and `describe` publishes `Reachable()`. The policy half (`PolicyOptsIn`) and the cap
   (`SpendCapAllowsCalls`) are functions the stage's own code calls, so they have one definition. Tests drive the **real** wiring and the **real** stage over every
   switch and require a vendor request exactly when the field says `true`.
8. It reveals **no key, no variable name and no reason**: the caller learns whether, never how (PROJECT_RULES §3). It is configuration, not state: it ignores spend
   already used and an open breaker.

## Departures from the brief, and why

- **No `.down` migration.** The brief asked for "the down file the scheme needs"; this module's scheme is forward-only on purpose (`migrations/README.md` "No Down
  Migrations": the runner refuses a database ahead of the checkout, and a down file would be a second, untested way to lose history). `0020` is idempotent instead,
  and its header says why there is no faithful inverse (a `cancelled` item cannot honestly become `dead`).
- **`cancelled` is not in the verdict `status` vocabulary**, and `cancelled_by_caller` is not in `reason`'s. The brief said to extend "the status vocabulary and its
  CHECK constraints"; the status that the CHECKs on `verifications` and `cache` mirror is the *verdict* status, and widening it would let the LOG store a "verdict" that
  says `cancelled`. The work-item status CHECK is what is widened.
- **Leased-but-not-started items are cancelled by the drainer's gate**, though the brief said items "already leased" finish. A leased item whose probe has not begun
  is not in flight in any sense that costs money, and the exit ("after the cancel is committed no new probe starts") cannot hold for a batch without it.
- **The exit test counts probes at a TCP listener the test owns**, not at the node's `smtp_mock`: see `api-contract.md` "Cancelling a job", "What is proved where".

## Consequences

- A cancel while the drainer is stopped leaves the dead batch's leased items `in_flight` until the reclaim sweep sees their lease expire (one TTL, `operator-runbook.md`
  §5.2); the job completes then.
- Every claim now carries a `NOT EXISTS` on `jobs`, a primary-key lookup per candidate row.
- `requeue` and `reclaim` take a share lock on the job row; the settlement already updated that row, so the contention is not new, and the lock order (work item,
  then job) is the settlement's.
- The platform's adapter, which switches on item `status` / `reason` through a closed table, sees a new status only on a job it cancelled, and every value it
  knew still means what it meant. A client that does not know `cancelled` reads it as `unknown` (Door 1).

## Reopens it?

No. Every change is additive (a route, response keys, a work-item status word, a nullable column, a vocabulary of its own); the frozen verdict vocabularies and the
verdict object are untouched.
