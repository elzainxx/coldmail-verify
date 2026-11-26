package api

// The EXIT TEST of owner ruling C2 (ADR-0023), written once and run over BOTH stores: a job large enough to outlast the drainer's pace is cancelled while it
// runs, over HTTP, and the probes are counted AT A REAL SMTP LISTENER (a TCP server this file owns, which counts RCPT TO per recipient on arrival):
// none starts after the cancel committed, the probes in flight finish and settle, the totals add up (submitted = settled + cancelled), a second cancel is
// a no-op, another caller's cancel is a 404, and the SAME job not cancelled ends with every item settled and every recipient probed exactly once.
//
//   - TestCancel_ARunningJobStopsProbingAtTheSMTPFixture_InMemory runs it over the in-memory store (everywhere, with no database);
//   - TestPGCancel_ARunningJobStopsProbingAtTheSMTPFixture (cancel_pg_test.go) runs it over REAL Postgres, which is the real-infrastructure run.
//
// WHAT THE FIXTURE TEST DOES AND DOES NOT PROVE. Everything the ruling asks to be shown about CANCELLING is real in it: the HTTP handler, the store and
// its SQL, the queue, the drainer and its gate. What is stood in is only the step the drainer calls to check one address: the production step is the
// orchestrator talking to a verifier NODE (a Ruby truemail server, which this module's Go CI does not start), so here that step is a client that speaks
// real SMTP over a real TCP socket to the counting listener and then returns a settled verdict. The module's own socket-level harness for the node
// (verifier-node/truemail-rack/test/p2, Ruby, smtp_mock) runs out of band and not in CI; running the cancel through the node needs that image in CI,
// which is not built here (Docs/api-contract.md "Cancelling a job", "What is proved where").

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/orchestrator"
	"github.com/coldmail-verify/control-plane/internal/policy"
	"github.com/coldmail-verify/control-plane/internal/queue"
	"github.com/coldmail-verify/control-plane/internal/store"
)

// smtpFixture is a TCP server speaking just enough SMTP (greeting, EHLO/HELO, MAIL FROM, RCPT TO, QUIT) to be probed, that COUNTS every RCPT TO per
// recipient on ARRIVAL, before it answers (the answer is held back by delay, which is the "pace" of a node). It is the Go counterpart of the counting
// listener of the node harness (test/p2/socket_proof.rb rows 9-11): zero is an observation, not an inference, because the same listener sees the probes of
// the control job.
type smtpFixture struct {
	ln    net.Listener
	delay time.Duration

	mu     sync.Mutex
	counts map[string]int
	total  int
	conns  []net.Conn
	wg     sync.WaitGroup
}

func newSMTPFixture(t *testing.T, delay time.Duration) *smtpFixture {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &smtpFixture{ln: ln, delay: delay, counts: map[string]int{}}
	f.wg.Add(1)
	go f.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		f.mu.Lock()
		for _, c := range f.conns {
			_ = c.Close()
		}
		f.mu.Unlock()
		f.wg.Wait()
	})
	return f
}

func (f *smtpFixture) serve() {
	defer f.wg.Done()
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.conns = append(f.conns, c)
		f.mu.Unlock()
		f.wg.Add(1)
		go f.handle(c)
	}
}

func (f *smtpFixture) handle(c net.Conn) {
	defer f.wg.Done()
	defer c.Close()
	br := bufio.NewReader(c)
	say := func(s string) bool { _, err := fmt.Fprintf(c, "%s\r\n", s); return err == nil }
	if !say("220 fixture ESMTP") {
		return
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
			if !say("250 fixture") {
				return
			}
		case strings.HasPrefix(cmd, "MAIL FROM"):
			if !say("250 2.1.0 OK") {
				return
			}
		case strings.HasPrefix(cmd, "RCPT TO"):
			rcpt := ""
			if i, j := strings.Index(line, "<"), strings.Index(line, ">"); i >= 0 && j > i {
				rcpt = strings.ToLower(line[i+1 : j])
			}
			f.mu.Lock()
			f.counts[rcpt]++
			f.total++
			f.mu.Unlock()
			time.Sleep(f.delay) // the pace of a node: the answer is late, the probe is already counted
			if !say("250 2.1.5 OK") {
				return
			}
		case strings.HasPrefix(cmd, "QUIT"):
			say("221 bye")
			return
		default:
			if !say("502 5.5.2 not implemented") {
				return
			}
		}
	}
}

func (f *smtpFixture) addr() string { return f.ln.Addr().String() }
func (f *smtpFixture) totalCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.total
}
func (f *smtpFixture) snapshot() (map[string]int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.counts))
	for k, v := range f.counts {
		out[k] = v
	}
	return out, f.total
}

// smtpProbeComputer is the drainer's check-one-address step for this test: it opens a real SMTP session to the fixture, probes the address with RCPT TO,
// quits, and returns a settled verdict (as pgSettleComputer does). It records a probe that failed to talk, so the test can say so instead of timing out.
type smtpProbeComputer struct {
	pgSettleComputer
	fixtureAddr string
	mu          sync.Mutex
	errs        []string
}

func (c *smtpProbeComputer) ComputeForQueue(ctx context.Context, raw string, def *policy.Definition, jobID string) (orchestrator.QueueOutcome, error) {
	if err := c.probe(raw); err != nil {
		c.mu.Lock()
		c.errs = append(c.errs, fmt.Sprintf("%s: %v", raw, err))
		c.mu.Unlock()
		return orchestrator.QueueOutcome{}, err
	}
	return c.pgSettleComputer.ComputeForQueue(ctx, raw, def, jobID)
}

func (c *smtpProbeComputer) probe(rcpt string) error {
	conn, err := net.DialTimeout("tcp", c.fixtureAddr, 5*time.Second)
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	cl, err := smtp.NewClient(conn, "fixture")
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer cl.Close()
	if err := cl.Hello("verifier.test"); err != nil {
		return err
	}
	if err := cl.Mail("probe@verifier.test"); err != nil {
		return err
	}
	if err := cl.Rcpt(rcpt); err != nil {
		return err
	}
	return cl.Quit()
}

func (c *smtpProbeComputer) failures() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.errs...)
}

// waitFor polls cond every few milliseconds until it holds or the timeout passes.
func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// runFixtureCancelScenario is the whole exit test over a wired server (srv), its store (st) and the cipher its enqueuer sealed under. keyA is the owner's
// bearer key and keyB another caller's; tag makes the recipients unique to this run. now is the clock the drainer shares with the enqueuer (the in-memory
// store compares leases against it; Postgres against the database's own).
func runFixtureCancelScenario(t *testing.T, srv *Server, st store.Store, cipher *queue.AddrCipher, keyA, keyB, tag string, now func() time.Time) {
	t.Helper()
	const probeDelay = 120 * time.Millisecond
	const idlePoll = 20 * time.Millisecond
	fix := newSMTPFixture(t, probeDelay)
	comp := &smtpProbeComputer{pgSettleComputer: pgSettleComputer{now: now()}, fixtureAddr: fix.addr()}
	dr, err := queue.NewDrainer(queue.Deps{
		Store: st, Compute: comp, Policy: fixedPolicy{}, Cipher: cipher,
		Backoff:  queue.Backoff{Base: time.Minute, Factor: 2, Cap: time.Hour, RateWait: time.Second},
		Now:      now,
		WorkerID: "cancel-fixture-drainer", LeaseTTL: time.Minute, MaxSMTPDeadline: 10 * time.Second,
		MaxAttempts: 3, MaxRetryAge: time.Hour, BatchSize: 5, IdlePoll: idlePoll, ReclaimEvery: time.Hour,
	})
	if err != nil {
		t.Fatalf("drainer: %v", err)
	}
	runCtx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { dr.Run(runCtx); close(done) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the drainer did not stop")
		}
	})

	// A job large enough to outlast the drainer's pace: 40 distinct recipients, ~120 ms each (about 5 s of work).
	const total = 40
	addr := func(prefix string, i int) string {
		return fmt.Sprintf("%s%02d-%s@acmecorp.com", prefix, i, strings.NewReplacer(".", "", "-", "").Replace(tag))
	}
	var items []string
	for i := 0; i < total; i++ {
		items = append(items, fmt.Sprintf(`{"item_id":"row-%d","address":%q}`, i, addr("u", i)))
	}
	acc := mustAccept(t, postBulkAs(t, srv, keyA, `{"caller_ref":"platform-cancel-fixture","items":[`+strings.Join(items, ",")+`]}`))
	jobID := acc["job_id"].(string)

	// Let it run: the cancel arrives WHILE probes are happening.
	waitFor(t, "6 probes to reach the fixture", 60*time.Second, func() bool { return fix.totalCount() >= 6 })
	body := mustCancel(t, srv, keyA, jobID, "cancelled")
	before := fix.totalCount() // after the cancel returned: the commit is behind us
	if p := arithmeticProblems(body); len(p) != 0 {
		t.Errorf("the cancel's own answer breaks the arithmetic: %v", p)
	}
	if tot := totalsOfBody(t, body); tot["cancelled"] < 10 {
		t.Errorf("only %d row(s) cancelled while the job was running: the job did not outlast the drainer's pace (%v)", tot["cancelled"], tot)
	}

	// The in-flight probe finishes and settles; the job completes. Then watch the fixture for far longer than a queue poll interval.
	waitFor(t, "the cancelled job to complete", 30*time.Second, func() bool {
		s, _ := statusOf(t, srv, keyA, jobID)
		return s["complete"] == true
	})
	after := fix.totalCount()
	if after-before > 1 {
		t.Errorf("%d probe(s) reached the fixture AFTER the cancel returned (%d -> %d): at most the one whose gate preceded the commit may", after-before, before, after)
	}
	time.Sleep(10*idlePoll + 2*probeDelay) // 440 ms: 22 queue polls and 3 probe durations with the job final
	counts, final := fix.snapshot()
	if final != after {
		t.Errorf("the fixture's count moved from %d to %d after the job was complete: a probe started after the cancel", after, final)
	}
	if f := comp.failures(); len(f) != 0 {
		t.Fatalf("probes that failed to talk to the fixture: %v", f)
	}

	// Every recipient at most once; the probed recipients are exactly the rows that settled, and the rest are cancelled.
	for rcpt, n := range counts {
		if n != 1 {
			t.Errorf("%s was probed %d times, want exactly once", rcpt, n)
		}
	}
	st1, tot := statusOf(t, srv, keyA, jobID)
	if p := arithmeticProblems(st1); len(p) != 0 {
		t.Errorf("after: %v", p)
	}
	if tot["submitted"] != total || tot["submitted"] != tot["settled"]+tot["cancelled"] || tot["pending"] != 0 || st1["complete"] != true {
		t.Fatalf("totals %v complete=%v: submitted must equal settled + cancelled, nothing pending", tot, st1["complete"])
	}
	if tot["settled"] != len(counts) || tot["settled"] < 6 || tot["cancelled"] == 0 {
		t.Errorf("settled %d / probed %d recipient(s) / cancelled %d: every probe that began settled, and the rest were cancelled", tot["settled"], len(counts), tot["cancelled"])
	}
	rows := walkResults(t, srv, keyA, jobID, 7)
	if len(rows) != total {
		t.Fatalf("the listing holds %d row(s), want %d", len(rows), total)
	}
	for i, r := range rows {
		probed := counts[strings.ToLower(addr("u", i))] == 1
		switch {
		case ordinalOf(t, r) != i:
			t.Errorf("element %d has ordinal %v", i, r["ordinal"])
		case probed && r["status"] != "valid":
			t.Errorf("row %d was probed at the fixture but its result is %v, want its settled verdict", i, r["status"])
		case !probed && (r["status"] != "cancelled" || r["reason"] != "cancelled_by_caller"):
			t.Errorf("row %d was never probed but its result is %v/%v, want cancelled/cancelled_by_caller", i, r["status"], r["reason"])
		}
	}

	// A second cancel is a no-op: the same state, and the fixture sees nothing.
	repeat := mustCancel(t, srv, keyA, jobID, "already_cancelled")
	delete(repeat, "cancel_outcome")
	if string(mustJSON(t, repeat)) != string(mustJSON(t, st1)) {
		t.Errorf("a repeated cancel changed the state:\nbefore: %s\nrepeat: %s", mustJSON(t, st1), mustJSON(t, repeat))
	}
	// Another caller's cancel is a 404, identical to the one for an absent job, and does nothing.
	foreign := cancelAs(t, srv, keyB, jobID)
	absent := cancelAs(t, srv, keyB, "019fd000-0000-7000-8000-0000000000aa")
	requireEnvelope(t, foreign, codeNotFound, http.StatusNotFound)
	if string(normalizeErrRequestID(t, foreign.Body.Bytes())) != string(normalizeErrRequestID(t, absent.Body.Bytes())) {
		t.Errorf("another caller's job must look exactly like an absent one:\nforeign: %s\nabsent : %s", foreign.Body.String(), absent.Body.String())
	}
	if _, finalAgain := fix.snapshot(); finalAgain != final {
		t.Errorf("the repeat and the foreign cancel moved the fixture's count: %d -> %d", final, finalAgain)
	}

	// PAIRED CONTROL: the same kind of job, NOT cancelled, ends with every item settled and every recipient probed exactly once.
	const ctlTotal = 12
	var ctlItems []string
	for i := 0; i < ctlTotal; i++ {
		ctlItems = append(ctlItems, fmt.Sprintf(`{"item_id":"c-%d","address":%q}`, i, addr("c", i)))
	}
	ctlAcc := mustAccept(t, postBulkAs(t, srv, keyA, `{"items":[`+strings.Join(ctlItems, ",")+`]}`))
	ctlID := ctlAcc["job_id"].(string)
	waitFor(t, "the control job to complete", 60*time.Second, func() bool {
		s, _ := statusOf(t, srv, keyA, ctlID)
		return s["complete"] == true
	})
	cs, ctlTot := statusOf(t, srv, keyA, ctlID)
	if ctlTot["settled"] != ctlTotal || ctlTot["cancelled"] != 0 || ctlTot["pending"] != 0 || cs["cancel_requested"] != false {
		t.Errorf("control: an uncancelled job must end with every item settled: complete=%v totals=%v", cs["complete"], ctlTot)
	}
	ctlCounts, _ := fix.snapshot()
	for i := 0; i < ctlTotal; i++ {
		if n := ctlCounts[strings.ToLower(addr("c", i))]; n != 1 {
			t.Errorf("control: %s was probed %d times at the fixture, want exactly once (the listener does see probes, so the zero above is an observation)", addr("c", i), n)
		}
	}
	if fix.totalCount() < final+ctlTotal {
		t.Errorf("control: the fixture counted %d probe(s) in all, want at least %d", fix.totalCount(), final+ctlTotal)
	}
}

func TestCancel_ARunningJobStopsProbingAtTheSMTPFixture_InMemory(t *testing.T) {
	srv, _, cipher, st := idsServer(t, nil)
	runFixtureCancelScenario(t, srv, st, cipher, "bulk-key", "bulk-key-b", "mem", func() time.Time { return idsNow })
}
