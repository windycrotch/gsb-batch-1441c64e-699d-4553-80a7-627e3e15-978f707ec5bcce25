package prompt

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/qbitdevz/qbit-vault/internal/prompt/i18n"
)

// odd/tasks/dialog-emphasis.md S1-S4, direction 02-bold-grid: the heading is
// what is asked; the credential and the destination rows are emphasized in
// every backend; requester text stays escaped.

var globalReq = SecretRequest{Name: "GITHUB_TOKEN", Reason: "push the release", Host: "claude-code", Session: "claude-code:sess-aaaa", Existing: true}

func TestHeadingIsTheAction(t *testing.T) {
	tests := []struct {
		name string
		d    dialog
		want string
	}{
		{"capture", secretDialog(i18n.En, req), "Save a secret"},
		{"form", formDialog(i18n.En, formReqs), "Save 2 secrets"},
		{"permission", chooseDialog(i18n.En, "q", []string{"Once: only the next command", "Don't allow"}, 0), "Allow use of a secret"},
		{"unlock", passphraseDialog(i18n.En, VaultPassphrase, false), "Unlock the vault"},
		{"create", passphraseDialog(i18n.En, VaultPassphrase.Twice(), false), "Create the vault passphrase"},
	}
	for _, tt := range tests {
		if tt.d.heading != tt.want {
			t.Errorf("%s: heading %q, want %q", tt.name, tt.d.heading, tt.want)
		}
	}
}

func TestKeyRowsAreMarked(t *testing.T) {
	marks := func(d dialog) map[string]RowMark {
		m := map[string]RowMark{}
		for _, r := range d.rows {
			m[r.label] = r.mark
		}
		return m
	}
	m := marks(secretDialog(i18n.En, req))
	if m["Secret"] != MarkKey || m["Saved in"] != MarkProject || m["Who"] != MarkNone || m["Why"] != MarkNone || m["Value"] != MarkNone {
		t.Errorf("project marks = %v", m)
	}
	m = marks(secretDialog(i18n.En, globalReq))
	if m["Saved in"] != MarkWide || m["Secret"] != MarkKey {
		t.Errorf("global marks = %v", m)
	}
	if m := marks(formDialog(i18n.En, formReqs)); m["Secrets"] != MarkKey || m["Saved in"] != MarkProject {
		t.Errorf("form marks = %v", m)
	}
}

func TestUnlockNeededForRowOnlyWithNames(t *testing.T) {
	r := VaultPassphrase
	r.Who, r.Needed = "Claude Code", "GITHUB_TOKEN, NPM_TOKEN"
	d := passphraseDialog(i18n.En, r, false)
	if len(d.rows) != 2 || d.rows[1].label != "Needed for" || d.rows[1].value != "GITHUB_TOKEN, NPM_TOKEN" || d.rows[1].mark != MarkKey || d.tail != "Vault passphrase:" {
		t.Fatalf("rows=%+v tail=%q", d.rows, d.tail)
	}
	if !strings.Contains(d.text, ">> Needed for:") {
		t.Errorf("text=%q", d.text)
	}
	r.Needed = ""
	if d := passphraseDialog(i18n.En, r, false); len(d.rows) != 0 {
		t.Errorf("a row without names: %+v", d.rows)
	}
	if d := passphraseDialog(i18n.En, VaultPassphrase, false); len(d.rows) != 0 {
		t.Errorf("rows without a caller: %+v", d.rows)
	}
}

func TestPowerShellEmphasis(t *testing.T) {
	s := string(powershellTool{}.build("p", secretDialog(i18n.En, req)).Stdin)
	for _, want := range []string{"$marks = @(0, 1, 0, 2, 0)", "Segoe UI Semibold", "#1C6E9E", "#E8B04A", "$bar.Size = New-Object System.Drawing.Size(4, 1)"} {
		if !strings.Contains(s, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	if strings.Contains(s, "#2E9BE0") {
		t.Error("the primary button is still #2E9BE0")
	}
	g := string(powershellTool{}.build("p", secretDialog(i18n.En, globalReq)).Stdin)
	if !strings.Contains(g, "$marks = @(0, 1, 0, 3, 0)") || !strings.Contains(g, base64.StdEncoding.EncodeToString([]byte("all projects"))) {
		t.Error("the global layer must be marked and keep its words")
	}
	u := VaultPassphrase
	u.Who, u.Needed = "Claude Code", "A_KEY"
	if us := string(powershellTool{}.build("p", passphraseDialog(i18n.En, u, false)).Stdin); !strings.Contains(us, "$marks = @(0, 1)") {
		t.Error("unlock rows not marked")
	}
	for _, line := range strings.Split(s, "\n") {
		if strings.Count(line, "{") != strings.Count(line, "}") || strings.Count(line, "(") != strings.Count(line, ")") {
			t.Errorf("statement spans lines: %q", line)
		}
	}
}

func TestKdialogBoldIsAddedAfterEscaping(t *testing.T) {
	hostile := SecretRequest{Name: "A_KEY", Reason: "<b>pwn</b>", Host: "h<i>", Session: "s", Project: "p<u>"}
	c := kdialogTool{}.build("kdialog", secretDialog(i18n.En, hostile))
	text := c.Args[len(c.Args)-1]
	for _, want := range []string{"<b>Save a secret</b><br><br>", "Secret: <b>A_KEY</b><br>", "Saved in: <b>project p&lt;u&gt;</b><br>", "Why: &lt;b&gt;pwn&lt;/b&gt;<br>"} {
		if !strings.Contains(text, want) {
			t.Errorf("text lacks %q:\n%s", want, text)
		}
	}
	rest := strings.NewReplacer("<b>", "", "</b>", "", "<br>", "").Replace(text)
	if strings.ContainsAny(rest, "<>") || strings.Contains(text, "\n") {
		t.Errorf("markup other than ours: %q", text)
	}
	if strings.Count(text, "<b>") != 3 || strings.Count(text, "<b>") != strings.Count(text, "</b>") {
		t.Errorf("only the heading and the two key rows are bold: %q", text)
	}
}

func TestZenityAndOsascriptUseTheTextConvention(t *testing.T) {
	d := secretDialog(i18n.En, req)
	z := zenityTool{}.build("zenity", d).Args
	text := ""
	for _, a := range z {
		if strings.HasPrefix(a, "--text=") {
			text = a
		}
	}
	if !contains(z, "--no-markup") || strings.Contains(text, "<b>") {
		t.Errorf("zenity must stay --no-markup: %q", z)
	}
	for _, want := range []string{"Save a secret\n\n", ">> Secret:    \"GITHUB_TOKEN\"\n", ">> Saved in:  \"project shop-api\"\n", "   Who:       Claude Code"} {
		if !strings.Contains(text, want) {
			t.Errorf("zenity text lacks %q:\n%q", want, text)
		}
	}
	o := string(osascriptTool{}.build("osascript", d).Stdin)
	if !strings.Contains(o, `>> Secret:    \"GITHUB_TOKEN\"`) || strings.Contains(o, "<b>") {
		t.Errorf("osascript script:\n%s", o)
	}
}

// ansiTerm is a terminal that says whether it understands ANSI sequences.
type ansiTerm struct {
	memTerm
	ansi bool
}

func (a *ansiTerm) ANSI() bool { return a.ansi }

func ttyOut(t *testing.T, ansi bool, r SecretRequest) string {
	t.Helper()
	at := &ansiTerm{memTerm: memTerm{lines: []string{fxValue}}, ansi: ansi}
	b := New(func() (Terminal, error) { return at, nil })
	if _, err := b.Secret(r); err != nil {
		t.Fatal(err)
	}
	return at.out.String()
}

func TestTTYBoldOnlyOnATerminalWithoutNoColor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	out := ttyOut(t, true, req)
	for _, want := range []string{"\x1b[1mQBit Vault: secret request\x1b[22m", "\x1b[1m  Secret:   GITHUB_TOKEN\x1b[22m\n", "\x1b[1m  Saved in: project shop-api\x1b[22m\n", "  Who:      Claude Code"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%q", want, out)
		}
	}
	if strings.Contains(out, "\x1b[1m  Who") || strings.Contains(out, "\x1b[1m  Why") {
		t.Errorf("only the key rows are bold: %q", out)
	}
	if out := ttyOut(t, false, req); strings.Contains(out, "\x1b") || out != Header(req)+"Value (hidden): " {
		t.Errorf("not a terminal: %q", out)
	}
	t.Setenv("NO_COLOR", "1")
	if out := ttyOut(t, true, req); strings.Contains(out, "\x1b") {
		t.Errorf("NO_COLOR set: %q", out)
	}
}

func TestTTYBoldKeepsRequesterTextEscaped(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	bad := req
	bad.Reason, bad.Name = "x\x1b[2J\x1b[1m", "A\x1b[31m"
	out := ttyOut(t, true, bad)
	if n := strings.Count(out, "\x1b"); n != 2*3 {
		t.Errorf("%d escape bytes, want only our 3 bold pairs: %q", n, out)
	}
}

func TestTTYUnlockShowsNeededForRow(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	r := VaultPassphrase
	r.Who, r.Needed, r.Reason = "Claude Code", "A_KEY", unlockReason
	at := &ansiTerm{memTerm: memTerm{lines: []string{fxPass}}, ansi: true}
	if _, err := New(func() (Terminal, error) { return at, nil }).Passphrase(r); err != nil {
		t.Fatal(err)
	}
	out := at.out.String()
	if !strings.Contains(out, "\x1b[1m  Needed for: A_KEY\x1b[22m\n") || !strings.Contains(out, "Unlock the vault") {
		t.Errorf("output: %q", out)
	}
}

// Spanish: every new string is in the catalogue.
func TestSpanishEmphasisDialogs(t *testing.T) {
	es := i18n.Es
	d := secretDialog(es, req)
	if d.heading != "Guardar un secreto" {
		t.Errorf("heading %q", d.heading)
	}
	labels := map[string]RowMark{}
	for _, r := range d.rows {
		labels[r.label] = r.mark
	}
	if labels["Secreto"] != MarkKey || labels["Se guarda en"] != MarkProject {
		t.Errorf("rows %v", d.rows)
	}
	if !strings.Contains(d.text, ">> Secreto:") || !strings.Contains(d.text, `"proyecto shop-api"`) {
		t.Errorf("text %q", d.text)
	}
	if g := secretDialog(es, globalReq); !strings.Contains(g.text, `"todos los proyectos"`) {
		t.Errorf("global text %q", g.text)
	}
	r := VaultPassphrase
	r.Who, r.Needed = "Claude Code", "A_KEY"
	u := passphraseDialog(es, r, false)
	if u.heading != "Desbloquear la bóveda" || len(u.rows) != 2 || u.rows[1].label != "Necesario para" {
		t.Errorf("unlock %+v", u)
	}
	if h := passphraseDialog(es, VaultPassphrase.Twice(), false).heading; h != "Crear la frase de contraseña de la bóveda" {
		t.Errorf("create heading %q", h)
	}
	if h := formDialog(es, formReqs).heading; h != "Guardar 2 secretos" {
		t.Errorf("form heading %q", h)
	}
	if h := chooseDialog(es, "q", []string{"Una vez", "No permitir"}, 0).heading; h != "Permitir el uso de un secreto" {
		t.Errorf("permission heading %q", h)
	}
	if c := (kdialogTool{}).build("kdialog", d); !strings.Contains(c.Args[len(c.Args)-1], "Secreto: <b>GITHUB_TOKEN</b>") {
		t.Errorf("kdialog %q", c.Args)
	}
}

// Invariant 1: no fixture value reaches any rendered dialog text or script,
// in any backend, whatever the dialog (the value only ever travels back).
func TestNoFixtureReachesAnyRenderedDialog(t *testing.T) {
	for _, loc := range []i18n.Locale{i18n.En, i18n.Es} {
		un := VaultPassphrase
		un.Who, un.Needed, un.Reason = "Claude Code", "A_KEY", unlockReason
		dialogs := []dialog{
			secretDialog(loc, req), secretDialog(loc, globalReq), formDialog(loc, formReqs),
			passphraseDialog(loc, un, false), passphraseDialog(loc, un.Twice(), true), retryDialog(loc, un),
			chooseDialog(loc, "q", []string{"Once", "Don't allow"}, 0), confirmDialog(loc, "Remove A?"),
			gridDialog(loc, dialogChoose, allowGridFx(loc), gridOptions, 0), gridDialog(loc, dialogConfirm, allowGridFx(loc), nil, 0),
		}
		for i, d := range dialogs {
			var blob strings.Builder
			for _, tl := range []tool{powershellTool{}, zenityTool{}, kdialogTool{}, osascriptTool{}} {
				c := tl.build("x", d)
				blob.WriteString(strings.Join(c.Args, "\n") + string(c.Stdin))
				if ft, ok := tl.(formTool); ok && d.kind == dialogForm {
					c := ft.buildForm("x", d)
					blob.WriteString(strings.Join(c.Args, "\n") + string(c.Stdin))
				}
			}
			if strings.Contains(blob.String(), "TESTSECRET_") {
				t.Errorf("dialog %d (%v): a fixture value in the rendered dialog", i, loc)
			}
		}
	}
	// Whole flows: the value comes back on stdout and is typed on the tty;
	// nothing sent to a helper or written to the terminal holds it.
	for _, tl := range []tool{powershellTool{}, zenityTool{}, kdialogTool{}, osascriptTool{}} {
		f := &fakeRun{res: []result{ok(fxValue), ok(fxPass)}}
		b := nativeOf(tl, f)
		s, err := b.Secret(globalReq)
		if err != nil {
			t.Fatal(err)
		}
		s.Wipe()
		un := VaultPassphrase
		un.Who, un.Needed = "Claude Code", "A_KEY"
		if p, err := b.Passphrase(un); err == nil {
			p.Wipe()
		}
		for _, c := range f.cmds {
			if strings.Contains(strings.Join(c.Args, "\n")+string(c.Stdin), "TESTSECRET_") {
				t.Errorf("%s: a fixture in the helper command", tl.name())
			}
		}
	}
	for _, tl := range []tool{powershellTool{}, zenityTool{}, kdialogTool{}, osascriptTool{}} {
		f := &fakeRun{res: []result{ok("1"), ok("")}}
		b := nativeOf(tl, f)
		_, _ = ChooseGrid(b, "q", allowGridFx(i18n.En), gridOptions, 0)
		_, _ = ConfirmGrid(b, "q", allowGridFx(i18n.En))
		for _, c := range f.cmds {
			if strings.Contains(strings.Join(c.Args, "\n")+string(c.Stdin), "TESTSECRET_") {
				t.Errorf("%s: a fixture in a grid command", tl.name())
			}
		}
	}
	t.Setenv("NO_COLOR", "")
	if out := ttyOut(t, true, globalReq); strings.Contains(out, "TESTSECRET_") {
		t.Errorf("tty output holds the value: %q", out)
	}
}
