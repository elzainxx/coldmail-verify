package api

// Cancelling a bulk job against REAL Postgres (owner ruling C2; migration 0020; ADR-0023). All of it runs in throwaway databases (testpg.Scratch) and SKIPS
// honestly without TM_TEST_DATABASE_URL, like every PG-gated test here (CI sets it, and the test-execution gate fails any skip there).
//
//   - the store-level suite of cancel_test.go, the SAME assertions the in-memory store meets;
//   - the RACES, which only a real database has: a claim racing the cancel never leases an item after the cancel committed; a requeue or a lease reclaim
//     racing the cancel never leaves an item of a cancelled job as work, in whichever order they interleave (the protocol of store/postgres_cancel.go,
//     held over many rounds with a paired control that shows the same race on an UNcancelled job does leave work);
//   - the EXIT TEST of the ruling: a job large enough to outlast the drainer's pace is cancelled while it runs, over HTTP, and the probes are counted AT A
//     REAL SMTP LISTENER (a TCP server the test owns, which counts RCPT TO per recipient): none starts after the cancel committed, the probes in flight
//     finish and settle, the totals add up, a second cancel is a no-op, another caller's cancel is a 404, and the same job NOT cancelled ends with
//     every item settled.
//
// WHAT THE FIXTURE TEST DOES AND DOES NOT PROVE. Everything the ruling asks to be shown about CANCELLING is real in it: the HTTP handler, the Postgres store
// and its SQL, the queue, the drainer and its gate. What is stood in is only the step the drainer calls to check one address: the production step is the
// orchestrator talking to a verifier NODE (a Ruby truemail server, which this module's Go CI does not start), so here that step is a client that speaks
// real SMTP over a real TCP socket to the counting listener and then returns a settled verdict. The module's own socket-level harness for the node
// (verifier-node/truemail-rack/test/p2, Ruby, smtp_mock) runs out of band and not in CI; running the cancel through the node needs that image in CI,
// which is not built here (Docs/api-contract.md "Cancelling a job", "What is proved where").

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/queue"
	"github.com/coldmail-verify/control-plane/internal/store"
	"github.com/coldmail-verify/control-plane/internal/testpg"
)

// pgCancelEnv builds the suite's environment over a fresh scratch database: the real PG store (as the migrating superuser: the grants as verify_app are
// proved by store.TestRuntimeAsVerifyApp/cancel_job_lifecycle) and the real enqueuer.
func pgCancelEnv(t *testing.T) cancelEnv {
	t.Helper()
	dsn := testpg.Scratch(t, 0)
	pg, err := store.OpenPG(context.Background(), dsn)
	if err != nil {
		t.Fatalf("OpenPG(scratch): %v", err)
	}
	t.Cleanup(pg.Close)
	now := func() time.Time { return time.Now().UTC() }
	cipher, err := queue.NewAddrCipher(key32(5))
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	enq := &queue.Enqueuer{Store: pg, Hasher: mustHasher(t), Cipher: cipher, ConfigFingerprint: "cfg-suite", Now: now}
	return cancelEnv{st: pg, enq: enq, cipher: cipher, owner: "0b0f4f2a-6d3c-4c53-9f3b-1b6a2c9d7e33", now: now,
		bound: func(n int) { pg.SetCancelSweep(0, n) }} // no time budget: exactly one chunk of n rows per call
}

func TestPGCancel_StoreSuite(t *testing.T) { cancelStoreSuite(t, pgCancelEnv) }

// A claim that begins AFTER the cancel returned never leases an item of the job, however many claimers race the cancel; every item is either leased
// before the cancel committed (then it stays in flight) or cancelled, and the two add up to the whole job. PAIRED CONTROL: the same claimers over a job
// nobody cancels lease every item, so "leased nothing" above is the cancel's doing.
func TestPGCancel_AClaimNeverLeasesAfterTheCancelCommitted(t *testing.T) {
	e := pgCancelEnv(t)
	ctx := context.Background()
	const n = 1500 // large enough that the claimers cannot lease it all before the cancel lands
	jobID := e.submit(t, n)

	var committed atomic.Bool
	var leasedBefore, violations atomic.Int64
	errc := make(chan error, 8)
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for {
				after := committed.Load() // read BEFORE the claim statement starts: if true, the cancel had committed before this claim began
				got, err := e.st.DequeueReady(ctx, fmt.Sprintf("claimer-%d", w), 3, time.Now())
				if err != nil {
					errc <- err
					return
				}
				for _, it := range got {
					if it.JobID != jobID {
						continue
					}
					if after {
						violations.Add(1)
					} else {
						leasedBefore.Add(1)
					}
				}
				if len(got) == 0 && after {
					return // nothing left to hand out, and the cancel is behind us
				}
			}
		}(w)
	}
	deadline := time.Now().Add(60 * time.Second)
	for leasedBefore.Load() < 30 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if leasedBefore.Load() < 30 {
		t.Fatalf("fixture: the claimers leased only %d item(s) in 60s", leasedBefore.Load())
	}
	if got := e.cancel(t, jobID); got != "cancelled" {
		t.Fatalf("cancel outcome %s", got)
	}
	committed.Store(true)
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Fatalf("a claimer failed: %v", err)
	}

	if v := violations.Load(); v != 0 {
		t.Fatalf("%d item(s) were LEASED by a claim that began after the cancel committed", v)
	}
	tot := e.totals(t, jobID)
	if tot.Submitted != n || tot.Cancelled+tot.Pending != n || int64(tot.Pending) != leasedBefore.Load() || tot.Cancelled == 0 {
		t.Fatalf("totals %+v with %d leased before the commit: every item is leased (still in flight: pending) or cancelled, and some were still unclaimed at the cancel", tot, leasedBefore.Load())
	}
	if tot.Settled != 0 {
		t.Errorf("settled = %d: nothing was settled in this test", tot.Settled)
	}

	// PAIRED CONTROL: the same racing claimers over a job that is never cancelled lease every one of its items.
	ctl := e.submit(t, 90)
	var leased atomic.Int64
	var wg2 sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg2.Add(1)
		go func(w int) {
			defer wg2.Done()
			for {
				got, err := e.st.DequeueReady(ctx, fmt.Sprintf("ctl-%d", w), 3, time.Now())
				if err != nil || len(got) == 0 {
					return
				}
				for _, it := range got {
					if it.JobID == ctl {
						leased.Add(1)
					}
				}
			}
		}(w)
	}
	wg2.Wait()
	if leased.Load() != 90 {
		t.Errorf("control: the claimers leased %d of the uncancelled job's 90 items", leased.Load())
	}
}

// A requeue (a retry: a new probe waiting to happen) or a lease reclaim that overlaps the cancel never leaves an item of the cancelled job as work: whichever
// order they interleave in, the item ends `cancelled`, the job is complete, and nothing is left to claim. Many rounds, alternating the two transitions, so both
// interleavings occur; a deadlock or a lost update would surface as an error or a wrong end state. PAIRED CONTROL: the same transition WITHOUT the cancel
// leaves the item as work (waiting_retry / ready), so the end state above is the cancel's doing.
func TestPGCancel_ARequeueOrAReclaimRacingTheCancelNeverLeavesWork(t *testing.T) {
	e := pgCancelEnv(t)
	ctx := context.Background()
	due := time.Now().Add(-time.Minute)
	const rounds = 80
	for r := 0; r < rounds; r++ {
		mode := []string{"requeue", "reclaim"}[r%2]
		jobID := e.submit(t, 1)
		leased, err := e.st.DequeueReady(ctx, "racer", 50, time.Now())
		if err != nil {
			t.Fatalf("round %d: lease: %v", r, err)
		}
		var itemID string
		for _, it := range leased {
			if it.JobID == jobID {
				itemID = it.ID
			}
		}
		if itemID == "" {
			t.Fatalf("round %d: the item was not leased", r)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var cancelErr, moveErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _, cancelErr = e.st.CancelJob(ctx, jobID, e.owner)
		}()
		go func() {
			defer wg.Done()
			<-start
			if mode == "requeue" {
				moveErr = e.st.RequeueWorkItem(ctx, itemID, "racer", due, "greylisted", true, store.WorkItemAttemptRow{})
			} else {
				_, moveErr = e.st.ReclaimExpiredLeases(ctx, time.Minute, time.Now().Add(time.Hour))
			}
		}()
		close(start)
		wg.Wait()
		if cancelErr != nil || moveErr != nil {
			t.Fatalf("round %d (%s): cancel err=%v, %s err=%v (a deadlock or a lock failure shows here)", r, mode, cancelErr, mode, moveErr)
		}
		if w := e.item(t, itemID); w.Status != "cancelled" || len(w.AddrCiphertext) != 0 {
			t.Fatalf("round %d (%s): the item ended %s (ciphertext %d bytes), want cancelled and purged: work was left behind by an overlap of the cancel and a %s", r, mode, w.Status, len(w.AddrCiphertext), mode)
		}
		if !e.complete(t, jobID) {
			t.Fatalf("round %d (%s): the job is not complete after both finished", r, mode)
		}
		if got, err := e.st.DequeueReady(ctx, "after", 50, time.Now().Add(2*time.Hour)); err != nil {
			t.Fatalf("round %d: claim: %v", r, err)
		} else {
			for _, it := range got {
				if it.JobID == jobID {
					t.Fatalf("round %d (%s): the claim leased item %s of the cancelled job", r, mode, it.ID)
				}
			}
		}
	}

	// PAIRED CONTROL: without the cancel, the same two transitions leave the item as work.
	ctlJob := e.submit(t, 2)
	leased, err := e.st.DequeueReady(ctx, "racer", 50, time.Now())
	if err != nil {
		t.Fatalf("control lease: %v", err)
	}
	var ids []string
	for _, it := range leased {
		if it.JobID == ctlJob {
			ids = append(ids, it.ID)
		}
	}
	if len(ids) != 2 {
		t.Fatalf("control: leased %d of 2", len(ids))
	}
	if err := e.st.RequeueWorkItem(ctx, ids[0], "racer", due, "greylisted", true, store.WorkItemAttemptRow{}); err != nil {
		t.Fatalf("control requeue: %v", err)
	}
	if _, err := e.st.ReclaimExpiredLeases(ctx, time.Minute, time.Now().Add(time.Hour)); err != nil {
		t.Fatalf("control reclaim: %v", err)
	}
	if s0, s1 := e.item(t, ids[0]).Status, e.item(t, ids[1]).Status; s0 != "waiting_retry" || s1 != "ready" {
		t.Errorf("control: without a cancel the requeue and the reclaim must leave work behind, got %s / %s", s0, s1)
	}
}

// ── the exit test over REAL Postgres: the probes counted at a real SMTP listener (cancel_fixture_test.go) ─────────────────────

func TestPGCancel_ARunningJobStopsProbingAtTheSMTPFixture(t *testing.T) {
	dsn := testpg.Scratch(t, 0)
	pg, err := store.OpenPG(context.Background(), dsn)
	if err != nil {
		t.Fatalf("OpenPG(scratch): %v", err)
	}
	t.Cleanup(pg.Close)
	now := time.Now().UTC()
	tag := now.Format("150405.000000000")
	const userA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const userB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	keyA, keyB := "cx-a-"+tag, "cx-b-"+tag
	seedTenantKey(t, pg, keyA, "caller_cx_a_"+tag, userA)
	seedTenantKey(t, pg, keyB, "caller_cx_b_"+tag, userB)
	srv, cipher := tenancyServer(t, pg, now)
	runFixtureCancelScenario(t, srv, pg, cipher, keyA, keyB, tag, func() time.Time { return time.Now().UTC() })
}
