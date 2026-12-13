package main

import "strings"

// SplitArgs tokenizes a Windows command line into individual arguments using
// the same rules as the C runtime / CommandLineToArgvW:
//
//   - arguments are separated by spaces or tabs;
//   - a double quote starts or ends a quoted run, and the quotes are removed;
//   - backslashes are literal unless they immediately precede a double quote,
//     where 2n backslashes yield n backslashes and 2n+1 backslashes yield
//     n backslashes followed by a literal quote.
//
// It is used for the -args flag, so that
// `-args "xxx --some -args 123"` becomes four separate arguments while
// `-args "-user \"a b\""` keeps the embedded space.
func SplitArgs(s string) []string {
	var (
		args    []string
		cur     strings.Builder
		inQuote bool
		started bool
	)

	flush := func() {
		if started || cur.Len() > 0 {
			args = append(args, cur.String())
			cur.Reset()
			started = false
		}
	}

	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inQuote {
				cur.WriteByte(c)
			} else {
				flush()
			}
			i++

		case c == '"':
			inQuote = !inQuote
			started = true
			i++

		case c == '\\':
			// Count the run of backslashes; only the ones directly before a
			// double quote are escape characters.
			n := 0
			for i < len(s) && s[i] == '\\' {
				n++
				i++
			}
			if i < len(s) && s[i] == '"' {
				cur.WriteString(strings.Repeat(`\`, n/2))
				started = true
				if n%2 == 1 {
					// Odd count: the backslash escapes the quote.
					cur.WriteByte('"')
					i++
				}
			} else {
				cur.WriteString(strings.Repeat(`\`, n))
				started = true
			}

		default:
			cur.WriteByte(c)
			started = true
			i++
		}
	}
	flush()

	return args
}
