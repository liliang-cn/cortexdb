package graph

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
)

func TestRDFTerm12AndSHACLPathsCoverage(t *testing.T) {
	ctx := context.Background()

	// 1. RDF 1.2 triple terms, canonical encoding/decoding, language tags, and datatype helpers.
	s := NewIRI("http://example.org/Alice")
	p := NewIRI("http://example.org/owns")
	o := NewIRI("http://example.org/Checkout")
	tt, err := NewTripleTerm(s, p, o)
	if err != nil {
		t.Fatalf("NewTripleTerm: %v", err)
	}
	if !tt.IsTripleTerm() {
		t.Fatalf("expected IsTripleTerm=true")
	}
	if s.IsTripleTerm() {
		t.Fatalf("expected IRI IsTripleTerm=false")
	}
	if _, _, _, err := tt.TripleTermParts(); err != nil {
		t.Fatalf("expected TripleTermParts nil err, got %v", err)
	}
	if _, _, _, err := s.TripleTermParts(); err == nil {
		t.Fatalf("expected IRI TripleTermParts error")
	}
	if _, _, err := decodeTripleTerm("not-a-triple"); err == nil {
		t.Errorf("expected error decoding malformed triple term")
	}
	if !isASCIIDigits("2026") || isASCIIDigits("20a6") {
		t.Errorf("unexpected isASCIIDigits results")
	}
	for _, tag := range []string{"en", "en-US", "zh-Hans-CN", "es-419", "de-CH-1996", "en-x-private", "x-private", "", "123", "en-", "en--US", "en-toolongtag123"} {
		_ = wellFormedLanguageTag(tag)
	}
	_ = rdfLiteralDatatype(NewTypedLiteral("1", XSDNamespace+"integer"))
	_ = rdfLiteralDatatype(NewLangLiteral("hi", "en"))
	_ = rdfLiteralDatatype(NewLiteral("plain"))

	// 2. SHACL property paths: inverse, sequence, alternative, zeroOrMore, oneOrMore, zeroOrOne.
	vs, err := core.New(filepath.Join(t.TempDir(), "shacl_paths_cov.db"), 0)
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

	dataTTL := `
@prefix ex: <http://example.org/> .
ex:a a ex:Node ; ex:p ex:b ; ex:alt ex:c .
ex:b ex:p ex:c ; ex:q ex:d .
ex:c ex:p ex:d .
`
	if _, err := gs.ImportRDF(ctx, strings.NewReader(dataTTL), "turtle"); err != nil {
		t.Fatalf("ImportRDF: %v", err)
	}

	shapesTTL := `
@prefix sh: <http://www.w3.org/ns/shacl#> .
@prefix ex: <http://example.org/> .

ex:PathShape a sh:NodeShape ;
  sh:targetClass ex:Node ;
  sh:property [ sh:path ( ex:p ex:q ) ; sh:minCount 1 ] ;
  sh:property [ sh:path [ sh:alternativePath ( ex:p ex:alt ) ] ; sh:minCount 1 ] ;
  sh:property [ sh:path [ sh:zeroOrMorePath ex:p ] ; sh:minCount 1 ] ;
  sh:property [ sh:path [ sh:oneOrMorePath ex:p ] ; sh:minCount 1 ] ;
  sh:property [ sh:path [ sh:zeroOrOnePath ex:p ] ; sh:minCount 1 ] ;
  sh:property [ sh:path [ sh:inversePath ex:p ] ; sh:maxCount 5 ] .
`
	report, err := gs.ValidateSHACL(ctx, turtleTriples(t, "paths", shapesTTL))
	if err != nil {
		t.Fatalf("ValidateSHACL paths: %v", err)
	}
	if !report.Conforms {
		t.Fatalf("expected SHACL paths shape to conform, got violations: %+v", report.Results)
	}
}
