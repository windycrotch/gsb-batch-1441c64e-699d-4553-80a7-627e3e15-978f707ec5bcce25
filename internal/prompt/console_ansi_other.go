//go:build !windows

package prompt

import (
	"os"

	"golang.org/x/term"
)

// enableANSI reports whether out is a terminal that takes ANSI sequences:
// a terminal, and TERM is not "dumb". It changes nothing, so its restore does
// nothing.
func enableANSI(out *os.File) (bool, func()) {
	return term.IsTerminal(int(out.Fd())) && os.Getenv("TERM") != "dumb", func() {}
}
