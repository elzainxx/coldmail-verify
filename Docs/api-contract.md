# API contract — the served surface of the control plane

**Status:** LIVE. This file is the DOCUMENTED SET, and it is **verified against the code**, not
maintained by hope. Four tests in `control-plane/internal/api/routes_contract_test.go` run on every
`go test` and each was verified by breaking it:

| Test | Holds | Break-verified by |
|---|---|---|
| `TestRoutes_ServedSetMatchesTheDocumentedSet` | the table below == `(*Server).Routes()`, both directions | B80 (served, undocumented), B81 (documented, not served), B84 (this file deleted → FAIL, not skip) |
| `TestRoutes_HandlerServesExactlyTheRouteTable` | every pattern dispatches; unclaimed paths get the envelope's 404 | B86 (404 fallback removed) |
| `TestRoutes_WrongVerbIsTheEnvelopeNotServeMuxsPlainText` | 30 wrong-verb combinations, all envelope, correct `Allow` | B85 (405 body regressed to plain text), B87 (`Allow` drifted) |
| `TestRoutes_HandlerIsALoopOverRoutes` | exactly three `mux.HandleFunc` registrations — no route bypasses `Routes()` | B83 (route registered outside the table) |

**This contract is the CALLERS' surface only.** Module 1's operator API (nodes, per-node warm-up cap, live dials; its own bearer key, its own error table, its own audit) is a
separate subtree with a separate contract, [`operator-api.md`](operator-api.md) (ADR-0026). Its routes are deliberately NOT in `Routes()` and not in the table below: they
are mounted beside it only when an operator key is configured, and `internal/operator/docs_test.go` holds that document to its own served set. Nothing in this document changed
because of it.

**Why the fourth test is a source scan.** A route registered directly on the mux is invisible from
outside the process unless you already know its path, so no probe finds it. B83 demonstrated this
rather than assuming it: with an extra `mux.HandleFunc("GET /v1/quickdebug", …)` in `Handler()`, the
doc-comparison test **passed** and only the scan went red. The behavioural tests cover what is
observable; the scan covers the structural property that makes their coverage total.

**Why this file exists (fix-plan item 14).** Modules 2 and 3 have had a `contract_drift` CI gate
since their Phase 0: it probes the running Control and asserts served-set == documented-set. M1 had
the other half of the mechanism — an in-code `Valid()` assertion on the response shape before every
sync write — and no route gate at all. Each module held half. This is M1's half, adapted rather than
copied, because the senders' gate probes a live compose stack over the network and **M1 has no
compose stack** (that is fix-plan item 15). Asserting the same property in-process gets it today
instead of after packaging, and it is strictly stronger in one respect: it runs on every `go test`,
including on a laptop with no Docker.

**The route table is derived, not restated.** `(*Server).Routes()` is a declared slice and
`Handler()` is a loop over it, so the served set is the compiler's view of itself. A gate that
grepped `mux.HandleFunc(` out of the source would be narrower than the property it guards — the same
shape as a config gate satisfied by a TODO naming the key, which this project has already found.

---

## Routes

Every route this module serves. `{id}` is a ServeMux wildcard.

| Method | Path | Auth | Purpose |
|---|---|---|---|
| `POST` | `/v1/verify` | per-caller key **or** legacy static token | Verify one address synchronously; returns the Door-1 v1 response (P1 §3.1.3) |
| `POST` | `/v1/verify/bulk` | per-caller key **required** (PN-13) | Submit a bulk job as `addresses` **or** `items` (each row with a caller `item_id`); returns a job handle (§7). **Idempotent on an optional `Idempotency-Key` header** (below). Row identity and dedup scope: [`bulk-item-identity.md`](bulk-item-identity.md) |
| `GET` | `/v1/jobs/{id}` | per-caller key **required** (PN-13) | Job progress counts **over input rows** (`pending` reaches 0 when complete), the job's **`totals`** (below, `cancelled` included) and `cancel_requested`, from one consistent read, scoped to the owning caller (D1 tenancy). `{id}` must be a UUID (else 400) |
| `GET` | `/v1/jobs/{id}/results` | per-caller key **required** (PN-13) | One result per input row that has an outcome, **ordered by `ordinal`**, cursor-paginated (cursor = the last row returned); each is the `/v1/verify` object plus `ordinal` and `item_id`; a row cancelled before its check began is served with status `cancelled` and no verdict (below). **Stable once `complete` is true** (below). `{id}` must be a UUID (else 400) |
| `POST` | `/v1/jobs/{id}/cancel` | per-caller key **required** (PN-13) | Cancel a bulk job (below, "Cancelling a job"): every row not yet claimed becomes `cancelled` (free, no verdict); rows already leased or in flight finish and settle. **Idempotent**: a repeat, and a cancel of a job that had already finished, are `200` no-ops that say so (`cancel_outcome`). **Bounded**: the call answers within a time budget however large the job, and says how many rows it has not yet swept (`remaining`; ADR-0025). Scoped to the owning caller exactly like the two reads above (another caller's job is the same `404` as an absent one). `{id}` must be a UUID (else 400). No body |
| `GET` | `/v1/describe` | per-caller key **required** | The module's self-description in the shape family of modules 2 and 3 (below): routes, schemas, vocabularies read from the code's own constants, error codes, whether a vendor answer can happen now (`vendor_fallback.reachable`) and the key of the policy that opts a job out of the vendor (`vendor_fallback.opt_out_policy`) |
| `GET` | `/healthz` | none | Liveness: the process is up. Additive `at` timestamp (item 10) |
| `GET` | `/readyz` | none | Readiness with secret PRESENCE only, never values. 503 `not_ready` unless `pepper`, `db` and (once declared) `queue` are all true; a not-ready queue adds `reasons` (below) |

**Bulk row identity and dedup scope (owner rulings A1/A2, migration 0018).** The bulk request takes exactly one of `addresses`
(unchanged) or `items` (`[{"item_id": "...", "address": "..."}]`; `item_id` mandatory, non-blank, at most 200 bytes, no control
characters, unique in the request). Every result element keeps all its Door-1 keys and gains `ordinal` (always), `item_id` (when the
row had one) and, on a row that repeats an earlier address, `duplicate_of` (the ordinal of the first such row, so a duplicated
address can be charged once); `email` stays blank. A malformed address keeps its ordinal, is listed in the 202's `malformed_rows`
(at most 1000, with `malformed_rows_truncated`), is **logged before the 202 is returned** (its own `verifications` row, exactly as
`/v1/verify` logs an un-addressable input) and is a result served from that row (`invalid` / `invalid_syntax`); a repeated malformed
address is several malformed rows, never a duplicate. Identical addresses **within one job** are checked once and every row gets the
result; **nothing is deduplicated across jobs or tenants**. Read results after `complete` is `true`. The whole contract, with
examples, is [`bulk-item-identity.md`](bulk-item-identity.md); the pagination property is held by a walk over several page sizes
that must return every ordinal exactly once, with paired controls (a look-ahead cursor, an unsorted listing).

### Policies: the `policy` field and the vendor opt-out (ADR-0024)

`POST /v1/verify` and `POST /v1/verify/bulk` take an optional `policy`. The module serves **two** names, and any other is refused exactly as it always was
(`400 validation_failed`, `details: [{"field":"policy","issue":"not_found"}]`; nothing is created):

| `policy` | Governs | Reaches the paid vendor? |
|---|---|---|
| omitted, or `"cold-email"` | the default policy (`policy_version` 1) | only when every vendor switch is on **and** the residue class is one the policy routes (`vendor_fallback.reachable`) |
| `"cold-email-no-vendor"` | the default's **twin without the `external` block** (same version, same layers, gates and thresholds: the verdict differs only by the absent vendor stage) | **never**, whatever the vendor switches say: not one address of the job reaches the vendor, no vendor key is read for it, no vendor request is made |

The key of the second policy is published in `GET /v1/describe` as `vendor_fallback.opt_out_policy`, so a platform reads it rather than copying it. A module that does not
serve the second policy (its record could not be written at boot) publishes no such key **and refuses the name**: asking for the opt-out then fails, it never silently
runs under the vendor-capable policy. Every result and LOG row carries the governing policy in `meta.policy` / `meta.policy_version`.

**Identity.** The effective policy key is part of the canonical request of an idempotent bulk create (below) and of each work item's dedup key: the same list under the two
policies is two jobs, and the same `Idempotency-Key` with the other policy is `409 idempotency_key_reused`, never a replay of the other's job.

**The cache is shared, and the rule is stated.** The verdict cache is keyed `(email_hash, config_fingerprint)`, not by policy. (1) A vendor-derived entry (`reason`
`external_verified`) **may answer an opted-out job**: nothing is sent to the vendor for that job, the answer is a value that already exists, and the result says
`from_cache: true` under the opt-out policy. (2) An opted-out job **never writes** the residue it left un-rented (`catch_all`, `provider_no_smtp`): the next
vendor-policy job would otherwise be answered from it and never reach the vendor stage. Every other verdict is the same under both policies and is cached as ever.
Held by `TestOptOutPolicy_*` in `internal/orchestrator`, `internal/queue`, `internal/api` and `cmd/control-plane` (below).

### Idempotent bulk create: `Idempotency-Key` (partial Tier 4, owner rulings OD-6 / OD-8; migration 0019)

`POST /v1/verify/bulk` takes an OPTIONAL request header `Idempotency-Key: <key>`. **Without it nothing changes**: every POST makes its own
job exactly as before (a retried POST is a second job), the 202 has the same six keys and no new header, and nothing is stored about
idempotency (proved byte for byte by `TestBulkIdempotency_NoHeaderIsTodaysBehaviour_ByteForByte` and, at the store, by
`TestUnkeyedJobsCarryNoIdempotencyRecord`).

| Property | Rule |
|---|---|
| The key | one header value of **1 to 128 characters of `[A-Za-z0-9._:-]`**. Anything else (empty, a space, another character, 129 characters, the header given twice) is `400 validation_failed` with `details: [{"field":"Idempotency-Key","issue":"malformed"}]`, judged after authentication and **before the body is read**; nothing is created |
| The scope | the key is scoped to the **authenticated caller** (the `caller_id` of the bearer key, never anything in the body). The same key from another caller is another job; one caller's key is invisible to another |
| A repeat of the same request | returns the **original job**: `202`, the **same body byte for byte** (`job_id`, `counts`, `malformed_rows`, `malformed_rows_truncated`; `processing_paused` stays the live value), plus the response header **`Idempotent-Replayed: true`**. No second job, no second set of work items, no second set of LOG rows. A first answer, and any answer without a key, carries no such header. It stays a replay after the job has completed |
| The same key with a different request | `409` with the envelope and the code **`idempotency_key_reused`**, `details: [{"field":"Idempotency-Key","issue":"conflict"}]`. Nothing is created and the other job's id is not disclosed. The key still names the original job |
| Two requests with one key at once | create exactly **one** job: a unique index on `(caller, key)` makes the second request wait for the first transaction and then be a replay (or, if the first failed, create the job itself). A request that fails creates nothing and does **not** consume the key, so it can be retried |
| What is stored | the key, the caller and a 32-byte fingerprint of the canonical request on the job row (columns `idem_caller_id`, `idempotency_key`, `request_fingerprint`). The 202's numbers are reproduced from the job's own rows (`job_rows` is append-only), so a replay equals the first answer. The fingerprint holds no address and no unkeyed hash of one (Door 3): it digests the keyed email hash |
| Retention | a key lives as long as its job row; there is no expiry |
| A keyed job is created atomically | the job, its rows, the malformed rows' LOG rows **and its work items** commit in ONE transaction, so a repeat can never meet a half-made job. (An unkeyed job is still written in two steps, as before.) |

**What "the same request" means (the canonical request).** After JSON decoding and norm/v1: the **effective policy** (an omitted
`policy` and `"cold-email"` are one; `"cold-email-no-vendor"` is another, so the same list under the two is two requests: [Policies](#policies-the-policy-field-and-the-vendor-opt-out-adr-0024)), the `caller_ref`, the owner (from the key), the number of rows and, per row in order, its
`item_id` and its **normalised** address. So whitespace and key order of the JSON, and the case or surrounding spaces of an address,
do not matter; a different address, a different or missing label, a different order, one more or fewer row, a different
`caller_ref`, or the `addresses` shape against the `items` shape, make it **another request** (409). A **malformed** row is identified
by its position and label only (its content does not change what the job holds, an `invalid_syntax` row), so two requests that differ
only in the garbage of a malformed row are the same request. The config fingerprint and the policy version are **not** part of it, so a
retry after a deploy is still a replay.

Held by `TestBulkIdempotency_*` (HTTP), `TestSubmitBulkRowsKeyed_*` (the enqueuer, on both stores), `TestRecordKeyedJob_*` (both stores)
and, on Postgres only, `TestPGKeyedJobs_*` (the CHECK and the unique index; the forced interleave in which both database backends are
proved in flight and the second waits on the first's key, with a paired control of two different keys that make two jobs).

### Job totals: `totals` on `GET /v1/jobs/{id}` (partial Tier 4; migration-free)

The status gains one additive object, **`totals`**, over the job's **input rows**:

```json
{"job_id": "019a…", "status": "running", "complete": false, "caller_ref": "platform-job-42",
 "counts": {"total": 8, "settled": 5, "pending": 3, "cancelled": 0},
 "totals": {"submitted": 8, "settled": 5, "pending": 3, "duplicates": 2, "malformed": 2, "cancelled": 0,
            "by_status": {"valid": 1, "invalid": 3, "risky": 1, "unknown": 0}},
 "processing_paused": false, "cancel_requested": false}
```

`cancelled` (in both `counts` and `totals`) and `cancel_requested` are **additive** (0020, [ADR-0023](adr/ADR-0023-cancel-a-bulk-job-and-vendor-reachability.md)):
every key above that existed before keeps its meaning, a job that was never cancelled reports `cancelled: 0` and `cancel_requested: false`, and a
client that ignores them reads exactly the document it always read.

| Field | Exactly |
|---|---|
| `submitted` | the number of input rows the job recorded, malformed and duplicate rows included. It equals `counts.total` for every job submitted since migration 0018 and equals the 202's `counts.total`; for an older job `counts.total` keeps the old figure and `submitted` is the number of rows that exist (one per work item) |
| `settled` | the rows that **have a verdict**: every malformed row (its `invalid`/`invalid_syntax` LOG row exists from the 202), plus every row whose work item is `settled` or `dead` (a duplicate row settles with the row it repeats). It is the number of elements of `GET /v1/jobs/{id}/results` that carry a verdict status (`valid`, `invalid`, `risky`, `unknown`) at that instant, and equals `counts.settled`. **A cancelled row is not settled**: nothing was checked, so it is never counted as work done |
| `cancelled` | the rows whose work item was **cancelled** before its check began (0020; below): no verdict, **free**. `0` for every job never cancelled. A duplicate row is cancelled with the row it repeats. Equals `counts.cancelled`. Counted in **rows**, like every other number here |
| `pending` | `submitted − settled − cancelled`: the rows still to be decided (waiting, or leased and in flight). For a job never cancelled this is `submitted − settled`, exactly the figure it always was (equals `counts.pending` for a job submitted since 0018) |
| `duplicates` | the rows that repeat an **earlier** row's normalised address in this job (the rows that carry `duplicate_of`), counted from submission, settled or not. Equals the 202's `counts.duplicate` |
| `malformed` | the rows whose address did not normalise, counted from submission, settled by construction. Equals the 202's `counts.malformed` |
| `by_status` | the **settled** rows counted by verdict `status`; **always the four keys** `valid`, `invalid`, `risky`, `unknown` (zero included), the vocabulary the code owns (`describe`: `vocabularies.status`). A malformed row counts as `invalid`; a duplicate row counts under its first row's verdict |

**The identities, true in every response, in flight and after completion:** `submitted = settled + cancelled + pending`, and
`sum(by_status) = settled`. They hold because `complete`, `counts` and `totals` all come from **one consistent read** (one SQL
statement on Postgres, one lock acquisition in memory), never from two reads the drainer could separate; the handler also refuses to
serve numbers that break them (`contract_violation`). **A job is complete when every row is final, cancelled rows included**, so
after completion `pending = 0` and **`submitted = settled + cancelled`**: for a job never cancelled that is `submitted = settled`, as it
always was; for a cancelled job `settled` is the rows whose check ran and settled (the ones in flight when the cancel arrived are among
them) and `cancelled` the rest. The results are then the whole listing, `settled` of its elements carry a verdict and `cancelled` carry
status `cancelled`, and each of `by_status`, `duplicates`, `malformed` equals the count of the same thing across the results row by row
(`TestJobStatus_TotalsEqualTheResultsRowByRow_InFlightAndAfterCompletion` and, for a cancelled job,
`TestCancel_TotalsArithmetic_TheListing_AndNothingIsCheckedAfterwards`, with a paired control per kind of wrong count, and
`TestJobStatusSnapshot_*` at the store). A job in flight has `pending > 0` and still satisfies them.

### When the listing of a job's results is stable

`GET /v1/jobs/{id}/results` is a **stable listing from the moment the status route answers `complete: true`**: the elements, their
order (`ordinal`), every verdict and every byte are then immutable (a settled or dead work item never changes, the LOG rows and
`job_rows` are append-only), so two full walks, with any page size, return **identical** results
(`TestJobResults_TheListingIsStableOnceTheJobIsComplete`). For a job submitted since 0018 `complete: true` also means
`totals.pending == 0` and the listing holds exactly `totals.submitted` elements, each ordinal once. **While the job runs it is not
stable**: a row that settles later at an ordinal below a cursor already issued is never revisited by that walk, and
`next_cursor: ""` means "nothing further *as the listing stands now*", not "the job is done". Read the results after `complete` is
`true`. (A job submitted before 0018 can be `complete` with `pending > 0`, because its old `total` can exceed its rows; its listing is
stable all the same.) Since 0020 the listing also serves the rows **cancelled** before their check began, so a complete listing holds
`totals.settled` elements with a verdict status plus `totals.cancelled` elements with status `cancelled`: `totals.submitted` in all.

### Cancelling a job: `POST /v1/jobs/{id}/cancel` (owner ruling C2; migration 0020; [ADR-0023](adr/ADR-0023-cancel-a-bulk-job-and-vendor-reachability.md))

Until 0020 the module had no cancel: the platform refused to cancel a running verification job. The route is **additive**; no existing
route, field, status, code or vocabulary word changed meaning.

**The request.** `POST /v1/jobs/{id}/cancel`, no body (a body, if sent, is ignored), `Authorization: Bearer <per-caller key>`. It is
authenticated and **tenant-scoped exactly like the two job reads**: the owner is taken from the credential, a job that belongs to another
caller is indistinguishable from one that does not exist (the same `404 not_found`, byte for byte but `request_id`, never a 403), and a
`{id}` that is not a UUID is `400 validation_failed` on field `id` before the database is touched. A cancel does **not** need the queue to
be running and is **not** stopped by kill-switch Rung 4 (it takes no work and produces no verdict; it only withdraws queued work). On a
deployment whose job store cannot cancel it answers `503 unavailable`, never an empty 200.

**What it does, exactly.**

| Row of the job | What happens |
|---|---|
| **not yet claimed**: its work item is `ready` or `waiting_retry` (not leased to the drainer, not being probed) | becomes **`cancelled`**: terminal and **free**. No check ever runs for it, no verdict exists, **nothing is written to the LOG or the cache** and nothing is sent to a vendor, and its plaintext address (the queue's one bounded exception, DR-4) is purged in the same transaction. A row that repeats such a row's address (`duplicate_of`) is cancelled with it |
| **already leased or in flight**: the drainer holds its work item | **finishes and settles normally**, exactly as before: its result is reported once, as a verdict. The cancel does not touch it |
| **leased but not yet started**: the drainer leased a batch and has not reached this item | **not probed**: the drainer asks the store, immediately before each probe, whether the item's job was cancelled, and if so ends the item as `cancelled`. So no probe *starts* after the cancel committed; a probe whose gate was passed *before* the commit is "in flight" and finishes |
| **settled, dead or malformed already** | unchanged (final already) |
| a **retry**: an in-flight item whose check comes back greylisted or timed out and would be requeued, or whose lease expires and is reclaimed | a retry is a new probe, so for a cancelled job the item ends `cancelled` instead of returning to the queue. It is never resurrected by a lease expiry or a requeue |

Nothing claims a cancelled item afterwards: the claim excludes it in **the same statement that leases** (its own status, and the job's
`cancelled_at`), and a holder of a stale lease on a cancelled item cannot settle or requeue it (`ErrLeaseLost`, its result is discarded).
After a stop or crash the leased batch that died with the process is ended `cancelled` by the reclaim sweep once its lease is one TTL old
(`operator-runbook.md` §5.2), so such a job completes one lease TTL after the cancel, not at once.

**The answer.** `200` with the job's status (the same body as `GET /v1/jobs/{id}`, read in one consistent snapshot taken after the cancel)
plus **`cancel_outcome`** and, since ADR-0025, **`remaining`** (below):

| `cancel_outcome` | Means | State change |
|---|---|---|
| `cancelled` | this call cancelled the job: `cancel_requested` is now `true` and every unclaimed row is `cancelled`, or is counted in `remaining` when the sweep ran out of its time budget (below) | yes |
| `already_cancelled` | the job was already cancelled by an earlier call (a repeat is **never an error**) | none |
| `already_complete` | every row was already final before this call, so there was nothing to cancel; **the job is not marked cancelled** (`cancel_requested` stays `false`) | none |

```json
{"job_id": "019a…", "status": "running", "complete": false, "caller_ref": "platform-job-42",
 "counts": {"total": 10, "settled": 4, "pending": 2, "cancelled": 4},
 "totals": {"submitted": 10, "settled": 4, "pending": 2, "duplicates": 1, "malformed": 1, "cancelled": 4,
            "by_status": {"valid": 3, "invalid": 1, "risky": 0, "unknown": 0}},
 "processing_paused": false, "cancel_requested": true, "cancel_outcome": "cancelled", "remaining": 0}
```

**The sweep is bounded, and `remaining` says how much is left (ADR-0025; additive).** A cancel commits `cancel_requested` **first**, in a short transaction, and then moves
the job's unclaimed rows to `cancelled` in chunks of 5,000, each its own transaction, until none is left or the call's **time budget** (`TM_CANCEL_SWEEP_BUDGET_MS`,
default 8000 ms, below the platform's 15 s per attempt) is used. A job of a few thousand rows is swept inside the call, as before, and `remaining` is `0`. A job of tens of
thousands of rows may not be: the call then answers `200`, with the **same** `cancel_outcome` it would have given, and `remaining` is the number of the job's work items still
waiting to be swept (`ready` or `waiting_retry`; one per distinct address, the rows of a repeated address sharing one; items in flight are **not** counted, they finish and
settle). What a caller can rely on:

- **`remaining > 0` is not an error and the job is not stuck.** From the moment the first call returned, **nothing of the job can be claimed or probed** (the claim excludes the
  items of a cancelled job in its own statement), so the unswept rows cost nothing and are checked by nobody. They are swept by the next repeat of the call (each repeat
  answers `already_cancelled` and sweeps another budget's worth) and by a maintenance loop in the module, so a job converges even if no caller repeats.
- **`complete` is the end.** While rows are unswept the job is **not** `complete` (they are not final) and `pending > 0`; it becomes `complete` once the unswept rows and the
  in-flight rows are final. A caller that already repeats the cancel until `complete` (the platform does) needs no change; one that wants to stop earlier may stop repeating when
  `remaining` is `0` and wait for the in-flight rows.
- **A call that is cut off by its caller keeps its progress.** Every finished chunk is committed, `cancel_requested` stays `true`, and the next call continues from there; before
  ADR-0025 a cut-off call rolled the whole sweep back and the next one started over, which is how a cancel of a 100,000-row job never finished.
- **The budget is a bound, not a hope** (ADR-0025, round 3). A call stops starting chunks it does not expect to finish inside the budget, and abandons a wait for a database connection, or a
  chunk after its first, at the budget plus half of it (a second at least); the chunks it had finished stay. The time of the answer's own read (the job's status) comes on top, and
  every call writes one log line saying where its time went (`Docs/operator-runbook.md` §5.3a).
- `remaining` is on the **cancel answer only**; `GET /v1/jobs/{id}` is unchanged. It is `0` for `already_complete`. `describe` lists it in `job_cancel_response`.

**The arithmetic.** In every answer and every status read, `totals.submitted = totals.settled + totals.cancelled + totals.pending` (and the
same in `counts`: `total = settled + cancelled + pending`). A job is **complete when every row is final, cancelled included**, and then
`pending = 0` and **`submitted = settled + cancelled`**: every row has exactly one final state, and the rows the platform pays for are
exactly `settled` (those with a verdict), never `cancelled`. `complete` becomes `true` once the in-flight rows have settled, which is
when the listing is stable. The handler refuses to serve totals that break the identity (`contract_violation`).

**A cancelled row in the results.** `GET /v1/jobs/{id}/results` serves it in the verdict object's shape, so a consumer that parses a
verdict parses it, with a status and a reason of its own and **no verdict**:

```json
{"api_version": "v1", "status": "cancelled", "reason": "cancelled_by_caller", "confidence": 0, "recommendation": "review",
 "email": "", "domain": "acmecorp.com", "flags": {}, "signals": {},
 "meta": {"request_id": "", "checked_at": "", "latency_ms": 0, "policy": "cold-email", "policy_version": 1,
          "verifier_ip": null, "node_id": null, "engine_version": null, "config_fingerprint": null, "from_cache": false},
 "raw": null, "ordinal": 5, "item_id": "row-5"}
```

`status: "cancelled"` and `reason: "cancelled_by_caller"` are **not** members of the verdict vocabularies (`vocabularies.status` and
`.reason` in `describe` are unchanged, and the LOG's and the cache's CHECK constraints still refuse them: a verdict is never cancelled). They are the
words of their own vocabularies, `non_verdict_status` and `non_verdict_reason`, which `describe` publishes. A consumer that does not know
them treats the status as `unknown` and the reason as opaque, as Door 1 already says of every unrecognised value. `confidence` is `0`, and
`recommendation` carries the neutral `review` only so that the key holds a legal value: it is **not an assessment** (the address was never
checked). The element carries no address (Door 3); its `domain` and `meta.policy*` are the work item's own.

**What is proved where.** The cancel is held by `internal/api` `TestCancel_*` (in memory: the arithmetic, the listing, idempotency, tenancy, the
element, the existing shapes unchanged, and the store-level suite for the claim, requeue, reclaim, stale settle and the drainer's gate, each with
a paired control), by `TestPGCancel_*` over **real Postgres** (the same store suite, the races of a claim, a requeue and a reclaim against
the cancel, and the fixture test below), by `store.TestRuntimeAsVerifyApp/cancel_job_lifecycle` (the statements as the runtime login) and by
`migrate.TestMigrate_0020*`. **The exit test** (`TestPGCancel_ARunningJobStopsProbingAtTheSMTPFixture`, with an in-memory twin that needs no
database): a 40-row job is cancelled over HTTP while it runs, the probes are **counted at a real SMTP listener** (a TCP server the test owns,
counting `RCPT TO` per recipient on arrival): after the cancel returned at most the one probe whose gate preceded the commit reaches the
listener, and the count is then constant for 22 queue polls; every recipient is probed at most once; the recipients probed are exactly the
rows that settled and the rest are `cancelled`; `submitted = settled + cancelled`; a second cancel is `already_cancelled` with the same
state; another caller's cancel is the 404 of an absent job; and the same job not cancelled ends with every item settled and every recipient
probed once. **One honest limit:** the step the drainer calls to check one address is, in production, the orchestrator talking to a verifier
**node** (Ruby truemail), which this module's Go CI does not start; in that test it is a client speaking real SMTP over a real TCP socket to the
counting listener. The module's own socket-level node harness (`verifier-node/truemail-rack/test/p2`, `smtp_mock`) is Ruby, runs out of band and is
not in CI; the cancel through the node itself is therefore not run by CI.

**The bounded sweep (ADR-0025) is held by** `TestCancel_ABoundedSweepAnswersRemaining_*` and `TestCancel_RemainingIsOnEveryAnswer_*` (the handler in memory: `remaining`, the
claim refusing the unswept rows, repeats converging, the describe schema, each with a paired control), by the last subtest of the store suite that both stores meet, by
`TestRunCancelSweepMaintenance_*` (the maintenance loop), and, over **real Postgres at 100,000 rows through the handler with the platform's 15 s request timeout**, by
`TestPGCancel_AHundredThousandRowJob_IsCancelledInTime_AndEverythingReadsBackFast` (one call answers in under 12 s, repeats converge inside 60 s, the status route says
complete with 100,000 cancelled, and the results walked in pages of 1,000 serve every row once with each page fast; every duration is logged),
`TestPGCancel_TheRealShape_*` (the shape of the real stack: a keyed bulk job, a real drainer, a status poller, autovacuum on, a 45 s client timeout; one call under 12 s, complete within 25 s, every duration logged),
`TestPGCancel_ASlowStack_NeverLosesProgress_AndConvergesByRepetition` (the same on a stack made slow on purpose, including a call cut off mid-sweep that keeps its chunks) and its
paired control `TestPGCancel_Control_TheSingleStatementSweepLosesEverythingWhenTheRequestTimesOut` (the pre-0025 algorithm, under the same slowness and a deadline, keeps nothing).
**The honest limit:** those three, `store.TestRuntimeAsVerifyApp/cancel_sweep_bounded` and `TestBuildAPI_StartsCancelSweepMaintenance` need a database and run only in CI; the
figures they log are the CI runner's, not the production stack's, and the slow-stack test fixes its per-row cost by construction rather than measuring a disk.
**A second finding, in the drainer's claim (ADR-0025, "Amendment: the claim's shape").** On a table with no statistics (a 100,000-row job seconds after its bulk insert) the claim's old
`UPDATE … WHERE id IN (SELECT … LIMIT … FOR UPDATE SKIP LOCKED)` could run as a nested loop that re-executed the subquery per row, held thousands of row locks for tens of seconds and
starved the sweep, so a big job never drained. The claim and the sweep chunk now choose their rows once in an `ARRAY(subselect)` and reach the table by primary key, under a plan guard (ADR-0025, amendments 1 and 3); `store.TestPGClaim_*` and `store.TestPGStaleStats_*` hold it
over real Postgres on exactly that table, with a paired control that runs the old statement and must be cancelled by a 15 s timeout (CI only; not run where it was written).

### Job ids and the results cursor are validated, not guessed (close-out A3)

A `{id}` that is not a UUID (its canonical 8-4-4-4-12 form, hex digits of either case) is **`400 validation_failed`** with
`details: [{"field":"id","issue":"malformed"}]` on **every** route that takes one (`GET /v1/jobs/{id}`, `GET /v1/jobs/{id}/results` and,
since 0020, `POST /v1/jobs/{id}/cancel`), after authentication and **before the database is touched** (it used to reach Postgres and come back as a
`500 internal_error`). A well-formed id that names no job, or another caller's job, is still the `404 not_found` of tenancy, and a
known id works (`TestJobRoutes_ANonUUIDJobIDIs400WithTheEnvelope_AndNeverReachesTheStore`, one case per route, with those controls).
A results `cursor` that is not one this service issued was already, and stays, `400 validation_failed` on field `cursor`
(`TestJobResults_AGarbageCursorIsA400NotA500`); it is checked after the tenancy 404.

### `GET /v1/describe` (partial Tier 4)

Authenticated like the bulk and job routes (a **per-caller key**; the legacy static token is refused, 401). It reads no database and serves no secret (the one thing it reads from outside the configuration is the PRESENCE of the vendor key variable, for `vendor_fallback`, below). The body is in the shape family of modules 2 and 3:

| Key | Content |
|---|---|
| `module`, `api_version` | `"verify"`, and `"v1"` derived from the served `/v1` routes (never typed; a table whose versioned routes disagree names none) |
| `capabilities` | `sync_verify`, `bulk_verify`, `idempotent_bulk_create`, `job_totals`, `job_cancel` (0020): `true`; `quote`, `run`, `report`: `false` (no verb parity was built; what is charged depends on the answer, so module 1 has nothing to quote) |
| `routes[]` | every served route, **derived from the same table the router serves**: `{id, method, path, auth, description, request_schema_ref?, response_schema_ref?}`; `auth` is `per_caller_key`, `per_caller_key_or_legacy_token` or `none`. A served route cannot be undescribed and a described route cannot be unserved (`TestDescribe_EveryServedRouteIsDescribedAndNothingElse`, both directions, each with a paired control) |
| `schemas` | JSON-schema-like fragments of every request and response body; where a value set exists the schema says `vocabulary: <name>` instead of repeating it. Held against **real responses** of the real handlers by `TestDescribe_SchemasMatchRealResponses` |
| `vocabularies{}` | `{name: {source: "module_constant", values[], fields[]}}` for `status`, `reason`, `recommendation`, `failure_origin`, `smtp_skipped_reason`, `job_status`, `submit_status`, `detail_issue` and, since 0020, `non_verdict_status` (`cancelled`), `non_verdict_reason` (`cancelled_by_caller`) and `cancel_outcome` (`cancelled`, `already_cancelled`, `already_complete`). The first eight are unchanged: `status` and `reason` are what the LOG stores and stay the verdict vocabularies, and the words of a cancelled row live in the two `non_verdict_*` ones (`internal/vocab/cancel.go`). **Every value list is built from the code's own constants** (`internal/vocab`, the issue slugs of `errors.go`), never retyped; `TestDescribe_VocabulariesAndErrorCodesEqualTheCodesOwn` compares the endpoint with them and has a paired control (a value removed from the describe source turns it red). The node lifecycle (`provisioning`/`active`/…) is deliberately **not** published: it never appears in a response, and the two-vocabulary rule keeps mechanics out of the caller's view |
| `error_codes[]` | `[{code, http_status}]` sorted by status then code, **derived from `codeStatus`**, the map the error serializer resolves a status from, so it can neither omit an emittable code nor invent one. The fixed message is not published |
| `idempotency` | the contract above in machine form: the header, its pattern, the scope, the replay response header and the code a reused key answers with |
| `vendor_fallback` | **additive** (0020, owner ruling C3): `{"reachable": <bool>}`, and **additive again** (ADR-0024): `{"reachable": <bool>, "opt_out_policy": "<policy key>"}`. Can an answer from the external vendor (ZeroBounce) happen **now**, and which policy key opts a job out of it? See below |

**`vendor_fallback.reachable`.** `true` only when **every switch the external-fallback stage itself requires is on at this moment**: the
fallback rung (`TM_FALLBACK_MODE=enabled`; `off` is the global-fallback-kill and forces `false` over everything else), the DPA confirmation
(`TM_EXTERNAL_DPA_CONFIRMED=true`), the vendor key present in the environment variable the key dial names, a daily spend cap above zero
(`TM_EXTERNAL_DAILY_SPEND_CAP`; `0`, the default, sends nothing), the adapter accepting its configuration (base URL, timeout), and the policy
opting in (its `external` block names a vendor, is enabled and routes at least one residue class). It is computed **per request** (nothing is
cached; the module has no hot reload, so a change of a dial is a restart, but the environment is read at each request) and it is
**`external.Gate.Reachable()`, the one predicate the stage itself is wired from** (`internal/external/gate.go`;
[`vendor-zerobounce.md`](vendor-zerobounce.md) §2a): `TestVendorGate_*` and `TestStage_CallsTheVendorExactlyWhenTheGateIsReachable` run the
real wiring and the real stage over every switch and require a vendor request exactly when the field says `true`. **A caller learns whether,
never how**: the object carries no key, no variable name, no reason and no word that says which switch is off (PROJECT_RULES §3: no mechanics or cost structure
in a caller-facing field). It is about **configuration**, not state: it does not read the database, so it says nothing about the day's spend already
used against the cap or an open circuit breaker, and nothing about whether a particular address reaches the stage (only a residue verdict does). It is what a
caller deciding whether a job should reserve the vendor's price at preview and confirm needs, never a promise that a vendor answer will happen.
Held by `TestDescribeVendorFallback_*` (every switch off alone is `false`, all on is `true`, the same server flips when the environment does, no
secret in the body, no other top-level key of `describe` changed).

**`vendor_fallback.opt_out_policy`** (ADR-0024; **additive**: `reachable` and every key above keep their meaning). The key of the second served policy,
`"cold-email-no-vendor"`: the policy a platform names in a job's `policy` to opt that job out of the vendor (see "Policies" above). It is present **exactly when the
module serves that policy and whatever `reachable` says**: with the fallback switched off, with the cap at 0, with the global-fallback-kill pulled, the key is there, so the platform can
read it at any time and need not wait for the vendor to become reachable. A job under it cannot reach the vendor even when `reachable` is `true`. It is a policy NAME (the string
a result carries in `meta.policy`), never a key, a switch or a reason (PROJECT_RULES §3). Held by `TestOptOutPolicy_DescribeCarriesTheKey` (present with the vendor reachable,
never switched on, killed and capped at 0; absent when the module serves no second policy; the published key is servable and is the one results carry) and
`TestDescribeVendorFallback_RevealsNothingAndChangesNothingElse` (the object is exactly `{reachable, opt_out_policy}`).

The body holds no secret (`TestDescribe_HoldsNoSecret` wires run-time-generated canaries for every secret the server holds and scans the
body, with a control that finds a planted one).

**`/readyz` body.** `status` (`ready`/`not_ready`), `ready` (bool, the same answer), `checks{}` (booleans: `pepper`,
`db`, and `queue` on a process whose boot reached the queue wiring), `at`, and the older `config`, `pepper`,
`supabaseKey`, all unchanged. When the queue is declared not ready (no `TM_QUEUE_ADDR_KEY`, a key that does not
build the cipher, or a drainer that cannot be built) the body also carries an additive top-level
`"reasons": ["queue: <why>"]`, a JSON array of strings that is **omitted entirely** when there is nothing to say.
The exact reason texts are in [`operator-runbook.md`](operator-runbook.md) §6.1.

**The `/v1` prefix is LOCKED** (build-plan §1.1, URI-path versioning). A breaking change means
`/v2`, never an in-place edit — which is the same rule `verdict.APIVersion` enforces on the body.

### Auth: the `Bearer` scheme is MANDATORY (fix-plan item 15b)

Every authenticated route takes `Authorization: Bearer <token>`. **A scheme-less bare token is
rejected**, on both credential kinds (per-caller key and the legacy static token) and both surfaces
(sync and bulk). The scheme name is matched **case-insensitively**, so `bearer`/`BEARER` are accepted:
RFC 9110 §11.1 makes the scheme case-insensitive, both senders already do this
(`platformapi/auth.go`, `adminapi/auth.go` — `strings.EqualFold`), and M1 alone used to reject a
conforming request. Closing the laxness and fixing that strictness were the same edit; a
case-sensitive fix would have swapped one cross-module divergence for another.

The ruling predates the fix twice: **OQ-13**, resolved "Bearer for `/v1/verify`"
(`history/phase-1-foundations-spec.md:774`), and `canonical-module-contract.md` §1 clause 1, which names M1's
laxness explicitly. No ADR is owed.

**Why it survived a full audit — the comment, not the code.** The old `trimBearer` fell through to
`return h` for any header lacking the prefix, justified by "the front door is bearer; the verifier-node
token is raw — kept distinct per P1 §3.5.4". Both halves are true and they describe **opposite
directions**: the raw node token is sent *outbound* by `internal/node/*_client.go` and validated by the
Ruby node (`wrapper/app.rb:176`, stock `AccessToken`). It never arrives at this package. `trimBearer`
had exactly one caller — the inbound front door — so the clause mentioning raw tokens did no work at
the only site that ran. A comment explaining why a laxness is acceptable is the most durable kind of
laxness.

A scheme-less credential now lands on the same path as no credential at all: `presented == ""` skips
the per-caller branch and fails the static branch's non-empty guard, so it is `unauthenticated` (401)
rather than being compared against a secret, and the envelope never echoes what was presented.

Held by `control-plane/internal/api/bearer_scheme_test.go` (3 tests, 9 cases), break-verified with two
splits that are **not** what they read like: **B110** (fallback restored) reddens only the two *bare*
cases — `Basic …` and `Bearer…`-no-space stay green, because with the fallback they are rejected for
the wrong reason (compared whole, matching no secret); **B111** (case-sensitive `CutPrefix`, the naive
fix) reddens *only* the case test while every refusal case stays green; **B112** (always return `""`)
reddens both authenticating tests; **B113** (static compare neutered) reddens only the positive
control, which is what makes it non-redundant with the case test.

### `api_version` is DERIVED and never invented (fix-plan item 14, M1's own half)

Item 14's property, identical in all three modules: **declare the version once, derive what you
publish from it, and refuse rather than emit a version you cannot vouch for.** M1 declares it once as
`verdict.APIVersion` and enforces it with `verdict.Response.Valid()`, which every writer calls before
the write. Both senders derive theirs from the served route table instead; the property is the same,
the mechanism differs per module.

**The gap this closed, found by adopting the senders' gate rather than by reading the code.** §7.4
promises a bulk result is byte-identical to a sync verdict. The sync path honoured that —
`handleVerify` refuses a response failing `Valid()` (`api.go:328`, `contract_violation`). The bulk
results path did **not check at all**, and `verdictFromRow` coerced a missing `api_version` to `"v1"`:

```go
APIVersion: firstNonEmpty(row.APIVersion, "v1"),   // REMOVED
```

So the two halves of one promise had different enforcement, and the weaker half was the one serving
stored, PII-adjacent rows. The coercion was worse than a missing check because it was
**self-concealing**: it guaranteed the field always looked right, so no caller-side check could ever
observe it missing. `firstNonEmpty` was deleted along with it — a helper whose only purpose is to
invent a default invites re-introducing the defect at the next field that looks empty.

**The bad row is reachable, not hypothetical.** `migrations/0001_verifications.sql:41` declares
`api_version text NOT NULL` with **no CHECK**, and status/reason/recommendation/confidence are
likewise unconstrained at the column level. An older build, a partially-applied migration, or a
future `/v2` writer each produce a row this surface must refuse.

**What a caller sees.** `GET /v1/jobs/{id}/results` answers `contract_violation` (500) if **any** row
on the page fails `Valid()`, and ships no partial page. Failing the page is deliberate: filtering the
bad rows out would look friendlier and be silent data loss — a page that quietly omits rows is
indistinguishable from one whose omitted rows were never submitted, and `next_cursor` still advances,
so the caller has no field to detect it by. Tenancy still short-circuits first: a job that is absent
or another caller's is `not_found` before the page is read, so the refusal code cannot become a
cross-tenant oracle.

Held by `control-plane/internal/api/job_results_contract_test.go` (8 tests), each break-verified:
B106 restored the coercion (only the empty-version cases went red, proving the other four control the
missing `Valid()` call independently), B107 deleted the `Valid()` branch (all five refusal cases red,
positive control green), and B109 replaced the page refusal with a per-row skip plus an
all-rows-bad check — which left every single-row case green and only
`TestJobResults_ARefusedRowFailsTheWholePage` red, which is that test's whole reason for existing.

### Not served, deliberately

- **No `/metrics`.** `internal/metrics` computes block/unknown/cache rates and latency percentiles
  with no HTTP exposure. That is fix-plan item 15b, open, and listed here so its absence reads as a
  known gap rather than an oversight.
- **No platform-facing admin surface, and no `quote` / `run` / `report`.** M1 serves a **partial** Tier 4 (owner rulings OD-6 / OD-8, 2026-11-18): `describe`, an idempotent bulk create and `totals` on the job status, all above; the full verb parity was declined (what is charged depends on the answer, so a quote would be an estimate); see
  `../../coldmail-platform/alignment-fix-plan.md`.

---

## Errors

Every error body from a handler in this package is the item-18 envelope, written by the one
serializer in `internal/api/errors.go`:

```json
{"error":{"code":"validation_failed","message":"One or more fields are invalid.",
          "details":[{"field":"email","issue":"required"}],
          "request_id":"01997f4e-...-7000-8000-..."}}
```

`code` is machine-readable and additive-only; `message` is a curated constant, never interpolated
from input; `request_id` is a UUIDv7 valid in the LOG's `uuid` column, so the body, the LOG row, and
the one log line an operator greps all name the same id.

| Code | Status | Means |
|---|---|---|
| `unauthenticated` | 401 | Missing or invalid credentials |
| `validation_failed` | 400 | A field is missing, malformed, or out of range. `details[].issue` is one of `required`, `malformed`, `out_of_range`, `not_found`, and (bulk, 0018) `conflict` (both `addresses` and `items` given) and `duplicate` (a repeated `item_id`; the field is `items[N].item_id`). Since 0019 it is also the answer to a job id that is not a UUID (field `id`, issue `malformed`) and to a bad `Idempotency-Key` header (field `Idempotency-Key`, issue `malformed`) |
| `not_found` | 404 | No such resource — **or** it belongs to another caller (tenancy scoping, D1: the two are indistinguishable on purpose) |
| `method_not_allowed` | 405 | A real path, a verb it does not serve |
| `idempotency_key_reused` | 409 | (0019) The `Idempotency-Key` of `POST /v1/verify/bulk` was already used, by this caller, for a **different** request. Nothing was created. A repeat of the *same* request is not an error: it is a 202 with `Idempotent-Replayed: true`. M1-only (the senders have no key on a create) |
| `payload_too_large` | 413 | Over the §7.5 submission cap |
| `unavailable` | 503 | This deployment is not wired (no pepper, no reachable DB) — page someone |
| `paused` | 503 | An operator pulled kill-switch Rung 4 — retry later, page nobody |
| `internal_error` | 500 | An unexpected failure |
| `contract_violation` | 500 | A Door-1 shape check failed; never lost in generic 500 noise |

`unauthenticated`, `validation_failed`, `not_found`, `paused`, and `method_not_allowed` are spelled
BYTE-IDENTICALLY to the senders' codes so a platform client's error handling is one switch across
three modules; that is asserted by
`TestErrorEnvelope_CodesSharedWithTheSendersMatchByteForByte`, not assumed.

### 405 and 404 come from this module, not from ServeMux

**Found while adopting the senders' gate (item 14), and it is the same defect module 3's audit D17
found in module 3.** Before this change, every wrong verb and every unknown path on M1 was answered
by `net/http.ServeMux` itself:

```
GET     /v1/verify   -> 405 text/plain  "Method Not Allowed\n"   (no code, no request_id)
DELETE  /healthz     -> 405 text/plain  "Method Not Allowed\n"
GET     /v1/nope     -> 404 text/plain  "404 page not found\n"
```

So a client doing `body.error.code` on any non-2xx got a nil deref on those paths, and there was no
`request_id` to correlate — the exact operational gap item 18 was built to close, surviving in the
one place item 18 could not see, because it never reached a handler. Both are now the envelope:
`method_not_allowed` with a correct `Allow` header, and `not_found` for an unknown path.

`OPTIONS` is served on no route: Go's ServeMux does not auto-answer it, and this module has no CORS
surface. An `OPTIONS` request therefore gets `method_not_allowed`, which is what the wrong-verb tests
probe with.

---

## Appendix A — Reading a verdict (what each field means, in plain language)

*Folded in from the former end-user guide (kept whole in [`history/USER_GUIDE.md`](history/USER_GUIDE.md)) and corrected
against the code on 2026-11-13. This appendix has no route rows; the route table above is the only thing
`TestRoutes_ServedSetMatchesTheDocumentedSet` reads.*

Each result has four parts: a **status** (the headline answer), a **reason** (the single most important cause), a
**confidence** (0–100, how strongly the evidence supports the status) and a **recommendation** (what to do next). The
vocabulary is frozen and additive-only: a value means the same thing today as on the first day the system ran, so you can
build rules on it. An unrecognised `status` should be treated as `unknown` and an unrecognised `reason` as opaque.

### A.1 The four statuses

| Status | What it means | In practice |
|---|---|---|
| **valid** | Positive evidence the mailbox can receive mail. | Safe to send. |
| **invalid** | Positive evidence it cannot. | Don't send. |
| **risky** | Real enough to accept mail, but sending carries elevated risk (a shared inbox, a throwaway address, a domain that accepts everything, a provider that will not say). | Send with care, or review. |
| **unknown** | We could not determine the answer. | Honest, not broken — see A.3. |

`invalid` is reserved for actual evidence of non-deliverability (bad syntax, no mail host at all, a null MX, a confirmed
no-such-mailbox). **An address we merely could not check is never `invalid`** — blocked, rate-limited, greylisted, timed-out
and "our own DNS failed" all come back `unknown` or `risky`. That protects you from silently discarding good contacts.

### A.2 The reason — the common ones

- **invalid_syntax** — not a well-formed address.
- **invalid_domain / no_mx** — the domain has no mail host: no MX *and* no A/AAAA record (a domain with only an A/AAAA
  record is treated as receiving mail at that host, RFC 5321 §5.1, and is **not** `invalid`), or it publishes a null MX
  (**null_mx**).
- **dns_error** — our DNS lookup failed; the answer is `unknown`, never `invalid`.
- **mailbox_not_found** — the mail service said this mailbox does not exist.
- **mailbox_full** — the mailbox exists but is over quota (a real mailbox, so a `valid` result).
- **role_account** — a shared inbox (`info@`, `sales@`) rather than a person.
- **disposable** — a throwaway address: real today, likely gone tomorrow, so **risky** and never `invalid`.
- **catch_all / accept_all** — the domain accepts mail to every address, so this particular mailbox cannot be confirmed.
- **provider_no_smtp** — a large mailbox provider that does not reveal whether a mailbox exists (A.4); we did not probe it.
- **greylisted · smtp_blocked · smtp_timeout · smtp_error · connection_failed** — the probe could not get an answer
  (`unknown`/`risky`); retry later. Every one of them says **who** failed in `signals.failure_origin` (A.7).
- **unknown_error** — we could not compute this address at all (our node, key or policy failed on it repeatedly), so
  the item was settled as `unknown` rather than left pending forever. Always `signals.failure_origin = "own"` and
  `signals.error_capped = true` (A.7).
- **non_public_mx** — the domain's mail host resolves to a non-public address (loopback, a private range, cloud
  metadata, …). We refuse to connect to such an address, so the result is `risky`, never `invalid`, and is not cached.
- **external_verified · historical_bounce** — provenance values for a rented third-party answer (capped at `risky`) and
  for an address with confirmed earlier bounces. They tell you where an answer came from, not an extra mailbox fact.
- **plausible** — the address looks deliverable and nothing is wrong, but there is no positive proof either way.

### A.3 What `unknown` means — and why it is a good answer

`unknown` means we could not obtain reliable evidence and are saying so instead of guessing. A fake `valid` costs a bounce
(and enough bounces damage your ability to reach anyone); a fake `invalid` costs a real customer you never contact again;
an honest `unknown` costs a moment's judgment and is recoverable — send cautiously, verify again later, or hold. A verifier
that never returns `unknown` is not more capable; it is guessing where this one is honest. Treat `unknown` as "proceed with
caution."

### A.4 Confidence, and the addresses nobody can determine

**Confidence is how strongly the evidence supports the status — not a probability of delivery** (80 does not mean "80%
deliverable"; delivery also depends on the recipient's spam filter, whether they muted you, whether their mailbox fills up
tomorrow). A `risky` at 60 and a `valid` at 60 are not equally good: the status is the headline, confidence refines it.

Some addresses are inherently undeterminable, because of how email works: the largest consumer providers deliberately do
not reveal whether a mailbox exists (we return `risky`, honestly), and catch-all domains accept everything, so "accepted"
says nothing about one mailbox (we return `risky / catch_all`). A system that returns a confident `valid` here is
overstating what it knows.

### A.5 The recommendation

| Recommendation | Meaning |
|---|---|
| **send** | The evidence supports delivery. |
| **review** | Worth a human look, or send with care. |
| **skip** | Don't send — proven undeliverable, or the risk outweighs the benefit. |

It follows the status honestly and is checked in code (`vocab.ComposabilityOK`): `invalid ⇒ skip`; `valid ⇒ send` or
`review`; `risky` and `unknown ⇒ review` or `skip`. You are free to apply your own thresholds.

### A.6 Two worked examples

> **status:** risky · **reason:** catch_all · **confidence:** 45 · **recommendation:** review
> *The domain accepts all mail, so this exact mailbox cannot be confirmed. Probably deliverable, no proof of the specific
> recipient — review before sending, especially for a cold, reputation-sensitive campaign.*

> **status:** valid · **reason:** mailbox_full · **confidence:** 88 · **recommendation:** send
> *The mailbox exists — it is over quota, which only a real mailbox can be. Safe; it may just be temporarily full.*

### A.7 When an answer could not be produced: who failed, and why SMTP did not run

Three additive keys in `signals` (Door 1: the bag is open, every consumer ignores keys it does not know). None of them
changes a status, reason, confidence, recommendation, caching decision or retry; they only say more about a result.

**`signals.failure_origin`** — present on **every `unknown`** result, in the response and in the log row. Exactly three values:

| Value | Means | Typical cause |
|---|---|---|
| `own` | the cause is on our side of the wire | our verifier node unreachable or erroring, our resolver unreachable or timing out, a policy or reputation block against our IP, an item we could not compute |
| `remote` | the recipient's side provably caused it | their server answered with an SMTP reply code (a 4xx greylist, an ambiguous 550), or accepted the connection and then did not answer; their domain's DNS failed behind a working resolver of ours (SERVFAIL) |
| `undetermined` | M1 cannot prove either side | the connection never opened (our egress blocked and their refusal look identical), a session that dropped with no reply, an unclassifiable DNS error |

The default for anything not proven is `undetermined`, never `remote`. A consumer must treat an unrecognised value as
`undetermined`. The complete mapping — every code path that yields an `unknown`, the evidence it rests on, the file and line of
the branch and the test that covers it — and the list of cases that cannot be classified honestly is
[`failure-origin.md`](failure-origin.md).

The key also appears, as `own`, on a non-`unknown` result that is a **degraded cheap-only fallback caused by us**: a `risky`
answer whose `signals.smtp_skipped_reason` is one of `no_eligible_node`, `audit_red`, `warmup_cap`, `rate_limited` or
`smtp_unwired`. It is never present on a normal answer.

**`signals.smtp_skipped_reason`** — present when the SMTP probe did not run for a `risky/plausible` residue. An open, additive
string enum; the tokens today:

| Token | Meaning | Cached? |
|---|---|---|
| `no_eligible_node` | no verifier node is eligible for SMTP (health or routing gap) | no |
| `audit_red` | the node pool is red | no |
| `warmup_cap` | the node is at its warm-up cap | no |
| `rate_limited` | every eligible node is at its per-provider cap | no |
| `smtp_unwired` | the SMTP stage is not wired in this process at all (SMTP disabled, or no node or config could be fetched at boot). Before this token existed such a result was indistinguishable from a genuine cheap-layers answer | no |
| `provider_mx_routed` | a large provider that is deliberately never probed (`risky/provider_no_smtp`): a settled answer, not a failure | yes |

Every token except `provider_mx_routed` marks a result that is **not what a working M1 would have answered**; none of them is
cached, so the address is probed afresh once the cause clears.

**`signals.error_capped`** — `true` only on a result the queue settled because the item could not be computed (a policy,
decryption or compute error) on `TM_QUEUE_ERROR_MAX_ATTEMPTS` attempts (default 5). Such a result is
`unknown` / `unknown_error`, confidence 10, recommendation `review`, `failure_origin = "own"`, and is not cached. It is a
terminal state: the item appears in the job's results and the job can complete, where before such an item was retried forever
and the job never did.

The principle behind all of it: **we tell you what we can prove, and tell you honestly when we cannot prove anything.**
