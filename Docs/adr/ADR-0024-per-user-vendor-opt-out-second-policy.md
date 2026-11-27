# ADR-0024 — A second served policy, `cold-email-no-vendor`: the per-user vendor opt-out (and the research note behind it)

- **Status:** ACCEPTED (2026-11-27) — owner ruling recorded in the platform's Phase 5 spec (decision 8: a customer may opt out of the paid vendor fallback; an
  opted-out job is reserved at the non-vendor price and module 1 receives the policy without the `external` block) and go-live row G2.7.
- **Kind:** additive. **No door is reopened.** Door 1: one additive key inside the existing `vendor_fallback` object of `describe`, and one more accepted value of the
  existing `policy` request field; the verdict object is untouched. Door 2: every LOG row already stamps `(policy_key, policy_version)`; the opt-out is visible
  there. Door 4: no vocabulary value is minted. Doors 3 and 5: untouched.
- **Deciders:** owner.
- **Governs:** `internal/policy` (`ColdEmailNoVendorDefinition`, `OptsOutOfVendor`) · `internal/orchestrator` (`runExternal`, `EscalateExhausted`, the cache rule in
  `compute`) · `internal/api` (`policyNamed`, `WithOptOutPolicy`, `describe.go`) · `cmd/control-plane` (`loadOptOutPolicy`, `policyResolver`).

---

## Context

The mechanical privacy lever has existed since Phase 6 (§7.5, OQ-P6-6): a policy **without** an `external` block never runs the external layer. Module 1 served exactly one
policy, the default, so the lever could not be pulled per customer. The platform now keeps a per-user setting (default opted in) and must be able to create an
opted-out user's module 1 jobs under a policy that **cannot** reach the vendor, whatever the operator's vendor switches say.

## Decision

1. **A second policy, the default's twin.** Key `cold-email-no-vendor` (the default's key plus `-no-vendor`), version = the default's version (`ColdEmailNoVendorVersion =
   ColdEmailVersion`). Its data is **derived** from `ColdEmailDefinitionJSON` by deleting the top-level `external` key and nothing else (`order` still lists `external`,
   the `external:*` gates remain: no cheap layer by that name exists, so the engine never runs one). It cannot drift: there is one constant to edit, a change to it is a
   version bump of both, and `TestOptOutPolicy_IsTheDefaultsTwinWithoutTheExternalBlock` compares the two field for field. Its record is seeded beside the default's
   (`EnsurePolicy`, never as the single default); if the record cannot be written the policy is **not served** (the platform is refused, never handed a job under the
   vendor-capable policy).
2. **Selected by name, everywhere the default is.** `POST /v1/verify` and `POST /v1/verify/bulk` accept `policy` = `""` / the default's key / the twin's key; any
   other name is refused exactly as before (`400 validation_failed`, details `policy` / `not_found`). The queue drainer resolves a work item's policy by
   `(key, version)`, so the resolver serves both.
3. **No vendor path for it, by construction.** `runExternal` asks the policy **first**: a policy that opts out of the vendor returns before the stage's wiring, the
   vendor's name, the durable spend facts or the budget are read; `EscalateExhausted` (the drainer's give-up path) returns before classifying. The vendor key is read at
   boot by the stage's constructor and never per job. The counting vendor in the tests records every method touched, and a counting store records every spend read: both are
   zero.
4. **The cache.** The cache is keyed `(email_hash, config_fingerprint)`, not by policy. Decided: (a) **a vendor-derived entry may answer an opted-out job** — nothing is
   sent for that job; the user pays the cache price for a value that already exists; the result says `external_verified` and carries `meta.policy` = the opt-out key.
   (b) **An opted-out job never writes an entry the vendor policy would not have written**: a residue verdict (`catch_all`, `provider_no_smtp`) produced without the stage
   is not cached by a policy that opts out, because the next vendor-policy job would otherwise be answered from it and never reach the stage. Every other verdict is the
   same under both policies and is cached and shared as ever. Cost: an opted-out job re-probes a residue address each time it is asked.
5. **Identity.** The work item's idempotency key (`sha256(email_hash ‖ policy_key ‖ policy_version ‖ config_fingerprint)`) and the keyed request's fingerprint (it
   digests the effective policy **key**) already include the policy: the same list under the two policies is two jobs, and the same `Idempotency-Key` with the other
   policy is `409 idempotency_key_reused`, never a replay of the other's job. Pinned by `TestOptOutPolicy_TheSameListUnderTwoPoliciesNeverCollides` and, over HTTP,
   `TestOptOutPolicy_TheSameListUnderTwoPoliciesIsTwoRequests`.
6. **`describe`.** `vendor_fallback.opt_out_policy` = the twin's key, present exactly when the module serves it, **independent of `reachable`** (it is there with the
   fallback off, so the platform can read it at any time). `reachable` keeps its meaning (about the default policy).
7. **Result fields, job records, metrics, flywheel.** `meta.policy` / `meta.policy_version` and the LOG, job and work-item rows carry the twin's key and version. There is
   no policy dimension in the metrics (`store.MetricRow` carries none), so opted-out jobs are counted with the rest. The flywheel never reads a verification's policy
   key (checked: no reference in `internal/flywheel`): opted-out rows join to send outcomes like any other and never mint an `external_verified` row, so they add only to
   the un-rented residue buckets (`catch_all`, `provider_no_smtp`), which the recalibration and weaning mutators (A6, A9; recommend-only) read by `(reason × provider)`.

## Alternatives considered (rejected)

- **A request flag (`vendor: false`).** A second axis outside the policy: the LOG would say `cold-email` for a job that never could reach the vendor, and provenance (what
  policy governed this row) would no longer answer the privacy question. The policy is already the lever.
- **A per-user setting held by module 1.** Module 1 holds no user identity beyond the credential-derived owner; the platform owns the user ↔ setting map (GAP-36).
- **A policy-scoped cache.** The opted-out would never read a vendor-derived entry. Costs a cache-key change (a migration or a fingerprint change that also moves the
  work-item key) and throws away value the owner ruled the user pays for; kept as the fallback if the owner later rules that an opted-out user must not receive a rented
  verdict at all (one place to change: the `cacheable` rule and `GetCachedVerdict`'s key in `compute`).
- **Opted-out jobs write no cache at all.** Simpler, but re-checks every settled verdict that is identical under both policies.
- **A hand-written second JSON.** Drifts from the default on the first edit.

## Not claimed

Real-vendor behaviour (the stand-in and a mock stand in for it, as in ADR-0012); that the platform sends the key (it reads `opt_out_policy` and names it); how the platform
prices a row answered from a vendor-derived cache entry for an opted-out user (a platform decision, flagged in the go-live checklist, G2.7).
