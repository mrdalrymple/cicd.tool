package cli

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableColor makes a console act on color sequences, which an old one does only
// when asked, and reports whether it does.
func enableColor(file *os.File) bool {
	console := windows.Handle(file.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(console, &mode); err != nil {
		return false
	}
	return mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 ||
		windows.SetConsoleMode(console, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
