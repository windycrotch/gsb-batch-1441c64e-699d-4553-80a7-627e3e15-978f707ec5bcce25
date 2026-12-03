package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qbitdevz/qbit-vault/internal/exitcode"
	"github.com/qbitdevz/qbit-vault/internal/prompt/prompttest"
	"github.com/qbitdevz/qbit-vault/internal/refusal"
)

// A project layer is paused when the repository at its root now has another
// origin than the one it was saved for (STORAGE.md § Layers, R-LAYER-06).

const (
	originA = "git@github.com:acme/shop-api.git"
	originB = "https://github.com/other/thing.git"
)

func (w *world) setOrigin(origin string) {
	w.t.Helper()
	cfg := "[core]\n\tbare = false\n"
	if origin != "" {
		cfg += "[remote \"origin\"]\n\turl = " + origin + "\n"
	}
	if err := os.WriteFile(filepath.Join(w.repo, ".git", "config"), []byte(cfg), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// pausedWorld has a project layer (P_KEY) saved for originA, a global A with a
// project grant bound to the repository, and then the repository's origin
// changed to originB.
func pausedWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.setOrigin(originA)
	w.inRepo()
	w.mustRun("TESTSECRET_project\n", "set", "P_KEY", "--project", "--stdin")
	w.approveProjectGrant()
	w.setOrigin(originB)
	return w
}

const pausedMsg = " is paused: this repository's origin remote changed since its project secrets were saved; the user can run 'qbit-vault accept-origin' here if it is the same project"

func TestPausedNameIsGrantRequiredWithItsOwnHint(t *testing.T) {
	w := pausedWorld(t)
	code, m, _ := w.check(w.repo, "P_KEY")
	r, _ := m["refusal"].(map[string]any)
	if code != exitcode.Refusal || r["type"] != "grant_required" || r["message"] != "P_KEY"+pausedMsg ||
		r["retryable"] != false || r["hint"] != refusal.HintPaused {
		t.Fatalf("code=%d refusal=%v", code, r)
	}
	if !strings.Contains(refusal.HintPaused, "accept-origin") || !strings.Contains(refusal.HintPaused, "Do not call secret_request") {
		t.Fatalf("hint=%q", refusal.HintPaused)
	}
	// The CLI says the same, and never falls back to a global value.
	w.mustRun("TESTSECRET_global\n", "set", "P_KEY", "--global", "--stdin")
	code, out, errs := w.run("", "exec", "--secret", "P_KEY", "--", "true")
	if code != exitcode.Refusal || out != "" || errs != "error: P_KEY"+pausedMsg+"\n" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	noFixtures(t, "paused refusal", errs)
}

func TestPausedRootDisablesProjectGrantsOfGlobalRecords(t *testing.T) {
	w := pausedWorld(t)
	if e, _ := w.listed(w.repo, "A"); e["grant"] != nil {
		t.Fatalf("list shows a grant for a paused root: %v", e["grant"])
	}
	code, m := w.execIn(w.repo)
	if code != exitcode.Refusal || refusalType(m) != "grant_required" {
		t.Fatalf("exec while paused: code=%d m=%v", code, m)
	}
	if c, m, _ := w.check(w.repo, "A"); c != exitcode.Refusal || refusalType(m) != "grant_required" {
		t.Fatalf("check while paused: code=%d m=%v", c, m)
	}
	// A global secret outside the repository is not affected by the pause.
	if e, _ := w.listed(w.outside, "A"); e["grant"] != nil {
		t.Fatalf("grant bound to the root applies elsewhere: %v", e["grant"])
	}

	withBackend(t, answers(yes()))
	w.mustRun("", "accept-origin")
	if e, _ := w.listed(w.repo, "A"); e["grant"] == nil {
		t.Fatal("project grant does not apply after accept-origin")
	}
	if code, m := w.execIn(w.repo); code != exitcode.OK {
		t.Fatalf("exec after accept-origin: code=%d m=%v", code, m)
	}
}

func TestPausedWritesFailBeforeAnyValuePrompt(t *testing.T) {
	w := pausedWorld(t)
	before := w.snapshot()
	f := withBackend(t, answers())
	want := "error: NEW_KEY" + pausedMsg + "\n"
	code, out, errs := w.run("", "set", "NEW_KEY", "--project")
	if code != exitcode.Refusal || out != "" || errs != want {
		t.Fatalf("set: code=%d out=%q err=%q", code, out, errs)
	}
	code, _, errs = w.run("TESTSECRET_x\n", "set", "NEW_KEY", "--project", "--stdin")
	if code != exitcode.Refusal || errs != want {
		t.Fatalf("set --stdin: code=%d err=%q", code, errs)
	}
	// request of a name that would be offered the project layer
	code, m, _ := w.broker("request", envelope("request", w.repo, `"name":"NEW_KEY","reason":"`+reqReason+`"`))
	if code != exitcode.Refusal || refusalType(m) != "grant_required" {
		t.Fatalf("request: code=%d m=%v", code, m)
	}
	// manage that edits or moves into the paused layer
	for _, extra := range []string{
		`"action":"edit","name":"P_KEY","layer":"project","changes":{"description":"new"}`,
		`"action":"move","name":"P_KEY","layer":"project","to":"global"`,
		`"action":"replace","name":"P_KEY","layer":"project"`,
		`"action":"revert","name":"P_KEY","layer":"project"`,
	} {
		code, m, _ := w.broker("manage", manageReq(w.repo, extra))
		if code != exitcode.Refusal || refusalType(m) != "grant_required" {
			t.Fatalf("manage %s: code=%d m=%v", extra, code, m)
		}
	}
	if len(f.Calls) != 0 {
		t.Fatalf("a prompt was shown: %+v", f.Calls)
	}
	if w.snapshot() != before {
		t.Fatal("a refused write changed the vault")
	}
}

func TestPausedRequestOfAGlobalNameStillWorks(t *testing.T) {
	w := pausedWorld(t)
	f := withBackend(t, answers(pick(0)))
	code, m, _ := w.broker("request", reqFor(w.repo, ""))
	if code != exitcode.OK || m["ok"] != true || len(f.Calls) != 1 || f.Calls[0].Kind != "choose" {
		t.Fatalf("code=%d m=%v calls=%+v", code, m, f.Calls)
	}
}

func TestPausedRemoveIsAllowed(t *testing.T) {
	w := pausedWorld(t)
	withBackend(t, answers(yes()))
	code, m, _ := w.broker("manage", manageReq(w.repo, `"action":"remove","name":"P_KEY","layer":"project"`))
	if code != exitcode.OK || m["ok"] != true {
		t.Fatalf("code=%d m=%v", code, m)
	}
}

func TestListMarksPausedLayerAndHints(t *testing.T) {
	w := pausedWorld(t)
	code, out, errs := w.run("", "list")
	hint := "hint: project secrets \"shop-api\" are paused: this repository's origin changed; if it is the same project run 'qbit-vault accept-origin'\n"
	if code != exitcode.OK || errs != hint || !strings.Contains(out, "project shop-api (this repository) (paused: repository changed)\n  P_KEY\n") {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	js := w.mustRun("", "--json", "list")
	if !strings.Contains(js, `"name":"P_KEY"`) || !strings.Contains(js, `"paused":true`) || strings.Count(js, `"paused"`) != 1 {
		t.Fatalf("json=%s", js)
	}
	if _, _, errs := w.run("", "--json", "list"); errs != "" {
		t.Fatalf("json mode printed the hint: %q", errs)
	}
	// Broker list output is unchanged.
	_, _, raw := w.broker("list", envelope("list", w.repo, ""))
	if strings.Contains(raw, "\"paused\"") {
		t.Fatalf("broker list mentions the pause: %s", raw)
	}
	noFixtures(t, "list", out+js)

	// Not paused: no marker, no hint.
	withBackend(t, answers(yes()))
	w.mustRun("", "accept-origin")
	code, out, errs = w.run("", "list")
	if code != exitcode.OK || errs != "" || strings.Contains(out, "paused") {
		t.Fatalf("after accept: code=%d out=%q err=%q", code, out, errs)
	}
	if js := w.mustRun("", "--json", "list"); strings.Contains(js, `"paused"`) {
		t.Fatalf("json after accept: %s", js)
	}
}

func TestAcceptOriginStoresTheOriginAndDropsLayerGrants(t *testing.T) {
	asTerminal(t, true)
	w := newWorld(t)
	w.setOrigin(originA)
	w.inRepo()
	w.setSecret("P_KEY", "TESTSECRET_project", "--project")
	w.grantTo(brokerSession, "P_KEY", "session")
	w.setOrigin("")
	f := withBackend(t, answers(yes()))
	code, out, errs := w.run("", "accept-origin")
	if code != exitcode.OK || errs != "" || out != "accepted the new origin for shop-api (1 secret), 1 grant dropped\n" {
		t.Fatalf("code=%d out=%q err=%q", code, out, errs)
	}
	q := "The repository in " + w.root + " now has the origin (none), but the project secrets of shop-api were saved for " +
		"github.com/acme/shop-api. Use them here? Their grants will be dropped."
	if len(f.Calls) != 1 || f.Calls[0].Kind != "confirm" || !strings.HasPrefix(f.Calls[0].Q, "The repository in "+w.root+" now has the origin (none), but the project secrets of shop-api were saved for ") ||
		!strings.HasSuffix(f.Calls[0].Q, ". Use them here? Their grants will be dropped.") {
		t.Fatalf("question=%+v want like %q", f.Calls, q)
	}
	if !w.auditHas(`"event":"relink"`) || !w.auditHas(`"detail":"origin accepted"`) {
		t.Fatalf("audit: %s", w.auditText())
	}
	if w.value("P_KEY") != "TESTSECRET_project" {
		t.Fatal("the layer does not resolve after accept-origin")
	}
	// Accepted: the origin is the new one, so a second run has nothing to do.
	code, _, errs = w.run("", "accept-origin")
	if code != exitcode.Usage || errs != usageErr("the project secrets of this repository are not paused") {
		t.Fatalf("second run: code=%d err=%q", code, errs)
	}
}

func TestAcceptOriginJSON(t *testing.T) {
	w := pausedWorld(t)
	withBackend(t, answers(yes()))
	w.outRepo()
	code, out, errs := w.run("", "--json", "accept-origin", w.repo)
	want := `{"ok":true,"label":"shop-api","root":` + jsonString(w.root) + `,"secrets":1}` + "\n"
	if code != exitcode.OK || errs != "" || out != want {
		t.Fatalf("code=%d out=%q err=%q want %q", code, out, errs, want)
	}
}

func TestAcceptOriginRefusalsChangeNothing(t *testing.T) {
	w := pausedWorld(t)
	before := w.snapshot()
	grantsBefore := w.grantsState()

	withBackend(t, &prompttest.Fake{Unavailable: true})
	code, _, errs := w.run("", "accept-origin")
	if code != exitcode.Refusal || errs != "error: this operation is not available to the model\n" {
		t.Fatalf("no prompt: code=%d err=%q", code, errs)
	}
	withBackend(t, answers(no()))
	if code, _, errs := w.run("", "accept-origin"); code != exitcode.Failure || errs != msgCancelled {
		t.Fatalf("declined: code=%d err=%q", code, errs)
	}
	if code, _, errs := w.run("", "accept-origin", w.outside); code != exitcode.Refusal || errs != "error: not inside a repository\n" {
		t.Fatalf("outside: code=%d err=%q", code, errs)
	}
	if code, _, errs := w.run("", "accept-origin", "a", "b"); code != exitcode.Usage || errs != usageErr("unexpected arguments") {
		t.Fatalf("args: code=%d err=%q", code, errs)
	}
	if w.snapshot() != before || w.grantsState() != grantsBefore {
		t.Fatal("a refused accept-origin changed the vault")
	}
	// Still paused after every refusal.
	if code, _, _ := w.check(w.repo, "P_KEY"); code != exitcode.Refusal {
		t.Fatalf("not paused anymore: %d", code)
	}
	// A repository with no layer.
	other := w.mkRepo("blog")
	withBackend(t, answers(yes()))
	if code, _, errs := w.run("", "accept-origin", other); code != exitcode.Usage || errs != usageErr("no project secrets for this repository") {
		t.Fatalf("no layer: code=%d err=%q", code, errs)
	}
}

func TestPausedGrantAndRevertRefuseBeforeAnyPrompt(t *testing.T) {
	w := pausedWorld(t)
	before := w.snapshot()
	f := withBackend(t, answers(yes(), yes()))
	want := "error: P_KEY" + pausedMsg + "\n"
	for _, args := range [][]string{
		{"grant", "P_KEY", "--project", "--scope", "project"},
		{"revert", "P_KEY", "--project"},
	} {
		code, out, errs := w.run("", args...)
		if code != exitcode.Refusal || out != "" || errs != want {
			t.Fatalf("%v: code=%d out=%q err=%q", args, code, out, errs)
		}
	}
	if len(f.Calls) != 0 {
		t.Fatalf("a prompt was shown: %+v", f.Calls)
	}
	if w.snapshot() != before {
		t.Fatal("a refused command changed the vault")
	}
}

func TestPausedRootListNoteSaysTheProjectIsPaused(t *testing.T) {
	w := pausedWorld(t)
	const note = "the project secrets of this repository are paused because its origin changed; ask the user to run 'qbit-vault accept-origin'"
	e, raw := w.listed(w.repo, "A")
	if e["grant"] != nil || e["grant_note"] != note {
		t.Fatalf("paused root: grant=%v note=%v", e["grant"], e["grant_note"])
	}
	noFixtures(t, "paused list", raw)
	// Elsewhere the grant is simply not there: the old advice still holds.
	if e, _ := w.listed(w.outside, "A"); e["grant_note"] != noteOtherDir {
		t.Fatalf("outside the repository: note=%v", e["grant_note"])
	}
	// Accepted: the grant applies again and there is no note.
	withBackend(t, answers(yes()))
	w.mustRun("", "accept-origin")
	if e, _ := w.listed(w.repo, "A"); e["grant"] == nil || e["grant_note"] != nil {
		t.Fatalf("after accept-origin: grant=%v note=%v", e["grant"], e["grant_note"])
	}
}
