package cli

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/qbitdevz/qbit-vault/internal/exitcode"
	"github.com/qbitdevz/qbit-vault/internal/prompt/i18n"
	"github.com/qbitdevz/qbit-vault/internal/vault"
)

// Records not used on this device for a long time (odd/tasks/stale-secrets.md):
// list marks them, doctor names them, from the one vault.Unused predicate.

func day(t time.Time) string { return t.UTC().Format("2006-01-02") }

// unusedWorld has three global secrets and a clock 120 days after they were
// saved: A_OLD was last used 200 days before the clock, B_NEW 5 days before,
// C_NEVER never. Returns the world, the clock and the day C_NEVER was saved.
func unusedWorld(t *testing.T) (w *world, at time.Time, saved string) {
	t.Helper()
	w = newWorld(t)
	w.outRepo()
	w.setSecret("A_OLD", "TESTSECRET_unused_a_0123456789", "--global", "--description", "old one")
	w.setSecret("B_NEW", "TESTSECRET_unused_b_0123456789", "--global")
	w.setSecret("C_NEVER", "TESTSECRET_unused_c_0123456789", "--global")
	saved = day(time.Now())
	at = time.Now().UTC().AddDate(0, 0, 120)
	pinClock(t)(at)

	g := &globals{getenv: envFrom(nil), home: w.home}
	s, err := g.openSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	for name, when := range map[string]time.Time{"A_OLD": at.AddDate(0, 0, -200), "B_NEW": at.AddDate(0, 0, -5)} {
		rec, _, err := s.v.Resolve(name, w.outside)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.v.RecordUses([]string{rec.ID}, when, 0); err != nil {
			t.Fatal(err)
		}
	}
	return w, at, saved
}

func (w *world) listHuman(t *testing.T, env map[string]string) string {
	t.Helper()
	code, out, errs := run(t, env, "--home", w.home, "list", "--layer", "all")
	if code != exitcode.OK || errs != "" {
		t.Fatalf("code=%d err=%q", code, errs)
	}
	return out
}

func lineOf(t *testing.T, out, name string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), name) {
			return l
		}
	}
	t.Fatalf("no row for %s in:\n%s", name, out)
	return ""
}

func TestListMarksUnusedSecretsAndCountsThem(t *testing.T) {
	w, at, saved := unusedWorld(t)
	out := w.listHuman(t, nil)
	if l := lineOf(t, out, "A_OLD"); !strings.HasSuffix(l, "old one  unused since "+day(at.AddDate(0, 0, -200))) {
		t.Errorf("A_OLD row = %q", l)
	}
	if l := lineOf(t, out, "C_NEVER"); !strings.HasSuffix(l, "  never used here, saved "+saved) {
		t.Errorf("C_NEVER row = %q", l)
	}
	if l := lineOf(t, out, "B_NEW"); strings.Contains(l, "unused") {
		t.Errorf("B_NEW row = %q", l)
	}
	if !strings.HasSuffix(out, "\n2 secrets unused for 90+ days on this device (doctor lists them)\n") {
		t.Errorf("footer missing:\n%s", out)
	}
	if strings.Contains(out, "\x1b") || strings.Contains(out, "TESTSECRET_") {
		t.Errorf("plain output expected:\n%q", out)
	}
}

func TestListAddsNothingWhenNothingIsUnused(t *testing.T) {
	w, _, _ := unusedWorld(t)
	for _, days := range []string{"0", "400"} {
		out := w.listHuman(t, map[string]string{vault.EnvUnusedDays: days})
		if strings.Contains(out, "unused") {
			t.Errorf("threshold %s must add nothing:\n%s", days, out)
		}
	}
	// A bad value keeps the default (90): the same marks as an unset variable.
	if bad := w.listHuman(t, map[string]string{vault.EnvUnusedDays: "soon"}); bad != w.listHuman(t, nil) {
		t.Errorf("an invalid threshold changed the list:\n%s", bad)
	}
}

func TestListSingularFooterAndThreshold(t *testing.T) {
	w, _, _ := unusedWorld(t)
	out := w.listHuman(t, map[string]string{vault.EnvUnusedDays: "150"})
	if !strings.HasSuffix(out, "\n1 secret unused for 150+ days on this device (doctor lists it)\n") || strings.Contains(out, "never used here") {
		t.Errorf("out:\n%s", out)
	}
}

func TestListDimsTheMarkerOnlyOnATerminalWithoutNoColor(t *testing.T) {
	w, at, _ := unusedWorld(t)
	old := listIsTerminal
	listIsTerminal = func(io.Writer) bool { return true }
	t.Cleanup(func() { listIsTerminal = old })

	out := w.listHuman(t, nil)
	if want := "\x1b[2munused since " + day(at.AddDate(0, 0, -200)) + "\x1b[0m"; !strings.Contains(out, want) {
		t.Errorf("no dimmed marker %q in %q", want, out)
	}
	if !strings.Contains(out, "\x1b[2m2 secrets unused for 90+ days on this device (doctor lists them)\x1b[0m\n") {
		t.Errorf("footer is not dimmed: %q", out)
	}
	if plain := w.listHuman(t, map[string]string{"NO_COLOR": "1"}); strings.Contains(plain, "\x1b") {
		t.Errorf("NO_COLOR ignored: %q", plain)
	}
	if code, out, _ := run(t, nil, "--home", w.home, "--no-color", "list", "--layer", "all"); code != exitcode.OK || strings.Contains(out, "\x1b") {
		t.Errorf("--no-color ignored: %q", out)
	}
}

func TestListUnusedInSpanish(t *testing.T) {
	w, at, saved := unusedWorld(t)
	out := w.listHuman(t, map[string]string{i18n.EnvLocale: "es"})
	if l := lineOf(t, out, "A_OLD"); !strings.HasSuffix(l, "sin uso desde "+day(at.AddDate(0, 0, -200))) {
		t.Errorf("A_OLD row = %q", l)
	}
	if l := lineOf(t, out, "C_NEVER"); !strings.HasSuffix(l, "nunca usado aquí, guardado "+saved) {
		t.Errorf("C_NEVER row = %q", l)
	}
	if !strings.HasSuffix(out, "\n2 secretos sin uso hace más de 90 días en este dispositivo (doctor los lista)\n") {
		t.Errorf("footer:\n%s", out)
	}
	one := w.listHuman(t, map[string]string{i18n.EnvLocale: "es", vault.EnvUnusedDays: "150"})
	if !strings.HasSuffix(one, "\n1 secreto sin uso hace más de 150 días en este dispositivo (doctor lo lista)\n") {
		t.Errorf("singular footer:\n%s", one)
	}
}

// list --json carries the same fields whatever the threshold: the notice is
// derived by clients from last_used_at, created_at and updated_at.
func TestListJSONIgnoresTheUnusedNotice(t *testing.T) {
	w, _, _ := unusedWorld(t)
	list := func(env map[string]string) string {
		code, out, errs := run(t, env, "--home", w.home, "--json", "list", "--layer", "all")
		if code != exitcode.OK || errs != "" {
			t.Fatalf("code=%d err=%q", code, errs)
		}
		return out
	}
	base := list(nil)
	for _, env := range []map[string]string{{vault.EnvUnusedDays: "1"}, {vault.EnvUnusedDays: "0"}, {vault.EnvUnusedDays: "x"}, {i18n.EnvLocale: "es"}} {
		if got := list(env); got != base {
			t.Errorf("env %v changed list --json:\n%s\n%s", env, got, base)
		}
	}
	if strings.Contains(base, "unused") || !json.Valid([]byte(base)) {
		t.Errorf("json:\n%s", base)
	}
}

func doctorUnused(t *testing.T, w *world, env map[string]string, args ...string) (code int, detail, status string) {
	t.Helper()
	code, out, _ := run(t, env, append([]string{"--home", w.home, "--json"}, append(args, "doctor")...)...)
	var rep struct {
		Checks []struct{ Name, Status, Detail string }
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("doctor json: %v\n%s", err, out)
	}
	for _, c := range rep.Checks {
		if c.Name == "unused" {
			return code, c.Detail, c.Status
		}
	}
	return code, "<absent>", ""
}

func TestDoctorListsUnusedSecretsAsInformation(t *testing.T) {
	w, _, _ := unusedWorld(t)
	code, detail, status := doctorUnused(t, w, nil)
	if code != exitcode.OK || status != "ok" || detail != "2 not used for 90+ days on this device: A_OLD (global), C_NEVER (global)" {
		t.Errorf("code=%d status=%q detail=%q", code, status, detail)
	}
	if _, human, _ := run(t, nil, "--home", w.home, "doctor"); !strings.Contains(human, "ok    unused       2 not used for 90+ days") {
		t.Errorf("human doctor:\n%s", human)
	}
	if _, detail, _ := doctorUnused(t, w, map[string]string{i18n.EnvLocale: "es"}); detail != "2 sin uso hace más de 90 días en este dispositivo: A_OLD (global), C_NEVER (global)" {
		t.Errorf("es detail=%q", detail)
	}
	if _, detail, _ := doctorUnused(t, w, map[string]string{vault.EnvUnusedDays: "400"}); detail != "none" {
		t.Errorf("detail=%q", detail)
	}
}

func TestDoctorUnusedOffInvalidAndTruncated(t *testing.T) {
	w, _, _ := unusedWorld(t)
	if _, detail, status := doctorUnused(t, w, map[string]string{vault.EnvUnusedDays: "0"}); status != "ok" || detail != "off (QBIT_VAULT_UNUSED_DAYS=0)" {
		t.Errorf("off: %q %q", status, detail)
	}
	code, detail, status := doctorUnused(t, w, map[string]string{vault.EnvUnusedDays: "3651"})
	if code != exitcode.OK || status != "ok" || !strings.HasSuffix(detail, "; QBIT_VAULT_UNUSED_DAYS must be a whole number from 0 to 3650, using 90") || !strings.HasPrefix(detail, "2 not used") {
		t.Errorf("invalid: code=%d %q %q", code, status, detail)
	}
	_, detail, _ = doctorUnused(t, w, map[string]string{i18n.EnvLocale: "es", vault.EnvUnusedDays: "oops"})
	if !strings.HasSuffix(detail, "; QBIT_VAULT_UNUSED_DAYS debe ser un número entero de 0 a 3650, se usa 90") {
		t.Errorf("es invalid: %q", detail)
	}
	for _, n := range []string{"K01", "K02", "K03", "K04", "K05", "K06", "K07", "K08", "K09", "K10", "K11", "K12"} {
		w.setSecret(n, "TESTSECRET_unused_k_0123456789", "--global")
	}
	_, detail, _ = doctorUnused(t, w, nil)
	if !strings.HasPrefix(detail, "14 not used for 90+ days on this device: ") || !strings.HasSuffix(detail, ", and 4 more") || strings.Count(detail, "(global)") != 10 {
		t.Errorf("truncated: %q", detail)
	}
	_, detail, _ = doctorUnused(t, w, map[string]string{i18n.EnvLocale: "es"})
	if !strings.HasSuffix(detail, ", y 4 más") {
		t.Errorf("es truncated: %q", detail)
	}
}

func TestDoctorSaysNothingAboutUnusedWhenTheVaultIsLocked(t *testing.T) {
	w := passphraseWorld(t)
	code, detail, _ := doctorUnused(t, w, nil)
	if code != exitcode.OK || detail != "<absent>" {
		t.Errorf("code=%d detail=%q", code, detail)
	}
}
