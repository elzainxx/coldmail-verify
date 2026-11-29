# Future work — everything not done yet, and why

> **OWNER: MODULE 1 (`coldmail-verify`, the Truemail control-plane / verifier-node pair).** "The arc" below means module 1's own phases 0–7 — nothing here concerns module 2 (`coldmail-send-managed`) or module 3 (`coldmail-send-byo`), which keep their own `Docs/future-work.md`. Module 1's *rulings of record* are in [`open-decisions.md`](open-decisions.md) (zero open items); this file is the register of everything still to do: §1–3.5 work that is built and fail-verified but honestly blocked on a real-world input; §4 work inside this repo that is simply not built yet; §5 the four sub-decisions that still need an owner; §6 what has closed since the register was first written.

**Verified:** 2026-11-13 against the code, migrations 0001–0015 and CI run [43445703791](https://github.com/elzainxx/coldmail-verify/actions/runs/43445703791) (all 11 jobs green on `de8b2a5`). **Re-read 2026-11-27 against the tree (migrations 0001–0020):** H2 (TLS at the app) and FO-1 (the failure-origin section 4 cases) are closed by owner rulings, FW-10 left the open table for §6, and the migration counts below are current (§6). **Status of §1–3.5:** the single register of everything that is BUILT + fail-verified in logic but honestly deferred until a real-world input exists. **Every row was flagged PENDING at build time and NONE was ever faked green** (each phase's status doc carries the same "never faked green — the honest ledger" framing; grep-confirmed across `Docs/`, §8 below).

**How to read a row:** *Item* = the deferred thing · *Built + fail-verified now* = the logic that exists and is tested locally · *Why deferred* = the real-world dependency · *Verification command / proof* = the exact thing to run when the dependency lands · *Unblocked by* = the real-world event that makes the proof runnable.

**The through-line:** exactly one behavior per phase is genuinely un-mockable pre-integration, and they chain — the greylist round-trip (P2/P3/P5, GAP-35) → vendor accuracy (P6, GAP-46/47) → real send-outcome accuracy + live authentication (P7, GAP-48). Each resolves only at real-box / real-vendor / real-sender rollout. This ledger keeps them in one place so the machine's honesty survives the arc.

---

## 1. PENDING-REAL-BOX (Phase 3, carried through P4/P5) — the SMTP verifier-node

The pool/queue/audit LOGIC is built and tested against simulated nodes + a controllable LOG; only real-IP *reputation behavior* and the *proof values* are deferred. Source: [`history/phase-3-status.md`](history/phase-3-status.md), [`history/phase-3-cutover-runbook.md`](history/phase-3-cutover-runbook.md), [`history/phase-4-status.md`](history/phase-4-status.md), [`history/phase-5-status.md`](history/phase-5-status.md).

| # | Item | Built + fail-verified now | Why deferred | Verification command / proof | Unblocked by |
|---|---|---|---|---|---|
| B1 | **Outbound port-25 works (GAP-15)** | `port25_open` eligibility input + the egress-smoke-test capability shape; `false` in the local build → no node eligible | a host that genuinely allows outbound :25 is a narrow market | on the trial box: `nc -vz <external-mx> 25` (or `swaks --server <mx>:25 --quit-after CONNECT`) establishes + sees a `220` banner → then set the node's `port25_open=true` | a real host with :25 open |
| B2 | **Real PTR / rDNS** | the `/audit` gate reads `warnings` (green iff `{}`); proven vs `dns_mock` + the sim surface | needs a provider that lets you set PTR | `dig -x <public-egress-ip> +short` == verifier FQDN; then `GET /v1/audit` → `warnings:{}` | a host with settable PTR |
| B3 | **Egress IP == audited IP == PTR (GAP-24, four-way)** | the four-way cross-check (eligibility gate + re-audit scheduler), fail-verified (re-verified this closeout) | requires the real box's real egress identity | all four identical: `curl -s ifconfig.me` == `dig +short <verifier-fqdn>` == `dig -x <ip>` PTR == `host_audit.current_host_ip` == `TM_NODE_PUBLIC_EGRESS_IP` | the real box |
| B4 | **Clean IP (no spam history)** | procurement gate — the audit does NOT check blocklists (GAP-17 sibling) | out-of-band reputation check | Spamhaus/Barracuda/passive check on `<box-ip>` **before** warmup | procurement |
| B5 | **SPF published (GAP-17)** | out-of-band checklist item (`host_audit` does NOT check it) | DNS the operator controls | `dig TXT <verifier-domain>` shows an SPF authorizing the egress IP | DNS config |
| B6 | **Real greylist reject-then-accept round-trip (GAP-35)** | the retry loop mechanics (requeue, ceiling→settle, hint-seeded backoff, idempotency) on a by-attempt-count stub (P5); `greylisted→unknown`+retry-eligible (P2/P3) | the `smtp_mock` cannot do a stateful 450-then-250; **un-mockable** | **rollout observation only** — a REAL greylisting provider; no runnable local command (honest — the single un-mockable P5 behavior) | a real greylisting MX at rollout |
| B7 | **2-box reputation isolation in the wild** | per-`verifier_ip` isolation proven on seeded LOG rows; node #2 = +1 config line proven (`TestLoad_NodeTwoIsConfigOnly_GAP31`) | needs two real IPs | one dirty real IP vs one clean real IP (P4 acceptance criterion 6) | two real boxes |
| B8 | **DR-4 backup/PITR restore drill** | the at-rest ciphertext + transactional purge, proven locally (dump-the-row → ciphertext only) | a real snapshot restore-into-isolation | a real backup/PITR restore-into-isolation drill at go-live (ADR-0002 compliance test) | go-live infra |

> **B8 got more load-bearing on 2026-08-07, so it should stop being the easy deferral.** The schema is
> forward-only with **no** down-migration mechanism (measured 2026-08-07, re-measured 2026-11-27 over 20 migrations: 0 `.down.sql`; a version-tracking
> table has existed since `0017` and records what each database ran — [FW-3](#6-closed-since-this-register-was-written-2026-07-19--2026-11-16), closed), and the LOG tables are append-only with `verify_app` holding no `UPDATE`/`DELETE` on them by
> construction. So for the LOG, **restore IS the only recovery path there is** — B8 is not one recovery
> option among several, it is the whole set. Detail and the go-live checklist:
> [`operator-runbook.md`](operator-runbook.md) §9 (the original 2026-08-07 write-up is kept in
> [`history/go-live-rollback-posture.md`](history/go-live-rollback-posture.md)).

**The one wiring gap, now closed in code (owner ruling OD-4, migration `0019`):** `port25_open` used to be only ever *written false* (boot registration) and a human had to `UPDATE` it. Since `0019` a node **promotes itself**: a green audit recorded after the boot's registration, on the node's egress IP, sets `status='active'`, takes `port25_open` from that audit and records the audit's id, in one statement ([`install-and-deploy.md`](install-and-deploy.md) §3.2 d.4). What remains is FW-2: a dedicated, audited *outbound-port-25* smoke test (the audit itself does not probe port 25). Recorded in [`go-live-checklist.md`](go-live-checklist.md) G0.2, G1.2 and G1.9.

---

## 2. PENDING-REAL-VENDOR (Phase 6) — the third-party fallback

The external layer is BUILT, DISABLED, and fail-verified against a controllable **mock vendor**; the two irreversible surfaces (anti-laundering, spend-once) are re-fail-verified this closeout. Only real-vendor *accuracy* + the *legal/operational enablement* are deferred. Source: [`history/phase-6-status.md`](history/phase-6-status.md).

| # | Item | Built + fail-verified now | Why deferred | Verification command / proof | Unblocked by |
|---|---|---|---|---|---|
| V1 | **Vendor accuracy on the residue (GAP-46/47)** | the residue-only routing, anti-laundering (`Resolve`), spend-once (in-CAS), breaker — all fail-verified vs the mock | catch-all/big-provider is exactly where vendors are weakest; **un-mockable pre-integration** (like GAP-35) | live integration + P7 measurement: `SELECT residue_class, vendor, vendor_status_raw, <bounced?> FROM external_calls JOIN outcomes …` — measured, never claimed | a real vendor + the P7 outcome feed |
| V2 | **Real vendor HTTP adapter** | **built, ships disabled:** a ZeroBounce client behind the swappable `external.Vendor` interface, wired in `buildExternal`, tested against a local stand-in (no real vendor call in CI) as well as the mock; `buildExternal` still returns nil (fail-closed) unless every gate is open ([`vendor-zerobounce.md`](vendor-zerobounce.md) §2) | owner action to enable: no account yet; the (status, sub_status) mapping was written from ZeroBounce's official SDKs and has since been corrected by the owner against the live status-codes page (2026-11-17), apart from four SDK-only pairs the page does not list, while the other UNVERIFIED items ([`vendor-zerobounce.md`](vendor-zerobounce.md) §6) are still unchecked against the live documentation (unreachable for our tooling) | the owner opens the account and checks the remaining items against the live documentation, then follows the enablement runbook ([`vendor-zerobounce.md`](vendor-zerobounce.md) §8) with the §7.4 checklist from live | a ZeroBounce account + the mapping checked (owner) |
| V3 | **The §7.4 DPA / due-diligence gate** | the three-switch enablement guard is built + tested (any missing ⇒ off; global-kill overrides) | owner/legal action; **enabling pre-DPA = unlawful sub-processing** | DPA signed + retention/deletion recorded + TLS + key custody → set `TM_EXTERNAL_DPA_CONFIRMED=true` + `TM_FALLBACK_MODE=enabled` + the vendor key in the environment variable named by `TM_EXTERNAL_ZEROBOUNCE_KEY_ENV` (default `ZEROBOUNCE_API_KEY`; `TM_VENDOR_KEYS` is no longer read for the vendor); nothing is sent until `TM_EXTERNAL_DAILY_SPEND_CAP` is also set above its default `0` | a signed DPA (owner/legal) |
| V4 | **Budget ceiling values (OQ-P6-5)** | the budget/breaker consume the dials; UNSET = not-enforced (never unbounded — the layer only egresses when enabled) | owner-OQ: "start conservative, raise from observed residue-tail volume, never loosen blind" | set `TM_EXTERNAL_DAILY_CAP` / `_MONTHLY_CAP` / `_PER_JOB_CAP` / `_RATE_CEILING` from observed §9 volume | observed volume |
| V5 | **PN-7/F-5 standing controls** | `external_calls` is queryable by `email_hash` for SAR/deletion (PN-10) | cumulative-egressed metric + periodic vendor-deletion are operational, not built here | operational: exercise the DPA deletion right on a cadence (the exposure grows unbounded) | ongoing operations |

**Claim discipline (GAP-47):** coverage is bounded and honest, **not** accurate. We can prove we only spend on the tail and only rent on the residue; we cannot prove the vendor is *right* until P7 measures it against real bounces. "We have fallback coverage now" must never harden into "we're accurate on Gmail now."

---

## 3. PENDING-REAL-SENDER (Phase 7) — the outcome feed / the flywheel

The whole flywheel is BUILT and fail-verified against a `SimulatedSource`; the two irreversible surfaces (classifier exclusion, recalibration CAS) are re-fail-verified this closeout. Only real *accuracy*, live *authentication*, and any mutator *actually firing* are deferred — the sender ("Feature 2") does not exist yet (GAP-48). Source: [`history/phase-7-status.md`](history/phase-7-status.md), [ADR-0013](adr/ADR-0013-outcome-feed-auth-mechanism-and-tb7-threat-model.md).

| # | Item | Built + fail-verified now | Why deferred | Verification command / proof | Unblocked by |
|---|---|---|---|---|---|
| S1 | **Real accuracy numbers (§8)** | the classifier, recalibration + 4 guards, promotion, accuracy-with-coverage, weaning — all tested vs a simulated corpus | measurable only against real send→bounce outcomes; a simulated corpus tests the MACHINE, never the ACCURACY | live integration + `AccuracyByProvider` over real outcomes, reported WITH coverage (never a bare global number) | the real sender emitting outcomes |
| S2 | **A real mTLS transport client** | the swappable `OutcomeSource` interface + `SimulatedSource` prove the mechanics; `PullSource` is the fail-closed skeleton (`Authenticated()`=false with no client) | the sender must implement its half of the mTLS feed (cross-project, GAP-48) | wire a real `MTLSClient` into `PullSource`; `Authenticated()` flips true only then (fail-closed until) | the sender project |
| S3 | **The agreed `send_outcome` contract** | P7 §3.2 LOCKS the shape P7 consumes; the ingestion path is built against it | the SUPPLY is the sender's commitment | the sender emits the locked shape into its authenticated feed | cross-project agreement |
| S4 | **DSN-fidelity-bounded classification quality** | the classifier is correct by construction (structural DSN parse, fail-verified); `send_outcomes.raw` retained for re-audit | real-world accuracy depends on the sender's raw DSNs — un-mockable pre-integration | measured against real DSNs; `NormalizeEvent` re-audited against retained raw events | real DSNs |
| S5 | **Any promotion/weaning actually firing** | `EvaluatePromotion`/`EvaluateWeaning` are sample-gated, reversible, recommend-only; on a fresh system both return "hold" | volume-gated per provider (§7.4/§9.4); day one = ZERO promoted, ZERO weaned | over real accumulated accuracy — the moat is years of running it, not a ship-time feature | volume over time |

---

## 3.5 PENDING-LIVE-HTTP — the endpoint tiers run in-process locally, verified against a live server at cutover

This is **not** an un-mockable-behavior gap like §1–§3 (those wait on a real counterparty's reputation). It is a **dev-host limitation**: on the Windows dev host a long-lived HTTP server could not be run/killed reliably, so the endpoint tiers of the full test plan (history/TEST-PLAN.md §5/§6/§10) were proven by the projects' own **in-process handler tests** — `httptest` for the Go API, RSpec request specs for the fork — which exercise the *identical* handler code. That is the correct local substitute, but by construction it does not cover port binding, real socket serialization, production middleware ordering, or TLS. Those are verified against a **live server on the first Linux/production host**.

| # | Item | Built + verified now | Why deferred | Verification command / proof | Unblocked by |
|---|---|---|---|---|---|
| H1 | **Live-HTTP endpoint parity (§5/§6/§10)** | every endpoint's behavior is proven in-process — Go `httptest` handler tests (verdict matrix, contract, auth) + the fork's RSpec request specs (71 examples, 0 failures) exercise the same handlers | the dev host cannot run/kill a live server reliably (Windows-specific; the Go binary and Ruby container both boot but don't serve dependably) | on the first Linux host, run history/TEST-PLAN.md **§5.4** (summarised in [`install-and-deploy.md`](install-and-deploy.md) §4) (start the server on a real port; re-run the §5.1 matrix, §5.3 auth, §6 rows, and the §10 fork endpoints over a real socket) and confirm they **match** the in-process results | the first Linux/production host |

**Expectation, stated plainly:** this is almost certainly a Windows-only limitation and will **likely just work** on Linux — the handler code is identical and already green in-process. But it is **untested until cutover, so it is verified there, not assumed.** Recorded in [`go-live-checklist.md`](go-live-checklist.md) Stage 1 (a code/config step, not a real-world-input gate). The other half of the original pair, **H2 (TLS termination at the app)**, is closed: the owner ruled (platform Phase 5) that no module terminates TLS (§6, [`go-live-checklist.md`](go-live-checklist.md) G1.18).

---

## 4. Not built yet, inside this repo

Everything in §1–3.5 waits on something *outside* this repo. These five do not: nothing external is missing, the work is simply unwritten. Each was checked absent on 2026-11-13 (the command is in the last column). They are build tasks, not decisions; none changes a door.

| ID | Task | What it blocks / why it matters | Fix shape | Verified absent by |
|---|---|---|---|---|
| **FW-1** | **DR-3 admin-audit log** — an append-only table with per-actor identity (who / what / when) that every manual control-plane action writes: node disable, global-fallback-kill, pause, shadow-mode promotion, budget change, breaker/brake confirm, privacy opt-out flip. Distinct from the verdict LOG. | Gates **go-live** ([`open-decisions.md`](open-decisions.md) §2, DR-3). Until it exists, "promote to `auto` is an admin-audited action" and "the fallback-kill is audited" are not true in code. | Reuse the `node_audits` / `work_item_attempts` append-only pattern (migrations 0007, 0009): table + `verify_app` INSERT/SELECT only + a typed writer every mutator calls. FW-2 is its first slice. | `grep -rniE "admin_audit\|AdminAudit" control-plane` → no hits; no migration 0001–0020 creates such a table (re-checked 2026-11-27). |
| **FW-2** | **A dedicated, audited outbound-port-25 egress test.** (Narrowed by `0019`: `port25_open` is no longer a hand-written `UPDATE`; the control plane takes it from the audit that promotes a node.) What is still missing is a test that actually opens port 25 from the node, records the result, and lets that result veto the promotion. | A green audit checks the public-IP lookup, the A record, the PTR and the resolver, **not** outbound 25: a host that blocks port 25 would promote and then answer `unknown`/`smtp_timeout` until the warm-up cap and the block-rate watcher react. The operator's V1 check is the interim proof. | A node-side egress probe in `GET /v1/audit` (`port25_open` in its result, subject to the probe-destination guard) and the DR-3 audit trail (FW-1) for the writer. | `grep -rn "port25_open" verifier-node` → no hits: the node reports no such field. |
| **FW-4** | **Package the control-plane.** There is no Dockerfile or compose file for it (`control-plane/` holds `cmd config go.mod go.sum internal migrations test`); the verifier-node has both. | Deployment is `go build` + env + the migration runner (`cmd/migrate`) today. Not a go-live blocker for a single host, but nothing builds a control-plane image. | A multi-stage Dockerfile pinned by digest; extend `check-base-image-pinned.sh` to cover it so it cannot be cache-only. | `ls control-plane`. |
| **FW-5** | **`TM_SUPABASE_KEY` has no consumer.** `secrets.Load` requires it when `TM_ENV=production` and `/readyz` reports it as `supabaseKey`, but nothing reads its value — the database connection uses `TM_DATABASE_URL`. | An operator on plain Postgres must set a meaningless secret to start in production. | Retire it (keep accepting it — additive only) or give it a real consumer. [`install-and-deploy.md`](install-and-deploy.md) §3.1 tells the operator what to do meanwhile. | `grep -rn "SupabaseKey()\|supabaseKey" control-plane --include=*.go` → only the presence check. |
| **FW-11** | **Operator API follow-ups** ([ADR-0026](adr/ADR-0026-operator-api.md)). (a) The dials still restart-only could be made reloadable, each by giving its consumer a live accessor and a test and flipping one registry entry and one row of [`operator-api.md`](operator-api.md): the health watcher's guard parameters (its loop and hysteresis state are built once), the flywheel switches, the vendor adapter's own dials. (b) Per-key scopes (any valid operator key may do everything the subtree does, as in modules 2 and 3). (c) A poll for overrides edited directly in the database (today they are installed at the next start or the next API change). (d) The platform's read-only install function `platform.m1_nodes()` becomes redundant once its console reads this API. (e) FW-1 is the shell-side counterpart: the operator API audits what is done through it, not an environment edit. | (a) a dial an operator cannot change without a restart; (b) least privilege; (c) a surprise after a hand edit; (e) attribution of every manual action | each is small and independent; (a) is one consumer plus one registry entry per dial | the registry `internal/config/dials.go` (every restart-only entry says why) |

FW-3 (migration version tracking) stood in this table until 2026-11-16; it is built and closed, see §6.

The two other in-repo seams are in §2 and §3 because they wait on an external party: the real vendor adapter (**V2**: built and shipped disabled, it waits on the owner to open the account and check the mapping) and the real mTLS client (**S2**, needs the sender).

---

## 5. PARKED — sub-decisions that still need an owner

Moved here from [`open-decisions.md`](open-decisions.md) §5 on 2026-11-09. Each needs an owner call, and **no recommendation is recorded anywhere** — so none is ruled here. For each, the built behaviour is safe, which is why none blocks go-live.

| ID | The question | What is built today | Source |
|---|---|---|---|
| **FW-6** (PN-15 / FLAG-A) | `signals.platform` is a reserved response key that no phase populates. Assign it to a phase, or declare it Phase-8+? | The key stays reserved and absent; the open `signals` bag tolerates absence (Door 1). | `history/cross-phase-consistency-report.md` FLAG-A; P1 §3.1.3 note. |
| **FW-7** (PN-15 / FLAG-C) | Who owns the loop that re-probes a catch-all verdict when `catchall_domains.expires_at` passes — the P4 health-watcher, the P5 queue, or Phase-8+? | `expires_at` is written (`store/postgres.go`); nothing re-probes on it (`orchestrator/smtp_stage.go`, the FLAG-C comment). | `history/cross-phase-consistency-report.md` FLAG-C; P2 §5.6 note. |
| **FW-8** (PN-8 / F-12) | When a brake (fleet block-spike, or the recalibration cascade) is holding for a human, should it ever time out — and if so, stay held or auto-release? Should the human confirm be an authenticated, audited action (depends on FW-1)? | **Stay-held:** both brakes alert and hold; there is no timeout and nothing auto-releases (`flywheel/guards.go`, `health/decide.go`). | P4 §5.5 and P7 §6.4 notes. |
| **FW-9** (PN-9 / F-13) | Add an external tamper-evidence checkpoint (periodic hash-chain of `verifications` to write-once storage), or accept grant-based immutability with a documented residual? | Grant-based immutability: the runtime role cannot update or delete the LOG; the residual — a `verify_admin` holder can — is written down in [`security-posture.md`](security-posture.md) §3. | P1 §3.2.1 note; checklist §1.2 in `history/pre-takeoff-checklist.md`. |
| **FO-2** (what is left of FO-1) | `dns_servfail → remote` rests on a premise M1 cannot verify: "our resolver was healthy" (a stub resolver sees only its own resolver's SERVFAIL, which a working recursive resolver also says when it has trouble of its own). Should it stay `remote`, or become `undetermined` (then no DNS unknown is ever billable)? | `remote`, as ruled earlier; the same section of the doc lists the other judgment calls on the rulings (a resolver timeout is `own`, silence after an open session is `remote`, a 4xx at RCPT is `remote`), each "the owner's to confirm". The owner's 2026-11-27 ruling covers the cases that are `undetermined` and does not mention these. | [`failure-origin.md`](failure-origin.md) §4 "Judgment calls on the rulings". |

The disclosure decisions OQ-P6-6 and OQ-P7-8 are *ruled* (disclose + opt-out; disclose-don't-hide) — what is left is the platform's own wording, tracked in [`go-live-checklist.md`](go-live-checklist.md) G2.6 and G3.5, not here.

---

## 6. Closed since this register was written (2026-07-19 → 2026-11-27)

Rows that used to be open here or in the go-live path, with the evidence that closed them. CI: every job green on `4b73326`, run [42633652063](https://github.com/elzainxx/coldmail-verify/actions/runs/42633652063).

| Was open | Closed by | Evidence |
|---|---|---|
| The project's own LICENSE (deferred since Phase 0) | Proprietary / all-rights-reserved, 2026-07-19 | [`LICENSE`](../LICENSE), [`NOTICE`](../NOTICE); `open-decisions.md` §6.1. |
| **Ruby 3.2 end-of-life** (2026-04-01) | Node moved to Ruby 3.4.12, truemail 3.3.1 unchanged | [ADR-0018](adr/ADR-0018-verifier-node-base-image.md) addendum 2; FORK.md row 18; `check-base-image-pinned.sh` and `check-gemfile-lock.sh` pass on 3.4.12; RSpec 180/0 and the socket-level proof 11/11 per FORK.md. |
| **The SMTP probe's destination was unfiltered** (SSRF) | Pre-flight guard + post-check + egress firewall file; brain returns `risky` / `non_public_mx` | [ADR-0021](adr/ADR-0021-smtp-probe-destination-guard.md); migration 0015; `check-probe-guard.sh` + selftest. Installing the firewall on the real box is the real-world step G1.5. |
| A-only domains reported `invalid / no_mx` | Implicit MX (RFC 5321 §5.1) | [ADR-0020](adr/ADR-0020-implicit-mx-rfc5321.md); `check-implicit-mx.sh` + selftest. |
| A dirty resolver on the node let it resolve another domain's MX | Resolver hygiene turns the host audit red | [ADR-0019](adr/ADR-0019-dns-names-are-rooted-and-failure-is-unknown.md) addendum; `check-resolver-hygiene.sh` + selftest. Giving the real box a short hostname is the real-world step G1.4. |
| A DNS failure of ours was reported as `invalid` | Rooted names; failure is `unknown` | ADR-0019; `check-dns-search-domain.sh` + selftest. |
| `verification_raw` ran out of partitions on 2026-10-01 | Maintenance function + loop | [ADR-0017](adr/ADR-0017-raw-partition-maintenance.md); migration 0014. |
| The node image could not be built from scratch; transitive gems floated | Digest-pinned base, `--no-cache` CI builds, committed `Gemfile.lock` | ADR-0018 and its first addendum; `check-base-image-pinned.sh`, `check-gemfile-lock.sh`. |
| Kill-switch Rung 4 was validated but never enforced | `TM_FRONTDOOR_MODE` moves both halves | [ADR-0015](adr/ADR-0015-rung4-pause-enforcement.md). |
| **M1-G4** — an `unknown` could not be told apart by who failed (our node, our egress or resolver, or the recipient's server) (2026-11-17) | `signals.failure_origin` ∈ `own` / `remote` / `undetermined` on every `unknown`, computed in one place (`failureorigin.OriginFor`, written by `verdict.Assemble`); `unknown/smtp_blocked` is always `own`; anything not provable is `undetermined` | [`failure-origin.md`](failure-origin.md); `TestAssemble_EveryUnknownReasonCarriesAFailureOrigin`, `TestFailureOrigin_*`, `TestDNSFailureCause_*`, `TestScore_FailureOrigin_*`. What stays unattributable was decided 2026-11-27: the FO-1 row below. |
| **M1-G5** — capacity failures settled as `risky/plausible` with nothing saying the cause was ours (2026-11-17) | Such a result now also carries `failure_origin: own` (token-level; the verdict, caching and retry are unchanged) | [`failure-origin.md`](failure-origin.md) §3; `TestFailureOrigin_DegradedCheapOnlyAnswersAreOwn_AndSettledRoutingIsNot`. |
| **M1-G6** — with the SMTP stage unwired at boot every residue address settled `risky/plausible` with no skip token, cacheable, indistinguishable from a genuine cheap-layers answer (2026-11-17) | `signals.smtp_skipped_reason = "smtp_unwired"` (the sixth token, declared once in `internal/vocab`); the result is provisional and never cached; a queued item still settles (it does not wait) | [`api-contract.md`](api-contract.md) A.7; `TestSMTPUnwired_*`. A deliberate cheap-layers-only deployment (kill-switch Rung 3, the shipped default) now sees the token and writes no verdict cache for the residue. |
| **M1-G7** — a policy-resolve, decrypt or compute error requeued forever: no result, a job that never completed, no terminal state (2026-11-17) | Attempt cap `TM_QUEUE_ERROR_MAX_ATTEMPTS` (default 5, range 1..50) counted on the item's attempt column; at the cap the item settles `dead` as `unknown/unknown_error`, `failure_origin: own`, `error_capped: true`, not cached, through the same CAS settle | [`config-manifest.md`](config-manifest.md); `TestDrainer_ErrorCap_*`, `TestQueueErrorMaxAttempts_*`, `TestErrorCapDial_HasAConsumerAndADoc`. |
| A credential could reach a log line | Redaction + a gate that boots the real binary | [ADR-0016](adr/ADR-0016-no-credential-in-a-log-line.md); `check-no-secret-leak.sh`. |
| The parked sub-decisions in `open-decisions.md` | Five closed with evidence, four moved to §5 above | `open-decisions.md` §5. |
| **FW-3 — migration version tracking.** Migrations were applied by a shell loop and nothing recorded what a database had run (2026-11-16) | Owner ruling "M1 migration tracker: add one so migrations run exactly once and in order; the full chain twice must be a no-op; a fresh install must end in the same state as an upgraded one; prove both on the runner; keep 0016's refusal guard." Built as migration `0017` (`verify.schema_migrations`, `verify_app` holds nothing on it) plus the runner `control-plane/cmd/migrate` / `internal/migrate` (`up`, `status`; session advisory lock, one transaction per file, refusal on a changed file, a database ahead of the checkout, or a hole in the history). `0016`'s own guard is untouched. | Operator view: [`../control-plane/migrations/README.md`](../control-plane/migrations/README.md) "The runner and the tracker". **Proven in CI against a real Postgres** (`internal/migrate`, `cmd/migrate`): fresh install; the whole chain twice is a no-op (no row rewritten, catalog fingerprint unchanged); upgrade from a `0015`, a `0016` and a `0017` database left by the old loop each ends with the same catalog fingerprint and tracker `(version, checksum)` pairs as a fresh install, with a paired control showing the fingerprint changes and names the object when a table, column, grant or function body changes; `0001`–`0016` are never executed on a database that already ran `0016` (they are replaced by statements that raise); a changed file, a hole and an ahead-of-checkout database are refused leaving the database byte-identical; two runners at once are both seen blocked by the server and then yield one set of rows; a failing file stops the run and a rerun repeats the error; `0001`–`0016` are pinned by checksum. **Not proven:** the runner against Supabase's own `postgres` role (only the platform's supabase job exercises `0016`'s grant path for it); row data beyond one seeded row; an old-loop database that ran a non-idempotent migration *past* `0017` (the runner would apply it again: keep every migration idempotent). **Still open and unchanged:** there are no down-migrations (deliberate, `migrations/README.md`), and `git revert` of an applied migration is still not a rollback; the tracker only makes the divergence visible and refused. |
| **M1-G1 / M1-G2 — a bulk result could not be mapped to its input row, and the dedup was global and permanent** (platform research record `m1-verify-outcomes.txt`, 2026-11-17) | Owner rulings **A1** and **A2**, built as migration `0018` and the `items` request shape: every result carries its `ordinal` and optional `item_id` and comes back in ordinal order; a malformed row is logged (its own `invalid_syntax` LOG row, as the sync path logs it, committed with the job before the 202) and is a result served from that row; identical addresses inside one job are checked once, every row gets the result and a repeated row says which row it repeats (`duplicate_of`, so the platform charges the address once); nothing is deduplicated across jobs or tenants; `pending` reaches 0. The idempotency key moved from globally unique to unique per job. | [`bulk-item-identity.md`](bulk-item-identity.md) (the contract and §10, the tests); `TestEnqueueScope_*`, `TestSubmitBulkRows_*`, `TestBulkItems_*`, `TestJobCompletion_PendingReachesZeroWithDuplicates`, `TestMigrate_0018*`, each with a paired control (the old global scope, a look-ahead cursor, an unsorted listing, the old per-work-item counter). **Pagination sweep (A7):** M1's results listing did **not** have M2's skipped-row bug (both stores took the cursor from the last row returned); recorded in `bulk-item-identity.md` §9. **Not proven:** the new tests have not yet run on the runner. |
| **FW-10 — `POST /v1/verify/bulk` retried after a lost 202 made a second job** (closed 2026-11-18, partial Tier 4, owner ruling OD-6/OD-8; migration `0019`) | An optional `Idempotency-Key` header: a repeat of the same request returns the original job, the same key with another request is `409 idempotency_key_reused`; without the header a retried POST is still a second job (unchanged). Moved here 2026-11-27 from the "not built" table, where it had stayed with a DONE mark and a verification command (`grep -n "Idempotency" control-plane/internal/api/api.go` → nothing) that no longer holds. | [`api-contract.md`](api-contract.md) "Idempotent bulk create"; [`open-decisions.md`](open-decisions.md) §6.5; `TestBulkIdempotency_*`, `TestSubmitBulkRowsKeyed_*`, `TestPGKeyedJobs_*`. |
| **FO-1 — which `undetermined` failure origins could be made attributable?** (M1-G4 close-out; owner ruling 2026-11-27, recorded in the platform's Phase 5 decisions) | **DECIDED: the section 4 cases KEEP `undetermined`** (no TCP session in the transcript, a reply at the greeting or MAIL FROM, a dropped session with no reply, a timeout with no proof the session opened, unclassified DNS errors, the unreachable fall-throughs). The platform bills an `unknown` only when the origin is `remote`, so `undetermined` is free: the safe direction, and no egress probe or resolver canary is built. What is left of the old row is FO-2 in §5. | [`failure-origin.md`](failure-origin.md) §4 (the DECIDED note); [`open-decisions.md`](open-decisions.md) §6.7. |
| **H2 — TLS termination at the app (if used)** (§3.5) | **DECIDED (owner ruling, platform Phase 5): no module terminates TLS.** A reverse proxy (Caddy, automatic HTTPS) is the platform's one public edge; module 1 listens only on the private network and is never exposed, and the platform calls it over that network. There is no `https://` leg to verify at the app. The operator's step is G1.18. H1 (the live-HTTP run on the first Linux host) is unchanged. | [`go-live-checklist.md`](go-live-checklist.md) G1.11, G1.18; the platform's `Docs/install.md` ("TLS ends at one public edge"); [`open-decisions.md`](open-decisions.md) §6.7. |
| **Go-live row G2.7 — the platform's opt-out flag maps 1:1 to a policy without `external`** (PN-6, F-4) | A second served policy, `cold-email-no-vendor`, built and tested; `describe` publishes its key. The real-vendor proof and the owner's switches stay with the owner (G2.1 to G2.5, G2.9). | [`adr/ADR-0024-per-user-vendor-opt-out-second-policy.md`](adr/ADR-0024-per-user-vendor-opt-out-second-policy.md); [`go-live-checklist.md`](go-live-checklist.md) G2.7. |

---

## 7. Cross-arc: the un-mockable chain (why none of the above could be faked)

Each phase has exactly one behavior that **cannot** be proven locally, and they are the same shape — a real counterparty's reputation/behavior:

1. **P2/P3 greylist round-trip (GAP-35)** — a real MX's stateful 450-then-250. `smtp_mock` can't reproduce reputation.
2. **P5 greylist reject-then-accept** — the same, under the durable retry loop.
3. **P6 vendor accuracy (GAP-46/47)** — "like P2's un-mockable greylist"; the vendor is weakest exactly on the residue we route.
4. **P7 real accuracy + live authentication (GAP-48)** — the sender must exist and emit authenticated outcomes.

None carries a runnable local command; each is honestly rollout-only. This is by design — the machine is verified; the accuracy is earned.

---

## 8. "Never faked green" — grep-confirmed

Every `PENDING-REAL-*` marker sits inside an "honest ledger / never faked green" framing. Occurrence counts across `Docs/`, re-measured 2026-11-13, **excluding this file, `go-live-checklist.md` and `history/arc-closing.md`** (counting them would be circular):
- **`PENDING-REAL-BOX`** — 26 occurrences across 11 files; anchor: `history/phase-3-status.md:7` ("every real-IP-dependent check is honestly marked PENDING-REAL-BOX with its verification command — never faked green").
- **`PENDING-REAL-VENDOR`** — 13 occurrences across 8 files; anchor: `history/phase-6-status.md:103` ("never faked green — the honest ledger").
- **`PENDING-REAL-SENDER`** — 16 occurrences across 8 files; anchor: `history/phase-7-status.md:70` ("PENDING-REAL-SENDER / rollout (never faked green — the honest ledger)").

**Confirmed: no PENDING item was ever asserted as passing.** Each is built, wired, logic-tested, and marked deferred with (where a command exists) the exact proof to run at rollout — or, where the behavior is un-mockable, an honest "rollout observation only."

---

## 9. Chunk-4 disposition (2026-08-07) — all 20 rows are GENUINELY UNCLOSABLE here, and that is a claim about the rows, not about effort

> **Update 2026-11-27.** H2 was closed by an owner ruling (§6): **nineteen** rows remain, and the group "infrastructure that only exists at go-live" below is B8 and H1. The record that follows is
> left as it was written on 2026-08-07 and re-checked on 2026-11-13.

The Chunk-4 close required emptying every open-decision ledger in all four repos — rule it, close it,
or move it to future-work — and listing anything genuinely unclosable. **This ledger is the honest
"unclosable" list. All twenty rows stay open, and none is a deferral of a decision.**

**The test applied to every row, one at a time.** A row may stay only if its blocker is a *real-world
input that does not exist yet* — not a design question, not unfinished work, not a judgement call
someone has been avoiding. A row that could be closed by *deciding* something must be decided now; a
row that could be closed by *building* something belongs in a future-work register with a fix shape.
**Every one of these twenty fails to be closable for the first reason.** Grouped by what is actually
missing:

| What is missing | Rows | Count |
|---|---|---|
| **A physical machine with a specific network identity** — outbound :25, settable PTR, a known-clean IP, a second IP | B1, B2, B3, B4, B5, B7 | 6 |
| **A counterparty whose behaviour cannot be simulated** — a real greylisting MX, a real vendor's accuracy on the residue, real DSN fidelity | B6, V1, S4 | 3 |
| **A commercial or legal act** — a signed DPA, a vendor selection | V2, V3 | 2 |
| **Another system that does not exist yet** — the sender emitting authenticated outcomes, and the contract it commits to | S2, S3 | 2 |
| **Accumulated time or observed volume** — you cannot fast-forward a reputation or a calibration corpus | S1, S5, V4, V5 | 4 |
| **Infrastructure that only exists at go-live** — a real snapshot to restore; a Linux host to bind a real port | B8, H1, H2 | 3 |

**Twenty rows, twenty blockers, zero of them a decision.** That distribution is itself the finding: the
un-mockable surface of this system is almost entirely *reputation, counterparties, and elapsed time* —
the three things a test harness structurally cannot manufacture. §7's chain is the same observation
stated per phase.

**What was checked, so this is a verification and not a re-assertion.** Each row was read for the three
disqualifying shapes rather than taken on trust:

1. **Is it actually a disguised open decision?** Two came close and both were checked and cleared.
   `V4` (budget ceiling *values*) reads like an unmade decision, but the mechanism consumes the dials
   and UNSET means not-enforced — the *policy* is ruled ("start conservative, raise from observed
   volume, never loosen blind"); only the numbers wait on volume that does not exist. `V5` is
   explicitly labelled operational-not-built, which is a correct disposition, not a pending one.
2. **Is it a build task hiding in a deferral?** One is, and it is already flagged loudly rather than
   quietly parked: the `port25_open` write path (§1's note) has **no** operator/env/admin command to
   flip it true, with a `verify_admin` break-glass `UPDATE` as the interim and the DR-3 admin-audit
   egress-test-writer as its permanent home. [Overtaken 2026-11-18: migration `0019` made a green audit set `port25_open` and promote the node, so the break-glass `UPDATE` no longer exists;
   what is left is FW-2, a test that opens port 25.] That is real work with a known shape, recorded in
   `go-live-checklist.md` G0.2 and G1.2 (build tasks FW-1 and FW-2 in §4) — **it is not one of the twenty**, and it is named
   here again so the distinction stays visible: the *reputation behaviour* is unclosable, the *plumbing
   to record it* is merely unbuilt.
3. **Does the row still describe the tree?** `B8` did not, and was corrected on 2026-08-07 — see the
   blockquote under §1. It read as one recovery option among several; measurement (0 `.down.sql`, no
   version-tracking table, `verify_app` holding no `UPDATE`/`DELETE` on the LOG) showed restore is the
   *only* recovery path the LOG has. **A row that understates its own load-bearing weight is the same
   failure class as a stale assertion:** it stays technically true while quietly ceasing to mean what a
   reader takes it to mean.

**What this section does not claim.** It does not claim the twenty are un-closable *forever* — each has
a named unblocking event and (where one can exist) an exact command to run when it lands. It does not
claim they are low-risk: `V1`, `S1`, and `S4` are precisely where this system's *accuracy* will first be
measured against reality, and §2's claim discipline exists because "we have coverage" must never harden
into "we are accurate." And it does not claim the *count* is stable — a new phase can add a
twenty-first. What it claims is narrower and checkable: **as of 2026-08-07 nothing in this ledger is
waiting on a decision, a judgement, or a piece of unwritten code inside this repo.** Re-checked 2026-11-13: still true of these twenty rows. The unwritten in-repo code that does exist is §4 (FW-1 … FW-5) and the decisions that remain are §5 (FW-6 … FW-9) — deliberately outside the twenty.

---

*Companion docs: the ordered go-live path is [`go-live-checklist.md`](go-live-checklist.md); the arc's honest close is [`history/arc-closing.md`](history/arc-closing.md).*
