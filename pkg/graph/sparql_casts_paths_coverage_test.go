package graph

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
)

func TestSPARQLCastsFunctionsPathsAndFormsCoverage(t *testing.T) {
	ctx := context.Background()
	vs, err := core.New(filepath.Join(t.TempDir(), "sparql_cov.db"), 0)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	defer func() { _ = vs.Close() }()
	if err := vs.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	gs := NewGraphStore(vs)
	if err := gs.InitGraphSchema(ctx); err != nil {
		t.Fatalf("InitGraphSchema: %v", err)
	}

	ttl := `
@prefix ex: <http://example.org/> .
@prefix xsd: <http://www.w3.org/2001/XMLSchema#> .

ex:a ex:name "Alice"@en ;
     ex:age "30"^^xsd:integer ;
     ex:score "9.5"^^xsd:double ;
     ex:active "true"^^xsd:boolean ;
     ex:joined "2024-03-15T10:20:30Z"^^xsd:dateTime ;
     ex:knows ex:b ;
     ex:likes ex:c .
ex:b ex:name "Bob"@en ;
     ex:age "25"^^xsd:integer ;
     ex:knows ex:c .
ex:c ex:name "Carol"@fr ;
     ex:age "40"^^xsd:integer ;
     ex:knows ex:d .
ex:d ex:name "Dave" .
`
	if _, err := gs.ImportRDF(ctx, strings.NewReader(ttl), "turtle"); err != nil {
		t.Fatalf("ImportRDF: %v", err)
	}

	queries := []string{
		// XSD casts (valid + invalid error-to-unbound + unknown IRI function)
		`PREFIX xsd: <http://www.w3.org/2001/XMLSchema#>
		 PREFIX ex: <http://example.org/>
		 SELECT
		   (xsd:string(ex:a) AS ?s1) (xsd:string(42) AS ?s2) (xsd:string(true) AS ?s3) (xsd:string("hi"@en) AS ?sErr)
		   (xsd:boolean("true") AS ?b1) (xsd:boolean("0") AS ?b2) (xsd:boolean(1) AS ?b3) (xsd:boolean("nope") AS ?bErr)
		   (xsd:integer("42") AS ?i1) (xsd:integer(3.9) AS ?i2) (xsd:integer(true) AS ?i3) (xsd:integer("bad") AS ?iErr)
		   (xsd:decimal("12.34") AS ?d1) (xsd:decimal(false) AS ?d2) (xsd:decimal("bad") AS ?dErr)
		   (xsd:float("1.5e2") AS ?f1) (xsd:float("NaN") AS ?f2) (xsd:float("INF") AS ?f3) (xsd:float("bad") AS ?fErr)
		   (xsd:double("2.5") AS ?db1) (xsd:double(true) AS ?db2) (xsd:double("bad") AS ?dbErr)
		   (xsd:dateTime("2025-01-02T03:04:05Z") AS ?dt1) (xsd:dateTime("bad") AS ?dtErr)
		   (ex:unknownFn(1, 2) AS ?uErr)
		 WHERE { ex:a ex:age ?a }`,

		// String, numeric, hash, date, type, and conditional functions
		`PREFIX ex: <http://example.org/>
		 SELECT
		   (STRLEN("hello") AS ?l)
		   (SUBSTR("abcdef", 2, 3) AS ?sub)
		   (UCASE("abc") AS ?u) (LCASE("ABC") AS ?lo)
		   (STRSTARTS("hello", "he") AS ?st) (STRENDS("hello", "lo") AS ?en) (CONTAINS("hello", "ell") AS ?cn)
		   (STRBEFORE("a-b-c", "-") AS ?bf) (STRAFTER("a-b-c", "-") AS ?af)
		   (ENCODE_FOR_URI("a b/c") AS ?enc) (CONCAT("a", "-", "b") AS ?cat)
		   (LANGMATCHES("en-US", "en") AS ?lm) (REGEX("abc123", "[0-9]+") AS ?rx) (REPLACE("a-b", "-", "_") AS ?rp)
		   (ABS(-5) AS ?ab) (ROUND(1.6) AS ?rd) (CEIL(1.2) AS ?cl) (FLOOR(1.8) AS ?fl) (RAND() AS ?rn)
		   (YEAR(?dt) AS ?yr) (MONTH(?dt) AS ?mo) (DAY(?dt) AS ?dy)
		   (HOURS(?dt) AS ?hr) (MINUTES(?dt) AS ?mn) (SECONDS(?dt) AS ?sc) (TIMEZONE(?dt) AS ?tz) (TZ(?dt) AS ?tzs)
		   (MD5("abc") AS ?h1) (SHA1("abc") AS ?h2) (SHA256("abc") AS ?h3) (SHA384("abc") AS ?h4) (SHA512("abc") AS ?h5)
		   (COALESCE(?missing, "fallback") AS ?co) (IF(?age > 20, "adult", "minor") AS ?ifv)
		   (ISIRI(?s) AS ?ii) (ISBLANK(?s) AS ?ib) (ISLITERAL(?name) AS ?il) (ISNUMERIC(?age) AS ?in)
		   (BOUND(?age) AS ?bd) (DATATYPE(?age) AS ?dtp) (LANG(?name) AS ?lg) (STR(?s) AS ?sv)
		   (STRLANG("bonjour", "fr") AS ?sl) (STRDT("123", <http://www.w3.org/2001/XMLSchema#integer>) AS ?sdt)
		   (UUID() AS ?uu) (STRUUID() AS ?suu) (BNODE() AS ?bn) (IRI("http://example.org/x") AS ?ir)
		   (sameTerm(?s, ex:a) AS ?sm) (NOW() AS ?nw)
		 WHERE { ?s ex:name ?name ; ex:age ?age ; ex:joined ?dt }`,

		// Property paths: sequence (/), alternative (|), inverse (^), zero-or-more (*), one-or-more (+), zero-or-one (?), negated (!)
		`PREFIX ex: <http://example.org/> SELECT ?x WHERE { ex:a ex:knows/ex:knows ?x }`,
		`PREFIX ex: <http://example.org/> SELECT ?x WHERE { ex:a (ex:knows|ex:likes) ?x }`,
		`PREFIX ex: <http://example.org/> SELECT ?x WHERE { ex:b ^ex:knows ?x }`,
		`PREFIX ex: <http://example.org/> SELECT ?x WHERE { ex:a ex:knows* ?x }`,
		`PREFIX ex: <http://example.org/> SELECT ?x WHERE { ex:a ex:knows+ ?x }`,
		`PREFIX ex: <http://example.org/> SELECT ?x WHERE { ex:a ex:knows? ?x }`,
		`PREFIX ex: <http://example.org/> SELECT ?x WHERE { ex:a !(ex:age|ex:score) ?x }`,
		`PREFIX ex: <http://example.org/> SELECT ?x WHERE { ex:a !^ex:knows ?x }`,

		// Aggregates, GROUP BY, HAVING, VALUES, OPTIONAL, UNION, MINUS, EXISTS, NOT EXISTS, BIND, ASK, CONSTRUCT, DESCRIBE
		`PREFIX ex: <http://example.org/>
		 SELECT ?s (COUNT(?o) AS ?c) (SUM(?age) AS ?sum) (AVG(?age) AS ?avg) (MIN(?age) AS ?mn) (MAX(?age) AS ?mx) (GROUP_CONCAT(?name; SEPARATOR=",") AS ?gc) (SAMPLE(?name) AS ?sp)
		 WHERE { ?s ex:name ?name ; ex:age ?age . OPTIONAL { ?s ex:knows ?o } }
		 GROUP BY ?s HAVING (COUNT(?o) >= 0) ORDER BY DESC(?sum) LIMIT 5 OFFSET 0`,
		`PREFIX ex: <http://example.org/> SELECT ?s WHERE { VALUES ?s { ex:a ex:b } ?s ex:name ?n }`,
		`PREFIX ex: <http://example.org/> SELECT ?s WHERE { { ?s ex:knows ex:b } UNION { ?s ex:likes ex:c } }`,
		`PREFIX ex: <http://example.org/> SELECT ?s WHERE { ?s ex:name ?n MINUS { ?s ex:likes ?x } }`,
		`PREFIX ex: <http://example.org/> SELECT ?s WHERE { ?s ex:name ?n FILTER EXISTS { ?s ex:knows ?o } }`,
		`PREFIX ex: <http://example.org/> SELECT ?s WHERE { ?s ex:name ?n FILTER NOT EXISTS { ?s ex:likes ?o } }`,
		`PREFIX ex: <http://example.org/> ASK { ex:a ex:knows ex:b }`,
		`PREFIX ex: <http://example.org/> CONSTRUCT { ?s ex:connected ?o } WHERE { ?s ex:knows+ ?o }`,
		`PREFIX ex: <http://example.org/> DESCRIBE ex:a`,
		// SPARQL Update forms
		`PREFIX ex: <http://example.org/> INSERT DATA { ex:e ex:name "Eve" . ex:e ex:knows ex:a . }`,
		`PREFIX ex: <http://example.org/> DELETE { ex:e ex:knows ex:a } INSERT { ex:e ex:knows ex:b } WHERE { ex:e ex:knows ex:a }`,
		`PREFIX ex: <http://example.org/> DELETE WHERE { ex:e ex:knows ?o }`,
		`PREFIX ex: <http://example.org/> DELETE DATA { ex:e ex:name "Eve" }`,
	}

	for i, q := range queries {
		_ = gs.SPARQLMutates(ctx, q)
		res, err := gs.ExecuteSPARQL(ctx, q)
		if err != nil {
			t.Errorf("SPARQL query %d failed: %v\n%s", i, err, q)
			continue
		}
		if res == nil {
			t.Errorf("SPARQL query %d returned nil result", i)
		}
	}
}
