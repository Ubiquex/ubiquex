package cli

import (
	"strings"
	"unicode/utf8"
)

// padStyled right-pads a possibly-styled string to width terminal
// columns, measuring by cellWidth so escape sequences do not count.
func padStyled(s string, width int) string {
	visible := cellWidth(s)
	if visible >= width {
		return s
	}
	return s + strings.Repeat(" ", width-visible)
}

// cellWidth is how many terminal columns a possibly-styled string
// occupies: escape sequences are free, and a multi-byte rune is one.
func cellWidth(s string) int {
	return utf8.RuneCountInString(stripANSI(s))
}

// stripANSI drops escape sequences, so a styled line can be measured
// against a terminal width.
func stripANSI(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '\x1b' {
			j := i + 1
			for j < len(s) && s[j] != 'm' {
				j++
			}
			i = j + 1
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}
