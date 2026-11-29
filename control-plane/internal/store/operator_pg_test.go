package store

// operator_pg_test.go — the operator store against a REAL Postgres, logged in as verify_app (the runtime identity, not a superuser with SET ROLE). Written for the runner: they SKIP
// honestly without TM_TEST_DATABASE_URL like every PG-gated test here (check-test-execution.sh fails the run in CI if they do), and nothing here has run on a developer machine. What they
// prove that the in-memory contract cannot:
//
//	append-only    UPDATE / DELETE / TRUNCATE of verify.operator_audit are refused by PRIVILEGE (verify_app, verify_admin) and by TRIGGER (a superuser, the owner, a session that turned
//	               replication triggers off). The control: with the triggers disabled the superuser's UPDATE succeeds, so it is the trigger that stopped it.
//	one transaction  a change whose audit row cannot be written leaves the change unmade (a CHECK on the audit row is violated on purpose).
//	contention     two requests with one Idempotency-Key, and two config writes, are serialised by an advisory lock; a held lock is proved to BLOCK the store call (pg_stat_activity).
//	grants         exactly the privileges the migration says, as the login the control plane uses.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/coldmail-verify/control-plane/internal/testpg"
)

func pgOperatorEnv(t *testing.T) (operatorEnv, *PG, *pgx.Conn) {
	t.Helper()
	suDSN := testpg.Scratch(t, 0)
	su := superConn(t, suDSN)
	pg := openAsVerifyApp(t, suDSN)
	env := operatorEnv{st: pg, ops: pg, auditRows: func() int { return suOne[int](t, su, `SELECT count(*)::int FROM verify.operator_audit`) }}
	return env, pg, su
}

func TestPGOperator_Contract(t *testing.T) {
	runOperatorContract(t, func(t *testing.T) operatorEnv {
		env, _, _ := pgOperatorEnv(t)
		return env
	})
}

func sqlstate(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// TestPGOperator_AuditTableIsAppendOnlyByPrivilegeAndByTrigger.
func TestPGOperator_AuditTableIsAppendOnlyByPrivilegeAndByTrigger(t *testing.T) {
	ctx := context.Background()
	env, pg, su := pgOperatorEnv(t)
	opSeedNode(t, env, "n1")
	if _, err := env.ops.ApplyNodeOperation(ctx, opReq(t, OpNodeDrain, "n1"), opNodeRender); err != nil {
		t.Fatal(err)
	}
	if n := env.auditRows(); n != 1 {
		t.Fatalf("premise: one audit row, got %d", n)
	}

	// 1. PRIVILEGE, as the runtime login: every forbidden statement is 42501 (insufficient_privilege).
	for _, stmt := range []string{
		`UPDATE verify.operator_audit SET reason = 'tampered with the audit'`,
		`DELETE FROM verify.operator_audit`,
		`TRUNCATE verify.operator_audit`,
	} {
		if _, err := pg.pool.Exec(ctx, stmt); sqlstate(err) != "42501" {
			t.Errorf("verify_app: %q must be refused by privilege (42501), got %v", stmt, err)
		}
	}
	// CONTROL (the role switch bites, the privilege test is not vacuous): the same login CAN do what it was granted, on the same table and on a sibling.
	if _, err := pg.pool.Exec(ctx, `SELECT count(*) FROM verify.operator_audit`); err != nil {
		t.Errorf("control: verify_app must be able to SELECT the audit table: %v", err)
	}
	if _, err := pg.pool.Exec(ctx, `DELETE FROM verify.config_overrides`); err != nil {
		t.Errorf("control: verify_app must be able to DELETE from config_overrides (clearing an override): %v", err)
	}

	// 2. PRIVILEGE, as the break-glass role (no UPDATE, DELETE, TRUNCATE on this table although it holds ALL on every older one).
	for _, stmt := range []string{`UPDATE verify.operator_audit SET reason = 'x'`, `DELETE FROM verify.operator_audit`, `TRUNCATE verify.operator_audit`} {
		tx, err := su.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE verify_admin`); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(ctx, stmt)
		_ = tx.Rollback(ctx)
		if sqlstate(err) != "42501" {
			t.Errorf("verify_admin: %q must be refused by privilege (42501), got %v", stmt, err)
		}
	}

	// 3. TRIGGER, as the superuser (no privilege wall applies): the same statements are refused with the trigger's own code and message.
	for _, stmt := range []string{`UPDATE verify.operator_audit SET reason = 'tampered with the audit'`, `DELETE FROM verify.operator_audit`, `TRUNCATE verify.operator_audit`} {
		_, err := su.Exec(ctx, stmt)
		if sqlstate(err) != "23001" || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("superuser: %q must be refused by the trigger (23001, append-only), got %v", stmt, err)
		}
	}
	// ... and also in a session that switched replication triggers off (the triggers are ENABLE ALWAYS).
	if _, err := su.Exec(ctx, `SET session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := su.Exec(ctx, `UPDATE verify.operator_audit SET reason = 'tampered with the audit'`); sqlstate(err) != "23001" {
		t.Errorf("a replica-role session must still be refused by the trigger, got %v", err)
	}
	if _, err := su.Exec(ctx, `SET session_replication_role = DEFAULT`); err != nil {
		t.Fatal(err)
	}

	// 4. CONTROL for the trigger wall: with the update trigger switched off the superuser's UPDATE succeeds (so it was the trigger, not something else, that refused it).
	suExec(t, su, `ALTER TABLE verify.operator_audit DISABLE TRIGGER operator_audit_no_update_delete`)
	if _, err := su.Exec(ctx, `UPDATE verify.operator_audit SET reason = 'edited with the trigger off'`); err != nil {
		t.Errorf("control: with the trigger disabled the superuser's UPDATE must succeed (else the test above proves nothing): %v", err)
	}
	suExec(t, su, `ALTER TABLE verify.operator_audit ENABLE ALWAYS TRIGGER operator_audit_no_update_delete`)
	if _, err := su.Exec(ctx, `UPDATE verify.operator_audit SET reason = 'again'`); sqlstate(err) != "23001" {
		t.Errorf("re-enabled trigger must refuse again, got %v", err)
	}
}

// TestPGOperator_TheChangeAndItsAuditRowAreOneTransaction: the audit row is made to fail AFTER the change statements ran (a CHECK on the audit row), and nothing of the change survives. The
// control is the same request with a valid audit row, which commits both.
func TestPGOperator_TheChangeAndItsAuditRowAreOneTransaction(t *testing.T) {
	ctx := context.Background()
	env, _, su := pgOperatorEnv(t)
	opSeedNode(t, env, "n1")

	bad := opReq(t, OpNodeDrain, "n1")
	bad.RequestedBy = strings.Repeat("n", 101) // violates operator_audit_requested_by_shape, AFTER the node was updated inside the transaction
	if _, err := env.ops.ApplyNodeOperation(ctx, bad, opNodeRender); err == nil {
		t.Fatal("the audit row's CHECK must have refused this request")
	}
	if suOne[bool](t, su, `SELECT NOT enabled FROM verify.nodes WHERE id = 'n1'`) {
		t.Fatal("the node was drained although its audit row was not written: the change and the row are not one transaction")
	}
	if n := suOne[int](t, su, `SELECT count(*)::int FROM verify.node_operator_state`); n != 0 {
		t.Fatalf("an operator-state row survived the rolled-back change: %d", n)
	}
	if env.auditRows() != 0 {
		t.Fatal("an audit row survived")
	}

	good := opReq(t, OpNodeDrain, "n1")
	if _, err := env.ops.ApplyNodeOperation(ctx, good, opNodeRender); err != nil {
		t.Fatalf("control: %v", err)
	}
	if !suOne[bool](t, su, `SELECT NOT enabled FROM verify.nodes WHERE id = 'n1'`) || env.auditRows() != 1 {
		t.Fatal("control: the valid request must commit the change and its row together")
	}

	// the same for a dial, in both orders of failure. First the AUDIT row fails (after nothing else ran), then the OVERRIDE write fails AFTER the audit row was inserted: a key the
	// override table refuses (its CHECK) while the audit table takes any target. Neither may leave a row behind.
	afterAudit := opReq(t, OpConfigSet, "Bad-Key")
	afterAudit.ConfigValue = json.RawMessage("25")
	if _, err := env.ops.ApplyConfigOperation(ctx, afterAudit, opPlan(func(map[string]json.RawMessage) error { return nil })); err == nil {
		t.Fatal("the override table's CHECK must have refused this key")
	}
	if env.auditRows() != 1 { // the node drain of the control above is the only row
		t.Fatalf("the audit row of a failed override write survived: %d rows", env.auditRows())
	}
	short := opReq(t, OpConfigSet, "queue_drain_batch_size")
	short.ConfigValue, short.Reason = json.RawMessage("25"), "no" // violates operator_audit_reason_shape
	if _, err := env.ops.ApplyConfigOperation(ctx, short, opPlan(func(map[string]json.RawMessage) error { return nil })); err == nil {
		t.Fatal("the audit row's CHECK must have refused this override")
	}
	if n := suOne[int](t, su, `SELECT count(*)::int FROM verify.config_overrides`); n != 0 {
		t.Fatalf("an override survived its failed audit row: %d", n)
	}
}

// waitBlocked polls pg_stat_activity until a backend of this database waits on an advisory lock: the proof that the store call is genuinely blocked by the lock we hold.
func waitBlocked(t *testing.T, su *pgx.Conn) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if suOne[int](t, su, `SELECT count(*)::int FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory' AND state = 'active'`) > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no backend was observed waiting on the advisory lock: the contention this test claims was not demonstrated")
}

// TestPGOperator_KeyedRequestsAndConfigWritesAreSerialisedByAdvisoryLocks proves contention rather than hoping for it: the test HOLDS the lock a request needs, starts the request, sees it
// blocked in pg_stat_activity, and only then lets go.
func TestPGOperator_KeyedRequestsAndConfigWritesAreSerialisedByAdvisoryLocks(t *testing.T) {
	ctx := context.Background()
	env, _, su := pgOperatorEnv(t)
	opSeedNode(t, env, "n1")
	holder := superConn(t, suDSNOf(su))

	run := func(name string, lock func(tx pgx.Tx), do func() error) {
		t.Helper()
		tx, err := holder.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		lock(tx)
		done := make(chan error, 1)
		go func() { done <- do() }()
		waitBlocked(t, su)
		select {
		case err := <-done:
			t.Fatalf("%s: the call returned (%v) while the lock was held: it is not serialised", name, err)
		case <-time.After(200 * time.Millisecond):
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("%s: after the lock was released the call failed: %v", name, err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("%s: the call did not finish after the lock was released", name)
		}
	}

	keyed := opReq(t, OpNodeDrain, "n1")
	keyed.IdemKey, keyed.Fingerprint = "contention-key", []byte(strings.Repeat("k", 32))
	run("an idempotency key",
		func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1::int, hashtext($2))`, operatorLockClass, "idem:contention-key"); err != nil {
				t.Fatal(err)
			}
		},
		func() error { _, err := env.ops.ApplyNodeOperation(ctx, keyed, opNodeRender); return err })

	cfg := opReq(t, OpConfigSet, "queue_drain_batch_size")
	cfg.ConfigValue = json.RawMessage("25")
	run("the config lock",
		func(tx pgx.Tx) {
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1::int, $2::int)`, operatorLockClass, operatorConfigLock); err != nil {
				t.Fatal(err)
			}
		},
		func() error {
			_, err := env.ops.ApplyConfigOperation(ctx, cfg, opPlan(func(map[string]json.RawMessage) error { return nil }))
			return err
		})

	// A key's lock does not hold up an unrelated request (it is the KEY that is serialised): a different key's call returns while one key is held.
	tx, err := holder.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1::int, hashtext($2))`, operatorLockClass, "idem:some-other-key"); err != nil {
		t.Fatal(err)
	}
	other := opReq(t, OpNodeUndrain, "n1")
	other.IdemKey, other.Fingerprint = "an-unrelated-key", []byte(strings.Repeat("u", 32))
	finished := make(chan error, 1)
	go func() { _, err := env.ops.ApplyNodeOperation(ctx, other, opNodeRender); finished <- err }()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("control: an unrelated key must not be held up: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("control: an unrelated key was held up by another key's lock")
	}
	_ = tx.Rollback(ctx)
}

func suDSNOf(su *pgx.Conn) string { return su.Config().ConnString() }

// TestPGOperator_ConcurrentConfigWritesAreJudgedAgainstEachOther: two overrides that are each fine alone but break a relation together, sent at once: exactly one wins. The check sees the
// overrides AS COMMITTED by the other, because the writes are serialised.
func TestPGOperator_ConcurrentConfigWritesAreJudgedAgainstEachOther(t *testing.T) {
	ctx := context.Background()
	env, _, _ := pgOperatorEnv(t)
	// The relation: batch and attempts may not both be overridden (a stand-in for a real ordering rule; the store only runs the check it is given).
	check := func(next map[string]json.RawMessage) error {
		if _, a := next["queue_drain_batch_size"]; a {
			if _, b := next["queue_max_attempts"]; b {
				return errors.New("ordering")
			}
		}
		return nil
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, refused := 0, 0
	for _, key := range []string{"queue_drain_batch_size", "queue_max_attempts"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := opReq(t, OpConfigSet, key)
			r.ConfigValue = json.RawMessage("7")
			_, err := env.ops.ApplyConfigOperation(ctx, r, opPlan(check))
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				won++
			} else {
				refused++
			}
		}()
	}
	wg.Wait()
	if won != 1 || refused != 1 {
		t.Fatalf("won=%d refused=%d: two writes that break a relation together must not both pass", won, refused)
	}
	if rows, _ := env.ops.ConfigOverrides(ctx); len(rows) != 1 {
		t.Fatalf("exactly one override must exist: %+v", rows)
	}
}

// TestPGOperator_RuntimeLoginHoldsExactlyTheGrants: as verify_app.
func TestPGOperator_RuntimeLoginHoldsExactlyTheGrants(t *testing.T) {
	ctx := context.Background()
	_, pg, _ := pgOperatorEnv(t)
	expect := func(stmt string, wantState string) {
		t.Helper()
		_, err := pg.pool.Exec(ctx, stmt)
		if got := sqlstate(err); got != wantState {
			t.Errorf("verify_app: %q -> %q (%v), want %q", stmt, got, err, wantState)
		}
	}
	// node_operator_state: SELECT, INSERT, UPDATE; never DELETE or TRUNCATE (a state is cleared by writing it).
	expect(`SELECT count(*) FROM verify.node_operator_state`, "")
	expect(`DELETE FROM verify.node_operator_state`, "42501")
	expect(`TRUNCATE verify.node_operator_state`, "42501")
	// config_overrides: a clear deletes the row.
	expect(`DELETE FROM verify.config_overrides`, "")
	expect(`TRUNCATE verify.config_overrides`, "42501")
	// nodes: the drain flag is the existing UPDATE grant; DELETE stays refused (0007).
	expect(`UPDATE verify.nodes SET enabled = enabled`, "")
	expect(`DELETE FROM verify.nodes`, "42501")
	// the trigger function: the runtime cannot execute it directly (it is only ever fired by the table's triggers)
	var can bool
	if err := pg.pool.QueryRow(ctx, `SELECT has_function_privilege(current_user, 'verify.operator_audit_append_only()', 'EXECUTE')`).Scan(&can); err != nil || can {
		t.Errorf("verify_app can execute the trigger function directly: can=%v err=%v", can, err)
	}
}
