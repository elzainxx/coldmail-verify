# ADR-0026 — Module 1 gets an operator API: nodes, one warm-up cap per node, and dials that reload without a restart

- **Status:** ACCEPTED (2026-11-29) — Phase 8, chunk A5 of the platform (`Docs/phase-8-spec.md` of the platform repository
  decision 7: "Module 1 operator API (additive, module repo `coldmail-verify`) … audited in module 1 and in the platform, idempotent per action"). It lifts the Phase 7
  ruling that module 1 is read-only in the console (platform decision 20: "an operator API for module 1 would be a module change and an owner ruling"): the owner's
  Phase 8 order is that ruling.
- **Kind:** additive. **No door is reopened.** Door 1: the callers' contract is untouched (no route, field or value of it changed; the new subtree is in its own document and
  is deliberately absent from `api-contract.md`, and a test holds both). Door 2: the LOG is untouched. Door 3: no address, hash or key is stored; the audit holds node ids and the
  values of non-secret dials only. Door 4: no vocabulary value minted. Door 5: the engine is not involved; the node LIST stays the configuration's.
- **Deciders:** owner.
- **Governs:** `internal/operator` (the subtree) · `internal/config` (`dials.go`: the registry of every dial; `live.go`: the atomic snapshot) · `internal/store` (`operator*.go`,
  `mem_operator.go`) · `migrations/0021_operator_api.sql` · `internal/router` (reads the drain switch, the hold and the per-node cap) · `internal/orchestrator`
  (`SMTPTunables`, `ExternalLive`, the per-node cap) · `internal/queue` (`Tunables`) · `internal/health` (`Wake`, the live canary cap) · `internal/api` (`api_live.go`: `config()` and the
  mount point) · `cmd/control-plane` (`live_wiring.go`).

---

## Context

Module 1's nodes and its dials could be changed only by an operator with a shell: its configuration is environment variables read once at start, its node list is a config
list, and its lifecycle is the health watcher's alone. The platform's console therefore showed module 1 read-only ("a change is an environment edit and a restart"). Modules 2
and 3 have an operator API (`/v1/admin/*`, a bearer operator key whose hash is in the environment). Phase 8's kill switches (B1) also need a runtime lever for module 1: the panic
switch must be able to pause its drainer, and resume it, without a restart and without losing or double-processing a row.

## Decision

1. **A subtree under `/v1/admin/`, separate from the callers' contract, mirroring modules 2 and 3** (bearer key whose SHA-256 is in `TM_OPERATOR_KEY_HASHES`, the module's
   error envelope, `{items, next_cursor}` lists, a config entry that is a superset of theirs, a repeat of a state move answered `422` with a `conflict` detail). The
   contract is [`../operator-api.md`](../operator-api.md); a test holds it to the served routes, the dials and the error codes in both directions.
2. **Fail closed, with no development exception.** No operator key, or no open database, and the subtree is not mounted: every `/v1/admin/` path is the module's ordinary 404.
   A malformed hash stops the process at start; a listed key equal to the front-door token stops it too. The credential is distinct from every caller key (neither opens the
   other's surface; both directions are tested) and its comparison is constant time over every listed hash. Rotation is listing two.
3. **The node state machine is module 1's own, not extended.** *Drain* is the existing operator on/off switch of a node (`verify.nodes.enabled`, 0003), which the router now
   reads; *quarantine* is a hold beside the lifecycle (the status stays the health watcher's alone, the single writer); *re-audit* is a request the watcher honours at once
   (`Watcher.Wake`); the warm-up cap is a per-node override of the existing global dial, held to a ceiling (`TM_WARMUP_CAP_CEILING`, default 5000) that is restart-only so the API
   cannot move the limit it is held to. A drained or held node is never chosen for a new check; a check already running on it finishes.
4. **One registry of dials, one parser, one accessor.** `internal/config/dials.go` lists every dial the process reads (and the credentials, never shown): key, environment
   variable, type, description, reloadable or not and why. `Load` reads the environment through it, so the environment and an override are parsed by the SAME function; an override
   must then leave the whole configuration valid (`Validate`) and pass the dial's own live rule. **Reloadable** means a consumer reads the dial through `config.Live.Get()` (an
   atomic pointer to an immutable snapshot) at the point of use and keeps no copy; 26 dials are (the kill-switch rungs 4 and 2, the warm-up and audit-freshness dials, the canary
   pair, the queue's retry and batch dials, the bulk cap, the vendor's spend and breaker dials, the API's own rate). Everything else is restart-only with its reason in the API:
   a listener, a pool, a loop's parameters, a lease invariant (GAP-37), a legal gate (the DPA flag), key material.
5. **The vendor rung can be lowered live, raised only to what the process started with.** `fallback_mode` off stops every vendor call at the next decision (the panic button);
   `enabled` is accepted only if the process started enabled, because the vendor stage is built at start only then. Anything else is `restart_required`.
6. **Every write is audited in its own transaction.** `verify.operator_audit` (migration 0021; append-only by privilege AND by `ENABLE ALWAYS` triggers) gets its row in the
   same transaction as the change; a refusal writes nothing. `Idempotency-Key` makes a retry return the first stored answer, serialised by a lock on the key. The request carries
   `reason`, `requested_by` and `requested_by_id` (the three fields module 3's break-glass takes): recorded as asserted, not verified. The audit also records which operator key
   (the first 8 hex of its hash) made the call, so a rotation shows who still uses the old one. Overrides are stored in `verify.config_overrides` and loaded again at start.
7. **The pause is real.** `livePaused` and the drainer's `Tunables` read the live snapshot per tick: pull the rung and the leased items finish and settle once, nothing new is
   leased, bulk work is still accepted and stored, and the resume drains the rest, each item computed exactly once (`TestPanicSwitchArc_…`).

## Consequences

- The platform's `internal/modops` can drive module 1 with the same plumbing as 2 and 3; it needs a node view, the three identification fields in every write, the optional key, and
  `POST …/config/{key}/clear`. The module's anonymous `/healthz` and `/readyz` are unchanged.
- Module 1 now has an API rate limit for the first time (the callers' surface has none): a fixed bucket for requests that fail authentication and a live-dial bucket for the rest.
- A dial that stayed restart-only (the health watcher's guard parameters, the lease margin, the vendor adapter, the flywheel switches, the partition loop) can be made reloadable
  later by giving its consumer an accessor and a test, and flipping one registry entry and one row of the document.
- **Not decided here, flagged:** the audit's identity fields are asserted by the platform, not verified (the platform's own audit is the record of which human acted); overrides edited
  directly in the database take effect at the next start or the next API change, not by polling; a node configured but not yet registered cannot be acted on until module 1 has registered it.
