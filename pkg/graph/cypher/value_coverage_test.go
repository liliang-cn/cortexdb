package cypher

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

func TestCypherValueNormalizeMaterializeEqualsCompareOrderAndKeys(t *testing.T) {
	now := time.Date(2026, 12, 15, 8, 0, 0, 0, time.UTC)
	d1 := Date{t: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)}
	d2 := Date{t: time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)}
	dt1 := DateTime{t: now}
	dt2 := DateTime{t: now.In(time.FixedZone("UTC+8", 8*3600))}
	dur1 := Duration{Months: 1, Days: 2, Seconds: 3, Nanos: 4}
	dur2 := Duration{Months: 1, Days: 2, Seconds: 3, Nanos: 5}

	n1 := &Node{ID: "n1", Labels: []string{"Service"}, raw: `{"port":8080,"ratio":1.5,"tags":["a"],"meta":{"k":1}}`}
	n2 := &Node{ID: "n2"}
	r1 := &Rel{ID: "r1", Type: "CALLS", StartID: "n1", EndID: "n2", raw: `{"ok":true}`}
	r2 := &Rel{ID: "r2", Type: "CALLS", StartID: "n2", EndID: "n1", raw: `{bad`}
	p1 := &Path{Nodes: []*Node{n1, n2}, Rels: []*Rel{r1}}
	p2 := &Path{Nodes: []*Node{n1, n2}, Rels: []*Rel{{ID: "r9"}}}

	// materialize & decodeProps (including malformed properties error).
	if err := materialize([]any{n1, r1, p1, map[string]any{"n": n2}}); err != nil {
		t.Fatalf("materialize valid: %v", err)
	}
	if n1.label() != "Service" || n2.label() != "" {
		t.Fatalf("unexpected labels: %q, %q", n1.label(), n2.label())
	}
	if err := materialize(r2); err == nil {
		t.Errorf("expected error for malformed rel properties")
	}
	if err := materialize(&Node{ID: "bad", raw: "{bad"}); err == nil {
		t.Errorf("expected error for malformed node properties")
	}
	if m, err := decodeProps("123"); err != nil || len(m) != 0 {
		t.Fatalf("decodeProps non-object: err=%v m=%+v", err, m)
	}
	if got := normalizeJSON(json.Number("not-a-num")); got != "not-a-num" {
		t.Fatalf("normalizeJSON bad number: %v", got)
	}
	if got := normalizeJSON(float64(2.5)); got != 2.5 {
		t.Fatalf("normalizeJSON float64: %v", got)
	}

	// NormalizeParam across all numeric, slice, map, time, and unsupported types.
	for _, v := range []any{
		nil, true, "hi", int64(1), int(2), int32(3), int16(4), int8(5),
		uint8(6), uint16(7), uint32(8), float32(9.0), float64(10.5),
		json.Number("42"), now, []string{"a", "b"},
		[]any{int(1), "x"}, map[string]any{"k": int(3)},
	} {
		if _, err := NormalizeParam(v); err != nil {
			t.Errorf("NormalizeParam(%T): %v", v, err)
		}
	}
	for _, bad := range []any{struct{}{}, []any{struct{}{}}, map[string]any{"k": struct{}{}}} {
		if _, err := NormalizeParam(bad); err == nil {
			t.Errorf("expected error for unsupported NormalizeParam(%T)", bad)
		}
	}

	// typeName, isNumber, toFloat, triOf.
	allTyped := []any{nil, true, int64(1), 1.5, "s", []any{}, map[string]any{}, n1, r1, p1, d1, dt1, dur1, struct{}{}}
	for _, v := range allTyped {
		if typeName(v) == "" {
			t.Errorf("empty typeName for %T", v)
		}
	}
	if !isNumber(int64(1)) || !isNumber(1.5) || isNumber("1") {
		t.Errorf("unexpected isNumber results")
	}
	if toFloat(int64(2)) != 2 || toFloat(2.5) != 2.5 || !math.IsNaN(toFloat("x")) {
		t.Errorf("unexpected toFloat results")
	}
	if triTrue.value() != true || triFalse.value() != false || triNull.value() != nil {
		t.Errorf("unexpected tri.value()")
	}

	// equals matrix across all types & null propagation.
	eqCases := []struct {
		a, b any
		want tri
	}{
		{nil, int64(1), triNull},
		{int64(2), int64(2), triTrue},
		{int64(2), 2.0, triTrue},
		{int64(2), "2", triFalse},
		{2.0, int64(2), triTrue},
		{2.0, 2.0, triTrue},
		{2.0, "2", triFalse},
		{"a", "a", triTrue},
		{true, false, triFalse},
		{[]any{int64(1), nil}, []any{int64(1), int64(2)}, triNull},
		{[]any{int64(1), int64(3)}, []any{int64(1), int64(2)}, triFalse},
		{[]any{int64(1)}, []any{int64(1), int64(2)}, triFalse},
		{[]any{int64(1)}, "not-list", triFalse},
		{map[string]any{"a": nil}, map[string]any{"a": int64(1)}, triNull},
		{map[string]any{"a": int64(1)}, map[string]any{"a": int64(2)}, triFalse},
		{map[string]any{"a": int64(1)}, map[string]any{"b": int64(1)}, triFalse},
		{map[string]any{"a": int64(1)}, "not-map", triFalse},
		{n1, n1, triTrue},
		{r1, r1, triTrue},
		{p1, p1, triTrue},
		{p1, p2, triFalse},
		{p1, &Path{Nodes: []*Node{n2, n1}, Rels: []*Rel{r1}}, triFalse},
		{p1, "not-path", triFalse},
		{d1, d1, triTrue},
		{dt1, dt1, triTrue},
		{dt1, dt2, triFalse},
		{dur1, dur1, triTrue},
		{struct{}{}, struct{}{}, triFalse},
	}
	for i, tc := range eqCases {
		if got := equals(tc.a, tc.b); got != tc.want {
			t.Errorf("equals case %d (%T,%T): got=%v want=%v", i, tc.a, tc.b, got, tc.want)
		}
	}

	// compare matrix including NaN, lists, dates, datetimes.
	if c, ok := compare(int64(1), int64(2)); !ok || c >= 0 {
		t.Errorf("compare int64: %v %v", c, ok)
	}
	if c, ok := compare(int64(1), 2.0); !ok || c >= 0 {
		t.Errorf("compare int/float: %v %v", c, ok)
	}
	if _, ok := compare(int64(1), math.NaN()); ok {
		t.Errorf("expected NaN compare false")
	}
	if _, ok := compare(math.NaN(), int64(1)); ok {
		t.Errorf("expected NaN compare false")
	}
	if _, ok := compare(1.0, math.NaN()); ok {
		t.Errorf("expected NaN compare false")
	}
	if c, ok := compare(2.0, int64(1)); !ok || c <= 0 {
		t.Errorf("compare float/int: %v %v", c, ok)
	}
	if c, ok := compare(2.0, 2.0); !ok || c != 0 {
		t.Errorf("compare float/float: %v %v", c, ok)
	}
	if c, ok := compare("a", "b"); !ok || c >= 0 {
		t.Errorf("compare string: %v %v", c, ok)
	}
	if c, ok := compare(false, true); !ok || c >= 0 {
		t.Errorf("compare bool: %v %v", c, ok)
	}
	if c, ok := compare(true, false); !ok || c <= 0 {
		t.Errorf("compare bool rev: %v %v", c, ok)
	}
	if c, ok := compare([]any{int64(1), int64(2)}, []any{int64(1), int64(3)}); !ok || c >= 0 {
		t.Errorf("compare list: %v %v", c, ok)
	}
	if c, ok := compare([]any{int64(1)}, []any{int64(1), int64(2)}); !ok || c >= 0 {
		t.Errorf("compare list len: %v %v", c, ok)
	}
	if _, ok := compare([]any{int64(1)}, []any{"x"}); ok {
		t.Errorf("expected incomparable list elems false")
	}
	if _, ok := compare([]any{int64(1)}, "not-list"); ok {
		t.Errorf("expected list vs string false")
	}
	if c, ok := compare(d1, d2); !ok || c >= 0 {
		t.Errorf("compare Date: %v %v", c, ok)
	}
	if c, ok := compare(dt1, dt2); !ok || c >= 0 {
		t.Errorf("compare DateTime offset: %v %v", c, ok)
	}
	if _, ok := compare(nil, int64(1)); ok {
		t.Errorf("expected nil compare false")
	}

	// orderCompare & groupKey across every value kind including NaN and equal int/float tie-break.
	orderVals := []any{
		map[string]any{"a": int64(1)}, map[string]any{"a": int64(2)}, map[string]any{"b": int64(1)},
		n1, n2, r1, r2,
		[]any{int64(1)}, []any{int64(1), int64(2)},
		p1, p2,
		dt1, dt2, d1, d2, dur1, dur2,
		"a", "b", false, true,
		int64(1), 1.0, int64(1<<55 + 1),
		math.NaN(), nil, struct{}{},
	}
	for i := range orderVals {
		_ = orderCompare(orderVals[i], orderVals[i])
		if i+1 < len(orderVals) {
			_ = orderCompare(orderVals[i], orderVals[i+1])
			_ = orderCompare(orderVals[i+1], orderVals[i])
		}
		if groupKey(orderVals[i]) == "" {
			t.Errorf("empty groupKey for %T", orderVals[i])
		}
	}
}

func TestCypherEvalExpressionsAndFunctions(t *testing.T) {
	n1 := &Node{
		ID:         "n1",
		Labels:     []string{"Person"},
		Content:    "fallback-content",
		Properties: map[string]any{"title": "Alice", "age": int64(30)},
		decoded:    true,
	}
	n2 := &Node{ID: "n2", Labels: []string{"Service"}, Properties: map[string]any{"name": "checkout"}, decoded: true}
	r1 := &Rel{
		ID: "r1", Type: "OWNS", StartID: "n1", EndID: "n2", Weight: 0.75,
		Properties: map[string]any{"since": int64(2024)},
		decoded:    true,
	}
	p1 := &Path{Nodes: []*Node{n1, n2}, Rels: []*Rel{r1}}

	ev := &evaluator{
		params: map[string]any{"p": int64(7), "nan": math.NaN(), "minInt": int64(math.MinInt64), "maxInt": int64(math.MaxInt64)},
		nodeAt: func(id string) (*Node, error) {
			if id == "n1" {
				return n1, nil
			}
			return n2, nil
		},
		now: time.Date(2026, 6, 15, 12, 30, 0, 0, time.UTC),
	}
	baseRow := row{
		"n":   n1,
		"r":   r1,
		"p":   p1,
		"m":   map[string]any{"k": "v", "num": int64(5)},
		"xs":  []any{int64(1), int64(2), int64(3), int64(4)},
		"nil": nil,
	}

	evalExpr := func(exprSrc string) (any, error) {
		q, err := Parse("RETURN " + exprSrc)
		if err != nil {
			t.Fatalf("Parse(%q): %v", exprSrc, err)
		}
		ret := q.Parts[0].Clauses[0].(*ProjectionClause)
		return ev.eval(ret.Items[0].Expr, baseRow)
	}

	validExprs := []string{
		// Literals, params, collections, indexing, slicing, properties
		`$p`, `{a: 1, b: 'x'}`, `[1, 2, 3]`,
		`n.name`, `n.content`, `n.created_at`, `n.updated_at`, `n.missing`,
		`r.weight`, `r.created_at`, `r.since`, `r.missing`,
		`m.k`, `m['k']`, `n['title']`, `nil.k`, `nil[0]`,
		`xs[0]`, `xs[-1]`, `xs[99]`, `xs[1..3]`, `xs[-2..]`, `xs[..2]`, `xs[3..1]`, `xs[null..2]`, `nil[0..1]`,
		// Unary, boolean, three-valued logic, comparisons, IN, string ops, regex
		`NOT true`, `NOT false`, `NOT null`, `-5`, `-1.5`, `-null`, `+5`, `+null`,
		`true AND false`, `true AND null`, `true AND true`,
		`true OR false`, `false OR null`, `false OR false`,
		`true XOR false`, `true XOR null`,
		`1 = 1`, `1 <> 2`, `1 <> null`, `1 < 2`, `2 > 1`, `2 <= 2`, `2 >= 2`,
		`$nan < 1`, `1 < $nan`, `'a' < 1`,
		`2 IN xs`, `9 IN xs`, `null IN xs`, `2 IN [null, 1]`, `2 IN null`,
		`'hello' STARTS WITH 'he'`, `'hello' ENDS WITH 'lo'`, `'hello' CONTAINS 'ell'`, `'hello' CONTAINS null`,
		`'abc123' =~ 'abc[0-9]+'`, `'abc123' =~ 'abc[0-9]+'`, `'abc' =~ null`,
		`null IS NULL`, `1 IS NOT NULL`,
		`n:Person`, `r:OWNS`, `nil:Person`,
		// Arithmetic & concatenation
		`1 + 2`, `1 + 2.5`, `'a' + 'b'`, `'a' + 1`, `1 + 'a'`, `[1] + [2]`, `[1] + 2`, `1 + [2]`, `1 + null`,
		`5 - 2`, `5 * 3`, `7 / 2`, `7 % 3`, `2 ^ 3`, `5.0 - 2.0`, `5.0 * 2.0`, `5.0 / 2.0`, `5.5 % 2.0`,
		`date('2026-01-10') + duration('P5D')`, `date('2026-01-10') - duration('P5D')`,
		// CASE & ListComp & Quantifiers
		`CASE 2 WHEN 1 THEN 'one' WHEN 2 THEN 'two' ELSE 'other' END`,
		`CASE 9 WHEN 1 THEN 'one' END`,
		`CASE WHEN false THEN 1 WHEN true THEN 2 ELSE 3 END`,
		`[x IN xs WHERE x > 1 | x * 2]`, `[x IN xs | x + 1]`, `[x IN nil | x]`,
		`ALL(x IN xs WHERE x > 0)`, `ALL(x IN xs WHERE x > 2)`, `ALL(x IN [true, null] WHERE x)`, `ALL(x IN nil WHERE x)`,
		`ANY(x IN xs WHERE x = 3)`, `ANY(x IN xs WHERE x = 9)`, `ANY(x IN [false, null] WHERE x)`,
		`NONE(x IN xs WHERE x > 9)`, `NONE(x IN xs WHERE x = 2)`, `NONE(x IN [false, null] WHERE x)`,
		`SINGLE(x IN xs WHERE x = 2)`, `SINGLE(x IN xs WHERE x > 1)`, `SINGLE(x IN xs WHERE x > 9)`, `SINGLE(x IN [true, null] WHERE x)`,
		// Scalar functions
		`id(n)`, `elementId(r)`, `id(null)`,
		`labels(n)`, `labels(null)`, `type(r)`, `type(null)`,
		`keys(n)`, `keys(r)`, `keys(m)`, `keys(null)`,
		`properties(n)`, `properties(r)`, `properties(m)`, `properties(null)`,
		`size(xs)`, `size('hello')`, `size(null)`, `length(p)`, `length('abc')`, `length(null)`,
		`char_length('héllo')`, `character_length(null)`,
		`nodes(p)`, `nodes(null)`, `relationships(p)`, `rels(p)`, `relationships(null)`,
		`startNode(r)`, `endNode(r)`, `startNode(null)`, `endNode(null)`,
		`coalesce(null, null, 'ok')`, `coalesce(null, null)`,
		`head(xs)`, `head([])`, `head(null)`,
		`last(xs)`, `last([])`, `last(null)`,
		`tail(xs)`, `tail([])`, `tail(null)`,
		`reverse(xs)`, `reverse('abcd')`, `reverse(null)`,
		`range(1, 5)`, `range(5, 1, -2)`, `range(1, 5, 2)`, `range(5, 1)`,
		`toLower('HeLLo')`, `toUpper('HeLLo')`, `lower(null)`, `upper(null)`,
		`trim('  hi  ')`, `lTrim('  hi')`, `rTrim('hi  ')`, `trim(null)`, `lTrim(null)`, `rTrim(null)`,
		`replace('a-b-c', '-', '_')`, `replace('abc', null, 'x')`,
		`substring('abcdef', 2)`, `substring('abcdef', 2, 3)`, `substring('abcdef', 99)`, `substring('abcdef', 2, 0)`, `substring(null, 1)`,
		`left('abcdef', 3)`, `left('ab', 9)`, `left('ab', 0)`, `left(null, 2)`,
		`right('abcdef', 3)`, `right('ab', 9)`, `right('ab', 0)`, `right(null, 2)`,
		`split('a,b,c', ',')`, `split('abc', '')`, `split(null, ',')`,
		`toString(42)`, `toString(1.5)`, `toString(true)`, `toString('s')`, `toString(date('2026-01-02'))`, `toString(null)`,
		`toInteger('42')`, `toInteger(42.9)`, `toInteger(42)`, `toInteger('nope')`, `toInteger(true)`, `toInteger(false)`, `toInteger(null)`,
		`toFloat('3.5')`, `toFloat(3)`, `toFloat(3.5)`, `toFloat('nope')`, `toFloat(null)`,
		`toBoolean('true')`, `toBoolean('false')`, `toBoolean('nope')`, `toBoolean(true)`, `toBoolean(null)`,
		`abs(-5)`, `abs(-2.5)`, `abs(null)`, `ceil(1.2)`, `ceil(2)`, `ceil(null)`,
		`floor(1.8)`, `floor(2)`, `floor(null)`,
		`round(1.6)`, `round(1.234, 2)`, `round(null)`,
		`sign(-3)`, `sign(0)`, `sign(4)`, `sign(-0.5)`, `sign(0.5)`, `sign(null)`,
		`sqrt(9)`, `sqrt(-1)`, `sqrt(null)`,
		`log(2.71828)`, `log(0)`, `log(null)`,
		`log10(100)`, `log10(0)`, `log10(null)`,
		`exp(1)`, `exp(null)`,
		`exists(n.title)`, `exists(n.missing)`,
		`isEmpty([])`, `isEmpty([1])`, `isEmpty('')`, `isEmpty('a')`, `isEmpty({})`, `isEmpty({a:1})`, `isEmpty(null)`,
		// Temporal functions
		`date()`, `date('2026-06-15')`, `date({year: 2026, month: 6, day: 15})`, `date(null)`,
		`datetime()`, `datetime('2026-06-15T10:00:00Z')`, `datetime({year: 2026, month: 6, day: 15, hour: 10})`, `datetime(null)`,
		`duration('P1Y2M3DT4H5M6S')`, `duration({days: 3, hours: 4})`, `duration(null)`,
		`date.truncate('month', date('2026-06-15'))`, `datetime.truncate('day', datetime('2026-06-15T10:20:30Z'))`,
		`datetime.fromepoch(1700000000, 0)`, `datetime.fromepochmillis(1700000000000)`,
		`duration.between(date('2026-01-01'), date('2026-03-15'))`,
		`duration.inMonths(date('2026-01-01'), date('2026-06-01'))`,
		`duration.inDays(date('2026-01-01'), date('2026-01-11'))`,
		`duration.inSeconds(datetime('2026-01-01T00:00:00Z'), datetime('2026-01-01T00:01:30Z'))`,
	}
	for _, exprSrc := range validExprs {
		if _, err := evalExpr(exprSrc); err != nil {
			t.Errorf("evalExpr(%q) failed: %v", exprSrc, err)
		}
	}

	// Runtime error branches (type errors, overflow, div-by-zero, bad regex, unknown param/var, etc.)
	errExprs := []string{
		`$missingParam`, `undefinedVar`, `NOT 1`, `-'a'`, `-$minInt`, `+'a'`,
		`1:Person`, `1.k`, `xs['bad']`, `m[1]`, `1[0]`, `1[0..1]`, `xs['a'..1]`,
		`1 AND true`, `1 IN 2`, `'a' =~ '[invalid'`,
		`true + false`, `'a' - 1`, `1 / 0`, `1 % 0`, `$maxInt + 1`, `$minInt - 1`, `$maxInt * 2`,
		`[x IN 1 | x]`, `ALL(x IN 1 WHERE x)`, `ALL(x IN [1] WHERE x)`,
		`id(1)`, `labels(1)`, `type(1)`, `keys(1)`, `properties(1)`,
		`size(1)`, `length(1)`, `nodes(1)`, `relationships(1)`, `startNode(1)`, `endNode(1)`,
		`head(1)`, `last(1)`, `tail(1)`, `reverse(1)`, `range(1, 5, 0)`, `range('a', 5)`,
		`toLower(1)`, `toUpper(1)`, `trim(1)`, `lTrim(1)`, `rTrim(1)`,
		`replace(1, 'a', 'b')`, `substring(1, 0)`, `substring('ab', -1)`, `substring('ab', 0, -1)`,
		`left(1, 2)`, `left('ab', -1)`, `right(1, 2)`, `right('ab', -1)`, `split(1, ',')`,
		`abs('a')`, `ceil('a')`, `floor('a')`, `round('a')`, `sign('a')`, `sqrt('a')`, `log('a')`, `log10('a')`, `exp('a')`,
		`isEmpty(1)`, `count(n)`,
	}
	for _, exprSrc := range errExprs {
		if _, err := evalExpr(exprSrc); err == nil {
			t.Errorf("expected runtime error for evalExpr(%q)", exprSrc)
		}
	}
}
