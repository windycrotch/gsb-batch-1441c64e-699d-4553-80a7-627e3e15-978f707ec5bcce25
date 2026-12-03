package prompt

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableANSI turns on virtual terminal processing for the console output and
// reports whether it is on: a console that refuses it would print the
// sequences as text, so it gets none. The returned func puts the console mode
// back as it was found, so the console is not left in VT mode after the
// prompt (it does nothing when the mode was already on or was not changed).
func enableANSI(out *os.File) (bool, func()) {
	h := windows.Handle(out.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return false, func() {}
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true, func() {}
	}
	if windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) != nil {
		return false, func() {}
	}
	return true, func() { _ = windows.SetConsoleMode(h, mode) }
}
