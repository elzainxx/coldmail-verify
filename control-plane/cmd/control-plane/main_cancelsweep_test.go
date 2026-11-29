package main

// Wiring tests for ADR-0025 (the bounded cancel sweep). The store and api tests prove what the sweep DOES; these prove the control plane actually RUNS it and
// hands it its dial. That is a separate failure mode and the one that matters: delete the single `startCancelSweepMaintenance` line from buildAPI and every
// store test stays green while a cancel that nobody repeats stays half-swept for ever; delete the `SetCancelSweep` line and TM_CANCEL_SWEEP_BUDGET_MS is a
// dial that is read, validated, documented and ignored (the settable-but-ignored footgun this repository has removed before).

import (
	"context"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/hash"
	"github.com/coldmail-verify/control-plane/internal/secrets"
	"github.com/coldmail-verify/control-plane/internal/testpg"
)

type recordingSweeper struct {
	mu      sync.Mutex
	budgets []time.Duration
	first   chan struct{}
	once    sync.Once
}

func newRecordingSweeper() *recordingSweeper { return &recordingSweeper{first: make(chan struct{})} }

func (r *recordingSweeper) SweepCancelledJobs(_ context.Context, budget time.Duration) (int, error) {
	r.mu.Lock()
	r.budgets = append(r.budgets, budget)
	r.mu.Unlock()
	r.once.Do(func() { close(r.first) })
	return 0, nil
}

func (r *recordingSweeper) snapshot() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Duration(nil), r.budgets...)
}

// The loop must pass at STARTUP (not after the first cadence) with the budget taken from config.
func TestStartCancelSweepMaintenance_PassesAtStartupWithTheConfiguredBudget(t *testing.T) {
	for _, ms := range []int{2500, 4100} { // two values: the second is the control that the budget is read, not constant
		cfg := config.Defaults()
		cfg.Dials.CancelSweepBudgetMS = ms
		rec := newRecordingSweeper()
		ctx, cancel := context.WithCancel(context.Background())

		startCancelSweepMaintenance(ctx, cfg, rec)

		select {
		case <-rec.first:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatalf("budget %d ms: no startup pass within 3s", ms)
		}
		cancel()
		if got := rec.snapshot(); len(got) < 1 || got[0] != time.Duration(ms)*time.Millisecond {
			t.Errorf("startup pass used budget %v, want %d ms (read from the config dial)", got, ms)
		}
	}
}

// The dial has a CONSUMER (main hands it to the store, and starts the loop) and a DOC (the manifest, the generated reference, the ADR): pinned at both ends.
func TestCancelSweepDial_HasAConsumerAndADoc(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	if !regexp.MustCompile(`pg\.SetCancelSweep\(cfg\.CancelSweepBudget\(\),`).Match(src) {
		t.Error("buildAPI no longer hands cfg.CancelSweepBudget() to the store (pg.SetCancelSweep): TM_CANCEL_SWEEP_BUDGET_MS has no consumer, and a cancel is bounded by the built-in default whatever the operator sets")
	}
	if !regexp.MustCompile(`startCancelSweepMaintenance\(appCtx, cfg, pg\)`).Match(src) {
		t.Error("buildAPI no longer starts the cancel-sweep maintenance loop: a cancel that nobody repeats stays half-swept")
	}
	for _, doc := range []string{"../../../Docs/config-manifest.md", "../../../Docs/config-reference.md", "../../../Docs/adr/ADR-0025-bounded-cancel-sweep.md"} {
		b, err := os.ReadFile(doc)
		if err != nil {
			t.Fatalf("read %s: %v", doc, err)
		}
		if !strings.Contains(string(b), "TM_CANCEL_SWEEP_BUDGET_MS") {
			t.Errorf("%s does not document TM_CANCEL_SWEEP_BUDGET_MS (regenerate the reference with scripts/gen-config-reference.sh after editing the manifest)", doc)
		}
	}
}

// The real wiring, end to end: buildAPI against a real (scratch) database must finish the sweep of a cancelled job that still holds unclaimed rows, and must
// leave a job nobody cancelled alone. The same database visibly holds both before buildAPI runs, so neither assertion can pass for the wrong reason.
func TestBuildAPI_StartsCancelSweepMaintenance(t *testing.T) {
	dsn := testpg.Scratch(t, 0)
	ctx := context.Background()

	su, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer su.Close(ctx)
	const owner = "0b0f4f2a-6d3c-4c53-9f3b-1b6a2c9d7e66"
	const cancelledJob, liveJob = "019fd000-0000-7000-8000-00000000c001", "019fd000-0000-7000-8000-00000000c002"
	for job, cancelledAt := range map[string]string{cancelledJob: "now()", liveJob: "NULL"} {
		if _, err := su.Exec(ctx, `INSERT INTO verify.jobs (id, policy_key, policy_version, status, total_count, settled_count, owner_user_id, cancelled_at)
			VALUES ('`+job+`'::uuid, 'cold-email', 1, 'running', 3, 0, '`+owner+`'::uuid, `+cancelledAt+`)`); err != nil {
			t.Fatalf("seed job: %v", err)
		}
		if _, err := su.Exec(ctx, `INSERT INTO verify.work_items
			(id, idempotency_key, job_id, domain, email_hash, policy_key, policy_version, config_fingerprint, status, attempt, not_before, addr_ciphertext)
			SELECT md5('`+job+`:' || g)::uuid, sha256(convert_to('`+job+`:' || g, 'UTF8')), '`+job+`'::uuid, 'wire.test',
			       sha256(convert_to('h`+job+`' || g, 'UTF8')), 'cold-email', 1, 'cfg_sha256:wire', 'ready', 0, now() - interval '1 minute', decode('abcd', 'hex')
			FROM generate_series(1, 3) AS g`); err != nil {
			t.Fatalf("seed work items: %v", err)
		}
	}
	count := func(job, status string) int {
		var n int
		if err := su.QueryRow(ctx, `SELECT count(*)::int FROM verify.work_items WHERE job_id = $1 AND status = $2`, job, status).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}
	if count(cancelledJob, "ready") != 3 || count(liveJob, "ready") != 3 {
		t.Fatalf("precondition: both jobs must hold 3 ready rows (cancelled job %d, live job %d)", count(cancelledJob, "ready"), count(liveJob, "ready"))
	}

	pepper := make([]byte, 32)
	for i := range pepper {
		pepper[i] = byte(i + 1)
	}
	hasher, err := hash.NewHasher(pepper)
	if err != nil {
		t.Fatalf("hasher: %v", err)
	}
	sec, err := secrets.Load(secrets.EnvSource{}, false)
	if err != nil {
		t.Fatalf("secrets: %v", err)
	}
	cfg := config.Defaults()
	cfg.DatabaseURL = dsn

	appCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	_ = buildAPI(appCtx, cfg, sec, hasher)

	deadline := time.Now().Add(20 * time.Second)
	for count(cancelledJob, "cancelled") != 3 {
		if time.Now().After(deadline) {
			t.Fatalf("buildAPI did not start the cancel-sweep maintenance: the cancelled job still holds %d ready row(s) after 20s", count(cancelledJob, "ready"))
		}
		time.Sleep(100 * time.Millisecond)
	}
	var purged int
	if err := su.QueryRow(ctx, `SELECT count(*)::int FROM verify.work_items WHERE job_id = $1 AND addr_ciphertext IS NULL AND locked_by IS NULL`, cancelledJob).Scan(&purged); err != nil || purged != 3 {
		t.Errorf("the swept rows must be purged and unleased: %d of 3 (err %v)", purged, err)
	}
	// CONTROL: the loop touched nothing of the job nobody cancelled, and it has had time to (the other job was swept within the same pass).
	time.Sleep(300 * time.Millisecond)
	if n := count(liveJob, "ready"); n != 3 {
		t.Errorf("the maintenance loop moved rows of a job nobody cancelled: %d of 3 are still ready", n)
	}
}
