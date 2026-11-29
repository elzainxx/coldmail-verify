# ADR-0025 — The cancel sweep is bounded: `cancelled_at` first, then the unclaimed rows in chunks (`remaining`, `TM_CANCEL_SWEEP_BUDGET_MS`)

- **Status:** ACCEPTED (2026-11-29) — Phase 8 chunk A1, on a finding of the platform. **AMENDED 2026-11-29 (round 2):** the claim statement and the sweep chunk are `MATERIALIZED` CTEs, see "Amendment: the claim's shape" below. **AMENDED again (round 3):** the budget is a hard bound, the chunk adapts, two workers, a pool of at least 12, the timing line, see "Amendment 2: the real shape". **AMENDED again (round 4):** the claim, the sweep chunk and every read a big job runs no longer depend on the table statistics (an `ARRAY(subselect)` instead of a join to the picked set, and a plan guard), see "Amendment 3".
- **Kind:** additive behaviour change and one additive response key. **No door is reopened.** Door 1 gains one key (`remaining`) on the cancel answer and nothing else;
  Door 2 (the LOG) is not touched; Door 3 is unchanged (a swept row's plaintext is still purged in the statement that cancels it); Door 4 gains no word; Door 5 is untouched.
  No migration: no table, column, index, grant or constraint changes.
- **Deciders:** the Phase 8 lead.
- **Amends:** [ADR-0023](ADR-0023-cancel-a-bulk-job-and-vendor-reachability.md) (the cancel is no longer one transaction; every guarantee that ADR states is kept, see "What does not change").
- **Governs:** `control-plane/internal/store` (`postgres_cancel.go`: `CancelJob`, `markCancelled`, `sweepJob`, `SweepCancelledJobs`, `SetCancelSweep`; `cancel_maintenance.go`;
  `mem_cancel.go`; `JobSnapshot.Unswept` and `statusSnapshotSQL`) · `internal/api` (`handleJobCancel`, `describe.go`) · `internal/config` (`TM_CANCEL_SWEEP_BUDGET_MS`) ·
  `cmd/control-plane` (`startCancelSweepMaintenance`) · and, since the amendment, the claim statement `dequeueReadySQL` (`DequeueReady`, `postgres.go`) · and, since round 3, `postgres_cancel_sweep.go` (the sweep's workers, its hard deadline and its adaptive chunk), `cancel_trace.go` (the numbers), `OpenPG`'s pool floor and `internal/api/cancel_log.go`.

---

## Context

The platform cancels a verification job by calling `POST /v1/jobs/{id}/cancel` at **every engine tick until the job is complete**, and gives every attempt 15 seconds
(`PLATFORM_MODULE_TIMEOUT_MS`, default 15000); when the time is up it abandons the request. On the real stack a cancel of a job of 10,240 rows worked, and a cancel
of a job of 50,000 or 100,000 rows stayed "cancelling" for 15 minutes with no result recorded.

### What the code proves, and what only a runner can show

**The code proves the shape of the failure.** Before this ADR, `CancelJob` opened one transaction, locked the job row, set `jobs.cancelled_at`, and moved **every**
`ready` / `waiting_retry` work item of the job with **one** `UPDATE`, inside that transaction, inside the request. Nothing on the server side ends a request (the
control plane's `http.Server` sets only `ReadHeaderTimeout`; there is no `WriteTimeout`, no handler timeout and no per-request deadline in `internal/api`), so the only
thing that ends a sweep that is too slow is the **caller giving up**: Go cancels the request context when the caller's connection closes, pgx cancels the running
statement, and the transaction **rolls back — `cancelled_at` included**. The next tick then starts the same sweep again from nothing. A sweep that needs longer than the
caller waits therefore never lands, however many times it is retried: a livelock, not a slowdown. The cost of the sweep grows with the size of the job (every row is an
update that is not "hot" — `status` is an indexed column — so it writes a new heap tuple and a new entry in each of the three indexes that cover the row: the primary key,
`uq_work_items_job_idem` and `idx_work_items_job_status` — plus the write-ahead log), and there is no trigger on `verify.work_items` and no partitioning of it, so the
cost is the plain one.

**Only a runner can show the number.** Why 10,240 rows fit inside 15 seconds on the real stack and 50,000 do not is a statement about that stack's disk, cache and
contention with the drainer, and none of it can be run here (no database on the machine that wrote this). Nothing below depends on that number: the fix does not make
the sweep faster, it makes **no amount of slowness able to erase progress**. The CI runner's own figures are logged by the new tests (below), which is the first real
measurement.

Also read for this finding, and found sound: the results listing is a keyset walk on the primary key `(job_id, ordinal)` (the cursor is an ordinal, not an offset), so a
page costs the same wherever it is in the job. (The claim, `DequeueReady`, was first judged sound because it uses `SKIP LOCKED`; that was wrong about its SHAPE, see the amendment.) One read is linear in the size of the job
and was **not changed**: `GET /v1/jobs/{id}` counts the job's rows (`job_rows` joined to `work_items`) on every call, so its cost grows with the job; the new test logs
its duration for a 100,000-row job.

## Decision

1. **`cancelled_at` is committed first, in a short transaction of its own.** The job row is locked `FOR UPDATE`, `cancelled_at` is read and, for the first cancel of an
   unfinished job, set; the transaction commits and the lock is released. The outcome (`cancelled` / `already_cancelled` / `already_complete`) is decided here exactly as
   before. A **repeat** does not even take the lock (`cancelled_at` is written once and never cleared, so a plain read says "already cancelled").
2. **Then the unclaimed rows are swept in chunks**, each chunk **one statement and so its own transaction**: `WITH picked AS MATERIALIZED (SELECT
   w.id … WHERE job_id = $1 AND status IN ('ready','waiting_retry') FOR UPDATE OF w SKIP LOCKED LIMIT n) UPDATE verify.work_items w SET status = 'cancelled', … FROM picked WHERE
   w.id = picked.id AND w.status IN ('ready','waiting_retry')` (the `MATERIALIZED` is amendment 1; it has itself been replaced by `id = ANY(ARRAY(subselect))` under a plan guard, amendment 3). It has the shape of the claim itself, takes **no lock on the job row**, and never queues behind the drainer (`SKIP LOCKED`). The chunk is **5,000 rows** (a constant, `DefaultCancelSweepChunk`: it
   bounds one statement's footprint, it is not an operator dial). A call **always runs at least one chunk** and keeps going while the next chunk is expected to fit in the
   time budget (judged from the duration of the last chunk), so every call makes progress and answers within the budget plus the error of that estimate.
3. **The time budget is a dial: `TM_CANCEL_SWEEP_BUDGET_MS`, default 8000, accepted 100..30000.** It is deliberately below the platform's 15 s per attempt. It is also the
   budget of one maintenance pass. It is read at start (`SetCancelSweep`), not reloaded.
4. **A call that runs out of budget is not an error.** It answers `200` with the same `cancel_outcome` it would have given, and a new additive key **`remaining`**: the number
   of the job's work items still `ready` or `waiting_retry` (the rows the sweep has not reached). Items in flight are not counted: they finish and settle as always.
   `remaining` counts **work items** (one per distinct address; the rows of a repeated address share one), is read in the same snapshot as the rest of the body
   (`JobSnapshot.Unswept`, computed only for a cancelled job), appears on the cancel answer **only** (the status route is unchanged), and is `0` on `already_complete`.
5. **Convergence has two roads.** (a) The platform's own repeat of the call (it repeats it at every tick until `complete`): each repeat answers `already_cancelled` and sweeps
   another budget's worth. (b) A **maintenance loop** (`RunCancelSweepMaintenance`, started in `buildAPI` beside the partition loop): at start-up and then every 2 s after a pass
   that moved rows and every 30 s after one that moved none, it finds cancelled jobs that still hold unclaimed rows (oldest cancel first, 20 jobs a pass) and sweeps them, so a
   job converges even when nobody repeats the call, and a process that restarted between the commit of `cancelled_at` and the end of the sweep finishes it on boot. The cadences are
   constants of the store package, not dials (a pass on an idle system is one cheap query). It does **not** stop at kill-switch Rung 4: the cancel route is not stopped there
   either, and the loop only completes what that route started.

## What does not change (every guarantee of ADR-0023)

- **The job row is the one serialisation point.** The cancel still takes it exclusively before it reads `cancelled_at` and holds it until `cancelled_at` is committed; a
  requeue or a lease reclaim still takes it shared, after moving its item, before reading `cancelled_at`, in a statement that starts after the lock was granted. Whichever of
  the two comes first, the item ends `cancelled`: if the cancel committed first the requeue/reclaim sees it and folds the item into `cancelled`; if the requeue/reclaim committed
  first the cancel waits for it, and the sweep (whose statements all start after the commit) takes the returned item. The full argument is the header of `postgres_cancel.go`.
- **Nothing is claimed after the commit.** `cancelled_at` is committed before the first chunk, and the claim excludes the items of a cancelled job in its own statement. A claim
  whose statement began before the commit may still lease an item (as before, whatever the sweep): it is then "in flight" and the drainer's gate stops it before a probe.
  Rows left by a bounded call are therefore **unclaimable, not merely waiting**: a half-swept job cannot start a probe.
- **An in-flight item finishes and settles; nothing is ever double-settled.** No sweep statement matches `in_flight`; the settle needs the lease; the requeue and reclaim folds are
  untouched.
- **A cancelled row is terminal and free** (no verdict, no LOG row, plaintext purged in the statement that cancels it, lease cleared, `last_reason = cancelled_by_caller`).
- **The contract of the platform.** Three outcomes (`cancelled`, `already_cancelled`, `already_complete`), idempotent, `200` with the job's status from one consistent read taken
  after the cancel, the same `404` for a foreign job as for an absent one, `400` for a non-UUID id. `complete` becomes `true` when every row is final, so a job whose sweep is
  unfinished is **not complete** (its unclaimed rows are non-terminal): the platform's "repeat until complete" is exactly the right loop. The arithmetic
  `submitted = settled + cancelled + pending` holds in every answer, including the half-swept ones.

## Amendment: the claim's shape (round 2, the platform's 100,000-row proof)

**The finding.** The platform ran a 100,000-row job through the whole stack against the build with the bounded sweep. The sweep worked (93,803 rows in 1.9 s) and **the job still
never ended**: nothing was ever settled. The database diagnostics named the cause in the drainer's **claim**, not in the cancel: `DequeueReady`'s single statement,
`UPDATE verify.work_items SET status='in_flight', … WHERE id IN (SELECT w.id … ORDER BY w.domain, w.not_before FOR UPDATE OF w SKIP LOCKED LIMIT $1) AND status IN (…)`, was
`active` in ONE transaction for 29 s at the start and for 49 s twenty seconds later, holding row locks on about 6,000 rows, so the sweep (which skips locked rows) could never
take them and no claim ever finished. The table had been bulk-loaded seconds earlier and had **no statistics** (`last_analyze` never, `last_autoanalyze` before the data,
`n_mod_since_analyze` 100,080). The plan of the statement at that moment was a **nested-loop semi join** whose inner side was the subquery's `Limit → LockRows`, re-executed
**once per row of the outer scan**.

**The cause.** `IN (SELECT … LIMIT n … FOR UPDATE SKIP LOCKED)` leaves it to the planner to decide how the subquery is joined, and with default selectivities (what a table without
statistics gets) a nested loop looks free: the subquery is re-run for every one of the 100,000 outer rows. Each re-run skips the rows this very statement has already updated and locks
ten more, so the statement is **quadratic** and also **leases far more than `n` rows** (it keeps updating rows as the outer scan matches them). This is the classic hazard of that shape;
it only shows after a big bulk insert and before autoanalyze, which is exactly a job of 100,000 rows. It also explains why a big verification job never drained normally, and very likely
the long "cancelling" seen before the bounded sweep: the claim was holding the rows.

**The decision.** The rows to claim are chosen **once**, whatever the statistics: a data-modifying statement over a `MATERIALIZED` common table expression.

```sql
-- OLD (removed)
UPDATE verify.work_items SET status='in_flight', locked_by=$2, locked_at=$3
WHERE id IN (SELECT w.id FROM verify.work_items w
             WHERE w.status IN ('ready','waiting_retry') AND w.not_before <= $3
               AND NOT EXISTS (SELECT 1 FROM verify.jobs j WHERE j.id = w.job_id AND j.cancelled_at IS NOT NULL)
             ORDER BY w.domain, w.not_before FOR UPDATE OF w SKIP LOCKED LIMIT $1)
  AND status IN ('ready','waiting_retry')
RETURNING id, …

-- NEW (dequeueReadySQL)
WITH picked AS MATERIALIZED (
  SELECT w.id FROM verify.work_items w
  WHERE w.status IN ('ready','waiting_retry') AND w.not_before <= $3
    AND NOT EXISTS (SELECT 1 FROM verify.jobs j WHERE j.id = w.job_id AND j.cancelled_at IS NOT NULL)
  ORDER BY w.domain, w.not_before FOR UPDATE OF w SKIP LOCKED LIMIT $1)
UPDATE verify.work_items w SET status='in_flight', locked_by=$2, locked_at=$3
FROM picked WHERE w.id = picked.id AND w.status IN ('ready','waiting_retry')
RETURNING w.id, …
```

A `MATERIALIZED` CTE is computed once and stored; the join reads the stored list, so no join order, no statistics and no plan can make the `LockRows` node run more than once. Every
predicate and guarantee of the old statement is kept: the status filter in the CTE and again on the `UPDATE` (re-checked on the locked row version), `not_before`, **the job-level cancel
exclusion in the same statement that leases** (ADR-0023), the `ORDER BY` that spreads a batch across domains, `SKIP LOCKED` and the `LIMIT`. The sweep chunk (`cancelSweepChunkSQL`) has
the same shape for the same reason. **Postgres 12 or later is required** (the keyword); the supported database is 16 and the managed ones are 15.

**The audit.** Every statement of the module that locks or updates rows was read for `IN (SELECT … LIMIT … FOR UPDATE)` / `= ANY(SELECT … LIMIT)`. Two had it, the claim and the sweep chunk, and
both are fixed. The rest do not have the hazard, each for a stated reason: the requeue and the settle are single-row compare-and-sets by primary key; the lease reclaim is one `UPDATE … WHERE
status = 'in_flight' AND locked_at < $1` with no subquery; the release gate (`ReleaseCancelledWorkItem`) joins `jobs` by primary key for one row; the fold's lock query
(`foldRequeuedIntoCancelled`) has an `IN (SELECT w.job_id … w.id = ANY($1))` with no `LIMIT` and no locking in the subquery (its re-execution would be one primary-key lookup per listed id,
a handful); the job-row lock of the cancel and the `SELECT … FOR UPDATE` of the rate budget and the operator API lock one row by key; the maintenance sweep's list of jobs
(`cancelledJobsWithWorkSQL`) is a plain `SELECT … EXISTS … ORDER BY … LIMIT` that locks nothing (its worst case under bad statistics is a slow read, not a lock held); the flywheel's
statements are keyed updates and ordered reads. Nothing else changed.

**Superseded in part by amendment 3.** The `MATERIALIZED` CTE chose the rows once but left the join of the picked set to the table to the planner, and on a table with stale statistics that
join was the 45 s of round 4. The claim and the chunk are now `id = ANY(ARRAY(subselect))` under a plan guard; what this section says about the subselect, the audit and the guarantees stands.

**What this does not claim.** It does not claim the old statement is slow on every database: the plan depends on the statistics the planner has. It claims the property that matters:
**with the new statement the rows are chosen once, so no plan can make the claim quadratic.**

## Amendment 2: the real shape (round 3, "one call lasted 45 s")

**The finding.** With the claim fixed the platform's 100,000-row proof passed, but only just: the job was `cancelled` 54.7 s after the request (target 60 s). The engine's slow-step log
said the single cancelling step took 52.2 s, of which ONE `POST /v1/jobs/{id}/cancel` call lasted 45 s although the sweep budget is 8 s, and the sweep ran at about 2,400 rows a second
(5,000-row chunks of about 2 s) where the CI test of `cancel_bulk_pg_test.go` does about 40,000. The stack that produced it is not the CI test's: a job created through the real keyed bulk
path (no statistics, fresh hint bits), autovacuum running, a real drainer (batch 10, a 20 ms verifier), the platform reading `GET /v1/jobs/{id}` every second (a join over 100,000 rows each
time), the cancel repeated every 200 ms, two CPUs shared with Postgres and every other service, and ONE database shared with the platform.

**What was and was not determined.** Where the 45 s went is **not known**: nothing in the code can be run here, and the module logged nothing that says. What the code reading did find is a set of
real, separate reasons a call can outlast its budget or a sweep can crawl on a busy stack, each fixed or logged below. The first thing the next runner run will show is the new log line (below),
which names the step.

**Where the reading looked, and what it found.**

| Candidate | Found | Done |
|---|---|---|
| the budget not being a bound | the budget stopped the CHUNK LOOP but nothing bounded a wait for a pooled connection, or a single chunk that ran for tens of seconds: either alone makes a call last as long as it likes | **fixed**: a wait for a connection and every chunk after the first are abandoned at a hard deadline (budget plus half of it, at least a second); the first chunk of a call is never abandoned; an abandoned chunk is rolled back whole and the chunks before it are kept |
| the pool | `pgxpool` defaults to the larger of 4 and the CPU count: FOUR connections for the drainer, every status read of the job, the cancel's own chunks and answer, the maintenance loops, the results listing. A few slow reads make everything else wait for a connection | **fixed**: `OpenPG` builds a pool of at least 12 unless the DSN names `pool_max_conns` |
| the status poll's extra work | every status read of a cancelled job counted its unswept rows (a walk of `idx_work_items_job_status`, which still holds an entry for each row the sweep has just moved, until autovacuum removes them), although only the cancel's answer shows the number | **fixed**: the count is made only when the read asks for it (`store.WithUnswept`, set by the cancel's answer); a poll no longer pays for it |
| a chunk's size | a fixed 5,000 rows is about a second on a fast stack and about two on a slow one, and a chunk that is cut off loses all of it | **fixed**: the chunk size follows the time a chunk takes (halved when over 1.5 s, doubled when under a quarter of a second, between 250 rows and the configured size) and is remembered across calls |
| one sweeper | one goroutine on one connection | **changed**: a call with a time budget sweeps with TWO workers on separate connections (the chunks lock what they take with `SKIP LOCKED`, so they never touch the same row); a call with no budget (the tests' "exactly one chunk") stays one worker |
| waiting for the loop | the maintenance loop waits 30 s when idle, so a call that left rows behind got a second sweeper only after up to 30 s | **fixed**: a call that leaves rows behind wakes the loop at once (`CancelSweepKick`) |
| the sweep's own scan | each chunk scans the status index from the start of the job's range, so chunk k walks the k x chunk entries the earlier chunks left (dead until autovacuum), about n^2 / (2 x chunk) visits in all (about a million at 100,000 rows and 5,000 per chunk; twice that if the chunk halves) | **not changed** (the observed rate was steady over 40 s, which a quadratic growth would not give); the log's `slowest_chunk_ms` and the order of the slow-chunk lines would show it. The change, if the data asks for it, is a keyset (`idempotency_key` ranges on `uq_work_items_job_idem`) so no chunk rescans |
| the claim after the cancel | until the sweep ends, every claim statement of the drainer evaluates the "job is cancelled" predicate for each unswept row before it can say nothing is leasable (about 100,000 primary-key probes, a few hundred milliseconds of CPU, every idle poll) | **not changed**; it is the cost of an unfinished sweep, and the faster the sweep the shorter it lasts |
| `GET /v1/jobs/{id}` | one statement joining all 100,000 `job_rows` to `work_items` and the LOG, at every poll, and again inside every cancel call to build the answer | **not changed** (a rewrite of the status totals is a larger change than a finding with no number can justify); `snapshot_ms` in the line says what it costs. If it is the 45 s, the change is to count by work item and correct for duplicates rather than join every row |
| TOAST, WAL, hint bits | `addr_ciphertext` is under the 2 kB TOAST threshold (an AES-GCM blob of an address), so purging it is an in-line tuple rewrite, not TOAST work; WAL is one heap record and three index records a row; rows written seconds earlier have no hint bits, which the first reader (the sweep or the first poll) sets once | nothing to change |
| row locks by the drainer | the drainer holds at most one batch of 10 leased rows; the sweep skips locked rows and never waits for them | nothing to change |
| `ANALYZE` after a bulk submit | `verify_app` owns none of the tables (`verify_owner` does), so it may not run it. Round 3 added that "with the claim and the chunk as `MATERIALIZED` CTEs no plan depends on statistics": **that was wrong**, see amendment 3 | not done, and not needed: the statements no longer depend on statistics |

**The numbers (`cancel: job=...`).** Every call to the cancel route writes ONE line, and every maintenance pass that moved rows (or took a second) writes one: the job id and counts and durations,
no address, no key, no caller.

```
cancel: job=<id> outcome=<o> mark_ms=<> sweep_ms=<> chunks=<n> rows=<n> slowest_chunk_ms=<> snapshot_ms=<> total_ms=<> remaining=<n> budget_ms=<> auth_ms=<> lock_ms=<>
        workers=<n> chunk_size=<n> acquire_wait_ms=<> pool=<in use>/<size> pool_waits=<n> pool_wait_ms=<>
```

and a line of its own for any chunk or wait for a connection over a second (`cancel: slow chunk job=... rows=... chunk_size=... ms=...`, `cancel: slow acquire job=... ms=...`). Reading it:
`budget_ms` is what the call ran with (if it is not 8000, the dial was set); `auth_ms` is the time in authentication before the store was reached; `mark_ms` is the whole of the first step and
`lock_ms` the part of it spent on the job row's lock; `sweep_ms` is every chunk and every wait for a connection; `acquire_wait_ms` is the sweep workers' own wait for connections and
`pool_wait_ms` the pool's total over the call (anyone's), so a pool that is too small shows there; `snapshot_ms` is the read that builds the answer; `total_ms` minus the sum of those is
the handler's own time. A maintenance pass logs `cancel-sweep: moved N unclaimed row(s) ... (pass: jobs=... chunks=... slowest_chunk_ms=... list_ms=... sweep_ms=... total_ms=...)`.

**The real-shape test.** `TestPGCancel_TheRealShape_AKeyedBulkJobWithADrainerAndAPoller_IsCancelledAndCompleteInTime` builds the stack the proof ran, on a scratch database with autovacuum
left on and nothing analysed: a 100,000-row job through the keyed `POST /v1/verify/bulk`, a real drainer goroutine (batch 10, a verifier that takes 20 ms an item, a 65 s lease), a status
poller every second, then the cancel through the handler with a 45 s client timeout, repeated at a 200 ms tick. It asserts that **one call answers in under 12 s** and that the job is
**cancelled and complete within 25 s of the first call**, and it logs every duration (the submit, each cancel call with its store line, the results walk, the polls). CI-only; it could not be
run where it was written, and a CI runner is not the platform's stack: its numbers say the shape holds, and the next proof's log says what the real stack does.

## Amendment 3: no statement may depend on the table statistics (round 4, "the chunk that ran for 45 s")

**The finding.** The platform's proof with the timeline of round 3 named the cause, and it is the claim's hazard again. Its cancel call at 06:35:15 logged `cancel: slow chunk … rows=0
chunk_size=5000 ms=11992 (abandoned at the hard deadline, rolled back)`, then `outcome=error sweep_ms=44998 chunks=0 rows=0 … total_ms=45000`: **no chunk of that call ever finished in 45 s**.
Meanwhile the maintenance loop, running the SAME chunk statement, moved 94,900 rows in 20 chunks in 995 ms (the slowest chunk 144 ms). The database samples at 20 s and 40 s showed exactly one
session, `active`, waiting on no lock (running on a CPU), its transaction open 20 s and 40 s, executing the chunk statement, with 5,000 rows left `ready` (the rows it had locked) and 95,000
cancelled by the loop. The table had been analysed while it held a handful of rows (an earlier stage of the run), was then bulk-loaded with 100,000 rows, and autovacuum's autoanalyze ran about
17 s into the call: after that, the same statement took 144 ms.

**The cause.** `WITH picked AS MATERIALIZED (…) UPDATE verify.work_items w … FROM picked WHERE w.id = picked.id` chooses the rows once (round 2's fix) but still leaves the planner to decide HOW
to join the picked set to the table, and it decides from the statistics. With statistics that describe a tiny table (and a queue with nothing `ready` in it), it chose a nested loop whose cost is
a pass over the table per picked row (or a pass over the picked set per table row): 5,000 picked rows against a 100,000-row table is about 5 x 10^8 row visits, tens of seconds of one CPU, with
the 5,000 row locks held throughout. (That the plan was a nested loop with a scan is the diagnosis of the platform's owner from the timing and from the plan after autoanalyze; the plan itself
was not captured, and the test below does not depend on knowing it.) Our CI tests never saw it because their tables had NEVER been analysed (default estimates, a sane plan); the hazard
needs an analyse of the table while it is small, THEN a bulk load, and no analyse since. `verify_app` does not own the tables and cannot `ANALYZE` them: waiting for statistics was never a fix.

**The rule (so it is not found a fourth time).** *A statement that joins a picked set to its table, or a read that joins big tables, must not depend on statistics.* Two things make that so,
together (`plan_guard.go` is the code and the argument):

1. **Shape.** No join between the picked set and the table. The rows are picked in an uncorrelated `ARRAY(subselect)`, which Postgres evaluates ONCE (an InitPlan), and the table is reached
   through `id = ANY(that array)`: a primary-key probe per id.
2. **The guard.** The transaction the statement runs in does `set_config('enable_seqscan', 'off', true)` (and `enable_hashjoin`, `enable_mergejoin`): `SET LOCAL`, user-settable, no
   privilege. The planner is then left with nested loops that PROBE an index, so the cost of a statement depends on the size of the SET it handles, never on the size of the table it is joined
   to or on what the statistics claim. It never makes a statement fail; where no index exists the planner still scans.

**Old and new.**

```sql
-- the chunk, round 3 (the previous commit)                       -- the chunk, now (cancelSweepChunkSQL, run in its own transaction after the guard)
WITH picked AS MATERIALIZED (                                      UPDATE verify.work_items
  SELECT w.id FROM verify.work_items w                             SET status = 'cancelled', settled_at = now(), addr_ciphertext = NULL,
  WHERE w.job_id = $1 AND w.status IN ('ready','waiting_retry')        locked_by = NULL, locked_at = NULL, last_reason = $2
  FOR UPDATE OF w SKIP LOCKED LIMIT $3)                            WHERE id = ANY(ARRAY(
UPDATE verify.work_items w SET status = 'cancelled', …               SELECT w.id FROM verify.work_items w
FROM picked WHERE w.id = picked.id                                   WHERE w.job_id = $1 AND w.status IN ('ready','waiting_retry')
  AND w.status IN ('ready','waiting_retry')                          FOR UPDATE OF w SKIP LOCKED LIMIT $3))
                                                                     AND status IN ('ready','waiting_retry')
```

The claim (`dequeueReadySQL`) has the same change (`UPDATE … WHERE id = ANY(ARRAY(SELECT … ORDER BY domain, not_before FOR UPDATE OF w SKIP LOCKED LIMIT $1)) AND status IN (…) RETURNING …`, run
under the guard). Every guarantee is kept: `SKIP LOCKED`; the job-level cancel exclusion in the claim's own statement; the status re-check on the locked row version; the `ORDER BY` that
spreads a claim across domains; each chunk its own transaction; the job row's lock taken only by the short first transaction.

**Every statement a big job runs, and what was done.**

| Statement | Was | Now |
|---|---|---|
| the claim (`DequeueReady`) | `MATERIALIZED` CTE joined to the table | `id = ANY(ARRAY(subselect))`, guarded transaction |
| the sweep chunk | the same | the same change, a guarded transaction per chunk |
| `ReleaseCancelledWorkItem` (one row, by key, joined to its job by key) | one statement | the same statement in a guarded transaction |
| settle, requeue, lease reclaim (the CAS by key, the lock query, the fold) | statements in a transaction | the guard is the transaction's first statement (the fold keeps its own, for the callers that reach it from elsewhere) |
| `statusSnapshotSQL` (`job_rows` LEFT JOIN `work_items` LEFT JOIN the LOG on a `COALESCE()` key, read at every poll) | one statement | the same statement, read-only guarded transaction: only index probes, so a poll costs the job's size and not the LOG's |
| the results page (an ordered walk of `job_rows` probing the work item and its verdict) | one statement | the same, guarded: ordered index scan, nested-loop probes, a page costs the page |
| `JobCompletion`'s row count (`job_rows` LEFT JOIN `work_items`) | one statement | the same, guarded |
| `cancelledJobsWithWorkSQL` (the maintenance list, a semi join) | one statement | the same, guarded: one probe of the job index per cancelled job |
| the completion check `NOT EXISTS (… status NOT IN …)`, the unswept count, `jobSubmissionOf`'s counts | single-table reads | not changed: one table, one pass at worst, no join to misplan |
| inserts of a submission, the settle's inserts | inserts | not changed |

**The tests.** `store.TestPGStaleStats_EveryStatementOfABigJobStaysLinear` starts from the condition: `ANALYZE` while the tables hold a handful of rows (two finished jobs and three LOG
rows), autovacuum switched OFF for them, then 100,000 rows inserted with set-based statements and no analyse after; the connections of the store under test carry a **10 s
`statement_timeout`** (`ALTER DATABASE … SET`, set before its pool is opened), so a statement that goes quadratic is cancelled and fails the test with SQLSTATE 57014. It asserts the plans
(under the guard no sequential scan of `work_items`, `job_rows` or the LOG, and no hash or merge join, in the claim, the chunk and the status snapshot) and times, with a bound each, the claim
of 10 (exactly 10, under 2 s), the status snapshot, the completion check, a results page, one chunk of 5,000, the maintenance sweep, the settle of the rows in flight and the first and last
results pages of the finished job; every duration is logged (`STALE …`). `api.TestPGCancel_TheRealShape_*` now starts from the same condition (an earlier stage's small keyed job finished
and analysed, autovacuum off, a 10 s statement timeout) and so covers **the whole cancel through the handler** with the real drainer and the poller.

**The paired control**, `store.TestPGStaleStats_Control_TheOldChunkStatementIsQuadratic`: the previous round's chunk statement, verbatim (kept in the test), on the same kind of table under a
15 s `statement_timeout`. It must be cancelled (SQLSTATE 57014); on a machine fast enough to finish, its plan must show a scan executed at least a thousand times; if it does neither the
test fails and prints the plan. **What was done to make it reproduce, and why:** the planner is kept from choosing an index scan, a bitmap scan, a hash join or a merge join (`SET LOCAL`, for
the control's transaction only). The platform's runner chose the bad plan by itself from the stale statistics; this test cannot know what the planner on its own runner chooses, and a
control that depends on the planner choosing the bad plan is not a control. The planner's OWN plan for the old statement on the stale statistics is logged next to it (`EXPLAIN` without
`ANALYZE`), so a reader can see whether the unforced planner would have been bad there. **These tests could not be run where they were written; the runner is their first run.**

**What this does not claim.** That the plan the platform's runner chose is the one the control forces; that a statement outside the list above is immune (the rule is the review question to
ask of the next one); or that `enable_seqscan = off` is free: it costs three round trips per guarded transaction (begin, guard, commit), a few milliseconds, and a statement that really wants a
hash join (two huge sets) must not use `guarded`. None of the guarded statements does.

## Alternatives considered

- **Raise the platform's timeout.** The module does not own the caller's timeout, and any finite timeout is beaten by a large enough job; the livelock is in the module.
- **Run the sweep only in the background and answer at once.** Rejected: the caller would never learn when its rows are gone except by polling, a cancel of a small job
  would no longer be final when it answers (every existing test and the contract say it is), and a crash would still need the repeat road. Bounded-in-the-call plus background keeps the
  fast, final answer for the common case and gives the large case two roads.
- **Make a cancelled job's unclaimed rows count as cancelled without rewriting them** (derive the status on read). Rejected: it changes every reader (claim, listing, status
  snapshot, completion) and it moves the DR-4 plaintext purge out of the statement that cancels the item.
- **Make the per-row work cheaper** (drop an index, or make the update hot). Rejected here: it needs a migration that changes the queue's indexes, for a gain nobody can state without
  the real stack's numbers; the bounded sweep does not need it.
- **Hold the job row lock during the whole sweep.** Rejected: it would bring back the long exclusive lock the settle path (which updates the job row for every settled item) would queue behind.

## Consequences

- A cancel of a large job answers within `TM_CANCEL_SWEEP_BUDGET_MS` plus one chunk, whatever the job's size, and a cancel that is cut off keeps the chunks it finished. A job of
  100,000 rows becomes terminal in as many calls as its budget needs; a caller that repeats at each tick, or the maintenance loop, does the rest.
- A caller that reads only `cancel_outcome` and `complete`, as the platform does, needs no change. A caller that wants to stop repeating early may read `remaining`.
- The status read of a cancelled, half-swept job says `cancel_requested: true`, `complete: false` and `pending > 0` (the unswept rows are pending); `GET /v1/jobs/{id}/results`
  serves the rows that have an outcome, as always, so a listing taken before `complete` is partial exactly as it is for a running job.
- While a cancelled job still holds unswept rows, every claim statement of the drainer evaluates the "job is cancelled" predicate for each of them before it can say that
  nothing is leasable (one primary-key lookup per row), so a very large half-swept job costs the claim some CPU until the sweep ends. The unswept rows were in the same position
  during the whole of the old single statement; the maintenance loop (every 2 s while there is work) is what keeps the window short.
- Each chunk leaves dead index entries behind until autovacuum runs; a later chunk's scan skips them (microvacuum marks them as it goes). This is the same cost the one big
  `UPDATE` had, spread over time.

## Proved where, and what is NOT proved

- **In every CI run, with no database** (and here): `TestCancel_ABoundedSweepAnswersRemaining_*` and `TestCancel_RemainingIsOnEveryAnswer_*` (the handler, `remaining`, the claim
  refusing the unswept rows, repeats converging, the describe schema), the in-memory run of the store suite, `TestRunCancelSweepMaintenance_*` (the loop: at start, busy and idle
  cadence, a failed pass, a prompt stop), `TestCancelSweepBudget_*` (the dial), `TestCancelSweepDial_HasAConsumerAndADoc` and `TestStartCancelSweepMaintenance_*` (the wiring).
- **On the CI runner only (real Postgres; they could not be run where this was written):**
  - `TestPGCancel_AHundredThousandRowJob_IsCancelledInTime_AndEverythingReadsBackFast`: a 100,000-row job (built with three set-based statements) is cancelled **through the HTTP
    handler with a 15 s request timeout**; the call must answer in under 12 s, the rows it did not reach are named, repeats converge inside 60 s, the status route says complete with
    `cancelled = 100000`, the database holds no plaintext and no lease, and the results listing, walked in pages of 1,000 from the first page, serves every row exactly once with
    every page under 3 s. **Every duration is logged** (`CANCEL call n`, `STATUS read`, `RESULTS walk`), and those figures are the first measurement of the real thing.
  - `TestPGCancel_ASlowStack_NeverLosesProgress_AndConvergesByRepetition`: the same job in a database where a trigger (installed only by the test) makes the sweep cost real
    time, so the property does not depend on the runner's speed: the call answers inside the caller's timeout having made progress, a call **cut off mid-sweep keeps its
    committed chunks**, and repeats converge.
  - `TestPGCancel_Control_TheSingleStatementSweepLosesEverythingWhenTheRequestTimesOut`: the **paired control**. The old algorithm, replayed in the test under the same slowness
    and a request deadline, keeps nothing: no cancelled row and not even `cancelled_at`. That is the incident reproduced, and it shows the slow-stack test can fail.
  - **the claim's shape (the amendment):** `store.TestPGClaim_ChosenOnce_OnATableWithNoStatistics_AndNeverBlocksNorIsBlockedByTheCancelSweep` builds the condition (a job of 100,000
    rows inserted with set-based statements into a table with **autovacuum off and no statistic**, checked in the catalogue) and holds: the claim of 10 rows returns exactly 10 in under
    2 s and leaves exactly 10 in flight; the claim's and the sweep chunk's `LockRows` node runs **once** in `EXPLAIN (ANALYZE)`, under the planner's own plan and with it made to
    prefer nested loops; a claim loop running during a cancel sweep neither blocks it nor is blocked (each call in seconds; afterwards nothing is ready except what is leased); the
    rows in flight settle and the job is complete within 30 s with every row accounted for. Its **paired control**
    `TestPGClaim_Control_TheOldStatementShapeReExecutesItsSubquery` runs the old statement text (kept in the test) under `statement_timeout = '15s'` with the planner made to prefer
    nested loops (`enable_hashjoin`, `enable_mergejoin`, `enable_hashagg`, `enable_sort` and `enable_material` off, local to its transaction, so the bad plan does not depend on what
    the planner would choose on that runner) and **expects it to be cancelled by the timeout**, or, on a machine fast enough to finish, to show `LockRows` executed more than once;
    it fails, printing the plan, if it does neither. **These two could not be run where they were written; the runner is their first run, and the control is the part most likely to need
    adjusting** (if the old statement finishes with `LockRows` once, the fixture did not reproduce the plan and the control says so).
  - **the real shape (amendment 2):** `TestPGCancel_TheRealShape_*` (above), which logs every duration; `TestOpenPG_ThePoolIsAtLeastTheFloor_UnlessTheDSNNamesASize` (the pool is at least 12
    unless the DSN says otherwise, with the sized-DSN control); the `cancel_sweep_bounded` subtest also holds that a plain status read does NOT count the unswept rows and the one that asks does.
    With no database, here and in every run: `TestSweepRun_*` (the chunk size follows the time a chunk takes, the first chunk is the one never abandoned, a finished run hands out nothing),
    `TestIsDeadlineErr` (a deadline is not mistaken for a database error, and the reverse), `TestRunCancelSweepMaintenanceKicked_*` (a kick ends the wait; without one the loop waits) and the
    `TestCancel_*TimingLine*` tests (one line per call, every field present and numeric, no address, no key, no caller; none for a call that never reached the store).
  - the last subtest of `TestPGCancel_StoreSuite` (the same suite the in-memory store meets), `store.TestRuntimeAsVerifyApp/cancel_sweep_bounded` (the new statements as the runtime
    login) and `TestBuildAPI_StartsCancelSweepMaintenance` (the loop is really started, and sweeps only cancelled jobs).
- **Not proved by any of them:** a number for the production stack (the figures logged are the runner's, and the slow-stack test fixes its per-row cost by construction), the cancel
  through the verifier node (unchanged from ADR-0023), and behaviour under autovacuum pressure on a table much larger than the test's.

## Reopens it?

No. One additive key on one route's answer, one additive dial, no vocabulary, no migration.
