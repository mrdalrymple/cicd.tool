package cli

import (
	"fmt"
	"io"
	"os"
	"sync"

	"golang.org/x/term"
)

// liveLine wraps the serve output so one status line can be rewritten in
// place on a terminal. Any other write first ends the status line with a
// newline, so no output is lost or overwritten. When the output is not a
// terminal (a pipe or file), every status is an ordinary appended line.
type liveLine struct {
	mu     sync.Mutex
	w      io.Writer
	tty    bool
	active bool
}

func newLiveLine(w io.Writer) *liveLine {
	file, ok := w.(*os.File)
	return &liveLine{w: w, tty: ok && term.IsTerminal(int(file.Fd()))}
}

// Write implements io.Writer for all non-status output.
func (l *liveLine) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.active {
		l.active = false
		if _, err := io.WriteString(l.w, "\n"); err != nil {
			return 0, err
		}
	}
	return l.w.Write(p)
}

// Status shows text as the current status line, replacing the previous one
// when it is still the last thing written.
func (l *liveLine) Status(text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.tty {
		fmt.Fprintln(l.w, text)
		return
	}
	// Carriage return plus "erase line" replaces the old text in place.
	fmt.Fprint(l.w, "\r\x1b[2K"+text)
	l.active = true
}
