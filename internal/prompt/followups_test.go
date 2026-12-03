package prompt

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/qbitdevz/qbit-vault/internal/prompt/i18n"
)

// odd/tasks/dialog-emphasis.md L7: the follow-ups of the native review.

// The PowerShell script gets the mark values from the Go constants, so
// reordering them cannot swap the colors.
func TestPowerShellMarksComeFromTheGoConstants(t *testing.T) {
	s := string(powershellTool{}.build("p", secretDialog(i18n.En, req)).Stdin)
	for name, m := range map[string]RowMark{"markNone": MarkNone, "markKey": MarkKey, "markProject": MarkProject, "markWide": MarkWide} {
		if want := fmt.Sprintf("$%s = %d\n", name, int(m)); !strings.Contains(s, want) {
			t.Errorf("script lacks %q", want)
		}
	}
	_, body, _ := strings.Cut(s, psBodyMarker)
	for _, lit := range []string{"$k -eq 2", "$k -eq 3", "$k -gt 0", "$k -eq 1"} {
		if strings.Contains(body, lit) {
			t.Errorf("the script body compares a mark as a literal: %q", lit)
		}
	}
	for _, want := range []string{"$k -ne $markNone", "$k -eq $markProject", "$k -eq $markWide"} {
		if !strings.Contains(body, want) {
			t.Errorf("the script body lacks %q", want)
		}
	}
}

// One helper pads the label of both text layouts.
func TestPadLabelIsSharedByBothLayouts(t *testing.T) {
	if got := padLabel("Who", 10); got != "Who:      " {
		t.Errorf("padLabel = %q", got)
	}
	if got := padLabel("Needed for", 10); got != "Needed for: " {
		t.Errorf("long label = %q", got)
	}
	rows := []headerRow{{label: "Who", value: "x"}, {label: "Secret", value: "y", mark: MarkKey}}
	if got := rowsText(rows); got != "  "+padLabel("Who", textLabelWidth)+"x\n  "+padLabel("Secret", textLabelWidth)+"y\n" {
		t.Errorf("rowsText = %q", got)
	}
	if got := rowsMarked(rows); got != "   "+padLabel("Who", markedLabelWidth)+"x\n>> "+padLabel("Secret", markedLabelWidth)+`"y"`+"\n" {
		t.Errorf("rowsMarked = %q", got)
	}
}

// The mismatch notice leads both the text and the tail of a retried
// passphrase, with and without rows.
func TestRetryNoticeLeadsTextAndTail(t *testing.T) {
	for _, loc := range []i18n.Locale{i18n.En, i18n.Es} {
		notice := loc.T("pass.mismatch_retry")
		plain := retryDialog(loc, VaultPassphrase.Twice())
		if !strings.HasPrefix(plain.text, notice+"\n\n") {
			t.Errorf("text without rows: %q", plain.text)
		}
		r := VaultPassphrase.Twice()
		r.Who, r.Needed = "Claude Code", "A_KEY"
		d := retryDialog(loc, r)
		if len(d.rows) == 0 || !strings.HasPrefix(d.tail, notice+"\n\n") || !strings.HasPrefix(d.text, notice+"\n\n") {
			t.Errorf("rows: tail %q text %q", d.tail, d.text)
		}
		if got := withNotice(d, "n"); !strings.HasPrefix(got.text, "n\n\n") || !strings.HasPrefix(got.tail, "n\n\n") {
			t.Errorf("withNotice: %+v", got)
		}
	}
}

// The console is put in VT mode only when bold will be written, and put
// back when the prompt ends.
func TestOpenANSIEnablesOnlyWithoutNoColorAndRestores(t *testing.T) {
	var on, restored int
	enable := func(*os.File) (bool, func()) {
		on++
		return true, func() { restored++ }
	}
	getenv := func(v string) func(string) string {
		return func(k string) string {
			if k == "NO_COLOR" {
				return v
			}
			return ""
		}
	}
	if ansi, restore := openANSI(nil, getenv("1"), enable); ansi || on != 0 {
		t.Errorf("NO_COLOR set: ansi=%v enabled=%d", ansi, on)
	} else {
		restore()
	}
	ansi, restore := openANSI(nil, getenv(""), enable)
	if !ansi || on != 1 || restored != 0 {
		t.Fatalf("ansi=%v enabled=%d restored=%d", ansi, on, restored)
	}
	f, err := os.CreateTemp(t.TempDir(), "console")
	if err != nil {
		t.Fatal(err)
	}
	c := &console{in: f, out: f, restore: restore}
	_ = c.Close()
	if restored != 1 {
		t.Errorf("restored=%d after Close", restored)
	}
	_ = c.Close()
	if restored != 1 {
		t.Errorf("restore ran twice: %d", restored)
	}
}
