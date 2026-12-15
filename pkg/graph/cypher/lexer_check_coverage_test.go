package cypher

import (
	"testing"
)

func TestCypherLexerAndSemanticCheckCoverage(t *testing.T) {
	// 1. Lexer valid edge cases: comments, escapes, hex/octal/scientific numbers, backticks, all operators.
	validLex := []string{
		"// line comment\nMATCH (n:`My Label`) /* block\ncomment */ RETURN n.`prop``1`, 0x1A, 0o17, 1.5e-3, 'a\\n\\t\\r\\\\\\'\\\"\\u0041\\U00000042'",
		`RETURN "double \"quoted\" \b\f string", 1 <> 2, 1 != 2, 1 <= 2, 2 >= 1, 'a' =~ 'a'`,
		`MATCH (a)-[r:T*1..3]->(b) RETURN a, r, b`,
		`MATCH (a)<-[r]-(b) RETURN a, b`,
	}
	for _, q := range validLex {
		if _, err := Parse(q); err != nil {
			t.Errorf("Parse valid lex %q failed: %v", q, err)
		}
	}

	// Lexer error cases: unterminated string, unterminated backtick, unterminated block comment, bad escapes, bad hex/number, unexpected char.
	badLex := []string{
		`RETURN 'unterminated`,
		`RETURN "unterminated`,
		"RETURN `unterminated",
		`/* unterminated block comment`,
		`RETURN '\u12'`,
		`RETURN '\U1234'`,
		`RETURN 0x`,
		`RETURN 0o`,
		`RETURN 1e`,
		`RETURN @invalid`,
		`RETURN ~`,
		`RETURN !`,
	}
	for _, q := range badLex {
		if _, err := Parse(q); err == nil {
			t.Errorf("expected lex/parse error for %q", q)
		}
	}

	// 2. Semantic check() error branches across check.go.
	badSemantic := []string{
		// Mixed UNION / UNION ALL & mismatched columns
		`RETURN 1 AS a UNION RETURN 2 AS a UNION ALL RETURN 3 AS a`,
		`RETURN 1 AS a UNION RETURN 2 AS b`,
		`RETURN 1 AS a UNION RETURN 2 AS a, 3 AS b`,
		// Query ending without RETURN or RETURN not last
		`MATCH (n)`,
		`UNWIND [1, 2] AS x`,
		`RETURN 1 RETURN 2`,
		// Duplicate UNWIND var & undefined variables
		`WITH 1 AS x UNWIND [1] AS x RETURN x`,
		`RETURN unknownVar`,
		`MATCH (n) WHERE unknownVar = 1 RETURN n`,
		// Kind mismatches (node vs rel vs path)
		`MATCH (n)-[n]->(m) RETURN n`,
		`MATCH p = (n)-[r]->(m), (p) RETURN p`,
		`MATCH (a)-[r]->(b)-[r]->(c) RETURN r`,
		`MATCH (a)-[r*1..2]->(b)-[r]->(c) RETURN r`,
		// Var-length bounds errors
		`MATCH (a)-[*0..10]->(b) RETURN a`,
		// Aggregates in forbidden places & nested aggregates
		`MATCH (n) WHERE count(n) > 1 RETURN n`,
		`MATCH (n) RETURN count(count(n))`,
		`UNWIND [count(1)] AS x RETURN x`,
		// Unaliased expression in WITH, duplicate aliases
		`WITH 1 + 2 RETURN 1`,
		`RETURN 1 AS a, 2 AS a`,
		`WITH 1 AS a, 2 AS a RETURN a`,
		// Unknown function & wrong arity
		`RETURN noSuchFunc(1)`,
		`RETURN toLower(1, 2)`,
		`RETURN substring('abc')`,
		`RETURN range(1)`,
		// Invalid LIMIT expression
		`RETURN 1 AS a LIMIT count(1)`,
		// Quantifier / list comprehension variable shadowing or errors
		`RETURN [x IN unknownList | x]`,
		`RETURN ALL(x IN [1,2] WHERE unknownVar = x)`,
		// Label check / property / map / case with undefined var
		`RETURN CASE unknownVar WHEN 1 THEN 2 END`,
		`RETURN {a: unknownVar}`,
		`RETURN [1, 2][unknownIdx]`,
		`RETURN [1, 2][0..unknownEnd]`,
	}
	for _, q := range badSemantic {
		parsed, err := Parse(q)
		if err != nil {
			continue // parse-time rejection also covers parser/lexer error paths
		}
		if _, err := check(parsed); err == nil {
			t.Errorf("expected semantic error for %q", q)
		}
	}

	// Valid semantic queries exercising varKind.String(), UNION, WITH *, OPTIONAL MATCH, UNWIND, ORDER BY, DISTINCT.
	validSemantic := []string{
		`MATCH (a:Person)-[r:OWNS*1..3]->(b:Service) WITH *, count(b) AS cnt ORDER BY cnt DESC SKIP 0 LIMIT 5 RETURN a, cnt`,
		`MATCH p = (a)-[r]->(b) OPTIONAL MATCH (b)-[:USES]->(c) UNWIND [1, 2] AS n RETURN DISTINCT p, n`,
		`RETURN 1 AS a UNION ALL RETURN 2 AS a`,
	}
	for _, q := range validSemantic {
		parsed, err := Parse(q)
		if err != nil {
			t.Fatalf("Parse valid semantic %q: %v", q, err)
		}
		if _, err := check(parsed); err != nil {
			t.Errorf("check valid semantic %q failed: %v", q, err)
		}
	}
	for _, k := range []varKind{kValue, kNode, kRel, kRelList, kPath, kList} {
		if k.String() == "" {
			t.Errorf("empty varKind.String() for %d", k)
		}
	}
}
