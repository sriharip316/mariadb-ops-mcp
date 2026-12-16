package redact

import (
	"strings"
	"unicode/utf8"
)

// RedactSQL replaces single- and double-quoted string literals and standalone numeric literals
// with '?' (§4.2, §5.1, §5.3), collapses whitespace runs, and truncates to maxChars runes.
func RedactSQL(sql string, maxChars int) string {
	if sql == "" {
		return ""
	}
	redacted := redactLiterals(sql, true)
	if maxChars > 0 {
		redacted = truncateRunes(redacted, maxChars)
	}
	return redacted
}

// RedactBlock redacts SQL literals across multi-line text (e.g. LATEST DETECTED DEADLOCK)
// while preserving line structure, and caps the result to maxBytes UTF-8 bytes.
func RedactBlock(text string, maxBytes int) string {
	if text == "" {
		return ""
	}
	redacted := redactLiterals(text, false)
	if maxBytes > 0 && len(redacted) > maxBytes {
		redacted = truncateUTF8Bytes(redacted, maxBytes)
	}
	return redacted
}

func redactLiterals(input string, collapseSpaces bool) string {
	var out strings.Builder
	out.Grow(len(input))

	n := len(input)
	inSpace := false
	emitSpace := func() {
		if collapseSpaces {
			if !inSpace && out.Len() > 0 {
				out.WriteByte(' ')
				inSpace = true
			}
		} else {
			out.WriteByte(' ')
		}
	}

	i := 0
	for i < n {
		c := input[i]

		// Whitespace handling
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if collapseSpaces {
				emitSpace()
			} else {
				out.WriteByte(c)
			}
			i++
			continue
		}
		inSpace = false

		// Quoted string literal ('...' or "...")
		if c == '\'' || c == '"' {
			quote := c
			i++
			for i < n {
				if input[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if input[i] == quote {
					if i+1 < n && input[i+1] == quote {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			out.WriteByte('?')
			continue
		}

		// Backtick-quoted identifier (`...`): never redact contents
		if c == '`' {
			start := i
			i++
			for i < n {
				if input[i] == '`' {
					if i+1 < n && input[i+1] == '`' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			out.WriteString(input[start:i])
			continue
		}

		// Standalone numeric literal (not part of an identifier such as t1, utf8mb4, col_2)
		if isDigit(c) && (i == 0 || !isIdentChar(input[i-1])) {
			j := i
			// Hex literal 0x...
			if c == '0' && j+1 < n && (input[j+1] == 'x' || input[j+1] == 'X') {
				j += 2
				for j < n && isHexDigit(input[j]) {
					j++
				}
			} else {
				for j < n && isDigit(input[j]) {
					j++
				}
				if j < n && input[j] == '.' && j+1 < n && isDigit(input[j+1]) {
					j++
					for j < n && isDigit(input[j]) {
						j++
					}
				}
				if j < n && (input[j] == 'e' || input[j] == 'E') {
					k := j + 1
					if k < n && (input[k] == '+' || input[k] == '-') {
						k++
					}
					if k < n && isDigit(input[k]) {
						j = k
						for j < n && isDigit(input[j]) {
							j++
						}
					}
				}
			}
			// If immediately followed by an identifier character (e.g. 123abc), treat as identifier token.
			if j < n && isIdentChar(input[j]) {
				out.WriteString(input[i:j])
				i = j
				continue
			}
			out.WriteByte('?')
			i = j
			continue
		}

		out.WriteByte(c)
		i++
	}

	res := out.String()
	if collapseSpaces {
		res = strings.TrimSpace(res)
	}
	return res
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isHexDigit(b byte) bool {
	return isDigit(b) || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

func truncateRunes(s string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxChars {
		return s
	}
	count := 0
	for idx := range s {
		if count == maxChars {
			return s[:idx] + "..."
		}
		count++
	}
	return s
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	suffix := "\n...[truncated]"
	if maxBytes <= len(suffix) {
		return s[:maxBytes]
	}
	limit := maxBytes - len(suffix)
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + suffix
}
