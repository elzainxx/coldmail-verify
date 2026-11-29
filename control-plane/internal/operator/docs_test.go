package operator

// docs_test.go — Docs/operator-api.md is held to the code in both directions, the way internal/api's routes_contract_test.go holds Docs/api-contract.md to the callers' routes: a route that
// is served and not documented is a surface nobody reviewed; a documented route that is not served is a promise that 404s. The same for the dial tables (the reloadable flag is the
// one the code has: the console reads that flag, so a drift would offer an edit that the module refuses) and for the error codes and the audit actions.
//
// The judge is a function of text and code, so TestDocsJudge_ControlCanFail can feed it a doc with a row deleted, a row invented and a flag flipped, and see it say so.

import (
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/coldmail-verify/control-plane/internal/config"
	"github.com/coldmail-verify/control-plane/internal/store"
)

const docPath = "../../../Docs/operator-api.md"

func readDoc(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(docPath)
	if err != nil {
		// NOT a skip: a missing document would make every comparison below pass by being empty.
		t.Fatalf("cannot read %s: %v", docPath, err)
	}
	return string(b)
}

var (
	routeRow = regexp.MustCompile("(?m)^\\|\\s*`([A-Z]+)`\\s*\\|\\s*`(/[^`]+)`\\s*\\|")
	dialRow  = regexp.MustCompile("(?m)^\\|\\s*`([a-z][a-z0-9_]*)`\\s*\\|\\s*`([A-Z][A-Z0-9_*]*)`\\s*\\|\\s*(yes|no)\\s*\\|")
	errorRow = regexp.MustCompile("(?m)^\\|\\s*`([a-z_]+)`\\s*\\|\\s*(\\d{3})\\s*\\|")
)

// docRoutes, docDials and docErrors read the three tables of the document (key -> value that the code must agree with).
func docRoutes(doc string) map[string]string {
	out := map[string]string{}
	for _, m := range routeRow.FindAllStringSubmatch(doc, -1) {
		out[m[1]+" "+m[2]] = ""
	}
	return out
}

func docDials(doc string) map[string]string {
	out := map[string]string{}
	for _, m := range dialRow.FindAllStringSubmatch(doc, -1) {
		out[m[1]] = m[2] + "|" + m[3]
	}
	return out
}

func docErrors(doc string) map[string]string {
	out := map[string]string{}
	for _, m := range errorRow.FindAllStringSubmatch(doc, -1) {
		out[m[1]] = m[2]
	}
	return out
}

// diff reports every difference between what the document says and what the code does, in both directions.
func diff(what string, doc, code map[string]string) []string {
	var out []string
	for k, v := range code {
		d, ok := doc[k]
		switch {
		case !ok:
			out = append(out, what+": IN THE CODE BUT NOT DOCUMENTED: "+k)
		case d != v:
			out = append(out, what+": "+k+": the document says "+strconv.Quote(d)+", the code says "+strconv.Quote(v))
		}
	}
	for k := range doc {
		if _, ok := code[k]; !ok {
			out = append(out, what+": DOCUMENTED BUT NOT IN THE CODE: "+k)
		}
	}
	sort.Strings(out)
	return out
}

func codeRoutes(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	f := newFixture(t)
	for _, r := range f.api.Routes() {
		out[r.Pattern] = ""
		if !strings.HasPrefix(r.Pattern[strings.Index(r.Pattern, " ")+1:], Prefix) {
			t.Errorf("%s is not under %s", r.Pattern, Prefix)
		}
	}
	return out
}

func codeDials() map[string]string {
	out := map[string]string{}
	for _, s := range config.AllDials() {
		flag := "no"
		if s.Reloadable {
			flag = "yes"
		}
		out[s.Key] = s.Env + "|" + flag
	}
	return out
}

func codeErrors() map[string]string {
	out := map[string]string{}
	for _, c := range Codes() {
		out[c] = strconv.Itoa(codeStatus[c])
	}
	return out
}

func TestOperatorRoutes_ServedSetMatchesTheDocumentedSet(t *testing.T) {
	doc := docRoutes(readDoc(t))
	if len(doc) == 0 {
		t.Fatalf("%s documents no route: the comparison would pass by being empty on both sides", docPath)
	}
	code := codeRoutes(t)
	for _, p := range diff("routes", doc, code) {
		t.Error(p)
	}
	if len(code) != 13 {
		t.Errorf("the subtree serves %d routes, the contract says 13", len(code))
	}
}

// TestOperatorRoutes_AreNotInTheCallersContract: the callers' contract document does not mention the subtree (it is visibly separate), and the subtree's document says where the callers' is.
func TestOperatorRoutes_AreNotInTheCallersContract(t *testing.T) {
	b, err := os.ReadFile("../../../Docs/api-contract.md")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "`/v1/admin/") {
		t.Error("Docs/api-contract.md lists an operator route: the callers' contract and the operator subtree must stay separate documents")
	}
	if !strings.Contains(readDoc(t), "api-contract.md") {
		t.Error("the operator document must say where the callers' contract is")
	}
}

func TestOperatorDoc_DialTablesMatchTheRegistry(t *testing.T) {
	text := readDoc(t)
	doc := docDials(text)
	if len(doc) < 60 {
		t.Fatalf("only %d dial rows found in %s: the parse is broken", len(doc), docPath)
	}
	for _, p := range diff("dials", doc, codeDials()) {
		t.Error(p)
	}
	reloadable := 0
	for _, s := range config.AllDials() {
		if s.Reloadable {
			reloadable++
		}
	}
	if !strings.Contains(text, "### 6.1 Reloadable ("+strconv.Itoa(reloadable)+")") {
		t.Errorf("the heading of the reloadable table must state the count %d", reloadable)
	}
}

func TestOperatorDoc_ErrorTableAndAuditActionsMatchTheCode(t *testing.T) {
	text := readDoc(t)
	for _, p := range diff("errors", docErrors(text), codeErrors()) {
		t.Error(p)
	}
	for _, a := range store.OperatorActions() {
		if !strings.Contains(text, "`"+string(a)+"`") {
			t.Errorf("audit action %s is not named in the document", a)
		}
	}
	// the words every write and every credential rests on
	for _, w := range []string{"reason", "requested_by", "requested_by_id", "Idempotency-Key", "TM_OPERATOR_KEY_HASHES", "operator_audit", "config_overrides"} {
		if !strings.Contains(text, w) {
			t.Errorf("the document does not mention %q", w)
		}
	}
}

// TestDocsJudge_ControlCanFail: the judge above, fed a document with a route row deleted, a dial row invented, a reloadable flag flipped and an error status changed, names every one. Without
// it the three tests above would pass for a judge that compares nothing.
func TestDocsJudge_ControlCanFail(t *testing.T) {
	text := readDoc(t)
	broken := strings.Replace(text, "| `POST` | `/v1/admin/nodes/{id}/drain` |", "| `POST` | `/v1/admin/nodes/{id}/dr4in` |", 1)
	broken = strings.Replace(broken, "| `queue_drain_batch_size` | `TM_QUEUE_DRAIN_BATCH_SIZE` | yes |", "| `queue_drain_batch_size` | `TM_QUEUE_DRAIN_BATCH_SIZE` | no |", 1)
	broken += "\n| `an_invented_dial` | `TM_AN_INVENTED_DIAL` | yes | nothing |\n"
	broken = strings.Replace(broken, "| `rate_limited` | 429 |", "| `rate_limited` | 418 |", 1)

	routes := strings.Join(diff("routes", docRoutes(broken), codeRoutes(t)), "\n")
	dials := strings.Join(diff("dials", docDials(broken), codeDials()), "\n")
	errs := strings.Join(diff("errors", docErrors(broken), codeErrors()), "\n")
	for _, c := range []struct{ got, want string }{
		{routes, "IN THE CODE BUT NOT DOCUMENTED: POST /v1/admin/nodes/{id}/drain"},
		{routes, "DOCUMENTED BUT NOT IN THE CODE: POST /v1/admin/nodes/{id}/dr4in"},
		{dials, "queue_drain_batch_size: the document says"},
		{dials, "DOCUMENTED BUT NOT IN THE CODE: an_invented_dial"},
		{errs, "rate_limited: the document says \"418\""},
	} {
		if !strings.Contains(c.got, c.want) {
			t.Errorf("the judge did not report %q in:\n%s", c.want, c.got)
		}
	}
	// and the real document is clean (the control of the control)
	if d := diff("routes", docRoutes(text), codeRoutes(t)); len(d) != 0 {
		t.Errorf("the real document has route drift: %v", d)
	}
}
