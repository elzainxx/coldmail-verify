package store

// Migration 0020 (cancelling a bulk job; ADR-0023) against a real Postgres: the work-item status CHECK mirrors the code's list, the CHECKs that mirror the
// VERDICT vocabularies were left alone (a verdict is never `cancelled`, and the database must keep refusing one), and a cancelled item cannot be turned
// back into work by any statement the runtime login can run. Runs in throwaway databases (testpg.Scratch) and SKIPS honestly without
// TM_TEST_DATABASE_URL, like every PG-gated test here.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/testpg"
	"github.com/coldmail-verify/control-plane/internal/vocab"
)

func constraintDef(t *testing.T, dsn, table, name string) string {
	t.Helper()
	su := superConn(t, dsn)
	var def string
	if err := su.QueryRow(context.Background(),
		`SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = $2 AND conrelid = $1::regclass`, table, name).Scan(&def); err != nil {
		t.Fatalf("read %s on %s: %v", name, table, err)
	}
	return def
}

func wordsIn(def string) []string {
	var out []string
	for _, m := range quotedText.FindAllStringSubmatch(def, -1) {
		out = append(out, m[1])
	}
	return out
}

// TestVocabMirror_WorkItemStatuses: verify.work_items.valid_work_item_status (0009, widened by 0020) names exactly vocab.WorkItemStatuses(). The CONTROLS:
// a code list with a word the database lacks is reported, and a database at 0019 (before this migration) really does reject `cancelled`, so the mirror
// above would have been red until 0020.
func TestVocabMirror_WorkItemStatuses(t *testing.T) {
	dsn := testpg.Scratch(t, 0)
	inDB := wordsIn(constraintDef(t, dsn, "verify.work_items", "valid_work_item_status"))
	inCode := vocab.WorkItemStatuses()
	if onlyCode, onlyDB := diff(inCode, inDB); len(onlyCode) != 0 || len(onlyDB) != 0 {
		t.Fatalf("verify.work_items.valid_work_item_status drifted from vocab.WorkItemStatuses(): in the code but REJECTED by the database: %v; in the database but not in the code: %v", onlyCode, onlyDB)
	}
	if onlyCode, _ := diff(append(append([]string(nil), inCode...), "paused"), inDB); len(onlyCode) != 1 || onlyCode[0] != "paused" {
		t.Fatalf("control: a status missing from the CHECK must be reported, got %v", onlyCode)
	}

	before := testpg.Scratch(t, 19)
	if onlyCode, _ := diff(inCode, wordsIn(constraintDef(t, before, "verify.work_items", "valid_work_item_status"))); len(onlyCode) != 1 || onlyCode[0] != "cancelled" {
		t.Fatalf("control: through 0019 the database must reject exactly `cancelled`, got %v", onlyCode)
	}
}

// The CHECKs that mirror the VERDICT vocabularies on the LOG and the cache were NOT widened: `cancelled` is no verdict status and `cancelled_by_caller` no
// verdict reason (internal/vocab/cancel.go), so the append-only log still refuses a row that says either.
func TestMigration0020_TheVerdictChecksStayClosedToCancelled(t *testing.T) {
	dsn := testpg.Scratch(t, 0)
	for _, table := range []string{"verify.verifications", "verify.cache"} {
		if def := constraintDef(t, dsn, table, "valid_status"); strings.Contains(def, "cancelled") {
			t.Errorf("%s.valid_status accepts `cancelled`: %s", table, def)
		}
		if def := constraintDef(t, dsn, table, "valid_reason"); strings.Contains(def, "cancelled") {
			t.Errorf("%s.valid_reason accepts a cancelled reason: %s", table, def)
		}
	}
	// And the database really refuses it (a constraint read from the catalogue is a claim; a refused INSERT is the fact): a LOG row with status `cancelled`.
	now := time.Now().UTC()
	row := rtRow(t, now, "cancel.test", []byte("h-cancel-refusal"))
	row.Status, row.Reason, row.Recommendation = "cancelled", "cancelled_by_caller", "review"
	row.Confidence = 0
	pg, err := OpenPG(context.Background(), dsn)
	if err != nil {
		t.Fatalf("OpenPG: %v", err)
	}
	t.Cleanup(pg.Close)
	if err := pg.AppendVerification(context.Background(), row, nil); err == nil || pgCode(err) != "23514" {
		t.Errorf("a LOG row with status cancelled must be refused with SQLSTATE 23514 (check_violation), got %v", err)
	}
	// CONTROL: the same row with a real verdict status is accepted, so the refusal above is about the status and nothing else.
	row.Status, row.Reason, row.Recommendation = "unknown", "unknown_error", "review"
	if err := pg.AppendVerification(context.Background(), row, nil); err != nil {
		t.Errorf("control: the same row with a real verdict must be accepted: %v", err)
	}
	// And the work-item CHECK itself: it accepts `cancelled` and refuses a word outside its list.
	item := WorkItemRow{ID: mustV7(t, now), IdempotencyKey: []byte("cancel-db-check"), Domain: "cancel.test", EmailHash: []byte("h-cancel-db"), PolicyKey: "cold-email",
		PolicyVersion: 1, ConfigFingerprint: "cfg_sha256:cancel-db", NotBefore: now, AddrCiphertext: []byte("ct")}
	item.Status = "resurrected"
	if _, _, err := pg.EnqueueWorkItem(context.Background(), item); err == nil || pgCode(err) != "23514" {
		t.Errorf("a work item with a status outside the list must be refused with SQLSTATE 23514, got %v", err)
	}
	item.Status = "cancelled"
	if _, _, err := pg.EnqueueWorkItem(context.Background(), item); err != nil {
		t.Errorf("a work item with status cancelled must be accepted after 0020: %v", err)
	}
}
