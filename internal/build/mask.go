package build

import (
	"bytes"
	"io"
	"slices"
)

const masked = "***"

// masker replaces values in text that comes in parts, wherever the text is
// split. It is a safety net, not a guarantee: a value the step transforms, such
// as base64, is not found.
type masker struct {
	values [][]byte
	held   []byte // the end of the text so far, which may be the start of a value
	hidden int    // how much of held belongs to a value already replaced
}

func newMasker(env map[string]string) *masker {
	m := &masker{}
	for _, value := range env {
		if value != "" {
			m.values = append(m.values, []byte(value))
		}
	}
	return m
}

// add returns what can be shown once text is added. It holds back an end that
// may be the start of a value, so less than the longest value.
func (m *masker) add(text []byte) []byte {
	m.held = append(m.held, text...)
	end := len(m.held)
	for _, value := range m.values {
		for size := min(len(value)-1, len(m.held)); size > len(m.held)-end; size-- {
			if bytes.HasSuffix(m.held, value[:size]) {
				end = len(m.held) - size
				break
			}
		}
	}
	return m.show(end)
}

// rest returns what add held back, once no more text comes.
func (m *masker) rest() []byte { return m.show(len(m.held)) }

// show returns the held text up to end. No value that starts before end may be
// incomplete. Values that overlap are replaced as one, so that no part of
// either is left.
func (m *masker) show(end int) []byte {
	type span struct{ from, to int }
	var found []span
	for _, value := range m.values {
		for from := 0; from < end; from++ {
			next := bytes.Index(m.held[from:], value)
			if next < 0 || from+next >= end {
				break
			}
			from += next
			found = append(found, span{from, from + len(value)})
		}
	}
	slices.SortFunc(found, func(a, b span) int { return a.from - b.from })
	var shown []byte
	hidden := m.hidden // where the last value ends
	for _, value := range found {
		if value.from >= hidden {
			shown = append(shown, m.held[hidden:value.from]...)
			shown = append(shown, masked...)
		}
		hidden = max(hidden, value.to)
	}
	if hidden < end {
		shown = append(shown, m.held[hidden:end]...)
	}
	m.held = append([]byte(nil), m.held[end:]...)
	m.hidden = max(hidden-end, 0)
	return shown
}

// maskValues replaces every injected value in text with ***.
func maskValues(text string, env map[string]string) string {
	if text == "" || len(env) == 0 {
		return text
	}
	m := newMasker(env)
	shown := m.add([]byte(text))
	return string(append(shown, m.rest()...))
}

// maskingWriter passes on output with values replaced. What it still holds back
// at the end is never passed on, because it may be a part of a value.
type maskingWriter struct {
	to   io.Writer
	mask *masker
}

func maskTo(to io.Writer, env map[string]string) io.Writer {
	return &maskingWriter{to: to, mask: newMasker(env)}
}

func (w *maskingWriter) Write(text []byte) (int, error) {
	if shown := w.mask.add(text); len(shown) > 0 {
		if _, err := w.to.Write(shown); err != nil {
			return 0, err
		}
	}
	return len(text), nil
}
