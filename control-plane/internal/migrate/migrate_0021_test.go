package migrate

// Tests of migration 0021 (the operator API's three tables; ADR-0026) as part of the chain. The chain-level properties "fresh equals upgraded" and "twice is a no-op" for every file, 0021
// included, are TestMigrate_FreshEqualsUpgraded and TestMigrate_TwiceIsANoOp. What is here is what only 0021 needs: it ADDS three tables and changes nothing that exists (no existing
// table, column or privilege moves), the audit table is append-only by privilege AND by two always-on triggers, every new object belongs to verify_owner, and the file refuses to run
// where the tables it builds on do not exist. Each has a paired control that shows the check can fail (it passes a database that is missing the thing).

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/coldmail-verify/control-plane/internal/testpg"
)

func TestMigrate_0021AddsThreeTablesAndChangesNothingElse(t *testing.T) {
	dir := testpg.MigrationsDir()
	files := mustLoad(t, dir)
	dsn := testpg.Scratch(t, 20)
	conn := testConn(t, dsn)

	tables := []string{"operator_audit", "config_overrides", "node_operator_state"}
	for _, tb := range tables {
		if scalar[bool](t, conn, `SELECT to_regclass('verify.`+tb+`') IS NOT NULL`) {
			t.Fatalf("fixture: verify.%s exists before 0021", tb)
		}
	}
	privsOfOlderTables := func() string {
		return scalar[string](t, conn, `SELECT COALESCE(string_agg(c.relname || ':' || a.grantee::text || ':' || a.privilege_type, ',' ORDER BY c.relname, a.grantee, a.privilege_type), '')
		                                  FROM pg_class c CROSS JOIN LATERAL aclexplode(c.relacl) a
		                                 WHERE c.relnamespace = 'verify'::regnamespace AND c.relkind IN ('r','p') AND c.relname NOT IN ('operator_audit','config_overrides','node_operator_state')`)
	}
	columnsOf := func(tb string) string {
		return scalar[string](t, conn, `SELECT COALESCE(string_agg(attname || ':' || format_type(atttypid, atttypmod), ',' ORDER BY attnum), '') FROM pg_attribute WHERE attrelid = 'verify.`+tb+`'::regclass AND attnum > 0 AND NOT attisdropped`)
	}
	privsBefore, nodesBefore, warmupBefore := privsOfOlderTables(), columnsOf("nodes"), columnsOf("node_warmup")
	nodeRowsBefore := scalar[int](t, conn, `SELECT count(*)::int FROM verify.nodes`)

	res := mustUp(t, dsn, dir)
	if want := (Result{Applied: len(files) - 17, Adopted: 17, Total: len(files)}); res != want {
		t.Fatalf("runner reported %+v, want %+v", res, want)
	}
	for _, tb := range tables {
		if !scalar[bool](t, conn, `SELECT to_regclass('verify.`+tb+`') IS NOT NULL`) {
			t.Errorf("verify.%s is missing after 0021", tb)
		}
		if owner := scalar[string](t, conn, `SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = 'verify.`+tb+`'::regclass`); owner != "verify_owner" {
			t.Errorf("verify.%s is owned by %s, want verify_owner", tb, owner)
		}
	}
	if got := privsOfOlderTables(); got != privsBefore {
		t.Errorf("0021 changed a privilege on an older table:\nbefore %s\nafter  %s", privsBefore, got)
	}
	if columnsOf("nodes") != nodesBefore || columnsOf("node_warmup") != warmupBefore {
		t.Error("0021 changed the columns of nodes or node_warmup (the drain flag is the existing nodes.enabled)")
	}
	if got := scalar[int](t, conn, `SELECT count(*)::int FROM verify.nodes`); got != nodeRowsBefore {
		t.Errorf("0021 changed the nodes row count: %d -> %d", nodeRowsBefore, got)
	}

	// Privileges of the new tables, exactly.
	priv := func(role, table string) string {
		return scalar[string](t, conn, `SELECT COALESCE(string_agg(p, ',' ORDER BY p), '') FROM unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE','TRUNCATE']) p
		                                 WHERE has_table_privilege($1::name, 'verify.'||$2::text, p)`, role, table)
	}
	for _, c := range []struct{ role, table, want string }{
		{"verify_app", "operator_audit", "INSERT,SELECT"},
		{"verify_admin", "operator_audit", "INSERT,SELECT"},
		{"verify_app", "config_overrides", "DELETE,INSERT,SELECT,UPDATE"},
		{"verify_app", "node_operator_state", "INSERT,SELECT,UPDATE"},
	} {
		if got := priv(c.role, c.table); got != c.want {
			t.Errorf("%s on verify.%s holds %q, want %q", c.role, c.table, got, c.want)
		}
	}
	// The two append-only triggers, always on, owned by the schema owner's function.
	if n := scalar[int](t, conn, `SELECT count(*)::int FROM pg_trigger WHERE tgrelid = 'verify.operator_audit'::regclass AND NOT tgisinternal AND tgenabled = 'A'`); n != 2 {
		t.Errorf("verify.operator_audit carries %d always-on triggers, want 2", n)
	}
	if owner := scalar[string](t, conn, `SELECT pg_get_userbyid(proowner) FROM pg_proc WHERE oid = 'verify.operator_audit_append_only()'::regprocedure`); owner != "verify_owner" {
		t.Errorf("the trigger function is owned by %s, want verify_owner", owner)
	}
	if scalar[bool](t, conn, `SELECT has_function_privilege('public', 'verify.operator_audit_append_only()', 'EXECUTE')`) {
		t.Error("PUBLIC can execute the trigger function")
	}

	// Replaying 0021 (the old psql loop does) changes nothing.
	before := fingerprintOf(t, dsn)
	testpg.Apply(t, dsn, 21)
	testpg.Apply(t, dsn, 21)
	requireSameCatalog(t, "after 0021 once", "after 0021 three times", before, fingerprintOf(t, dsn))
}

// TestMigrate_0021NeedsTheEarlierMigrationsAndSaysSo: on an empty database the file stops with SQLSTATE 55000 saying what must run first; on a database at 0020 it applies (the control).
func TestMigrate_0021NeedsTheEarlierMigrationsAndSaysSo(t *testing.T) {
	files := mustLoad(t, testpg.MigrationsDir())
	var sql string
	for _, f := range files {
		if f.Version == "0021" {
			sql = f.SQL
		}
	}
	if sql == "" {
		t.Fatal("there is no migration 0021 in the directory")
	}
	_, err := testConn(t, testpg.Empty(t)).Exec(context.Background(), sql)
	if sqlState(err) != "55000" || !strings.Contains(fmt.Sprint(err), "must run first") {
		t.Errorf("0021 on an empty database must fail with SQLSTATE 55000 saying what must run first, got %v", err)
	}
	if _, err := testConn(t, testpg.Scratch(t, 20)).Exec(context.Background(), sql); err != nil {
		t.Errorf("CONTROL: 0021 on a database at 0020 must apply: %v", err)
	}
}
