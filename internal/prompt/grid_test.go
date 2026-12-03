package prompt

import (
	"strings"
	"testing"

	"github.com/qbitdevz/qbit-vault/internal/prompt/i18n"
	"github.com/qbitdevz/qbit-vault/internal/secret"
)

// odd/tasks/dialog-emphasis.md S2-S4, L7: a permission question as a grid.

func allowGridFx(loc i18n.Locale) Grid {
	return Grid{
		Rows: []Row{
			{Label: loc.T("row.who"), Value: "Claude Code (session a3f9)"},
			{Label: loc.T("row.secret"), Value: "GITHUB_TOKEN", Mark: MarkKey},
			{Label: loc.T("row.why"), Value: "push\nthe \x1b[2Jrelease"},
			{Label: loc.T("row.saved_in"), Value: loc.T("val.project", "shop-api"), Mark: MarkProject},
		},
		Tail: "How long?",
	}
}

var gridOptions = []string{"Once: only the next command", "Don't allow"}

func TestGridDialogIsAPermissionGrid(t *testing.T) {
	for _, loc := range []i18n.Locale{i18n.En, i18n.Es} {
		d := gridDialog(loc, dialogChoose, allowGridFx(loc), gridOptions, 0)
		if d.heading != loc.T("heading.permission") || len(d.rows) != 4 || d.tail != "How long?" {
			t.Fatalf("%+v", d)
		}
		if d.rows[1].mark != MarkKey || d.rows[3].mark != MarkProject || d.rows[0].mark != MarkNone {
			t.Errorf("marks %+v", d.rows)
		}
		if strings.ContainsAny(d.text+d.rows[2].value, "\x1b") || strings.Count(d.rows[2].value, "\n") != 0 {
			t.Errorf("requester text not escaped: %q", d.rows[2].value)
		}
		if !strings.Contains(d.text, ">> "+loc.T("row.secret")+":") || !strings.Contains(d.text, `"`+loc.T("val.project", "shop-api")+`"`) {
			t.Errorf("text %q", d.text)
		}
	}
	if d := gridDialog(i18n.En, dialogConfirm, Grid{Tail: "q"}, nil, 0); d.kind != dialogConfirm || d.okLabel != "Confirm" || d.cancelLabel != "Decline" {
		t.Errorf("confirm labels %+v", d)
	}
}

func TestGridOnEveryBackend(t *testing.T) {
	d := gridDialog(i18n.En, dialogChoose, allowGridFx(i18n.En), gridOptions, 0)
	ps := string(powershellTool{}.build("p", d).Stdin)
	if !strings.Contains(ps, "$marks = @(0, 1, 0, 2)") || !strings.Contains(ps, "$markWide = 3") {
		t.Errorf("powershell marks")
	}
	kd := kdialogTool{}.build("kdialog", d).Args
	text := kd[3]
	for _, want := range []string{"<b>Allow use of a secret</b><br><br>", "Secret: <b>GITHUB_TOKEN</b><br>", "Saved in: <b>project shop-api</b><br>", "<br>How long?"} {
		if !strings.Contains(text, want) {
			t.Errorf("kdialog lacks %q: %q", want, text)
		}
	}
	z := zenityTool{}.build("zenity", d).Args
	if !contains(z, "--no-markup") || !contains(z, "--text="+d.plain()) || !strings.Contains(d.plain(), ">> Secret:    \"GITHUB_TOKEN\"") {
		t.Errorf("zenity %q", z)
	}
	if o := string(osascriptTool{}.build("osascript", d).Stdin); !strings.Contains(o, `>> Secret:    \"GITHUB_TOKEN\"`) {
		t.Errorf("osascript %s", o)
	}
}

func TestChooseGridAsksTheGridOnANativeBackend(t *testing.T) {
	f := &fakeRun{res: []result{ok("2"), {Exit: 0}}}
	b := nativeOf(powershellTool{}, f)
	i, err := ChooseGrid(b, "plain question", allowGridFx(i18n.En), gridOptions, 0)
	if err != nil || i != 1 {
		t.Fatalf("i=%d err=%v", i, err)
	}
	s := string(f.cmds[0].Stdin)
	if !strings.Contains(s, "$marks = @(0, 1, 0, 2)") || strings.Contains(s, "plain question") {
		t.Errorf("not asked as a grid")
	}
	yes, err := ConfirmGrid(b, "plain", allowGridFx(i18n.En))
	if err != nil || !yes || !strings.Contains(string(f.cmds[1].Stdin), "$confirm = $true") {
		t.Errorf("yes=%v err=%v", yes, err)
	}
}

// A backend without a grid gets the plain question.
func TestGridFallsBackToThePlainQuestion(t *testing.T) {
	b := &plainBackend{}
	if i, err := ChooseGrid(b, "plain", allowGridFx(i18n.En), gridOptions, 1); err != nil || i != 1 || b.q != "plain" {
		t.Errorf("choose i=%d err=%v", i, err)
	}
	if ok, err := ConfirmGrid(b, "plain2", Grid{}); err != nil || !ok || b.q != "plain2" {
		t.Errorf("confirm ok=%v err=%v", ok, err)
	}
}

func TestTTYGridBoldAndNoColor(t *testing.T) {
	run := func(ansi bool) string {
		at := &ansiTerm{memTerm: memTerm{lines: []string{""}}, ansi: ansi}
		b := New(func() (Terminal, error) { return at, nil })
		if _, err := ChooseGrid(b, "plain", allowGridFx(i18n.En), gridOptions, 0); err != nil {
			t.Fatal(err)
		}
		return at.out.String()
	}
	t.Setenv("NO_COLOR", "")
	out := run(true)
	for _, want := range []string{"\x1b[1mAllow use of a secret\x1b[22m\n", "\x1b[1m  Secret:   GITHUB_TOKEN\x1b[22m\n", "\x1b[1m  Saved in: project shop-api\x1b[22m\n", "  Who:      Claude Code (session a3f9)\n", "How long?\n  1) Once"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%q", want, out)
		}
	}
	if n := strings.Count(out, "\x1b"); n != 2*3 {
		t.Errorf("%d escape bytes, want only our 3 bold pairs: %q", n, out)
	}
	if out := run(false); strings.Contains(out, "\x1b") {
		t.Errorf("not a terminal: %q", out)
	}
	at := &ansiTerm{memTerm: memTerm{lines: []string{"y"}}, ansi: false}
	yes, err := ConfirmGrid(New(func() (Terminal, error) { return at, nil }), "plain", allowGridFx(i18n.En))
	if err != nil || !yes || !strings.HasSuffix(at.out.String(), "How long? [y/N] ") {
		t.Errorf("yes=%v err=%v out=%q", yes, err, at.out.String())
	}
}

// plainBackend is a Backend with no grid: it records the question it got.
type plainBackend struct{ q string }

func (*plainBackend) Name() string { return "plain" }
func (*plainBackend) Secret(SecretRequest) (secret.Secret, error) {
	return secret.Secret{}, ErrCancelled
}
func (*plainBackend) Passphrase(PassphraseRequest) (secret.Secret, error) {
	return secret.Secret{}, ErrCancelled
}
func (p *plainBackend) Choose(q string, _ []string, def int) (int, error) { p.q = q; return def, nil }
func (p *plainBackend) Confirm(q string) (bool, error)                    { p.q = q; return true, nil }

// The grid escapes every value it shows, and a caller may escape agent text
// first: escaping twice must read exactly as escaping once.
func TestEscapeIsIdempotent(t *testing.T) {
	for _, s := range []string{"plain", "x\nSaved in: y\x1b[2J", "tab\there", "bidi‮evil", "bad\xffutf8", `back\slash \x1b`, "emoji 🔑"} {
		once := escape(s)
		if twice := escape(once); twice != once {
			t.Fatalf("escape(%q): once %q, twice %q", s, once, twice)
		}
		g := Grid{Rows: []Row{{Label: "Why", Value: once}}}
		if rows, _ := g.escaped(); rows[0].value != once {
			t.Fatalf("grid changed an escaped value: %q -> %q", once, rows[0].value)
		}
		// Raw text, in a label or a value, is escaped by the grid itself.
		raw := Grid{Rows: []Row{{Label: s, Value: s}}, Tail: s}
		if rows, tail := raw.escaped(); rows[0].label != once || rows[0].value != once || tail != escapeLines(s) || strings.ContainsAny(tail, "\x1b\r\t") {
			t.Fatalf("grid did not escape %q: label %q value %q tail %q", s, rows[0].label, rows[0].value, tail)
		}
	}
}
