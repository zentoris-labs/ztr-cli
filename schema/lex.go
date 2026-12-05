package schema

import (
	"fmt"
	"strings"
)

// tokenKind is the lexical class of a token. The lexer knows just enough PostgreSQL
// syntax to find statement boundaries and keywords; it is not a parser.
type tokenKind int

const (
	tokWord   tokenKind = iota // an unquoted identifier or keyword
	tokIdent                   // a "quoted identifier"
	tokString                  // a '...' or E'...' string constant
	tokDollar                  // a $tag$ ... $tag$ string constant
	tokNumber                  // a numeric constant
	tokParam                   // a $1 positional parameter
	tokSemi                    // ;
	tokLParen                  // (
	tokRParen                  // )
	tokComma                   // ,
	tokDot                     // .
	tokOp                      // any other punctuation, one byte at a time
)

// token is one lexical token. start and end are byte offsets into the source; line is
// the 1-based line the token starts on.
type token struct {
	kind  tokenKind
	start int
	end   int
	line  int
	// up is the upper-cased text of a tokWord or a tokNumber, or the one byte of a
	// punctuation token.
	up string
	// value is the decoded content of a tokString or tokIdent, or the body of a tokDollar.
	value string
}

// comment is a -- line comment. Block comments are skipped without being recorded,
// because only a line comment can carry a directive.
type comment struct {
	text  string
	start int
	line  int
}

// syntaxError is a lexing or splitting failure: an unterminated quote, comment or dollar
// quote, or a BEGIN ATOMIC body that cannot be delimited.
type syntaxError struct {
	line int
	msg  string
}

func (e *syntaxError) Error() string { return fmt.Sprintf("line %d: %s", e.line, e.msg) }

// lex splits src into tokens and line comments in one linear pass. It fails on the first
// unterminated construct.
func lex(src string) ([]token, []comment, error) {
	var (
		toks     []token
		comments []comment
		line     = 1
		n        = len(src)
	)
	// A leading UTF-8 byte order mark is not SQL; skip it so it does not glue onto the
	// first keyword.
	i := 0
	if strings.HasPrefix(src, "\ufeff") {
		i = len("\ufeff")
	}
	if l, ok := bareCR(src); ok {
		return nil, nil, &syntaxError{l, "a carriage return without a line feed; use LF or CRLF line endings"}
	}
	emit := func(kind tokenKind, start, end, startLine int) {
		toks = append(toks, token{kind: kind, start: start, end: end, line: startLine})
	}
	for i < n {
		c := src[i]
		switch {
		case c == '\n':
			line++
			i++
		case c == ' ' || c == '\t' || c == '\r' || c == '\f' || c == '\v':
			i++
		case c == '-' && i+1 < n && src[i+1] == '-':
			end := strings.IndexByte(src[i:], '\n')
			if end < 0 {
				end = n
			} else {
				end += i
			}
			comments = append(comments, comment{text: src[i:end], start: i, line: line})
			i = end
		case c == '/' && i+1 < n && src[i+1] == '*':
			startLine := line
			depth := 1
			j := i + 2
			for depth > 0 {
				switch {
				case j >= n:
					return nil, nil, &syntaxError{startLine, "unterminated /* comment"}
				case src[j] == '/' && j+1 < n && src[j+1] == '*':
					depth++
					j += 2
				case src[j] == '*' && j+1 < n && src[j+1] == '/':
					depth--
					j += 2
				default:
					if src[j] == '\n' {
						line++
					}
					j++
				}
			}
			i = j
		case c == '\'':
			startLine := line
			end, value, nl, err := scanString(src, i, false)
			if err != nil {
				return nil, nil, &syntaxError{startLine, err.Error()}
			}
			toks = append(toks, token{kind: tokString, start: i, end: end, line: startLine, value: value})
			line += nl
			i = end
		case c == '"':
			startLine := line
			end, value, nl, ok := scanQuotedIdent(src, i)
			if !ok {
				return nil, nil, &syntaxError{startLine, "unterminated quoted identifier"}
			}
			toks = append(toks, token{kind: tokIdent, start: i, end: end, line: startLine, value: value})
			line += nl
			i = end
		case c == '$':
			if i+1 < n && isDigit(src[i+1]) {
				j := i + 1
				for j < n && isDigit(src[j]) {
					j++
				}
				emit(tokParam, i, j, line)
				i = j
				continue
			}
			tagEnd, ok := scanDollarTag(src, i)
			if !ok {
				emit(tokOp, i, i+1, line)
				i++
				continue
			}
			tag := src[i:tagEnd]
			body := strings.Index(src[tagEnd:], tag)
			if body < 0 {
				return nil, nil, &syntaxError{line, "unterminated dollar-quoted string"}
			}
			end := tagEnd + body + len(tag)
			startLine := line
			line += strings.Count(src[i:end], "\n")
			toks = append(toks, token{kind: tokDollar, start: i, end: end, line: startLine, value: src[tagEnd : tagEnd+body]})
			i = end
		case isIdentStart(c):
			j := i + 1
			for j < n && isIdentChar(src[j]) {
				j++
			}
			if j == i+1 && (c == 'E' || c == 'e') && j < n && src[j] == '\'' {
				startLine := line
				end, value, nl, err := scanString(src, j, true)
				if err != nil {
					return nil, nil, &syntaxError{startLine, err.Error()}
				}
				toks = append(toks, token{kind: tokString, start: i, end: end, line: startLine, value: value})
				line += nl
				i = end
				continue
			}
			toks = append(toks, token{kind: tokWord, start: i, end: j, line: line, up: strings.ToUpper(src[i:j])})
			i = j
		case isDigit(c) || (c == '.' && i+1 < n && isDigit(src[i+1])):
			j := i + 1
			for j < n && (isIdentChar(src[j]) || src[j] == '.') && src[j] != '$' {
				j++
			}
			toks = append(toks, token{kind: tokNumber, start: i, end: j, line: line, up: strings.ToUpper(src[i:j])})
			i = j
		default:
			kind := tokOp
			switch c {
			case ';':
				kind = tokSemi
			case '(':
				kind = tokLParen
			case ')':
				kind = tokRParen
			case ',':
				kind = tokComma
			case '.':
				kind = tokDot
			}
			toks = append(toks, token{kind: kind, start: i, end: i + 1, line: line, up: src[i : i+1]})
			i++
		}
	}
	return toks, comments, nil
}

// scanString scans a string constant whose opening quote is at src[q]. A doubled quote
// is an escaped quote; with backslashes set (an E'...' string) a backslash escapes the
// next byte. It returns the offset just past the closing quote, the decoded value
// (backslash escapes are kept as the escaped byte, which is enough for comparing simple
// labels) and the number of newlines inside.
func scanString(src string, q int, backslashes bool) (int, string, int, error) {
	var b strings.Builder
	nl := 0
	for j := q + 1; j < len(src); j++ {
		c := src[j]
		switch {
		case c == '\'' && j+1 < len(src) && src[j+1] == '\'':
			b.WriteByte('\'')
			j++
		case c == '\'':
			// Two constants separated only by whitespace holding a newline are one
			// constant, and the continuation keeps the first part's escape mode.
			if k, ok := quoteContinuation(src, j+1); ok {
				nl += strings.Count(src[j+1:k], "\n")
				j = k
				continue
			}
			return j + 1, b.String(), nl, nil
		case c == '\\' && backslashes && j+1 < len(src):
			j++
			if src[j] == '\n' {
				nl++
			}
			b.WriteByte(src[j])
		default:
			if c == '\n' {
				nl++
			}
			b.WriteByte(c)
		}
	}
	return 0, "", 0, fmt.Errorf("unterminated string constant")
}

// quoteContinuation reports whether a string constant that closed just before src[k]
// continues, as the PostgreSQL scanner reads it: horizontal whitespace and -- comments,
// a newline, then any whitespace and -- comments (each ending in a newline), then a
// quote. It returns the offset of that quote.
func quoteContinuation(src string, k int) (int, bool) {
	for k < len(src) {
		if c := src[k]; c == ' ' || c == '\t' || c == '\f' || c == '\v' {
			k++
		} else if c == '-' && k+1 < len(src) && src[k+1] == '-' {
			e := strings.IndexAny(src[k:], "\r\n")
			if e < 0 {
				return 0, false
			}
			k += e // the comment ends at the newline, which the check below needs
		} else {
			break
		}
	}
	if k >= len(src) || (src[k] != '\n' && src[k] != '\r') {
		return 0, false
	}
	for k++; k < len(src); {
		switch c := src[k]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			k++
		case c == '-' && k+1 < len(src) && src[k+1] == '-':
			e := strings.IndexAny(src[k:], "\r\n")
			if e < 0 {
				return 0, false
			}
			k += e + 1
		case c == '\'':
			return k, true
		default:
			return 0, false
		}
	}
	return 0, false
}

// bareCR returns the line of the first carriage return not followed by a line feed.
// PostgreSQL ends a -- comment at a lone CR while line-based readers do not, so such a
// file could be read two ways; it is refused instead.
func bareCR(src string) (int, bool) {
	line := 1
	for i := 0; i < len(src); i++ {
		switch src[i] {
		case '\n':
			line++
		case '\r':
			if i+1 >= len(src) || src[i+1] != '\n' {
				return line, true
			}
		}
	}
	return 0, false
}

// scanQuotedIdent scans a "quoted identifier" whose opening quote is at src[q]; a doubled
// quote is an escaped quote.
func scanQuotedIdent(src string, q int) (int, string, int, bool) {
	var b strings.Builder
	nl := 0
	for j := q + 1; j < len(src); j++ {
		c := src[j]
		switch {
		case c == '"' && j+1 < len(src) && src[j+1] == '"':
			b.WriteByte('"')
			j++
		case c == '"':
			return j + 1, b.String(), nl, true
		default:
			if c == '\n' {
				nl++
			}
			b.WriteByte(c)
		}
	}
	return 0, "", 0, false
}

// scanDollarTag reports whether a dollar-quote opening tag ($$ or $tag$) starts at
// src[i], and returns the offset just past it. A tag follows identifier rules but cannot
// contain '$'.
func scanDollarTag(src string, i int) (int, bool) {
	j := i + 1
	if j < len(src) && src[j] != '$' {
		if !isIdentStart(src[j]) {
			return 0, false
		}
		j++
		for j < len(src) && isIdentChar(src[j]) && src[j] != '$' {
			j++
		}
	}
	if j < len(src) && src[j] == '$' {
		return j + 1, true
	}
	return 0, false
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// isIdentStart reports whether c can start an unquoted identifier. Bytes of multi-byte
// UTF-8 characters count as letters, as they do in PostgreSQL.
func isIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c >= 0x80
}

func isIdentChar(c byte) bool { return isIdentStart(c) || isDigit(c) || c == '$' }
