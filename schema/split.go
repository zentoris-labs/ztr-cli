package schema

// Statement is one SQL statement of a migration file.
type Statement struct {
	// SQL is the statement exactly as written in the file, from its first token to its
	// last, without the terminating semicolon. Comments inside it are kept; comments
	// before it are not part of it.
	SQL string
	// Line is the 1-based line of the file the statement starts on.
	Line int
	// RunsAlone is true when the statement must run on its own, outside any transaction:
	// either PostgreSQL refuses it inside a transaction block (CREATE INDEX CONCURRENTLY,
	// VACUUM, ...), or it is ALTER TYPE ... ADD VALUE, whose new label cannot be used
	// until it is committed.
	RunsAlone bool

	tokens []token
	// timeoutMs and lockTimeoutMs are a declarative statement's own time limits; 0 is
	// the run's (see DeclarativeStatement).
	timeoutMs, lockTimeoutMs int64
}

// Split splits a file's SQL into statements as PostgreSQL reads them: a semicolon ends
// a statement unless it is inside a comment (line, or block with nesting), a string
// constant ('...' or E'...', including one continued on a later line, which keeps its
// escape mode), a quoted identifier, a dollar-quoted string ($$...$$ or $tag$...$tag$),
// parentheses, or the BEGIN ATOMIC ... END body of a CREATE FUNCTION or CREATE
// PROCEDURE. The SQL is literal: nothing is substituted. Comment-only input yields no
// statements.
//
// Split fails on an unterminated comment, string, quoted identifier or dollar quote, on
// a carriage return not followed by a line feed, on a BEGIN ATOMIC body not closed by
// END before the end of the input, and on text other than a semicolon after the END of
// a BEGIN ATOMIC body, naming the line.
func Split(sql string) ([]Statement, error) {
	toks, _, err := lex(sql)
	if err != nil {
		return nil, err
	}
	return splitTokens(sql, toks)
}

// caseAsName holds the tokens after which CASE is a column label, not an expression:
// a bare label (SELECT 1 case FROM ...) is followed by punctuation or a clause keyword.
var caseAsName = map[string]bool{
	"FROM": true, "WHERE": true, "GROUP": true, "ORDER": true, "HAVING": true,
	"LIMIT": true, "OFFSET": true, "UNION": true, "INTERSECT": true, "EXCEPT": true,
	"RETURNING": true, "INTO": true, "WINDOW": true, "FETCH": true, "FOR": true,
}

// splitTokens groups tokens into statements and fills in RunsAlone. It fails closed on
// a BEGIN ATOMIC body it cannot delimit with certainty: one still open at the end of the
// file, or one followed by more of the same statement after its END.
func splitTokens(src string, toks []token) ([]Statement, error) {
	var (
		stmts   []Statement
		cur     []token
		parens  int
		blocks  int
		closed  bool     // a BEGIN ATOMIC body of this statement has ended
		leading []string // the first four words, to recognize CREATE [OR REPLACE] FUNCTION
	)
	flush := func() {
		if len(cur) > 0 {
			stmts = append(stmts, newStatement(src, cur))
		}
		cur, parens, blocks, closed, leading = nil, 0, 0, false, nil
	}
	for k, t := range toks {
		if t.kind == tokSemi && parens == 0 && blocks == 0 {
			flush()
			continue
		}
		if closed {
			return nil, &syntaxError{t.line, "text after the END of a BEGIN ATOMIC body; end the statement with a semicolon"}
		}
		cur = append(cur, t)
		switch t.kind {
		case tokLParen:
			parens++
		case tokRParen:
			if parens > 0 {
				parens--
			}
		case tokWord:
			if len(leading) < 4 {
				leading = append(leading, t.up)
			}
			if parens != 0 || !isRoutineDefinition(leading) {
				break
			}
			// After "." or AS the word is a name (c.case, AS case, e.end), not a keyword.
			if prev := cur[max(len(cur)-2, 0)]; len(cur) >= 2 && (prev.kind == tokDot || (prev.kind == tokWord && prev.up == "AS")) {
				break
			}
			// Inside a routine definition, BEGIN ATOMIC opens a block, END closes one, and
			// CASE (which also ends with END) opens one only when already inside a block
			// and not used as a bare label. A bare BEGIN opens nothing: it may be a
			// routine's name.
			switch t.up {
			case "BEGIN":
				if k+1 < len(toks) && toks[k+1].kind == tokWord && toks[k+1].up == "ATOMIC" {
					blocks++
				}
			case "CASE":
				if blocks > 0 && !(k+1 < len(toks) && labelFollows(toks[k+1])) {
					blocks++
				}
			case "END":
				if blocks > 0 {
					blocks--
					closed = blocks == 0
				}
			}
		}
	}
	if blocks > 0 {
		return nil, &syntaxError{cur[0].line, "a BEGIN ATOMIC body is not closed by END before the end of the file"}
	}
	flush()
	return stmts, nil
}

// labelFollows reports whether the token after a CASE shows that the CASE is a bare
// column label.
func labelFollows(t token) bool {
	switch t.kind {
	case tokSemi, tokComma, tokRParen:
		return true
	case tokWord:
		return caseAsName[t.up]
	}
	return false
}

// isRoutineDefinition reports whether a statement's leading words are CREATE [OR
// REPLACE] FUNCTION or PROCEDURE.
func isRoutineDefinition(w []string) bool {
	routine := func(s string) bool { return s == "FUNCTION" || s == "PROCEDURE" }
	switch {
	case len(w) >= 2 && w[0] == "CREATE" && routine(w[1]):
		return true
	case len(w) >= 4 && w[0] == "CREATE" && w[1] == "OR" && w[2] == "REPLACE" && routine(w[3]):
		return true
	}
	return false
}

func newStatement(src string, toks []token) Statement {
	s := Statement{
		SQL:    src[toks[0].start:toks[len(toks)-1].end],
		Line:   toks[0].line,
		tokens: toks,
	}
	s.RunsAlone = nonTransactional(toks) != "" || addedEnumLabel(toks) != nil
	return s
}
