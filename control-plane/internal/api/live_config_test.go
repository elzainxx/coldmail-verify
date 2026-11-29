package api

// live_config_test.go — the front door reads the dials the operator API can change (ADR-0026) through ONE accessor, per request. The rung is moved on the server's live holder while it
// serves, and the very next request obeys; clearing the override gives the environment's value back. Each refusal is paired with the same request at the other rung.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coldmail-verify/control-plane/internal/config"
)

func applyLive(t *testing.T, srv *Server, over map[string]string) {
	t.Helper()
	m := map[string]json.RawMessage{}
	for k, v := range over {
		m[k] = json.RawMessage(v)
	}
	if verr := srv.Live().Apply(m, ""); verr != nil {
		t.Fatalf("apply %v: %v", over, verr)
	}
}

// TestLiveRung_TheFrontDoorObeysTheNextRequest walks serving -> accept_and_defer -> reject -> serving on ONE running server.
func TestLiveRung_TheFrontDoorObeysTheNextRequest(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	srv, _, _ := deferServer(t, now, config.FrontDoorServing)
	const verifyBody = `{"email":"jane.doe@acmecorp.com"}`
	const bulkBody = `{"addresses":["a@acmecorp.com","b@acmecorp.com"]}`

	// serving (CONTROL for everything below).
	if rec := do(t, srv, http.MethodPost, "/v1/verify", verifyBody); rec.Code == http.StatusServiceUnavailable {
		t.Fatalf("control: sync verify at serving must not be 503: %s", rec.Body.String())
	}
	rec := do(t, srv, http.MethodPost, "/v1/verify/bulk", bulkBody)
	if rec.Code != http.StatusAccepted || bodyOf(t, rec)["processing_paused"] != false {
		t.Fatalf("control: bulk at serving is accepted and not paused: %d %s", rec.Code, rec.Body.String())
	}

	// accept_and_defer, set on the live holder: the sync surface refuses at once, the bulk surface still accepts and now says it is paused.
	applyLive(t, srv, map[string]string{"frontdoor_mode": `"accept_and_defer"`})
	if rec := do(t, srv, http.MethodPost, "/v1/verify", verifyBody); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("after the live pause the sync surface must refuse: %d", rec.Code)
	}
	rec = do(t, srv, http.MethodPost, "/v1/verify/bulk", bulkBody)
	sub := bodyOf(t, rec)
	if rec.Code != http.StatusAccepted || sub["processing_paused"] != true {
		t.Fatalf("after the live pause bulk is still accepted and says it is paused: %d %s", rec.Code, rec.Body.String())
	}
	status := do(t, srv, http.MethodGet, "/v1/jobs/"+sub["job_id"].(string), "")
	if bodyOf(t, status)["processing_paused"] != true {
		t.Fatalf("the job status must disclose the pause too: %s", status.Body.String())
	}
	ready := do(t, srv, http.MethodGet, "/readyz", "")
	if cfg, _ := bodyOf(t, ready)["config"].(string); !strings.Contains(cfg, "frontdoor=accept_and_defer") {
		t.Fatalf("/readyz must show the live rung (the runbook greps it): %s", cfg)
	}

	// reject: nothing is accepted.
	applyLive(t, srv, map[string]string{"frontdoor_mode": `"reject"`})
	if rec := do(t, srv, http.MethodPost, "/v1/verify/bulk", bulkBody); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("at the live reject rung bulk must be refused: %d", rec.Code)
	}

	// cleared: the environment's serving is back for both surfaces.
	applyLive(t, srv, map[string]string{})
	if rec := do(t, srv, http.MethodPost, "/v1/verify/bulk", bulkBody); rec.Code != http.StatusAccepted || bodyOf(t, rec)["processing_paused"] != false {
		t.Fatalf("after the clear bulk is served again, not paused: %d %s", rec.Code, rec.Body.String())
	}
}

// TestLiveBulkCap_IsReadPerRequest: queue_bulk_max_addresses overrides the cap given at start; the built-in cap applies when neither is set.
func TestLiveBulkCap_IsReadPerRequest(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	srv, _, _ := deferServer(t, now, config.FrontDoorServing)
	const two = `{"addresses":["a@acmecorp.com","b@acmecorp.com"]}`
	if rec := do(t, srv, http.MethodPost, "/v1/verify/bulk", two); rec.Code != http.StatusAccepted {
		t.Fatalf("control: two rows under the built-in cap: %d", rec.Code)
	}
	applyLive(t, srv, map[string]string{"queue_bulk_max_addresses": `1`})
	if rec := do(t, srv, http.MethodPost, "/v1/verify/bulk", two); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("with the live cap at 1 two rows must be 413: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, srv, http.MethodPost, "/v1/verify/bulk", `{"addresses":["a@acmecorp.com"]}`); rec.Code != http.StatusAccepted {
		t.Fatalf("control: one row fits the live cap of 1: %d", rec.Code)
	}
	applyLive(t, srv, map[string]string{})
	if rec := do(t, srv, http.MethodPost, "/v1/verify/bulk", two); rec.Code != http.StatusAccepted {
		t.Fatalf("after the clear two rows fit again: %d", rec.Code)
	}
}

// TestAPI_ReadsConfigOnlyThroughTheAccessor is the structural half: no non-test file of this package reads the Config the server was built with except the accessor itself (api_live.go)
// and the constructor. A reader that took `s.cfg` directly would keep a value that an override could never reach.
func TestAPI_ReadsConfigOnlyThroughTheAccessor(t *testing.T) {
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	scanned := 0
	re := regexp.MustCompile(`\bs\.cfg\b`)
	for _, f := range files {
		name := f.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		scanned++
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			code, _, _ := strings.Cut(line, "//")
			if !re.MatchString(code) {
				continue
			}
			if name == "api_live.go" {
				continue // the accessor and WithLive/Live fall back to the start-up Config here, and nowhere else
			}
			t.Errorf("%s:%d reads s.cfg directly: use s.config() so a live override reaches it", name, i+1)
		}
	}
	if scanned < 6 {
		t.Fatalf("scanned only %d non-test files: the scan is not looking at the package", scanned)
	}
}

// bodyOf decodes a recorded JSON object answer.
func bodyOf(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("not a JSON object: %v\n%s", err, rec.Body.String())
	}
	return m
}
