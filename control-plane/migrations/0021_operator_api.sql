-- Migration 0021: the operator API (ADR-0026; Docs/operator-api.md). Three NEW tables, no existing table, column, constraint or privilege changes.
--
--   verify.operator_audit     every change the operator API makes, one row per change, written in the SAME transaction as the change. APPEND-ONLY: UPDATE, DELETE and
--                             TRUNCATE are refused by privilege (the runtime role holds SELECT and INSERT only, and so does the break-glass role) AND by triggers, so the
--                             refusal also holds for the table's owner and for a superuser.
--   verify.config_overrides   the dial overrides in force (key, value, who set it, when). Loaded at start and after every change; the process applies them on top of its
--                             environment. A cleared override is deleted here (the audit row of the clearing is the record).
--   verify.node_operator_state  one row per node an operator has acted on: the drain note, the operator quarantine hold, the per-node warm-up cap, the re-audit request time.
--                             The drain FLAG itself is the existing verify.nodes.enabled (0003: "operator on/off switch"), which the router now reads.
--
-- WHY NOT A FROZEN-DOOR CHANGE (additive-only against all five doors): the LOG (verifications) is untouched and so are the cache, the queue and the policies; no vocabulary is minted
-- (Door 4); no address, hash or key is stored anywhere here (Door 3: the audit holds node ids and dial values of non-secret dials only, and a secret is never a reloadable dial); the
-- engine is not involved (Door 5).
--
-- IDEMPOTENT, like every file here: the runner records it once and the old psql loop may apply it twice (CREATE ... IF NOT EXISTS, DROP TRIGGER IF EXISTS, grants that converge).
-- OWNERSHIP follows 0018: the migrating role creates the objects and hands them to verify_owner (which the migrating role can SET ROLE to).

DO $$
BEGIN
    IF to_regclass('verify.nodes') IS NULL OR to_regclass('verify.node_audits') IS NULL OR to_regclass('verify.node_warmup') IS NULL
       OR NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'verify_owner')
       OR NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'verify_app')
       OR NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'verify_admin') THEN
        RAISE EXCEPTION '0021: verify.nodes, verify.node_audits, verify.node_warmup and the roles verify_owner / verify_app / verify_admin do not exist; migrations 0003, 0007 and 0016 must run first'
            USING ERRCODE = '55000';
    END IF;
END
$$;

-- 1. operator_audit ----------------------------------------------------------------------------------------------------------------------
-- No foreign keys, deliberately: the audit must outlive the node or the dial it names. Every CHECK reads a NOT NULL column or says IS NULL / IS NOT NULL (a CHECK that evaluates to NULL
-- passes, which is how a constraint stops constraining).
CREATE TABLE IF NOT EXISTS verify.operator_audit (
    id                  uuid        PRIMARY KEY,
    at                  timestamptz NOT NULL DEFAULT now(),
    action              text        NOT NULL,
    target              text        NOT NULL,
    requested_by        text        NOT NULL,
    requested_by_id     uuid        NOT NULL,
    reason              text        NOT NULL,
    request_id          uuid        NOT NULL,
    idempotency_key     text,
    request_fingerprint bytea,
    operator_key_id     text        NOT NULL,
    "before"            jsonb       NOT NULL,
    "after"             jsonb       NOT NULL,
    response            jsonb       NOT NULL,
    outcome             text        NOT NULL,

    CONSTRAINT operator_audit_action_known CHECK (action IN (
        'node.drain', 'node.undrain', 'node.quarantine', 'node.unquarantine', 'node.reaudit',
        'node.warmup_cap.set', 'node.warmup_cap.clear', 'config.set', 'config.clear')),
    CONSTRAINT operator_audit_outcome_known CHECK (outcome IN ('applied')),
    CONSTRAINT operator_audit_target_shape CHECK (octet_length(target) BETWEEN 1 AND 100),
    CONSTRAINT operator_audit_requested_by_shape CHECK (char_length(btrim(requested_by)) BETWEEN 1 AND 100),
    CONSTRAINT operator_audit_reason_shape CHECK (char_length(btrim(reason)) BETWEEN 3 AND 500),
    CONSTRAINT operator_audit_key_id_shape CHECK (operator_key_id ~ '^[0-9a-f]{8}$'),
    CONSTRAINT operator_audit_idempotency_shape CHECK (
        (idempotency_key IS NULL AND request_fingerprint IS NULL)
        OR (idempotency_key IS NOT NULL AND request_fingerprint IS NOT NULL
            AND idempotency_key ~ '^[A-Za-z0-9._:-]{1,128}$'
            AND octet_length(request_fingerprint) = 32))
);

-- One key, one change, however many requests carry it at once: the unique index is what makes two simultaneous requests with one key create exactly one row.
CREATE UNIQUE INDEX IF NOT EXISTS uq_operator_audit_idempotency_key ON verify.operator_audit (idempotency_key) WHERE idempotency_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_operator_audit_at ON verify.operator_audit (at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_operator_audit_target ON verify.operator_audit (target, at DESC, id DESC);

-- 1b. The append-only triggers. A BEFORE trigger on every row for UPDATE and DELETE and one on the statement for TRUNCATE: privileges are the first wall, these are the second, and
-- the only one that also stops a role that owns the table or is a superuser (dropping a trigger is a separate, visible DDL act of the owner).
CREATE OR REPLACE FUNCTION verify.operator_audit_append_only() RETURNS trigger
LANGUAGE plpgsql
SET search_path = pg_catalog, pg_temp
AS $fn$
BEGIN
    RAISE EXCEPTION 'verify.operator_audit is append-only: % is refused', TG_OP
        USING ERRCODE = '23001', CONSTRAINT = 'operator_audit_append_only';
END
$fn$;

ALTER FUNCTION verify.operator_audit_append_only() OWNER TO verify_owner;
REVOKE ALL ON FUNCTION verify.operator_audit_append_only() FROM PUBLIC;

DROP TRIGGER IF EXISTS operator_audit_no_update_delete ON verify.operator_audit;
CREATE TRIGGER operator_audit_no_update_delete BEFORE UPDATE OR DELETE ON verify.operator_audit
    FOR EACH ROW EXECUTE FUNCTION verify.operator_audit_append_only();
DROP TRIGGER IF EXISTS operator_audit_no_truncate ON verify.operator_audit;
CREATE TRIGGER operator_audit_no_truncate BEFORE TRUNCATE ON verify.operator_audit
    FOR EACH STATEMENT EXECUTE FUNCTION verify.operator_audit_append_only();

-- ENABLE ALWAYS: the triggers also fire for a session that set session_replication_role = replica, the one switch that would otherwise let a superuser skip them.
ALTER TABLE verify.operator_audit ENABLE ALWAYS TRIGGER operator_audit_no_update_delete;
ALTER TABLE verify.operator_audit ENABLE ALWAYS TRIGGER operator_audit_no_truncate;

ALTER TABLE verify.operator_audit OWNER TO verify_owner;

-- SELECT and INSERT only, for the runtime AND for the break-glass role (verify_admin holds ALL PRIVILEGES on every older table; this one is deliberately narrower).
GRANT SELECT, INSERT ON verify.operator_audit TO verify_app;
GRANT SELECT, INSERT ON verify.operator_audit TO verify_admin;
REVOKE UPDATE, DELETE, TRUNCATE ON verify.operator_audit FROM verify_app, verify_admin;

COMMENT ON TABLE verify.operator_audit IS
    'Every change the operator API makes (0021; ADR-0026; Docs/operator-api.md), one row per applied change, written in the same transaction as the change. APPEND-ONLY: UPDATE, DELETE and TRUNCATE are refused by privilege (verify_app and verify_admin hold SELECT and INSERT only) and by the triggers operator_audit_no_update_delete / operator_audit_no_truncate. requested_by, requested_by_id and reason are what the caller asserted (module 1 records them and does not verify them); operator_key_id is the first 8 hex characters of the operator key hash that authenticated the request. "before" and "after" are the governed state only and never hold a secret (only non-secret dials can be changed). response is the first response body, returned byte for byte on an idempotent replay.';
COMMENT ON COLUMN verify.operator_audit.idempotency_key IS 'The Idempotency-Key header of the request when it carried one (1..128 characters of [A-Za-z0-9._:-]), unique across the table. request_fingerprint (sha256 of the canonical request) is set with it and tells a true replay from a reuse of the key for another request.';

-- 2. config_overrides --------------------------------------------------------------------------------------------------------------------
CREATE TABLE IF NOT EXISTS verify.config_overrides (
    key        text        PRIMARY KEY,
    value      jsonb       NOT NULL,
    set_by     text        NOT NULL,
    set_by_id  uuid        NOT NULL,
    set_at     timestamptz NOT NULL DEFAULT now(),
    reason     text        NOT NULL,
    audit_id   uuid        NOT NULL,

    CONSTRAINT config_overrides_key_shape CHECK (key ~ '^[a-z][a-z0-9_]{0,99}$'),
    CONSTRAINT config_overrides_value_shape CHECK (jsonb_typeof(value) IN ('number', 'string', 'boolean'))
);

ALTER TABLE verify.config_overrides OWNER TO verify_owner;
GRANT SELECT, INSERT, UPDATE, DELETE ON verify.config_overrides TO verify_app;
GRANT ALL PRIVILEGES ON verify.config_overrides TO verify_admin;

COMMENT ON TABLE verify.config_overrides IS
    'The dial overrides in force (0021; ADR-0026). One row per reloadable dial an operator set; the control plane applies them on top of its environment at start and after every change, and clearing an override deletes the row (the audit row of the clearing is the record). Only a dial the registry marks reloadable can be here, and no secret is ever a reloadable dial. audit_id is the verify.operator_audit row that set it (FK-less).';

-- 3. node_operator_state -----------------------------------------------------------------------------------------------------------------
-- The NOT NULL boolean is read directly in the hold CHECK, so no branch can evaluate to NULL. drained_* describe the drain whose FLAG is verify.nodes.enabled (false = drained); they are
-- NULL when the node is not drained.
CREATE TABLE IF NOT EXISTS verify.node_operator_state (
    node_id             text        PRIMARY KEY,
    drained_reason      text,
    drained_at          timestamptz,
    drained_by          text,
    quarantine_hold     boolean     NOT NULL DEFAULT false,
    quarantine_reason   text,
    quarantine_at       timestamptz,
    quarantine_by       text,
    warmup_cap_override integer,
    audit_requested_at  timestamptz,
    updated_at          timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT node_operator_state_cap_positive CHECK (warmup_cap_override IS NULL OR warmup_cap_override >= 1),
    CONSTRAINT node_operator_state_hold_shape CHECK (
        NOT quarantine_hold
        OR (quarantine_reason IS NOT NULL AND quarantine_at IS NOT NULL AND quarantine_by IS NOT NULL))
);

ALTER TABLE verify.node_operator_state OWNER TO verify_owner;
-- Never DELETE for the runtime (the same posture as node_warmup): an operator state is cleared by writing it, and the history is the audit.
GRANT SELECT, INSERT, UPDATE ON verify.node_operator_state TO verify_app;
GRANT ALL PRIVILEGES ON verify.node_operator_state TO verify_admin;
REVOKE DELETE ON verify.node_operator_state FROM verify_app;

COMMENT ON TABLE verify.node_operator_state IS
    'What an operator has done to a node through the operator API (0021; ADR-0026): the drain note (the flag is verify.nodes.enabled), the operator quarantine hold (independent of nodes.status, which only the health watcher writes), the per-node warm-up cap override (1..TM_WARMUP_CAP_CEILING, checked by the API) and the time of the last re-audit request. The router reads the hold and the cap through GetNodeHealth. verify_app: SELECT, INSERT, UPDATE.';

-- 4. Self-check --------------------------------------------------------------------------------------------------------------------------
DO $$
DECLARE
    missing text;
BEGIN
    SELECT string_agg(t, ', ') INTO missing FROM (VALUES ('verify.operator_audit'), ('verify.config_overrides'), ('verify.node_operator_state')) AS want(t)
    WHERE to_regclass(want.t) IS NULL;
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION '0021: tables missing after the migration: %', missing USING ERRCODE = '55000';
    END IF;
    IF (SELECT count(*) FROM pg_trigger WHERE tgrelid = 'verify.operator_audit'::regclass AND NOT tgisinternal AND tgenabled = 'A') <> 2
       OR (SELECT count(*) FROM pg_trigger WHERE tgrelid = 'verify.operator_audit'::regclass AND NOT tgisinternal) <> 2 THEN
        RAISE EXCEPTION '0021: verify.operator_audit must carry exactly its two append-only triggers, both ENABLE ALWAYS' USING ERRCODE = '55000';
    END IF;
    IF has_table_privilege('verify_app', 'verify.operator_audit', 'UPDATE') OR has_table_privilege('verify_app', 'verify.operator_audit', 'DELETE')
       OR has_table_privilege('verify_app', 'verify.operator_audit', 'TRUNCATE')
       OR has_table_privilege('verify_admin', 'verify.operator_audit', 'UPDATE') OR has_table_privilege('verify_admin', 'verify.operator_audit', 'DELETE')
       OR has_table_privilege('verify_admin', 'verify.operator_audit', 'TRUNCATE') THEN
        RAISE EXCEPTION '0021: verify.operator_audit grants UPDATE, DELETE or TRUNCATE to a runtime or break-glass role' USING ERRCODE = '55000';
    END IF;
END
$$;
