package api

// The cancel call's timing line (ADR-0025, "the numbers"): every call that reaches the store writes ONE line with the fields a runner needs to name where a slow
// cancel spent its time, and the line carries counts, durations and the job id only. In memory, so it runs everywhere; over Postgres the same line is read from the
// log of the real-shape test (cancel_realshape_pg_test.go), where the store fills in the numbers a memory store has no way to produce.
//
// PAIRED CONTROLS: a call that never reaches the store (a bad key) writes no line; a job that is not the caller's writes the line with outcome=not_found.

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// captureCancelLog replaces cancelLogf for one test and returns what was written.
func captureCancelLog(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	prev := cancelLogf
	cancelLogf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	t.Cleanup(func() { cancelLogf = prev })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines...)
	}
}

// fieldsOf parses the key=value pairs of a cancel line (the leading words are not pairs).
func fieldsOf(line string) map[string]string {
	out := map[string]string{}
	for _, tok := range strings.Fields(line) {
		if k, v, ok := strings.Cut(tok, "="); ok {
			out[k] = v
		}
	}
	return out
}

var cancelLineFields = []string{
	"job", "outcome", "mark_ms", "sweep_ms", "chunks", "rows", "slowest_chunk_ms", "snapshot_ms", "total_ms", "remaining",
	"budget_ms", "auth_ms", "lock_ms", "workers", "chunk_size", "acquire_wait_ms", "pool", "pool_waits", "pool_wait_ms",
}

func TestCancel_EveryCallWritesOneTimingLine_WithTheFieldsARunnerNeeds(t *testing.T) {
	lines := captureCancelLog(t)
	srv, _, _, _ := idsServer(t, nil)
	jobID := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))["job_id"].(string)

	mustCancel(t, srv, "bulk-key", jobID, "cancelled")
	mustCancel(t, srv, "bulk-key", jobID, "already_cancelled")

	got := lines()
	if len(got) != 2 {
		t.Fatalf("%d line(s) for 2 calls: %q", len(got), got)
	}
	for i, line := range got {
		if !strings.HasPrefix(line, "cancel: job="+jobID+" ") {
			t.Errorf("line %d does not start with the job id: %q", i, line)
		}
		f := fieldsOf(line)
		for _, k := range cancelLineFields {
			if _, ok := f[k]; !ok {
				t.Errorf("line %d lacks %s=: %q", i, k, line)
			}
		}
		// Every value but the job id and the outcome is a number (the pool is two numbers with a slash).
		for k, v := range f {
			if k == "job" || k == "outcome" {
				continue
			}
			if !regexp.MustCompile(`^-?\d+(/\d+)?$`).MatchString(v) {
				t.Errorf("line %d: %s=%q is not a number: %q", i, k, v, line)
			}
		}
	}
	if o := fieldsOf(got[0])["outcome"]; o != "cancelled" {
		t.Errorf("first line outcome = %q, want cancelled", o)
	}
	if o := fieldsOf(got[1])["outcome"]; o != "already_cancelled" {
		t.Errorf("second line outcome = %q, want already_cancelled", o)
	}
	// The answer's own read counted the unswept rows: with an unbounded in-memory sweep that is 0, and the line says so (-1 would mean the read never happened).
	if r := fieldsOf(got[0])["remaining"]; r != "0" {
		t.Errorf("remaining = %s, want 0", r)
	}
}

// What the line must NEVER hold: an address, a key, a caller. The job id is the only identifier, and the line is checked for the things this call touched.
func TestCancel_TheTimingLineCarriesNoAddressNoKeyNoCaller(t *testing.T) {
	lines := captureCancelLog(t)
	srv, _, _, _ := idsServer(t, nil)
	jobID := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))["job_id"].(string)
	mustCancel(t, srv, "bulk-key", jobID, "cancelled")
	line := strings.Join(lines(), "\n")
	for _, secret := range []string{"bulk-key", "acmecorp.com", "@", "caller_a", "Bearer", bulkOwner, "platform-cancel-1"} {
		if strings.Contains(line, secret) {
			t.Errorf("the timing line contains %q: %s", secret, line)
		}
	}
	// CONTROL: the scanner sees what it is looking for.
	if !strings.Contains(line+" bulk-key", "bulk-key") {
		t.Fatal("control: the scan must find a planted key")
	}
}

func TestCancel_NoLineWithoutAStoreCall_AndNotFoundIsNamed(t *testing.T) {
	lines := captureCancelLog(t)
	srv, _, _, _ := idsServer(t, nil)
	jobID := mustAccept(t, postBulkAs(t, srv, "bulk-key", cancelBody()))["job_id"].(string)

	// A bad key, a non-UUID id: the call never reaches the store, so there is nothing to time and no line.
	if rec := cancelAs(t, srv, "not-a-key", jobID); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad key: %d", rec.Code)
	}
	if rec := cancelAs(t, srv, "bulk-key", "not-a-uuid"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad id: %d", rec.Code)
	}
	if got := lines(); len(got) != 0 {
		t.Fatalf("a call that never reached the store wrote %d line(s): %q", len(got), got)
	}
	// CONTROL: someone else's job reaches the store and is NAMED in the line, with the outcome that says it was not theirs.
	if rec := cancelAs(t, srv, "bulk-key-b", jobID); rec.Code != http.StatusNotFound {
		t.Fatalf("foreign job: %d", rec.Code)
	}
	got := lines()
	if len(got) != 1 || fieldsOf(got[0])["outcome"] != "not_found" {
		t.Fatalf("a foreign job's call wrote %q, want one line with outcome=not_found", got)
	}
}
