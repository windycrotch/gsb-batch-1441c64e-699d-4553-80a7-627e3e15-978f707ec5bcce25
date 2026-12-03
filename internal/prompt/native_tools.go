package prompt

import (
	"fmt"
	"html"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ---- zenity ----

// zenityTool uses --entry --hide-text for a value, not --password: that dialog
// has no text, so it cannot show who asks and why (R-CAP-02).
type zenityTool struct{}

func (zenityTool) name() string    { return "zenity" }
func (zenityTool) program() string { return "zenity" }

func (zenityTool) build(path string, d dialog) command {
	var args []string
	ok, cancel := d.buttons()
	labels := []string{"--ok-label=" + ok, "--cancel-label=" + cancel}
	switch d.kind {
	case dialogSecret:
		args = []string{"--entry", "--hide-text", "--no-markup", "--width=480", "--title=" + d.title, "--text=" + d.plain()}
		if d.visible {
			args = append(args[:1], args[2:]...)
		}
		args = append(args, labels...)
	case dialogChoose:
		args = []string{"--list", "--radiolist", "--no-markup", "--width=480", "--title=" + d.title, "--text=" + d.plain(),
			"--column=Pick", "--column=Index", "--column=Option", "--hide-header", "--hide-column=2", "--print-column=2"}
		args = append(args, labels...)
		for i, o := range d.options {
			picked := "FALSE"
			if i == d.def {
				picked = "TRUE"
			}
			args = append(args, picked, fmt.Sprint(i+1), noDash(o))
		}
	case dialogConfirm:
		args = []string{"--question", "--no-markup", "--width=480", "--title=" + d.title, "--text=" + d.plain(), "--ok-label=" + ok, "--cancel-label=" + cancel, "--default-cancel"}
	}
	return command{Path: path, Args: args}
}

func (zenityTool) classify(d dialog, r result) status { return exitOneIsNo(d, r.Exit) }

// exitOneIsNo reads the exit code zenity and kdialog share: 0 is an answer,
// 1 is Cancel on a value or a list and "No" on a question.
func exitOneIsNo(d dialog, exit int) status {
	switch exit {
	case 0:
		return statusOK
	case 1:
		if d.kind == dialogConfirm {
			return statusNo
		}
		return statusCancel
	}
	return statusFail
}

// ---- kdialog ----

type kdialogTool struct{}

func (kdialogTool) name() string    { return "kdialog" }
func (kdialogTool) program() string { return "kdialog" }

// rich makes s safe for kdialog, which renders every text as rich text and
// has no flag to turn that off: markup characters become entities, and the
// newlines left are the layout's own (request fields had theirs escaped by
// escape), which become <br>.
func rich(s string) string {
	return strings.ReplaceAll(html.EscapeString(s), "\n", "<br>")
}

// richDialog is the text of a dialog as kdialog renders it: the same lines
// as plain, with the heading and the emphasized rows' values in <b>. Every
// piece of text is escaped by rich first and the tags are added around it, so
// nothing a requester wrote can open or close one.
func richDialog(d dialog) string {
	if d.heading == "" && len(d.rows) == 0 {
		return rich(d.plain())
	}
	var b strings.Builder
	if d.heading != "" {
		b.WriteString("<b>" + rich(d.heading) + "</b><br><br>")
	}
	if len(d.rows) == 0 {
		b.WriteString(rich(d.text))
		return b.String()
	}
	for _, r := range d.rows {
		v := rich(r.value)
		if r.mark != MarkNone {
			v = "<b>" + v + "</b>"
		}
		b.WriteString(rich(r.label) + ": " + v + "<br>")
	}
	b.WriteString("<br>" + rich(d.tail))
	return b.String()
}

func (kdialogTool) build(path string, d dialog) command {
	args := []string{"--title", rich(d.title)}
	switch d.kind {
	case dialogSecret:
		if d.visible {
			args = append(args, "--inputbox", richDialog(d))
		} else {
			args = append(args, "--password", richDialog(d))
		}
	case dialogChoose:
		args = append(args, "--radiolist", richDialog(d))
		for i, o := range d.options {
			state := "off"
			if i == d.def {
				state = "on"
			}
			args = append(args, fmt.Sprint(i+1), rich(noDash(o)), state)
		}
	case dialogConfirm:
		// A --yesno cannot default to no, and Escape answers like its no
		// button, so a confirmation is a list with Decline preselected.
		ok, cancel := d.buttons()
		args = append(args, "--radiolist", richDialog(d), "1", rich(cancel), "on", "2", rich(ok), "off")
	}
	return command{Path: path, Args: args}
}

// classify reads a confirmation from the list: only Confirm chosen and OK
// pressed confirms; Enter on the preselected Decline, Escape, closing the
// window and any other answer decline.
func (kdialogTool) classify(d dialog, r result) status {
	if d.kind == dialogConfirm {
		switch r.Exit {
		case 0:
			if i, ok := parseChoice(r.Stdout, 2); ok && i == 1 {
				return statusOK
			}
			return statusNo
		case 1:
			return statusNo
		}
		return statusFail
	}
	if r.Exit == 2 {
		return statusCancel
	}
	return exitOneIsNo(d, r.Exit)
}

// ---- osascript ----

type osascriptTool struct{}

func (osascriptTool) name() string    { return "osascript" }
func (osascriptTool) program() string { return "osascript" }

// build gives osascript its script on stdin. Every piece of text is an
// AppleScript string literal made by asString.
func (osascriptTool) build(path string, d dialog) command {
	var s strings.Builder
	ok, cancel := d.buttons()
	switch d.kind {
	case dialogSecret:
		hidden := " with hidden answer"
		if d.visible {
			hidden = ""
		}
		fmt.Fprintf(&s, `display dialog %s with title %s default answer ""%s buttons {%s, %s} default button %s cancel button %s with icon note`+"\n", asString(d.plain()), asString(d.title), hidden, asString(cancel), asString(ok), asString(ok), asString(cancel))
		s.WriteString("return text returned of result\n")
	case dialogChoose:
		items := make([]string, len(d.options))
		for i, o := range d.options {
			items[i] = asString(numbered(i, o))
		}
		fmt.Fprintf(&s, `set r to choose from list {%s} with prompt %s with title %s default items {%s} OK button name %s cancel button name %s without multiple selections allowed and without empty selection allowed`+"\n",
			strings.Join(items, ", "), asString(d.plain()), asString(d.title), items[d.def], asString(ok), asString(cancel))
		s.WriteString("if r is false then error number -128\n")
		s.WriteString("return item 1 of r\n")
	case dialogShow:
		fmt.Fprintf(&s, `display dialog %s with title %s buttons {%s, %s} default button %s cancel button %s with icon note`+"\n", asString(d.plain()), asString(d.title), asString(cancel), asString(ok), asString(ok), asString(cancel))
		s.WriteString("return button returned of result\n")
	case dialogConfirm:
		icon := "note"
		if d.removal() {
			icon = "caution"
		}
		fmt.Fprintf(&s, `display dialog %s with title %s buttons {%s, %s} default button %s cancel button %s with icon %s`+"\n", asString(d.plain()), asString(d.title), asString(cancel), asString(ok), asString(cancel), asString(cancel), icon)
		s.WriteString("return button returned of result\n")
	}
	return command{Path: path, Args: []string{"-"}, Stdin: []byte(s.String())}
}

// classify: Cancel is AppleScript error -128 ("User canceled."); on a
// question the cancel button is Decline.
func (osascriptTool) classify(d dialog, r result) status {
	switch {
	case r.Exit == 0:
		return statusOK
	case strings.Contains(string(r.Stderr), "(-128)"):
		if d.kind == dialogConfirm {
			return statusNo
		}
		return statusCancel
	}
	return statusFail
}

// asString makes s an AppleScript string literal that cannot end early or
// run over a line: quote and backslash are escaped, newline, return and tab
// become their escapes, and any other control or format character, or invalid
// UTF-8, is shown as a visible \xNN or \uNNNN (backslash doubled).
func asString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n == 1:
			fmt.Fprintf(&b, `\\x%02x`, s[i])
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsControl(r) && r < 0x100:
			fmt.Fprintf(&b, `\\x%02x`, r)
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Zl, r), unicode.Is(unicode.Zp, r):
			if r > 0xffff {
				fmt.Fprintf(&b, `\\U%08x`, r)
			} else {
				fmt.Fprintf(&b, `\\u%04x`, r)
			}
		default:
			b.WriteRune(r)
		}
		i += n
	}
	b.WriteByte('"')
	return b.String()
}
