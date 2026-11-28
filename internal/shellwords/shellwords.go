// Package shellwords splits a command line into arguments without a shell.
//
// fauxgy runs commands directly, so nothing expands variables or interprets
// operators. Split refuses any input that a real shell would treat
// differently. That keeps a command line from doing something on the local
// host that its text does not show.
package shellwords

import (
	"errors"
	"fmt"
	"strings"
)

// ErrEmpty reports a command line with no words.
var ErrEmpty = errors.New("the command line is empty")

// Split splits s into words with POSIX quoting rules. Single quotes keep
// every character. Double quotes allow backslash escapes. A backslash outside
// quotes keeps the next character.
//
// Split returns an error for an unterminated quote, and for an unquoted shell
// operator or expansion: ; & | < > ` $ ( ) and for $ or ` in double quotes.
func Split(s string) ([]string, error) {
	var words []string
	var cur strings.Builder
	inWord := false
	i := 0
	for i < len(s) {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
			i++
		case c == '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("a single quote is not closed")
			}
			cur.WriteString(s[i+1 : i+1+end])
			inWord = true
			i += end + 2
		case c == '"':
			i++
			closed := false
			for i < len(s) {
				d := s[i]
				if d == '"' {
					closed = true
					i++
					break
				}
				if d == '$' || d == '`' {
					return nil, fmt.Errorf("%q in double quotes is not expanded here: use single quotes", string(d))
				}
				if d == '\\' && i+1 < len(s) {
					switch n := s[i+1]; n {
					case '"', '\\', '$', '`':
						cur.WriteByte(n)
						i += 2
						continue
					case '\n':
						i += 2
						continue
					}
				}
				cur.WriteByte(d)
				i++
			}
			if !closed {
				return nil, errors.New("a double quote is not closed")
			}
			inWord = true
		case c == '\\':
			if i+1 >= len(s) {
				return nil, errors.New("the command line ends with a backslash")
			}
			if s[i+1] != '\n' {
				cur.WriteByte(s[i+1])
				inWord = true
			}
			i += 2
		case strings.IndexByte(";&|<>`$()", c) >= 0:
			return nil, fmt.Errorf("the shell operator %q is not allowed outside quotes: no shell runs this command line", string(c))
		default:
			cur.WriteByte(c)
			inWord = true
			i++
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	if len(words) == 0 {
		return nil, ErrEmpty
	}
	return words, nil
}
