package cortexdb

import (
	"strings"
	"testing"
	"time"
)

// The checks scan the whole graph, so what each row costs to read is the cost
// of the report. These tests hold the two reads that made it slow: the time
// columns handed to the driver as TIMESTAMP, and the edges walked in id order.

func TestGraphHealthLeavesNoTimestampToTheDriver(t *testing.T) {
	db, tools := provenanceBrain(t)
	entities(t, tools, "Ada", "Bob")
	writeRelation(t, tools, "", ToolRelationInput{From: "Ada", To: "Bob", Type: "knows"})
	if _, err := db.SQL().Exec(`INSERT INTO graph_edge_history (id, from_node_id, to_node_id, valid_to, retracted_at)
		VALUES ('h1', 'a', 'b', ?, ?)`, healthNow, healthNow); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{db.growthScanSQL("graph_nodes"), db.growthScanSQL("graph_edges"), db.supersessionHistorySQL()} {
		rows, err := db.SQL().Query(q)
		if err != nil {
			t.Fatal(err)
		}
		if !rows.Next() {
			t.Fatalf("%s: no row", q)
		}
		cols, _ := rows.Columns()
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		for i, v := range vals {
			if _, parsed := v.(time.Time); parsed {
				t.Errorf("%s: column %d was parsed by the driver into a time.Time", q, i)
			}
		}
		_ = rows.Close()
	}
}

// Each layout the engine writes must land on the same day as before: the
// driver used to parse them, nullableTime parses them now.
func TestGraphHealthGrowthReadsEveryStoredTimeLayout(t *testing.T) {
	db, tools := provenanceBrain(t)
	entities(t, tools, "a", "b", "c", "d", "e")
	backdateAll(t, db, "graph_nodes")
	backdateAll(t, db, "graph_edges")
	day := healthNow.AddDate(0, 0, -2)
	for i, at := range []any{
		day,                                   // written by the driver: Go's time.String layout
		day.Format("2006-01-02 15:04:05"),     // CURRENT_TIMESTAMP's layout
		day.Format(time.RFC3339Nano),          // RFC 3339 text
		day.Format("2006-01-02 15:04:05.999"), // fractional seconds, no zone
	} {
		id := writeRelation(t, tools, "", ToolRelationInput{From: string(rune('a' + i)), To: string(rune('b' + i)), Type: "related_to",
			Metadata: map[string]string{KeyProducer: ProducerLLMExtract}})
		if _, err := db.SQL().Exec(`UPDATE graph_edges SET recorded_at = ? WHERE id = ?`, at, id); err != nil {
			t.Fatal(err)
		}
	}
	// No recorded_at: growth falls back to created_at.
	id := writeRelation(t, tools, "", ToolRelationInput{From: "e", To: "a", Type: "related_to",
		Metadata: map[string]string{KeyProducer: ProducerLLMExtract}})
	if _, err := db.SQL().Exec(`UPDATE graph_edges SET recorded_at = NULL, created_at = ? WHERE id = ?`,
		day.Format("2006-01-02 15:04:05"), id); err != nil {
		t.Fatal(err)
	}
	r := runHealth(t, db, healthOpts())
	for _, p := range r.Growth.Producers {
		if p.Producer != ProducerLLMExtract {
			continue
		}
		if p.Edges != 5 || len(p.Days) != 1 || p.Days[0].Day != "2026-09-18" || p.Days[0].Count != 5 {
			t.Fatalf("producer growth = %+v, want 5 edges on 2026-09-18", p)
		}
		return
	}
	t.Fatalf("no growth for %s: %+v", ProducerLLMExtract, r.Growth)
}

func TestGraphHealthTemporalScanIsAPlainTableScan(t *testing.T) {
	db, _ := provenanceBrain(t)
	q, args := db.temporalEdgesSQL()
	rows, err := db.SQL().Query(`EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	scans := 0
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "INDEX") || strings.Contains(detail, "B-TREE") {
			t.Errorf("temporal scan plan: %q, want a plain scan of graph_edges", detail)
		}
		if strings.HasPrefix(detail, "SCAN") && strings.Contains(detail, "graph_edges") {
			scans++
		}
	}
	if scans != 1 {
		t.Errorf("temporal scan plan has %d scans of graph_edges, want 1", scans)
	}
}

// Rows come back in storage order once the query stops sorting them; the
// report still lists what it finds in edge-id order.
func TestGraphHealthTemporalReportsInEdgeIDOrder(t *testing.T) {
	db, tools := provenanceBrain(t)
	entities(t, tools, "Ann", "Bea", "Cy", "Dan")
	first := writeRelation(t, tools, "", ToolRelationInput{From: "Ann", To: "Bea", Type: "knows",
		Metadata: map[string]string{temporalValidFromProp: "2020-01-01", temporalValidToProp: "2019-01-01"}})
	second := writeRelation(t, tools, "", ToolRelationInput{From: "Cy", To: "Dan", Type: "knows",
		Metadata: map[string]string{temporalValidFromProp: "2020-01-01", temporalValidToProp: "2019-01-01"}})
	// Storage order: first, second. Byte order: second, first, which a
	// case-folding order would reverse.
	for id, to := range map[string]string{first: "edge:a", second: "edge:B"} {
		if _, err := db.SQL().Exec(`UPDATE graph_edges SET id = ? WHERE id = ?`, to, id); err != nil {
			t.Fatal(err)
		}
	}
	r := runHealth(t, db, healthOpts())
	got := []string{}
	for _, v := range r.Temporal.Violations {
		if v.Kind == "inverted_interval" {
			got = append(got, v.EdgeIDs...)
		}
	}
	if strings.Join(got, ",") != "edge:B,edge:a" {
		t.Errorf("inverted intervals reported as %v, want edge:B then edge:a", got)
	}
}
