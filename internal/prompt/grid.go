package prompt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/qbitdevz/qbit-vault/internal/prompt/i18n"
)

// A permission question can be laid out as the capture request is: the facts
// in rows (who, the secret, why, where it is saved) with the credential and the
// destination emphasized, and the question under them (dialog-emphasis,
// 02-bold-grid). A backend that has no grid gets the plain question.

// Row is one fact of a Grid. Label and Value are escaped when shown: a row
// never carries a secret value, and a requester's text cannot add a line.
type Row struct {
	Label, Value string
	Mark         RowMark
}

// Grid is a permission question as rows and the question that goes under them.
type Grid struct {
	Rows []Row
	Tail string
}

// Gridder is a backend that lays a permission question out as a grid. plain
// is the same question as one text, for the backends and tests that do not.
type Gridder interface {
	ChooseGrid(plain string, g Grid, options []string, def int) (int, error)
	ConfirmGrid(plain string, g Grid) (bool, error)
}

// ChooseGrid is Choose with the question as a grid when b can show one.
func ChooseGrid(b Backend, plain string, g Grid, options []string, def int) (int, error) {
	if gb, ok := b.(Gridder); ok {
		return gb.ChooseGrid(plain, g, options, def)
	}
	return b.Choose(plain, options, def)
}

// ConfirmGrid is Confirm with the question as a grid when b can show one.
func ConfirmGrid(b Backend, plain string, g Grid) (bool, error) {
	if gb, ok := b.(Gridder); ok {
		return gb.ConfirmGrid(plain, g)
	}
	return b.Confirm(plain)
}

// escaped is the grid as header rows and the escaped tail. The grid owns the
// escaping of what it shows: every label and value is escaped here, whatever
// the caller did. A caller may still escape text it took from an agent (the
// plain-question fallback needs it); escape is idempotent (its output holds
// only printable runes and backslashes, which it leaves alone), so text
// escaped twice reads exactly as text escaped once.
func (g Grid) escaped() ([]headerRow, string) {
	rows := make([]headerRow, len(g.Rows))
	for i, r := range g.Rows {
		rows[i] = headerRow{label: escape(r.Label), value: escape(r.Value), mark: r.Mark}
	}
	return rows, escapeLines(g.Tail)
}

// gridDialog is a permission question of kind (choose or confirm) as a dialog.
func gridDialog(loc i18n.Locale, kind dialogKind, g Grid, options []string, def int) dialog {
	rows, tail := g.escaped()
	opts := make([]string, len(options))
	for i, o := range options {
		opts[i] = escape(o)
	}
	d := dialog{kind: kind, title: dialogTitle, heading: loc.T("heading.permission"), rows: rows, tail: tail, text: rowsMarked(rows) + "\n" + tail, options: opts, def: def, loc: loc}
	if kind == dialogChoose {
		d.okLabel, d.cancelLabel = loc.T("btn.continue"), loc.T("btn.cancel")
	} else {
		d.okLabel, d.cancelLabel = loc.T("btn.confirm"), loc.T("btn.decline")
	}
	return d
}

// ChooseGrid implements Gridder.
func (n *native) ChooseGrid(_ string, g Grid, options []string, def int) (int, error) {
	if def < 0 || def >= len(options) {
		return 0, errors.New("prompt: default choice out of range")
	}
	return n.choose(gridDialog(n.loc, dialogChoose, g, options, def), len(options))
}

// ConfirmGrid implements Gridder.
func (n *native) ConfirmGrid(_ string, g Grid) (bool, error) {
	return n.confirm(gridDialog(n.loc, dialogConfirm, g, nil, 0))
}

// gridQuestion is what the terminal prints for a grid: the heading, the rows
// (the emphasized ones in bold when bold is set) and the question under them.
func gridQuestion(loc i18n.Locale, g Grid, bold bool) string {
	rows, tail := g.escaped()
	heading := loc.T("heading.permission")
	if bold {
		heading = ansiBold + heading + ansiBoldOff
	}
	return heading + "\n" + rowsStyled(rows, bold) + tail
}

// gridAsker is the question of a grid on the terminal b is using.
func (b *tty) gridAsker(g Grid) func(Terminal) string {
	return func(t Terminal) string { return gridQuestion(b.loc, g, b.styled(t)) }
}

// ChooseGrid implements Gridder on the controlling terminal.
func (b *tty) ChooseGrid(_ string, g Grid, options []string, def int) (int, error) {
	return b.choose(b.gridAsker(g), options, def)
}

// ConfirmGrid implements Gridder on the controlling terminal.
func (b *tty) ConfirmGrid(_ string, g Grid) (bool, error) {
	return b.confirm(b.gridAsker(g))
}

var (
	_ Gridder = (*native)(nil)
	_ Gridder = (*tty)(nil)
)

// choose runs the numbered menu after question was written.
func (b *tty) choose(question func(Terminal) string, options []string, def int) (int, error) {
	if def < 0 || def >= len(options) {
		return 0, errors.New("prompt: default choice out of range")
	}
	chosen := 0
	err := b.with(func(ctx context.Context, t Terminal) error {
		var m strings.Builder
		m.WriteString(question(t) + "\n")
		for i, o := range options {
			fmt.Fprintf(&m, "  %d) %s\n", i+1, escape(o))
		}
		_, _ = io.WriteString(t, m.String())
		for range maxChoiceTries {
			_, _ = io.WriteString(t, b.loc.T("tty.choice", def+1))
			line, err := t.ReadLine(ctx)
			if err != nil {
				return readErr(err)
			}
			s := strings.TrimSpace(string(line))
			if s == "" {
				chosen = def
				return nil
			}
			if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= len(options) {
				chosen = n - 1
				return nil
			}
			_, _ = io.WriteString(t, b.loc.T("tty.choice_retry", len(options))+"\n")
		}
		return ErrCancelled
	})
	return chosen, err
}

// confirm writes question and reads a yes or a no.
func (b *tty) confirm(question func(Terminal) string) (bool, error) {
	yes := false
	err := b.with(func(ctx context.Context, t Terminal) error {
		_, _ = io.WriteString(t, question(t)+b.loc.T("tty.yes_no"))
		line, err := t.ReadLine(ctx)
		if err != nil {
			return readErr(err)
		}
		answer := strings.ToLower(strings.TrimSpace(string(line)))
		for _, w := range strings.Split(b.loc.T("tty.yes_words"), ",") {
			if answer == w {
				yes = true
			}
		}
		return nil
	})
	return yes, err
}
