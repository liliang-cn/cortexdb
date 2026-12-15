package graph

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liliang-cn/cortexdb/v2/pkg/core"
)

func setupExportGraph(t *testing.T) (*core.SQLiteStore, *GraphStore) {
	t.Helper()
	ctx := context.Background()
	store, err := core.New(filepath.Join(t.TempDir(), "export.db"), 4)
	if err != nil {
		t.Fatalf("core.New: %v", err)
	}
	if err := store.Init(ctx); err != nil {
		_ = store.Close()
		t.Fatalf("Init: %v", err)
	}
	g := NewGraphStore(store)
	if err := g.InitGraphSchema(ctx); err != nil {
		_ = store.Close()
		t.Fatalf("InitGraphSchema: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, g
}

func TestGraphExportImportRoundTripsAndFormatDetection(t *testing.T) {
	ctx := context.Background()
	_, src := setupExportGraph(t)

	for _, n := range []*GraphNode{
		{ID: "n1", NodeType: "Service", Content: "checkout", Vector: []float32{1, 0, 0, 0}, Properties: map[string]any{"tier": "p0"}},
		{ID: "n2", NodeType: "Database", Content: "payments", Vector: []float32{0, 1, 0, 0}, Properties: map[string]any{"engine": "pg"}},
	} {
		if err := src.UpsertNode(ctx, n); err != nil {
			t.Fatalf("UpsertNode %s: %v", n.ID, err)
		}
	}
	if err := src.UpsertEdge(ctx, &GraphEdge{
		ID: "e1", FromNodeID: "n1", ToNodeID: "n2", EdgeType: "DEPENDS_ON", Weight: 0.75,
		Properties: map[string]any{"since": "2026"},
	}); err != nil {
		t.Fatalf("UpsertEdge: %v", err)
	}

	for _, format := range []ExportFormat{FormatGraphML, FormatGEXF, FormatJSON} {
		t.Run(string(format), func(t *testing.T) {
			var buf bytes.Buffer
			if err := src.Export(ctx, &buf, format); err != nil {
				t.Fatalf("Export(%s): %v", format, err)
			}
			detected, err := DetectFormat(bytes.NewReader(buf.Bytes()))
			if err != nil || detected != format {
				t.Fatalf("DetectFormat(%s): err=%v got=%s", format, err, detected)
			}

			_, dst := setupExportGraph(t)
			if err := dst.Import(ctx, bytes.NewReader(buf.Bytes()), format); err != nil {
				t.Fatalf("Import(%s): %v", format, err)
			}
			gotN1, err := dst.GetNode(ctx, "n1")
			if err != nil || gotN1.Content != "checkout" || gotN1.NodeType != "Service" || len(gotN1.Vector) != 4 {
				t.Fatalf("imported n1 mismatch (%s): err=%v node=%+v", format, err, gotN1)
			}
			edges, err := dst.GetEdges(ctx, "n1", "out")
			if err != nil || len(edges) != 1 || edges[0].ToNodeID != "n2" {
				t.Fatalf("imported edges mismatch (%s): err=%v edges=%+v", format, err, edges)
			}
		})
	}

	// Unsupported format & decode error paths.
	var sink bytes.Buffer
	if err := src.Export(ctx, &sink, ExportFormat("yaml")); err == nil {
		t.Errorf("expected error for unsupported export format")
	}
	if err := src.Import(ctx, strings.NewReader("{}"), ExportFormat("yaml")); err == nil {
		t.Errorf("expected error for unsupported import format")
	}
	if _, err := DetectFormat(strings.NewReader("plain unknown text")); err == nil {
		t.Errorf("expected DetectFormat error on unknown input")
	}
	if err := src.ImportGraphML(ctx, strings.NewReader("<not-xml")); err == nil {
		t.Errorf("expected ImportGraphML decode error")
	}
	if err := src.ImportGEXF(ctx, strings.NewReader("<not-xml")); err == nil {
		t.Errorf("expected ImportGEXF decode error")
	}
	if err := src.ImportJSON(ctx, strings.NewReader("{bad json")); err == nil {
		t.Errorf("expected ImportJSON decode error")
	}
	badGraphML := `<?xml version="1.0"?><graphml><key id="d2" for="node" attr.name="vector" attr.type="string"/><graph id="G" edgedefault="directed"><node id="x"><data key="d2">not-a-vec</data></node></graph></graphml>`
	if err := src.ImportGraphML(ctx, strings.NewReader(badGraphML)); err == nil {
		t.Errorf("expected ImportGraphML invalid vector error")
	}
	badGEXF := `<?xml version="1.0"?><gexf version="1.3"><graph mode="static" defaultedgetype="directed"><attributes class="node"><attribute id="2" title="vector" type="string"/></attributes><nodes><node id="x" label="x"><attvalues><attvalue for="2" value="bad-vec"/></attvalues></node></nodes></graph></gexf>`
	if err := src.ImportGEXF(ctx, strings.NewReader(badGEXF)); err == nil {
		t.Errorf("expected ImportGEXF invalid vector error")
	}
}
