package wire

import (
	"strings"
	"unicode/utf8"
)

// CleanText replaces every half of a surrogate pair, which arrives as three
// bytes that are not valid UTF-8, with one U+FFFD. The UTF-16 length, and with
// it every entity offset, stays the same.
func CleanText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if r, n := utf8.DecodeRuneInString(s[i:]); r != utf8.RuneError || n > 1 {
			b.WriteString(s[i : i+n])
			i += n
			continue
		}
		b.WriteRune(utf8.RuneError)
		if s[i] == 0xED && i+2 < len(s) && s[i+1]&0xE0 == 0xA0 && s[i+2]&0xC0 == 0x80 {
			i += 2
		}
		i++
	}
	return b.String()
}

// CutText returns the longest prefix of at most n UTF-16 units that does not
// split a character.
func CutText(s string, n int) string {
	for i, r := range s {
		n--
		if r > 0xFFFF {
			n--
		}
		if n < 0 {
			return s[:i]
		}
	}
	return s
}
