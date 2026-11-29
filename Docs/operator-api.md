# Operator API (module 1)

Module 1's own **operator surface**: the routes under `/v1/admin/` that an operator (in practice the platform's admin console, acting for a signed-in
administrator) uses to drain, quarantine and re-audit a verifier node, to set one node's warm-up cap, and to read and change the dials the control
plane can reload without a restart. It is **additive**: no caller route, field or behaviour changed (the callers' contract is
[`api-contract.md`](api-contract.md) and stays separate; this document is the only contract of the subtree). It mirrors the operator APIs of modules 2 and 3
(`/v1/admin/*`, a bearer operator key whose hash is in the environment, the same error envelope, the same `{items, next_cursor}` lists and config entries, a
repeat of a state move answered `422`) so one client can drive all three. Decision record: [ADR-0026](adr/ADR-0026-operator-api.md).

A test holds this document to the code in both directions (`internal/operator/docs_test.go`): the route table below is the served route table of the
subtree, and the dial tables list every dial the control plane reads, with the same reloadable flag the code has.

## 1. When the subtree exists, and who may call it

* **Fail closed.** The subtree is mounted only when **both** `TM_OPERATOR_KEY_HASHES` names at least one operator key **and** the database is open (the audit
  table is the same transaction as every change, so without the database there is nothing to write). Otherwise nothing under `/v1/admin/` is registered and
  every such path answers the module's ordinary `404 not_found` envelope, byte for byte what any unknown path answers (it does not say that an operator API
  exists). There is no "open" mode and no development exception.
* **The credential.** `Authorization: Bearer <operator key>`. The module keeps only the **SHA-256 of each operator key**, as 64 hex characters, in
  `TM_OPERATOR_KEY_HASHES` (comma separated; at most four). A presented key is hashed and compared with **every** configured hash in constant time with no early
  exit. **Rotation** is listing two hashes: add the new one, move the platform to the new key, remove the old one. A malformed entry stops the process at start
  (the error names the entry's position, never its text). Generate a key with `openssl rand -hex 32` and its hash with `printf %s "$KEY" | sha256sum`.
* **A distinct credential.** An operator key authenticates **nothing but this subtree**; a caller key (`api_callers`) or the legacy front-door token presented
  here is `401 unauthenticated`, and an operator key presented to any caller route is `401` too. The process refuses to start if the front-door token's hash
  equals an operator hash (one string must not open both).
* **No identity in the credential.** Like modules 2 and 3 the key is one scope (`platform_admin`): any valid key may do anything the subtree does. Who the
  human is comes from the request's own `requested_by` / `requested_by_id` fields, which the module **records and does not verify** (the platform's own audit is
  the record of which human acted). The audit row also records `operator_key_id`, the first 8 hex characters of the hash that matched, so a rotation shows
  which key still calls.
* **Limits.** Every body is at most 64 KiB (`413 payload_too_large`) and one JSON object; an unknown member is `400 validation_failed`. Authenticated requests
  are rate limited by the live dial `operator_rate_per_minute` (`429 rate_limited` with `Retry-After`); requests that fail authentication draw on a separate small
  bucket, so a flood of wrong keys can neither starve the real operator nor be answered faster than the bucket allows. Every answer carries
  `Cache-Control: no-store`.

## 2. Conventions

* **Error envelope** (the module's, unchanged): `{"error": {"code", "message", "details": [{"field", "issue"}], "request_id"}}`. `message` is a fixed sentence per
  code (or per refusal, see the tables); `details` are field names of ours with an issue from a closed set (`required`, `malformed`, `out_of_range`,
  `not_found`, `conflict`, `forbidden_value`, `ordering`); nothing of the request is echoed back. `request_id` is a UUIDv7 and is the `request_id` column of the
  audit row of the same request.
* **Identification fields** (every state-changing route, in the JSON body, all three required, no other member allowed besides the route's own):
  `reason` (3 to 500 characters after trimming, no control characters), `requested_by` (1 to 100 characters: the administrator's display name),
  `requested_by_id` (the administrator's id, a canonical lower-case UUID). They are written to the audit row; they are the same three fields module 3's break-glass
  route takes.
* **Idempotency.** `Idempotency-Key: <1..128 characters of [A-Za-z0-9._:-]>` is optional on every state-changing route (a malformed value is
  `400 validation_failed`, field `Idempotency-Key`); the platform should always send one. The key is unique across the whole table (one operator scope). A **replay**
  (same key, same request) returns the **first answer** (the stored response and operation record: the same JSON values, with `operation.replayed` true and the response header `Idempotent-Replayed: true`), writes nothing, changes nothing,
  and answers even if the state has moved on since. The same key with a different request (another action, target, parameters or identification field) is
  `409 idempotency_key_reused` and changes nothing. Two simultaneous requests with one key create exactly one change.
* **Repeating a state move** without a key is the module 2/3 convention: a drain of a node that is already drained is `422 unprocessable` with details
  `[{"field": "drained", "issue": "conflict"}]` and a curated sentence; **nothing is written**. A PUT of a value equal to the one already in force is `200` with
  `operation.outcome` `unchanged` and no audit row (nothing changed).
* **Atomic and audited.** Every state-changing route writes its `verify.operator_audit` row **in the same transaction** as the change: both commit or neither does.
  A refused request (validation, unknown target, state conflict, restart-only dial) writes nothing.
* **Lists** answer `{"items": [...], "next_cursor": null | "<opaque>"}` (the node and dial lists are never paginated: `next_cursor` is `null`).

## 3. Routes

| Method | Path | Request | Response |
|---|---|---|---|
| `GET` | `/v1/admin/nodes` | none | `200 {"items": [node], "next_cursor": null}` |
| `GET` | `/v1/admin/nodes/{id}` | none | `200 node` · `404 not_found` |
| `POST` | `/v1/admin/nodes/{id}/drain` | identification fields | `200 {"node", "operation"}` · `422` already drained |
| `POST` | `/v1/admin/nodes/{id}/undrain` | identification fields | `200 {"node", "operation"}` · `422` not drained |
| `POST` | `/v1/admin/nodes/{id}/quarantine` | identification fields | `200 {"node", "operation"}` · `422` already held |
| `POST` | `/v1/admin/nodes/{id}/unquarantine` | identification fields | `200 {"node", "operation"}` · `422` no operator quarantine to lift |
| `POST` | `/v1/admin/nodes/{id}/reaudit` | identification fields | `200 {"node", "operation"}` · `503 unavailable` when no health watcher is running |
| `PUT` | `/v1/admin/nodes/{id}/warmup-cap` | `{"cap": integer or null}` + identification fields | `200 {"node", "operation"}` · `400 out_of_range` above the ceiling |
| `GET` | `/v1/admin/config` | none | `200 {"items": [config entry]}` |
| `GET` | `/v1/admin/config/{key}` | none | `200 config entry` · `404 not_found` |
| `PUT` | `/v1/admin/config/{key}` | `{"value": ...}` + identification fields | `200 {"config", "operation"}` · `422 restart_required` · `400 validation_failed` / `config_ordering_violation` |
| `POST` | `/v1/admin/config/{key}/clear` | identification fields | `200 {"config", "operation"}` · `422` no override |
| `GET` | `/v1/admin/audit` | query `action`, `target`, `limit` (1..200, default 50), `cursor` | `200 {"items": [audit entry], "next_cursor"}` |

A wrong method on one of these paths is `405 method_not_allowed` with an `Allow` header, in the envelope (when the subtree is mounted).

### 3.1 The node object

```json
{
  "id": "node-a",
  "label": null,
  "state": "active",
  "status": "active",
  "configured": true,
  "registered": true,
  "configured_enabled": true,
  "drained": false,
  "drained_reason": null, "drained_at": null, "drained_by": null,
  "quarantine": { "active": false, "source": null, "reason": null, "at": null, "by": null },
  "port25_open": true,
  "registered_at": "2026-11-29T08:00:00Z",
  "promoted": true,
  "last_audit": { "at": "2026-11-29T09:00:00Z", "green": true, "failed": [], "reaudit_pending": false, "reaudit_requested_at": null },
  "eligibility": { "eligible": true, "blocked_by": null },
  "warmup": { "window_start": "2026-11-29T00:00:00Z", "count": 12, "cap": 50, "current": true,
              "cap_override": null, "global_cap": 50, "effective_cap": 50, "ceiling": 5000 },
  "updated_at": "2026-11-29T09:00:00Z"
}
```

* `status` is the node lifecycle module 1 already has (`provisioning`, `active`, `quarantined`, `recovering`; written only by the health watcher). `state` is the one
  word an operator reads: `quarantined` when an operator quarantine is in force or `status` is `quarantined`; else `recovering` when `status` is; else `drained`
  when the node is drained; else `status`; `unregistered` for a configured node with no row yet.
* **drained** is the existing operator on/off switch of a node (`verify.nodes.enabled`, migration 0003, which the router did not read before): a drained node is never
  chosen for a new check, work already running on it finishes, and nothing else about it changes (the watcher keeps auditing it). It survives a restart.
* **quarantine.source** is `operator` (a hold set through this API, with its reason, time and `by`) or `health` (module 1's own quarantine from a red audit, a dead
  liveness probe or the block rate). Module 1 does not record why or when the health watcher quarantined a node, so `reason` and `at` are `null` for `health`; the
  last audit is the evidence the tables hold. An operator hold is independent of `status`: the watcher may still move `status`, and the node is not routed while the hold
  stands, whatever `status` says.
* **last_audit.failed** is a closed set of words (`dns`, `ptr`, `resolver`, `probe_guard`, `other`), never the audit's own text. **reaudit_pending** is true from a
  `reaudit` request until the next audit row is recorded.
* **eligibility.blocked_by** is one closed word when the node cannot take a new SMTP check right now: `config_disabled`, `drained`, `operator_quarantine`,
  `not_active`, `never_audited`, `audit_red`, `port25_closed`, `egress_ip_mismatch`, `audit_stale`; else `null`.
* **warmup**: the node's newest warm-up window (`node_warmup`; `current` says whether it is today's, UTC), `cap_override` (the per-node cap an operator set, or
  `null`), `global_cap` (the live `warmup_daily_cap`), `effective_cap` (the override when set, else the global cap; `0` means warm-up is not enforced), `ceiling` (the
  module's hard limit, `TM_WARMUP_CAP_CEILING`).
* **Never returned**: a base URL, a token, the audit's raw warnings, the IP an audit detected.

### 3.2 Node actions

`POST .../drain`, `.../undrain`, `.../quarantine`, `.../unquarantine`, `.../reaudit` take only the identification fields. `PUT .../warmup-cap` takes `{"cap": N}`
with `1 <= N <= ceiling` to set the node's cap, or `{"cap": null}` to remove the override (the node follows the global dial again); `0` and a value above the ceiling are
`400 validation_failed` (`cap`, `out_of_range`), and the ceiling cannot be moved through this API (it is restart-only on purpose).

* **drain / undrain**: set / clear `nodes.enabled` and the drain note. Takes effect on the next routing decision.
* **quarantine / unquarantine**: set / clear the operator hold. `unquarantine` does not touch `status`; the node returns to whatever lifecycle the watcher holds, and
  re-warms only if an operator also sets a warm-up cap. It is refused (`422`, field `quarantine_source`) when the node is health-quarantined and has no hold: module 1
  lifts its own quarantine itself.
* **reaudit**: records a request time and wakes the health watcher, which audits every node in the pool at once and records the audit rows (the next audit is "now"
  rather than one cadence later). `503 unavailable` when the process has no health watcher (SMTP is off or no node is configured); nothing is written then.

Success body: `{"node": <node object after the change>, "operation": <operation>}`.

### 3.3 The operation object (every write; also what a replay returns)

```json
{ "id": "018f...", "action": "node.drain", "target": "node-a", "at": "2026-11-29T09:00:01Z", "outcome": "applied", "replayed": false,
  "before": { "drained": false, "quarantine_hold": false, "warmup_cap_override": null, "audit_requested_at": null },
  "after":  { "drained": true,  "quarantine_hold": false, "warmup_cap_override": null, "audit_requested_at": null } }
```

`id` is the audit row's id. `action` is one of the closed list in section 5. `outcome` is `applied`, or `unchanged` (a PUT of the value already in force: `id` and `at`
are then `null`). `before` / `after` are the governed state only (for a node: the four members above; for a dial: `{"source": "env"|"override", "value": ...}`).

### 3.4 The config entry

```json
{ "key": "queue_drain_batch_size", "env": "TM_QUEUE_DRAIN_BATCH_SIZE", "value": 10, "default_value": 10, "env_value": 10, "env_set": false,
  "value_type": "integer", "source": "env", "reloadable": true, "restart_reason": null, "secret": false,
  "description": "How many work items one drain tick leases.", "constraint": "integer > 0",
  "override": null, "updated_at": null }
```

This is a **superset** of module 2/3's entry (`key`, `value`, `default_value`, `value_type`, `description`, `updated_at`), so the platform's existing decoder reads it.

* `key` is the dial's environment name without `TM_`, lower case (`TM_QUEUE_DRAIN_BATCH_SIZE` is `queue_drain_batch_size`). `value` is what the process uses **now**: a JSON
  number, string or boolean, or `null` for a dial that is UNSET (an optional ceiling no owner has chosen) and for a secret. `default_value` is the built-in default.
* `source` is `override` when an override is in force, else `env` (the boot configuration: the environment, or the built-in default where the variable is unset;
  `env_set` says which). `env_value` is what clearing the override returns to.
* `reloadable` false means a **restart** is the only way to change it; `restart_reason` says why in one sentence. A secret (`secret` true) has `value`, `default_value` and
  `env_value` null and `env_set` says only whether it is set; the module never returns key material or a connection string, and a dial's description never contains one.
* `override` is `null` or `{"set_by", "set_by_id", "set_at", "reason", "audit_id"}`.
* `PUT .../config/{key}` takes `{"value": <number|string|boolean>}` + identification fields. The value is parsed by **the same parser the environment read uses**
  (one registry: `internal/config/dials.go`), so what the environment refuses is refused here with `400 validation_failed` (`value`, `malformed` or `out_of_range`). The
  whole candidate configuration (the environment plus every override plus this one) is then validated as a boot would validate it; a combination that would not start is
  `400 config_ordering_violation` naming the dial (`ordering`). A dial that is not reloadable is `422 restart_required`, details `[{"field": "key", "issue": "forbidden_value"}]`. An
  unknown key is `404 not_found`. `null` is not a value (use `clear`).
* **Live effect.** On success the new snapshot is installed atomically before the answer; the very next request, tick or call sees it. `clear` deletes the override and
  the environment value is back. Overrides are stored in `verify.config_overrides` and loaded again after a restart (an override that no longer validates is skipped at boot
  with a log line, never a failed start).
* A few reloadable dials have an extra rule on top of the parser: `warmup_daily_cap` must be `1..ceiling` here (`0`, "no warm-up", is a restart decision), and
  `fallback_mode` may be set to `off` at any time but to `enabled` only if the process started with it enabled (the vendor stage exists only then): otherwise
  `422 restart_required`.

### 3.5 The audit entry (`GET /v1/admin/audit`)

Newest first. `{"id", "at", "action", "target", "requested_by", "requested_by_id", "reason", "request_id", "idempotency_key", "operator_key_id", "outcome", "before", "after"}`.
Filters: `action` (one of the list below) and `target` (a node id or a dial key).

## 4. Errors

| Code | Status | Meaning |
|---|---|---|
| `validation_failed` | 400 | A field is missing, malformed or out of range, or the body is not one JSON object of the route's own members. `details` name the fields. |
| `config_ordering_violation` | 400 | The value passes alone but the resulting configuration would not start (a relation between dials). `details` name the dial with `ordering`. |
| `unauthenticated` | 401 | No operator key, or not one of ours (a caller key and the front-door token are not). Fixed message; no hint about which. |
| `not_found` | 404 | Unknown node or dial, or (alone) the subtree is not mounted. |
| `method_not_allowed` | 405 | A wrong method on a real path (subtree mounted). |
| `idempotency_key_reused` | 409 | The key already recorded a different request. Nothing changed. |
| `payload_too_large` | 413 | Body over 64 KiB. |
| `unprocessable` | 422 | A repeat of a state move, or a move that is not possible from this state. Nothing was written; `details` name the flag with `conflict`. |
| `restart_required` | 422 | The dial cannot be changed live (or not in that direction). |
| `rate_limited` | 429 | Over the operator rate; `Retry-After` in seconds. |
| `internal_error` | 500 | Unexpected; the internal reason is in the log under `request_id`, never in the answer. |
| `unavailable` | 503 | The store or the health watcher the action needs is not available. |

## 5. Audit trail

Table `verify.operator_audit` (migration `0021`), **append-only**: `UPDATE`, `DELETE` and `TRUNCATE` are refused by privilege (the runtime role holds `SELECT` and `INSERT` only)
**and** by triggers (so also for the owner and the break-glass role). One row per applied change:

| Column | Meaning |
|---|---|
| `id` (uuid, UUIDv7) | The operation id; `operation.id` in the answer. |
| `at` | Database clock. |
| `action` | `node.drain`, `node.undrain`, `node.quarantine`, `node.unquarantine`, `node.reaudit`, `node.warmup_cap.set`, `node.warmup_cap.clear`, `config.set`, `config.clear` (a closed list; a CHECK). |
| `target` | The node id or the dial key. |
| `requested_by`, `requested_by_id` | The request's own identification (asserted by the caller, not verified). |
| `reason` | The operator's reason (3..500 characters). |
| `request_id` | The request's id (UUIDv7), also in the answer's `error.request_id` on failures. |
| `idempotency_key`, `request_fingerprint` | The key (unique when present) and the SHA-256 of the canonical request; both or neither. |
| `operator_key_id` | First 8 hex of the matched key hash. |
| `before`, `after` | The governed state, jsonb, **never a secret** (only non-secret reloadable dials can be changed, and secrets are not reloadable). |
| `response` | The first response body (without the operation block), so a replay returns the same answer. |
| `outcome` | `applied`. |

`verify.config_overrides` (`key`, `value` jsonb, `set_by`, `set_by_id`, `set_at`, `reason`, `audit_id`) holds the overrides in force; `verify.node_operator_state` holds a node's
operator notes (drain note, the quarantine hold, the warm-up cap override, the re-audit request time).

## 6. The dials

Every dial the control plane reads is in the two tables below (the migration runner's `TM_MIGRATE_*` variables belong to a different binary and are not listed). `key` is the name in
the API. **Reloadable** means a `PUT` changes it live with no restart: every one of them is read through one accessor (`config.Live.Get()`, an atomic snapshot) at the point of use,
per request, per tick or per call, and no consumer keeps a copy. Everything else is restart-only and the console says so. The reason column is the `restart_reason` of the API.

### 6.1 Reloadable (26)

| Key | Environment | Reloadable | What it does |
|---|---|---|---|
| `frontdoor_mode` | `TM_FRONTDOOR_MODE` | yes | Kill-switch rung 4: `serving`, `accept_and_defer` (bulk work is still accepted and stored, the drainer leases nothing new, items in flight finish and settle once, sync verify answers paused) or `reject`. Read per request by the API and per tick by the drainer. |
| `fallback_mode` | `TM_FALLBACK_MODE` | yes | Kill-switch rung 2 and the global fallback kill: `off` stops every vendor call at once; `enabled` live only if the process started enabled. Read per vendor call and per describe. |
| `audit_max_age_seconds` | `TM_AUDIT_MAX_AGE_SECONDS` | yes | How old a green audit may be before the node stops taking SMTP checks. Read per routing decision. |
| `warmup_daily_cap` | `TM_WARMUP_DAILY_CAP` | yes | The daily SMTP-check ceiling per node (a node's own cap override wins). Read per reservation. |
| `canary_sample_n` | `TM_CANARY_SAMPLE_N` | yes | About one in N domains reaches a recovering node. Read per routing decision. |
| `canary_warmup_cap` | `TM_CANARY_WARMUP_CAP` | yes | The low daily cap of a recovering node (must stay at least `canary_min_samples`). Read per reservation and per recovery. |
| `queue_backoff_base_seconds` | `TM_QUEUE_BACKOFF_BASE_SECONDS` | yes | First retry wait for a greylisted or transient item. Read per retry decision. |
| `queue_backoff_factor` | `TM_QUEUE_BACKOFF_FACTOR` | yes | Multiplier per retry. Read per retry decision. |
| `queue_backoff_cap_seconds` | `TM_QUEUE_BACKOFF_CAP_SECONDS` | yes | Longest single retry wait. Read per retry decision. |
| `queue_backoff_jitter_pct` | `TM_QUEUE_BACKOFF_JITTER_PCT` | yes | Randomness added to a retry wait. Read per retry decision. |
| `queue_rate_wait_seconds` | `TM_QUEUE_RATE_WAIT_SECONDS` | yes | Short wait when no node has capacity. Read per retry decision. |
| `queue_max_attempts` | `TM_QUEUE_MAX_ATTEMPTS` | yes | Retry ceiling before an item settles unknown. Read per item. |
| `queue_max_retry_age_seconds` | `TM_QUEUE_MAX_RETRY_AGE_SECONDS` | yes | Longest time an item may keep retrying. Read per item. |
| `queue_error_max_attempts` | `TM_QUEUE_ERROR_MAX_ATTEMPTS` | yes | Failed computes before an item settles unknown/unknown_error. Read per item. |
| `queue_drain_batch_size` | `TM_QUEUE_DRAIN_BATCH_SIZE` | yes | Items one drain tick leases. Read per tick. |
| `queue_drain_idle_poll_seconds` | `TM_QUEUE_DRAIN_IDLE_POLL_SECONDS` | yes | Sleep when the queue is empty. Read per idle wait. |
| `queue_bulk_max_addresses` | `TM_QUEUE_BULK_MAX_ADDRESSES` | yes | Most rows one bulk submission may carry. Read per request. |
| `external_daily_cap` | `TM_EXTERNAL_DAILY_CAP` | yes | Vendor cost units per day (unset means not enforced). Read per vendor decision. |
| `external_monthly_cap` | `TM_EXTERNAL_MONTHLY_CAP` | yes | Vendor cost units per month (unset means not enforced). Read per vendor decision. |
| `external_per_job_cap` | `TM_EXTERNAL_PER_JOB_CAP` | yes | Vendor cost units per bulk job (unset means not enforced). Read per vendor decision. |
| `external_rate_ceiling` | `TM_EXTERNAL_RATE_CEILING` | yes | Vendor calls per minute (unset means not enforced). Read per vendor decision. |
| `external_daily_spend_cap` | `TM_EXTERNAL_DAILY_SPEND_CAP` | yes | The hard daily vendor credit cap; 0 means no calls. Read per vendor decision. |
| `external_error_rate_pct` | `TM_EXTERNAL_ERROR_RATE_PCT` | yes | Vendor error rate that opens the breaker (0 disables that condition). Read per vendor decision. |
| `external_error_min_samples` | `TM_EXTERNAL_ERROR_MIN_SAMPLES` | yes | Calls needed before the error rate can trip. Read per vendor decision. |
| `external_breaker_cooldown_seconds` | `TM_EXTERNAL_BREAKER_COOLDOWN_SECONDS` | yes | How long the breaker stays open. Read per vendor decision. |
| `operator_rate_per_minute` | `TM_OPERATOR_RATE_PER_MINUTE` | yes | Authenticated requests per minute this API accepts. Read per request. |

### 6.2 Restart-only

| Key | Environment | Reloadable | Why |
|---|---|---|---|
| `env` | `TM_ENV` | no | Read once at start: it selects production behaviour (required secrets, no open development auth). |
| `listen_addr` | `TM_LISTEN_ADDR` | no | Bound to the listener once, when the server starts. |
| `database_url` | `TM_DATABASE_URL` | no | A credential, and the connection pool is opened once at start. |
| `cache_ttl_seconds` | `TM_CACHE_TTL_SECONDS` | no | Read once when the orchestrator is built; not routed through the live snapshot. |
| `smtp_client_deadline_ms` | `TM_SMTP_CLIENT_DEADLINE_MS` | no | The node client and the queue lease time are built from it at start; a lease in flight must never be shortened. |
| `smtp_mode` | `TM_SMTP_MODE` | no | The SMTP stage, the node registration and the health watcher exist only if it was on at start (the live lever is draining a node). |
| `nodes` | `TM_NODE_*` | no | The node list is the module's list of record (Door 5) and is registered at start; drain, quarantine and re-audit act on it live. |
| `watcher_cadence_seconds` | `TM_WATCHER_CADENCE_SECONDS` | no | The health watcher's loop is built at start; the live lever is `reaudit`. |
| `block_rate_window_seconds` | `TM_BLOCK_RATE_WINDOW_SECONDS` | no | Parameter of the health watcher, fixed when its loop starts (single writer of node lifecycle). |
| `block_min_samples` | `TM_BLOCK_MIN_SAMPLES` | no | Parameter of the health watcher, fixed when its loop starts. |
| `block_quar_threshold_pct` | `TM_BLOCK_QUAR_THRESHOLD_PCT` | no | Parameter of the health watcher, fixed when its loop starts. |
| `block_recover_threshold_pct` | `TM_BLOCK_RECOVER_THRESHOLD_PCT` | no | Parameter of the health watcher, fixed when its loop starts. |
| `canary_recover_greens` | `TM_CANARY_RECOVER_GREENS` | no | Parameter of the health watcher, fixed when its loop starts (its streak memory is tied to it). |
| `canary_min_samples` | `TM_CANARY_MIN_SAMPLES` | no | Parameter of the health watcher, fixed when its loop starts. |
| `liveness_misses` | `TM_LIVENESS_MISSES` | no | Parameter of the health watcher, fixed when its loop starts. |
| `fleet_wide_pct` | `TM_FLEET_WIDE_PCT` | no | Parameter of the health watcher's cascade brake, fixed when its loop starts. |
| `pool_eligible_floor` | `TM_POOL_ELIGIBLE_FLOOR` | no | Parameter of the health watcher, fixed when its loop starts. |
| `rate_saturation_count` | `TM_RATE_SATURATION_COUNT` | no | Parameter of the health watcher, fixed when its loop starts. |
| `queue_lease_margin_seconds` | `TM_QUEUE_LEASE_MARGIN_SECONDS` | no | The lease time must always exceed the SMTP deadline (GAP-37); both are fixed when the drainer is built. |
| `external_dpa_confirmed` | `TM_EXTERNAL_DPA_CONFIRMED` | no | A legal enablement gate (the data-processing agreement): enabling it is a deployment act, never a live toggle. |
| `external_zerobounce_timeout_ms` | `TM_EXTERNAL_ZEROBOUNCE_TIMEOUT_MS` | no | The vendor adapter is built once at start with it. |
| `external_zerobounce_key_env` | `TM_EXTERNAL_ZEROBOUNCE_KEY_ENV` | no | Names the variable that holds the vendor key; the adapter is built once at start. |
| `external_zerobounce_base_url` | `TM_EXTERNAL_ZEROBOUNCE_BASE_URL` | no | The vendor adapter is built once at start with it. |
| `historical_bounce_ttl_days` | `TM_HISTORICAL_BOUNCE_TTL_DAYS` | no | Captured into the flywheel wiring at start. |
| `historical_bounce_min_n` | `TM_HISTORICAL_BOUNCE_MIN_N` | no | Captured into the flywheel wiring at start. |
| `historical_bounce_penalty` | `TM_HISTORICAL_BOUNCE_PENALTY` | no | Captured into the flywheel wiring at start. |
| `flywheel_gate_enabled` | `TM_FLYWHEEL_GATE_ENABLED` | no | Captured into the flywheel wiring at start; turning on a learning mechanism is a deployment decision. |
| `flywheel_calibration_enabled` | `TM_FLYWHEEL_CALIBRATION_ENABLED` | no | Captured into the flywheel wiring at start; turning on a learning mechanism is a deployment decision. |
| `recal_min_bucket_samples` | `TM_RECAL_MIN_BUCKET_SAMPLES` | no | Validated at start; the recalibration pass that would read it is not wired. |
| `recal_max_step` | `TM_RECAL_MAX_STEP` | no | Validated at start; the recalibration pass that would read it is not wired. |
| `recal_up_step_pct` | `TM_RECAL_UP_STEP_PCT` | no | Validated at start; the recalibration pass that would read it is not wired. |
| `recal_brake_window_cycles` | `TM_RECAL_BRAKE_WINDOW_CYCLES` | no | Validated at start; the recalibration pass that would read it is not wired. |
| `recal_brake_bucket_pct` | `TM_RECAL_BRAKE_BUCKET_PCT` | no | Validated at start; the recalibration pass that would read it is not wired. |
| `recal_brake_min_buckets` | `TM_RECAL_BRAKE_MIN_BUCKETS` | no | Validated at start; the recalibration pass that would read it is not wired. |
| `recal_cadence_seconds` | `TM_RECAL_CADENCE_SECONDS` | no | Validated at start; the recalibration pass that would read it is not wired. |
| `raw_partition_months_ahead` | `TM_RAW_PARTITION_MONTHS_AHEAD` | no | The partition maintenance loop is started once at start with it. |
| `raw_partition_maintain_interval_seconds` | `TM_RAW_PARTITION_MAINTAIN_INTERVAL_SECONDS` | no | The partition maintenance loop is started once at start with it. |
| `cancel_sweep_budget_ms` | `TM_CANCEL_SWEEP_BUDGET_MS` | no | Read once at start and handed to the cancel sweep (ADR-0025); not routed through the live snapshot. |
| `warmup_cap_ceiling` | `TM_WARMUP_CAP_CEILING` | no | The guard rail of this API itself: the API cannot move the limit it is held to. |
| `pepper` | `TM_PEPPER` | no | Key material (the Door 3 pepper): never shown, never changed through an API. |
| `supabase_key` | `TM_SUPABASE_KEY` | no | A credential: never shown, never changed through an API. |
| `frontdoor_token` | `TM_FRONTDOOR_TOKEN` | no | A credential: never shown, never changed through an API. |
| `node_tokens` | `TM_NODE_TOKENS` | no | Credentials: never shown, never changed through an API. |
| `vendor_keys` | `TM_VENDOR_KEYS` | no | Credentials: never shown, never changed through an API. |
| `queue_addr_key` | `TM_QUEUE_ADDR_KEY` | no | Key material (the queue's at-rest key): never shown, never changed through an API. |
| `queue_addr_key_prev` | `TM_QUEUE_ADDR_KEY_PREV` | no | Key material (the previous queue key during a rotation): never shown, never changed through an API. |
| `external_zerobounce_api_key` | `ZEROBOUNCE_API_KEY` | no | The vendor credential, read from the variable `external_zerobounce_key_env` names: never shown, never changed through an API. |
| `operator_key_hashes` | `TM_OPERATOR_KEY_HASHES` | no | The operator credentials' hashes: an API must not be able to change who may call it. |

## 7. What the platform needs to know

* One client shape serves all three modules: bearer operator key, the envelope, `{items, next_cursor}`, config entries (a superset), `422` + `conflict` detail for a repeat of
  a move. The differences are the nodes (not accounts), the **three identification fields in every write body**, the optional `Idempotency-Key`, the `{resource, operation}`
  write answer, and `POST .../config/{key}/clear` for removing an override (a `PUT` takes only a value).
* The platform's own audit row should carry the module's `operation.id` (the audit row id) so the two records join.
* Module 1's `GET /readyz` and `GET /healthz` are unchanged and anonymous; this subtree has no health route of its own (a `GET /v1/admin/nodes` proves the key and the store).
* The console must offer an edit only for `reloadable` entries and show `restart_reason` otherwise; secrets show only `env_set`.
* A write is **not** to be assumed effective until the answer says so: the answer is sent after the commit and, for a dial, after the live snapshot was replaced; read the entry back
  as for modules 2 and 3.
