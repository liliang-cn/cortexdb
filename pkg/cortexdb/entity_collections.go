package cortexdb

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/liliang-cn/cortexdb/v2/pkg/graph"
)

// Entity nodes and collections.
//
// An entity node's id is its normalised name (graphEntityNodeID), so "Acme"
// in one collection and "Acme" in another are one node, with the mention
// edges and relations of both. That is what makes a glossary work across a
// whole brain, and what let a graph walk confined to one collection reach the
// other collection's chunks through the shared node. The node now records
// which collections mention it, in the property below, and the walk keeps to
// entities the searched collection knows (entityKnownIn).
//
// The list is a union that grows with every ingest; delete_document_graph
// detaches the entity from the document but does not shrink the list.
// upsert_entities has no collection of its own: it adds the collections of
// the stored chunks it names (mergeMentionCollections). An entity with no
// list — written before this property existed, or by upsert_entities with
// no stored chunk — is known everywhere.
// A caller scope reads the same list (scopedNode), and is stricter: there an
// entity with no list is known nowhere.
//
// The node's type is the last writer's, whichever collection that was, so
// the node also records the type each collection's last write gave it
// (entityCollectionTypesKey), kept by the same writes as the list. A
// caller scope serves the type of a collection it may read, which no write
// of another collection, of a memory or of upsert_entities with no stored
// chunk can change.

// entityCollectionsKey is the entity node property that lists the
// collections whose chunks mention the entity.
const entityCollectionsKey = "collections"

// entityCollectionTypesKey is the entity node property that records, for
// each collection that lists the entity, the type its last write there
// gave it. Only the writes that list a collection change it; every other
// write keeps the stored record, whatever its own properties say.
const entityCollectionTypesKey = "collection_types"

// writtenTypes are, for the nodes whose type a write's stored declared type
// replaced (preserveDeclaredEntityTypes), the type the write itself gave.
type writtenTypes map[*graph.GraphNode]string

// typeOf is the type the write gave node: the one written down before its
// stored declared type replaced it, else the node's.
func (w writtenTypes) typeOf(node *graph.GraphNode) string {
	if nodeType, ok := w[node]; ok {
		return nodeType
	}
	return node.NodeType
}

// mergeEntityCollections adds collection to each node's list, keeping what
// prior writes recorded, and records for it the type the write gave the
// node (recordCollectionTypes, written). Mirrors mergeEntitySourceDocuments.
// Even when collection is empty, collections and collection_types stay
// engine-owned and never keep a caller-supplied metadata value.
func mergeEntityCollections(nodes []*graph.GraphNode, prior map[string]*graph.GraphNode, collection string, written writtenTypes) {
	var added []string
	if collection != "" {
		added = []string{collection}
	}
	for _, node := range nodes {
		if node.Properties == nil {
			node.Properties = map[string]interface{}{}
		}
		recordCollections(node, prior[node.ID], added)
		recordCollectionTypes(node, prior[node.ID], added, written.typeOf(node))
	}
}

// recordCollections sets node's collections list to the stored list unioned
// with added. Any caller-supplied value under entityCollectionsKey is dropped:
// with no stored list and no added collections, the key is removed.
func recordCollections(node, was *graph.GraphNode, added []string) {
	var before []string
	if was != nil && was.Properties != nil {
		before = toStringSlice(was.Properties[entityCollectionsKey])
	}
	merged := unionStrings(before, added)
	if len(merged) == 0 {
		delete(node.Properties, entityCollectionsKey)
		return
	}
	node.Properties[entityCollectionsKey] = merged
}

// recordCollectionTypes sets node's record of types to the stored one,
// with nodeType, the type the write gave, for each of collections. Not
// the node's own type when a stored declared type replaced it: that one
// may be another collection's. A generic type does not
// replace a declared one, as on the stored node
// (preserveDeclaredEntityTypes). With no collection the stored record is
// kept as it is, and a value the write itself carries under the key is
// dropped: no write that lists no collection can change what a collection
// gave.
func recordCollectionTypes(node, was *graph.GraphNode, collections []string, nodeType string) {
	types := map[string]string{}
	if was != nil {
		types = collectionTypesOf(was)
	}
	for _, collection := range collections {
		if nodeType != "" && (nodeType != genericEntityNodeType || types[collection] == "") {
			types[collection] = nodeType
		}
	}
	if len(types) == 0 {
		delete(node.Properties, entityCollectionTypesKey)
		return
	}
	node.Properties[entityCollectionTypesKey] = types
}

// collectionTypesOf is a copy of the node's record of types, read as the
// store returns it (a JSON object) or as a write left it. Anything else,
// such as a string a caller's metadata put there, is no record.
func collectionTypesOf(node *graph.GraphNode) map[string]string {
	types := map[string]string{}
	switch record := node.Properties[entityCollectionTypesKey].(type) {
	case map[string]string:
		maps.Copy(types, record)
	case map[string]any:
		for collection, nodeType := range record {
			if text, ok := nodeType.(string); ok {
				types[collection] = text
			}
		}
	}
	return types
}

// mergeMentionCollections adds to each node's list the collections of the
// chunks that mention it, keeping what prior writes recorded. edges are the
// mention edges of the write, from chunk to entity, and chunkCollections the
// collection of each stored chunk among them. Both collections and
// collection_types are engine-owned on every entity write: each always starts
// from the stored record, so a caller metadata key "collections" or
// "collection_types" is dropped even when the write names no stored chunk.
// The node's type is recorded for those collections (recordCollectionTypes),
// except on an entry under an alias, which changes nothing the entity says
// (keepCanonicalIdentity): its type is then the stored one, which another
// collection may have given. Every node keeps the stored record otherwise.
func mergeMentionCollections(nodes []*graph.GraphNode, prior map[string]*graph.GraphNode, edges []*graph.GraphEdge, chunkCollections map[string]string, aliased map[string]bool) {
	found := make(map[string][]string)
	for _, edge := range edges {
		if collection := chunkCollections[edge.FromNodeID]; collection != "" {
			found[edge.ToNodeID] = unionStrings(found[edge.ToNodeID], []string{collection})
		}
	}
	for _, node := range nodes {
		if node.Properties == nil {
			node.Properties = map[string]interface{}{}
		}
		listed := found[node.ID]
		if aliased[node.ID] {
			listed = nil
		}
		recordCollectionTypes(node, prior[node.ID], listed, node.NodeType)
		recordCollections(node, prior[node.ID], found[node.ID])
	}
}

// mentionChunkCollections reads the collection of each stored chunk the
// edges start from, on embeddings.collection_id. A chunk the store does not
// hold, such as a stub, is not in the map.
func (db *DB) mentionChunkCollections(ctx context.Context, edges []*graph.GraphEdge) (map[string]string, error) {
	ids := make([]string, 0, len(edges))
	for _, edge := range edges {
		ids = append(ids, edge.FromNodeID)
	}
	out := make(map[string]string, len(ids))
	for _, batch := range stringChunks(ids, 1) {
		placeholders, args := sqlPlaceholders(batch)
		rows, err := db.query(ctx, `SELECT e.id, c.name FROM embeddings e
			JOIN collections c ON c.id = e.collection_id
			WHERE e.id IN (`+placeholders+`)`, args...)
		if err == nil {
			err = eachRow(rows, func() error {
				var id, name string
				err := rows.Scan(&id, &name)
				out[id] = name
				return err
			})
		}
		if err != nil {
			return nil, fmt.Errorf("load mention chunk collections: %w", err)
		}
	}
	return out, nil
}

// entityKnownIn reports whether an entity with these collections may be
// walked through by a search confined to collection. No confinement, or an
// entity with no list, is a yes.
func entityKnownIn(collections []string, collection string) bool {
	if collection == "" || len(collections) == 0 {
		return true
	}
	for _, c := range collections {
		if c == collection {
			return true
		}
	}
	return false
}

// scopedNode is node as a caller whose knowledge rule is permits may see it,
// and false when it may not see it at all. Chunk, document and memory nodes
// follow the rules of their documents and memories (hiddenAmong,
// hiddenMemoryNodes) and pass as they are, and so does every node when
// there is no knowledge rule. Any other node, an entity or a node a tool
// wrote such as a decision, is served only when a collection it lists is
// permitted, and then keeps its id, its name and the type a permitted
// collection gave it (permittedType): its description and its stored type
// are the last writer's, whichever collection that was, and the store
// does not record which, and its other properties, its vector and the
// times of its last write come from the same writes. The name is bounded
// by the id, which every writer derives from it. A node that lists no
// collection is not served, since nothing says which collection it came
// from.
func scopedNode(node *graph.GraphNode, permits func(collection string) bool) (*graph.GraphNode, bool) {
	if _, memory := memoryIDFromGraphNode(node.ID); permits == nil || memory || isDocumentGraphNode(node) {
		return node, true
	}
	if !slices.ContainsFunc(toStringSlice(node.Properties[entityCollectionsKey]), permits) {
		return nil, false
	}
	served := *node
	served.NodeType = permittedType(node, permits)
	served.Vector = nil
	served.UpdatedAt, served.ValidFrom, served.RecordedAt = time.Time{}, time.Time{}, time.Time{}
	served.Properties = map[string]any{}
	if name, ok := node.Properties["name"]; ok {
		served.Properties["name"] = name
	}
	return &served, true
}

// permittedType is the type the first permitted collection, by name, gave
// the node and that is not the generic type, or else the generic type when
// a permitted collection gave it, or else none. It reads only what the
// writes of permitted collections recorded, and in an order no write
// changes.
func permittedType(node *graph.GraphNode, permits func(collection string) bool) string {
	types := collectionTypesOf(node)
	served := ""
	for _, collection := range slices.Sorted(maps.Keys(types)) {
		if !permits(collection) {
			continue
		}
		if nodeType := types[collection]; nodeType != genericEntityNodeType {
			return nodeType
		}
		served = genericEntityNodeType
	}
	return served
}

// servedTypeOf is, under a knowledge rule, the type a node is served with
// (scopedNode), for a walk to filter on that type rather than the stored
// one; nil, the stored type, without one.
func (db *DB) servedTypeOf(ctx context.Context) func(*graph.GraphNode) string {
	serve := db.servedNodeOf(ctx)
	if serve == nil {
		return nil
	}
	return func(node *graph.GraphNode) string {
		if served := serve(node); served != nil {
			return served.NodeType
		}
		return ""
	}
}

// servedNodeOf is, under a knowledge rule, node as the caller is served it
// (scopedNode), nil when it is not served; nil, the stored node, without
// one.
func (db *DB) servedNodeOf(ctx context.Context) func(*graph.GraphNode) *graph.GraphNode {
	scope, _ := callerScopeOf(ctx)
	if scope.Knowledge == nil {
		return nil
	}
	return func(node *graph.GraphNode) *graph.GraphNode {
		served, _ := scopedNode(node, scope.Knowledge)
		return served
	}
}

// isDocumentGraphNode reports whether a node is a chunk or document node of
// a document, which follows its document's rules rather than an entity's.
// It is decided by the id, which ingest derives from the document id
// (graphDocumentNodeID, graphChunkNodeID), and not by the node's type, which
// is the last writer's: an entity a writer typed "document" or "chunk" took
// the document branch and was served whole, with the description another
// collection wrote, to a caller confined to a collection that knows it.
func isDocumentGraphNode(node *graph.GraphNode) bool {
	docID, _ := node.Properties["document_id"].(string)
	return isDocumentNodeID(node.ID, docID)
}

// isDocumentNodeID reports whether id is the document node of docID or one
// of its chunk nodes.
func isDocumentNodeID(id, docID string) bool {
	if docID == "" {
		return false
	}
	return id == graphDocumentNodeID(docID) || strings.HasPrefix(id, "chunk:"+docID+":")
}
