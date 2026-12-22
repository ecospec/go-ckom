package cksql

import (
	"fmt"
	"strings"

	"github.com/MunMunMiao/go-ckom"
)

// constantSQL is unexported so an ordinary string value cannot convert to it.
type constantSQL string

// SQL is [Format] for a constant template. The template must be an untyped
// string constant: a string variable, a constant declared with type string, or a
// fmt.Sprintf result does not compile. Plain Go values in args are bound, while
// [Raw] fragments are embedded verbatim. Prefer SQL to Format and to the string
// methods of [ckom.Runner].
func SQL(tmpl constantSQL, args ...any) ckom.Fragment { return Format(string(tmpl), args...) }

// Format replaces SQL-code question marks with interpolated arguments.
// Use ?? for a literal question mark and Raw for trusted SQL in a slot.
// String arguments are bound as values. The template is trusted SQL: use [SQL]
// unless it is assembled at run time from trusted parts.
func Format(tmpl string, args ...any) ckom.Fragment {
	var fragments []ckom.Fragment
	start, arg := 0, 0
	for i := 0; i < len(tmpl); {
		s := tmpl[i:]
		switch {
		case s[0] == '?':
			fragments = append(fragments, Raw(tmpl[start:i]))
			i++
			if strings.HasPrefix(s, "??") {
				fragments = append(fragments, Raw("?"))
				i++
			} else {
				if arg == len(args) {
					return invalid(fmt.Sprintf("Format has a placeholder at byte %d without an argument", i-1))
				}
				fragments = append(fragments, interpolate(args[arg]))
				arg++
			}
			start = i
		case s[0] == '#' || strings.HasPrefix(s, "--"):
			end := strings.IndexByte(s, '\n')
			if end < 0 {
				end = len(s)
			}
			i += end
		case strings.HasPrefix(s, "/*"):
			end := blockEnd(s)
			if end < 0 {
				return invalid("Format has an unterminated block comment")
			}
			i += end
		case s[0] == '\'' || s[0] == '"' || s[0] == '`':
			end := quoteEnd(s)
			if end < 0 {
				return invalid(fmt.Sprintf("Format has an unterminated %q quote", s[0]))
			}
			i += end
		case s[0] == '$':
			end := 1
			for end < len(s) && wordByte(s[end]) {
				end++
			}
			if end < len(s) && s[end] == '$' {
				delimiter := s[:end+1]
				closing := strings.Index(s[len(delimiter):], delimiter)
				if closing < 0 {
					return invalid("Format has an unterminated heredoc")
				}
				i += 2*len(delimiter) + closing
			} else {
				i++
			}
		case identStartByte(s[0]):
			i++
			for i < len(tmpl) && (wordByte(tmpl[i]) || tmpl[i] == '$') {
				i++
			}
		case s[0] >= '0' && s[0] <= '9':
			i++
			for i < len(tmpl) && wordByte(tmpl[i]) {
				i++
			}
		default:
			i++
		}
	}
	if arg != len(args) {
		return invalid(fmt.Sprintf("Format used %d of %d arguments", arg, len(args)))
	}
	return Join("", append(fragments, Raw(tmpl[start:]))...)
}

func wordByte(c byte) bool {
	return identStartByte(c) || c >= '0' && c <= '9'
}

func identStartByte(c byte) bool {
	return c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

func blockEnd(s string) int {
	depth := 1
	for i := 2; i+1 < len(s); {
		switch s[i : i+2] {
		case "/*":
			depth++
			i += 2
		case "*/":
			i += 2
			depth--
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return -1
}

func quoteEnd(s string) int {
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case s[0]:
			if i+1 == len(s) || s[i+1] != s[0] {
				return i + 1
			}
			i++
		}
	}
	return -1
}
