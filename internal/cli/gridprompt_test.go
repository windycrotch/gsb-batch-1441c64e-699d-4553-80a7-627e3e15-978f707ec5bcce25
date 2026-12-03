package cli

import (
	"strings"
	"testing"

	"github.com/qbitdevz/qbit-vault/internal/exitcode"
	"github.com/qbitdevz/qbit-vault/internal/prompt"
	"github.com/qbitdevz/qbit-vault/internal/prompt/i18n"
)

// odd/tasks/dialog-emphasis.md S2-S4 and L7: the permission questions are a
// grid like the capture dialog: the secret and where it is saved emphasized.

// rowsOf is a grid's rows by label.
func rowsOf(t *testing.T, g *prompt.Grid) map[string]prompt.Row {
	t.Helper()
	if g == nil {
		t.Fatal("the question was asked as plain text, not as a grid")
	}
	m := map[string]prompt.Row{}
	for _, r := range g.Rows {
		m[r.Label] = r
	}
	return m
}

func TestGrantQuestionIsAGrid(t *testing.T) {
	pinClock(t)
	w := newWorld(t)
	w.mustRun(fxVal, "set", "A_KEY", "--global", "--stdin")
	f := withBackend(t, answers(yes()))
	if code, _, errs := w.run("", "--session", sessA, "grant", "A_KEY", "--scope", "session"); code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	c := f.Calls[0]
	if c.Kind != "confirm" || c.Q != "Grant A_KEY (all projects) to pi:sess-aaaa, scope session?" {
		t.Fatalf("call=%+v", c)
	}
	m := rowsOf(t, c.Grid)
	if m["Secret"].Value != "A_KEY" || m["Secret"].Mark != prompt.MarkKey ||
		m["Saved in"].Value != "all projects" || m["Saved in"].Mark != prompt.MarkWide ||
		m["Who"].Value != "pi:sess-aaaa" || m["Who"].Mark != prompt.MarkNone ||
		m["Scope"].Value != "session" || c.Grid.Tail != "Grant it?" {
		t.Errorf("grid=%+v", c.Grid)
	}
	noFixtures(t, "grid", strings.Join(c.Options, "")+c.Q+c.Grid.Tail)
}

func TestGrantQuestionInAProjectIsBlue(t *testing.T) {
	pinClock(t)
	w := newWorld(t)
	w.inRepo()
	w.mustRun(fxVal, "set", "A_KEY", "--project", "--stdin")
	f := withBackend(t, answers(yes()))
	if code, _, errs := w.run("", "--session", sessA, "grant", "A_KEY", "--scope", "once"); code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	m := rowsOf(t, f.Calls[0].Grid)
	if m["Saved in"].Value != "project shop-api" || m["Saved in"].Mark != prompt.MarkProject {
		t.Errorf("rows=%+v", m)
	}
}

func TestGrantQuestionInSpanish(t *testing.T) {
	pinClock(t)
	w := newWorld(t)
	w.mustRun(fxVal, "set", "A_KEY", "--global", "--stdin")
	f := withBackend(t, answers(yes()))
	code, _, errs := run(t, map[string]string{i18n.EnvLocale: "es"}, "--home", w.home, "--session", sessA, "grant", "A_KEY", "--scope", "session")
	if code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	m := rowsOf(t, f.Calls[0].Grid)
	if m["Secreto"].Mark != prompt.MarkKey || m["Se guarda en"].Value != "todos los proyectos" || m["Se guarda en"].Mark != prompt.MarkWide ||
		m["Quién"].Value != "pi:sess-aaaa" || m["Alcance"].Value != "session" || f.Calls[0].Grid.Tail != "¿Concederlo?" {
		t.Errorf("grid=%+v", f.Calls[0].Grid)
	}
}

func TestAgentRequestQuestionIsAGrid(t *testing.T) {
	w := newWorld(t)
	f := withBackend(t, answers(val("TESTSECRET_request_value"), pick(0)))
	if code, _, out := w.broker("request", reqFor(w.outside, "")); code != exitcode.OK {
		t.Fatalf("code=%d out=%s", code, out)
	}
	c := f.Calls[1]
	if c.Q != "Pi wants to use A (all projects).\nWhy: "+reqReason {
		t.Fatalf("plain question=%q", c.Q)
	}
	m := rowsOf(t, c.Grid)
	if m["Who"].Value != "Pi" || m["Secret"].Value != "A" || m["Secret"].Mark != prompt.MarkKey || m["Why"].Value != reqReason ||
		m["Saved in"].Value != "all projects" || m["Saved in"].Mark != prompt.MarkWide || c.Grid.Tail != "How long may the agent use it?" {
		t.Errorf("grid=%+v", c.Grid)
	}
}

func TestAgentRequestQuestionInSpanishAndWithSeveralSecrets(t *testing.T) {
	w := newWorld(t)
	f := withBackend(t, answers(val("TESTSECRET_es_value"), pick(0)))
	if code, _, out := w.broker("request", reqEsFor(w.outside, `,"locale":"es"`)); code != exitcode.OK {
		t.Fatalf("code=%d out=%s", code, out)
	}
	m := rowsOf(t, f.Calls[1].Grid)
	if m["Secreto"].Value != "A" || m["Motivo"].Value != reasonEs || m["Se guarda en"].Value != "todos los proyectos" || m["Se guarda en"].Mark != prompt.MarkWide {
		t.Errorf("rows=%+v", m)
	}
	if f.Calls[1].Grid.Tail != "¿Por cuánto tiempo puede usarlo el agente?" {
		t.Errorf("tail=%q", f.Calls[1].Grid.Tail)
	}
}

// A reason that tries to add a row stays inside its own row's value.
func TestAgentRequestGridKeepsTheReasonInItsRow(t *testing.T) {
	g := allowGrid(i18n.En, "Pi", []allowItem{{name: "A", where: "all projects", wide: true}}, "x\nSaved in: project y\x1b[2J")
	if len(g.Rows) != 4 || g.Rows[2].Label != "Why" || strings.ContainsAny(g.Rows[2].Value, "\n\x1b") {
		t.Errorf("rows=%+v", g.Rows)
	}
	two := allowGrid(i18n.En, "Pi", []allowItem{{name: "A", where: "all projects", wide: true}, {name: "B", where: "project shop", saved: true}}, "r")
	m := map[string]prompt.Row{}
	for _, r := range two.Rows {
		m[r.Label] = r
	}
	if m["Secrets"].Value != "A, B (already saved)" || m["Saved in"].Value != "A: all projects; B: project shop" || m["Saved in"].Mark != prompt.MarkWide {
		t.Errorf("rows=%+v", two.Rows)
	}
}

func TestAllowNowQuestionIsAGrid(t *testing.T) {
	pinClock(t)
	w := newWorld(t)
	f := withBackend(t, answers(val(fxVal), pick(0)))
	if code, _, errs := w.run("", "--session", sessA, "set", "A_KEY", "--grant", "session"); code != 0 {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	c := f.Calls[1]
	if c.Q != "Allow agents to use A_KEY (all projects) right away?" {
		t.Fatalf("plain question=%q", c.Q)
	}
	m := rowsOf(t, c.Grid)
	if m["Secret"].Mark != prompt.MarkKey || m["Saved in"].Value != "all projects" || m["Saved in"].Mark != prompt.MarkWide ||
		c.Grid.Tail != "Allow agents to use it right away?" {
		t.Errorf("grid=%+v", c.Grid)
	}
	if _, ok := m["Who"]; ok {
		t.Error("the user's own capture has no Who row")
	}
}

// The plain question (the backends without a grid) names each secret with
// where it is saved, and says which are already saved.
func TestAllowQuestionOfNamesEachSecret(t *testing.T) {
	one := allowItem{name: "API_KEY", where: "project shop"}
	saved := allowItem{name: "DB_URL", where: "all projects", saved: true}
	for _, c := range []struct {
		items []allowItem
		want  []string
	}{
		{nil, []string{}},
		{[]allowItem{one}, []string{"API_KEY (project shop)"}},
		{[]allowItem{one, saved}, []string{"API_KEY (project shop)", i18n.En.T("q.allow_saved", "DB_URL", "all projects")}},
	} {
		got := allowQuestionOf(i18n.En, "Pi", c.items, "deploy")
		if want := allowQuestion(i18n.En, "Pi", c.want, "deploy"); got != want {
			t.Fatalf("items %+v:\n got %q\nwant %q", c.items, got, want)
		}
	}
}

func TestAllowGridWithoutItems(t *testing.T) {
	g := allowGrid(i18n.En, "Pi", nil, "why")
	if len(g.Rows) != 2 || g.Rows[0].Value != "Pi" || g.Rows[1].Value != "why" || g.Tail == "" {
		t.Fatalf("grid = %+v", g)
	}
}
