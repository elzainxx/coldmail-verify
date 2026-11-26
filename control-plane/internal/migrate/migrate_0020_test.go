package migrate

// Tests of migration 0020 (cancelling a bulk job; owner ruling C2; ADR-0023) as part of the chain. They are in this package for the same reason
// migrate_0018_test.go is: they need the chain's own helpers (the runner, the catalog fingerprint). The chain-level properties "fresh equals upgraded" and "twice is a
// no-op" for EVERY file, 0020 included, are TestMigrate_FreshEqualsUpgraded and TestMigrate_TwiceIsANoOp. What is here is what only 0020 needs:
//   - on a database at 0019 it ADDS one nullable column and WIDENS one CHECK by one value, changes no existing row and no privilege, and is harmless applied
//     again (the old psql loop may do that);
//   - it refuses, naming the missing piece, on a database where the tables it alters do not exist.
//
// Each has a paired control that shows the check can fail.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/coldmail-verify/control-plane/internal/testpg"
)

func TestMigrate_0020AddsOneColumnAndOneStatus_AndChangesNothingElse(t *testing.T) {
	dir := testpg.MigrationsDir()
	files := mustLoad(t, dir)
	dsn := testpg.Scratch(t, 19)
	conn := testConn(t, dsn)

	// The state before: no column, and the database refuses a work item that says `cancelled`.
	if scalar[bool](t, conn, `SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'verify.jobs'::regclass AND attname = 'cancelled_at' AND NOT attisdropped)`) {
		t.Fatal("fixture: the database already has jobs.cancelled_at, so it does not predate 0020")
	}
	const probe = `INSERT INTO verify.work_items (id, idempotency_key, job_id, domain, email_hash, policy_key, policy_version, config_fingerprint, status)
	               VALUES ($1, decode($2, 'hex'), NULL, 'ex.com', decode('00', 'hex'), 'cold-email', 1, 'cfg', $3)`
	if _, err := conn.Exec(context.Background(), probe, "01900000-0000-7000-8000-0000000000e1", "e001", "cancelled"); sqlState(err) != "23514" {
		t.Fatalf("CONTROL (before 0020): a work item with status cancelled must be refused with 23514, got %v", err)
	}

	// Existing data, and the facts that must not move.
	seedLegacyJobs(t, dsn)
	statuses := func() string {
		return scalar[string](t, conn, `SELECT COALESCE(string_agg(status || ':' || n::text, ',' ORDER BY status), '') FROM (SELECT status, count(*) n FROM verify.work_items GROUP BY status) s`)
	}
	jobsBefore := scalar[int](t, conn, `SELECT count(*)::int FROM verify.jobs`)
	statusesBefore := statuses()
	privs := func() string {
		return scalar[string](t, conn, `SELECT string_agg(c.relname || ':' || a.grantee::text || ':' || a.privilege_type, ',' ORDER BY c.relname, a.grantee, a.privilege_type)
		                                  FROM pg_class c CROSS JOIN LATERAL aclexplode(c.relacl) a WHERE c.oid IN ('verify.jobs'::regclass, 'verify.work_items'::regclass)`)
	}
	privsBefore := privs()

	// The runner adopts what the loop built and applies 0018, 0019 (again) and 0020.
	res := mustUp(t, dsn, dir)
	if want := (Result{Applied: len(files) - 17, Adopted: 17, Total: len(files)}); res != want {
		t.Fatalf("runner reported %+v, want %+v", res, want)
	}

	if !scalar[bool](t, conn, `SELECT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'verify.jobs'::regclass AND attname = 'cancelled_at' AND NOT attisdropped AND NOT attnotnull)`) {
		t.Error("jobs.cancelled_at must exist and be NULLable")
	}
	if n := scalar[int](t, conn, `SELECT count(*)::int FROM verify.jobs WHERE cancelled_at IS NOT NULL`); n != 0 {
		t.Errorf("%d existing job(s) carry a cancelled_at: nothing may be backfilled", n)
	}
	if got := scalar[int](t, conn, `SELECT count(*)::int FROM verify.jobs`); got != jobsBefore {
		t.Errorf("jobs: %d row(s), want the %d that existed", got, jobsBefore)
	}
	if got := statuses(); got != statusesBefore {
		t.Errorf("work item statuses changed: %q -> %q", statusesBefore, got)
	}
	if got := privs(); got != privsBefore {
		t.Errorf("privileges on jobs / work_items changed:\nbefore: %s\nafter : %s", privsBefore, got)
	}
	// After: the database accepts `cancelled` and still refuses a word outside the list.
	if _, err := conn.Exec(context.Background(), probe, "01900000-0000-7000-8000-0000000000e1", "e001", "cancelled"); err != nil {
		t.Errorf("a work item with status cancelled must be accepted after 0020: %v", err)
	}
	if _, err := conn.Exec(context.Background(), probe, "01900000-0000-7000-8000-0000000000e2", "e002", "resurrected"); sqlState(err) != "23514" {
		t.Errorf("a status outside the list must still be refused with 23514, got %v", err)
	}
	if !scalar[bool](t, conn, `SELECT convalidated FROM pg_constraint WHERE conname = 'valid_work_item_status' AND conrelid = 'verify.work_items'::regclass`) {
		t.Error("valid_work_item_status must be validated (the existing rows were checked)")
	}
	// The existing status words are all still accepted: every one of the five survives the widening.
	for i, st := range []string{"ready", "in_flight", "waiting_retry", "settled", "dead"} {
		if _, err := conn.Exec(context.Background(), probe, fmt.Sprintf("01900000-0000-7000-8000-0000000000f%d", i), fmt.Sprintf("f00%d", i), st); err != nil {
			t.Errorf("the pre-0020 status %q must still be accepted: %v", st, err)
		}
	}

	// Replaying 0020 (the old psql loop does) changes nothing and adds no row.
	before := fingerprintOf(t, dsn)
	nRows := scalar[int](t, conn, `SELECT count(*)::int FROM verify.work_items`)
	testpg.Apply(t, dsn, 20)
	testpg.Apply(t, dsn, 20)
	requireSameCatalog(t, "after 0020 once", "after 0020 three times", before, fingerprintOf(t, dsn))
	if got := scalar[int](t, conn, `SELECT count(*)::int FROM verify.work_items`); got != nRows {
		t.Errorf("replaying 0020 changed the work_items row count: %d -> %d", nRows, got)
	}
}

// TestMigrate_0020NeedsTheEarlierMigrationsAndSaysSo: on an empty database the file stops with SQLSTATE 55000 saying what must run first (it must not half-run),
// and on a database at 0019 it applies. The second half is the control for the first.
func TestMigrate_0020NeedsTheEarlierMigrationsAndSaysSo(t *testing.T) {
	files := mustLoad(t, testpg.MigrationsDir())
	var sql string
	for _, f := range files {
		if f.Version == "0020" {
			sql = f.SQL
		}
	}
	if sql == "" {
		t.Fatal("there is no migration 0020 in the directory")
	}
	_, err := testConn(t, testpg.Empty(t)).Exec(context.Background(), sql)
	if sqlState(err) != "55000" || !strings.Contains(fmt.Sprint(err), "must run first") {
		t.Errorf("0020 on an empty database must fail with SQLSTATE 55000 saying what must run first, got %v", err)
	}
	if _, err := testConn(t, testpg.Scratch(t, 19)).Exec(context.Background(), sql); err != nil {
		t.Errorf("CONTROL: 0020 on a database at 0019 must apply: %v", err)
	}
}
