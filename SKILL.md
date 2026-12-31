---
name: cortexdb
description: Use CortexDB for local-first AI memory, vector search, RAG, knowledge graphs, SPARQL/RDFS/SHACL, corpus-to-graph workflows, external structured-data import (CSV / SQL dumps), and MCP/tool calling. Use when working with CortexDB, embeddings, memory, RAG, GraphRAG, knowledge graph, RDF, SPARQL, SHACL, data import, CSV/SQL dump import, memoryflow, graphflow, importflow, or MCP tools.
---

# CortexDB Skill

CortexDB is a pure-Go, single-file AI memory and knowledge graph library built on SQLite.

## Current Architecture

Use the right layer:

```text
pkg/cortexdb
  Main public DB facade: vectors, text search, knowledge, memory, KnowledgeMemory, KG, tools, MCP.

pkg/memoryflow
  Agent memory workflow: transcript ingest, recall, wake-up layers, diary, promotion.

pkg/graphflow
  Corpus-to-graph workflow: extraction schema, build, analyze, report, export, HTML.

pkg/importflow
  External structured-data import (CSV / MySQL-PG dumps) into RAG + knowledge-graph foundations, AI-assisted mapping optional.

pkg/connector
  Live data sources → importflow with desensitization: schema introspection, PII
  classification, a human-signed MaskingPlan, CDC.

pkg/agentmem
  SQL-backed agent memory: typed memories, banks, mental models, context slots;
  no embedder (FTS5 trigram + importance/decay ranking).

pkg/hindsight
  Optional recall-strategy plugin for memoryflow (bank/entity/keyword cues, KG enrichment).

pkg/semantic-router
  Optional pre-retrieval intent routing (embedding-based, sparse/lexical, or hybrid).

pkg/graph
  Low-level graph engine: property graph, RDF triples/quads, SPARQL, RDFS, SHACL.

pkg/core
  Storage engine (SQLite by default, PostgreSQL + pgvector by DSN), embeddings, FTS5,
  vector indexes, chat/session primitives.
```

Default recommendation:

- Use `pkg/cortexdb` for application code.
- Use `pkg/memoryflow` for chat/session/agent memory workflows.
- Use `pkg/graphflow` for document/corpus-to-graph extraction and report/export workflows.
- Use `pkg/graph` only for low-level RDF/SPARQL/RDFS/SHACL or property graph control.

## API Selection Cheat Sheet

Choose by the job to be done:

| Scenario | Start with | What it really does |
| --- | --- | --- |
| Store vectors, FTS5, or run simple TopK retrieval | `pkg/cortexdb` `Quick()`; drop to `pkg/core` only if needed | Thinnest layer for pure retrieval without knowledge or memory semantics. |
| Document RAG or knowledge-base QA | `SaveKnowledge` + `SearchKnowledge` | Ingest chunks, builds retrieval artifacts, can attach entities and relations, then runs semantic or lexical GraphRAG retrieval. |
| User preferences, session memory, or long-term memory | `SaveMemory` + `SearchMemory` | Resolves a memory bucket from `scope` / `user` / `session` / `namespace`, stores memory, then uses semantic retrieval or lexical fallback. |
| Retrieve both memory and knowledge and assemble prompt context | `db.KnowledgeMemory().Recall()` or `BuildContextPack()` | Runs memory recall and knowledge recall, then fuses entities, chunks, and context into one packed response. |
| Full chat-assistant memory workflow | `pkg/memoryflow` | Turns transcripts into episodic memories, supports recall, wake-up layers, and end-of-session promotion. |
| RDF, SPARQL, RDFS, or SHACL work | Knowledge graph APIs in `pkg/cortexdb` | Standard graph surface for upsert, find, query, import, export, validation, inference, and explanation. |
| Build a graph from documents, code, or other corpora and analyze it | `pkg/graphflow` | Runs the fixed pipeline `detect -> extract -> build -> analyze -> report -> export`. |
| Import external CSV or MySQL/PG SQL dumps into RAG + knowledge graph | `pkg/importflow` `New().Run()` / `AutoImport()` | Parses a source into records, routes columns via a `MappingPlan` to RAG content and KG entities/relations, with optional AI mapping inference and triple extraction. |
| Typed objects, governed writes, or composable object sets | Ontology APIs in `pkg/cortexdb` | Activates a schema that validates every write, then exposes actions, object sets, typed tool generation and schema diffing. |
| Expose CortexDB to an agent or MCP client | `db.GraphRAGTools()` or `db.NewMCPServer()`; `importflow.NewMCPServer()` for import tools | Wraps the high-level APIs as tool definitions or an MCP server rather than introducing a second implementation path. |

## How To Choose

- If the input is a document and the goal is QA or retrieval, use `SaveKnowledge` / `SearchKnowledge`.
- If the input is dialogue, user preference, or session state, use `SaveMemory` / `SearchMemory`.
- If you do not want to hand-assemble prompt context, use `KnowledgeMemory`.
- If you need startup context or multi-layer wake-up memory for an assistant, use `memoryflow`.
- If you need standard RDF semantics, SPARQL, inference, or SHACL validation, use the knowledge graph APIs.
- If you need to transform a corpus into a graph and then analyze or export it, use `graphflow`.
- If you only need to expose the same capabilities to another agent, use tools or MCP instead of rebuilding the logic.

## Short Mental Model

- Engine layer: `pkg/core` + `pkg/graph`
- Application facade: `pkg/cortexdb`
- Higher-level workflows: `KnowledgeMemory`, `memoryflow`, `graphflow`, `importflow` (+ `connector`)
- Standalone agent memory without an embedder: `agentmem`
- Optional plugins: `hindsight` (memoryflow recall strategy), `semantic-router` (intent routing)
- Agent exposure layer: `GraphRAGTools`, MCP

## Common Compositions

- Chat assistant: `memoryflow.IngestTranscript -> memoryflow.WakeUpLayers -> memoryflow.CloseSession`
- Enterprise knowledge-base QA: `SaveKnowledge -> SearchKnowledge`
- Personal assistant memory: `SaveMemory -> KnowledgeMemory.Recall`
- Graph question answering: `UpsertKnowledgeGraph -> QueryKnowledgeGraph -> ExplainKnowledgeGraphInference`
- Codebase knowledge graph: `graphflow.Pipeline.Run`

## Source Pointers

- Architecture and API selection overview: `README.md`, `README_CN.md`
- Knowledge APIs: `pkg/cortexdb/knowledge_api.go`
- Memory APIs: `pkg/cortexdb/memory_api.go`
- GraphRAG query path: `pkg/cortexdb/graphrag.go`
- KnowledgeMemory facade: `pkg/cortexdb/brain.go`
- Memory workflow service: `pkg/memoryflow/service.go`
- Corpus-to-graph pipeline: `pkg/graphflow/pipeline.go`
- External-data import: `pkg/importflow/importer.go`, `pkg/importflow/source_dump.go`, `pkg/importflow/mcp.go`
- Tool and MCP exposure: `pkg/cortexdb/graphrag_tool_defs.go`, `pkg/cortexdb/mcp.go`

## Install

```go
import "github.com/liliang-cn/cortexdb/v2/pkg/cortexdb"
```

## Core DB Usage

```go
db, err := cortexdb.Open(cortexdb.DefaultConfig("KnowledgeMemory.db"))
if err != nil {
    return err
}
defer db.Close()

quick := db.Quick()
_, _ = quick.Add(ctx, []float32{0.1, 0.2, 0.9}, "SQLite is a single-file database.")
hits, _ := quick.Search(ctx, []float32{0.1, 0.2, 0.8}, 3)
_ = hits
```

### Small devices

`cortexdb.EmbeddedConfig(path)` is the configuration for a Raspberry Pi, an industrial gateway or a router-class ARM board — Linux with an MMU and a few hundred megabytes. It holds the HNSW index as SQ8 codes, keeps SQLite to a 1 MiB page cache on each of at most 4 connections with up to 64 MiB of the file memory-mapped and temporary b-trees in files, and saves the index snapshot every 10 minutes when it has changed, so a power cut costs at most that much rebuilding. On 100,000 768-d vectors a store opens from its snapshot in 0.28 s with a 193 MB heap and a 297 MB peak RSS. The same settings are fields on `Config` (`Quantization`, `Binary`, `Resources`, `SnapshotInterval`) for a mix of your own. `IndexTypeBinary` is the smallest index — 27.5 MB of heap at 100,000 vectors — but has no snapshot (each open scans the table twice) and needs `Binary.Oversample` raised for tightly clustered vectors. Without an embedder none of the vector settings matter; the SQLite limits are what bound memory. Run with `GOMEMLIMIT` set below the device's memory so the garbage collector works before the kernel does.

## Storage Backend (SQLite or PostgreSQL)

The DSN chooses the backend. Nothing else changes:

```go
db, _ := cortexdb.Open(cortexdb.DefaultConfig("/var/lib/cortexdb/brain.db"))        // SQLite (default)
db, _ = cortexdb.Open(cortexdb.DefaultConfig("postgres://u:pw@host:5432/cortex"))   // or PostgreSQL + pgvector
```

- A bare path still means a SQLite file, so existing configuration is unaffected.
- `PostgresStore` satisfies the same `BrainStore` contract as `SQLiteStore`:
  vectors, hybrid search, memory, RDF graph, SPARQL, ontology and the tool
  surface all run on either. `db.Dialect().Kind()` reports which.
- The registry (`core.RegisterStore` / `core.OpenBrainStore`) is compile-time,
  not a plugin system — storage is the hot path, and a process boundary would
  add an IPC round trip per search and make transactions impossible.
- Real differences: lexical search maps FTS5 `unicode61` → `tsvector @@
  plainto_tsquery('simple')` and the CJK trigram companion → `LIKE` + `pg_trgm`
  (`pkg/core/fts_postgres.go` carries the table); pgvector's HNSW index takes
  up to 2000 dimensions, or 4000 as `halfvec` (pgvector >= 0.7); a wider model
  falls back to an exact scan and says so (`IndexTypeBinary` indexes embeddings
  and messages, not graph nodes, up to 64,000);
  pgvector itself is optional and a missing extension degrades to the in-Go scan.
- PostgreSQL tests are opt-in and loudly skipped:
  `CORTEXDB_TEST_POSTGRES="postgres://..." go test ./...` turns them on in
  `pkg/core`, `pkg/graph`, `pkg/cortexdb`, `pkg/agentmem`, `pkg/graphflow`,
  `pkg/sqldialect` and `internal/pgtest`; without it the run skips them, naming
  what is uncovered (`pkg/connector`'s source/CDC tests take their own
  `CONNECTOR_PG_DSN` / `CONNECTOR_PG_REPL_DSN` / `CONNECTOR_MYSQL_*`). Most are parity tests — one body,
  both databases, same answer required — because the failure mode is silent.
- External retrieval lanes are a *different* seam from storage:
  `cortexdb.QuerySource` (`Name()` + `Search()`) registered with
  `WithQuerySource`, asked for as `QueryPrefetch{Kind: QueryPrefetchSource,
  Source: "<name>"}`. A source returns **ids and scores only** — content is
  hydrated from the brain, ids the brain lacks are dropped, candidates still
  pass the filter and the normal fusion, and a source error fails the query
  rather than silently shrinking the result set. `db.QuerySources()` lists the
  registered ones. Adapters live outside `pkg/` (see
  `examples/17_query_source`, Meilisearch over plain `net/http`).
- **Not** storage backends: Neo4j, Qdrant and similar. The graph is
  `graph_nodes`/`graph_edges` in the same database and the same transaction as
  the vectors, with SPARQL/RDFS/SHACL implemented over that SQL. `pkg/sqldialect`
  is dialect adaptation (placeholders, BLOB→BYTEA, error text, JSON accessors),
  not a query builder — it does not reach Cypher. Export instead and keep
  CortexDB as the system of record: `knowledge_graph_export` for RDF, and
  `cortexdb graph export-neo4j [out-dir]` for Neo4j — `nodes.csv` and
  `relationships.csv` for `neo4j-admin database import full` (labels
  `CortexNode` + the node type, typed property columns), or `--cypher` for an
  `import.cypher` of `UNWIND … MERGE` batches. It reads the shared brain under
  `CORTEXDB_REMOTE` through the paged `graph_export_page` tool (`kind`
  `nodes`/`edges`, `cursor`); in Go, `db.ExportNeo4j`. No vectors, no chunks.

## Knowledge and Memory

```go
_, _ = db.SaveKnowledge(ctx, cortexdb.KnowledgeSaveRequest{
    KnowledgeID: "apollo-plan",
    Title:       "Apollo launch plan",
    Content:     "Alice owns Apollo. Apollo ships on Friday.",
    ChunkSize:   24,
    Entities: []cortexdb.ToolEntityInput{
        {Name: "Alice", Type: "person", ChunkIDs: []string{"chunk:apollo-plan:000"}},
        {Name: "Apollo", Type: "project", ChunkIDs: []string{"chunk:apollo-plan:000"}},
    },
    Relations: []cortexdb.ToolRelationInput{
        {From: "Alice", To: "Apollo", Type: "owns"},
    },
})

resp, _ := db.SearchKnowledge(ctx, cortexdb.KnowledgeSearchRequest{
    Query:         "Who owns Apollo?",
    Keywords:      []string{"Apollo", "Alice", "owns"},
    RetrievalMode: cortexdb.RetrievalModeLexical,
    TopK:          3,
})
_ = resp.Context

_, _ = db.SaveMemory(ctx, cortexdb.MemorySaveRequest{
    MemoryID:  "style",
    UserID:    "user-1",
    Scope:     cortexdb.MemoryScopeUser,
    Namespace: "assistant",
    Content:   "User prefers concise status updates.",
})
```

No-embedder mode is supported. Use lexical retrieval plus LLM-planned `Keywords`, `AlternateQueries`, `EntityNames`, and `RetrievalMode`.

Retrieval mode `ppr` runs Personalized PageRank (HippoRAG 2 style) from the entities a question names, rank-fused with the first stage; tune it with `ppr: {fusion, damping, passage_seed_weight, edge_type_weights}`. Without an embedder, `auto` takes that walk whenever a knowledge search names an entity specific enough to start from (an entity mentioned in more than 10% of passages and more than 20 times, like a conversation's speaker, is not) and stays lexical otherwise — recall@5 through the public API, lexical → auto: 2WikiMultiHopQA 0.657 → 0.807, MuSiQue 0.457 → 0.542, LoCoMo 0.493 → 0.495, LongMemEval 0.861 → 0.862. `SaveKnowledge` builds the entity graph without an embedder too, and a title that reads as a name links every chunk of its document. With an embedder, `auto` runs the vector search first, walks the entity graph from the entities its top hits mention, and rank-fuses the two rankings, so a passage or memory the walk reaches comes in without sharing a word with the query (#272); `knowledge_search`, `memory_search` and `knowledge_memory_recall` all do it, a recall walks once from both stores' hits, and responses carry `graph_entities`. The walk weighs 0.3 against the vector search's 1 for a passage both returned and 0.7 for one only the walk reached (#274): at equal weight, hits matching on common entities reordered the head of the list on a live brain. recall@5, embeddinggemma, old → new `auto`: 2WikiMultiHopQA 0.661 → 0.775, MuSiQue 0.587 → 0.59, MuSiQue single-hop 0.887 → 0.91; on 51 labelled queries against a live-brain snapshot, MRR@5 0.643 (vector alone) → 0.664. `disable_graph` keeps the vector and keyword ranking alone; `retrieval_mode: "ppr"` still walks from the query's entities instead.

Documents can expire and carry a review decision. `ingest_document`, `knowledge_save` and `knowledge_update` take `expires_at` (RFC 3339); past it the document is left out of every search, chunk tool, graph walk and aggregate, and `sweep_expired` / `cortexdb-mcp-stdio --sweep-expired [--dry-run]` deletes expired documents and memories. The same writes, plus `memory_save` and `memory_update`, take `review_status` (`proposed`, `accepted`, `rejected`) with `reviewed_by`/`reviewed_at`; with `CORTEXDB_REVIEW_GATE=1` (or `WithReviewGate()`) proposed and rejected rows are left out of search and recall; `include_proposed: true` on `knowledge_search` or `aggregate_metadata` shows proposed documents too, each hit with `metadata._review_status`. The gate is a curation filter, not access control. The engine keeps these under its own keys (`_expires_at`, `_review_status`, …); a caller's `expires_at` or `review_status` metadata key is plain data. `ingest_document` hashes its content (`_content_sha256`): an identical re-ingest returns `unchanged`, and `dedupe: true` refuses a copy already stored in the same collection. `if_absent: true` writes only a new document id, and `if_sha256` only over the stored `_content_sha256` the caller read; a refused condition writes nothing and fails with a failed precondition (gRPC `FailedPrecondition`, HTTP 412). With an embedder it embeds like `knowledge_save`.

Images, recordings and videos are documents too: `ingest_media` (`GraphRAGToolbox.IngestMedia`) takes the file (`data` base64 over a tool call, `Bytes` from Go, 32 MiB by default) and derives its text with the brain's derivers — `WithImageDescriber` (caption and visible text), `WithTranscriber` (timed segments), `WithFrameSampler` (video stills, captioned by the describer); `pkg/media` has an Ollama describer, an OpenAI-compatible transcriber (whisper.cpp's server too) and an ffmpeg sampler, and `media.OptionsFromEnv` reads `CORTEXDB_MEDIA_*`. A caller that derived the text itself sends `caption`, `text` or `segments` with the file's `sha256` and no bytes. A video's transcript and frame captions share one timeline; a chunk of a recording covers at most 30 s. The text takes the ordinary path, so it is searched with or without an embedder, and its entities are extracted as `knowledge_save` extracts them (mention edges, relations, the document among each entity's sources), so `graph` and `ppr` walk into a recording; a re-ingest rebuilds that graph, and a hit carries `media` (`media_type`, `duration_ms`, and `spans`: the `start_ms`/`end_ms` of each matching chunk, also `_start_ms`/`_end_ms` on the chunk row). The file's hash is the document's `_content_sha256`: an unchanged file re-ingested with the same derivers calls no model and writes nothing, another model replaces only its chunks, `dedupe` and `if_sha256` speak of files. The bytes are not stored (`source_url` says where the file is). Over gRPC and REST a call is capped at 4 MiB: send the derived text for larger files. `knowledge_update` of a media document rebuilds it as text and drops its media marks. With a media embedder (`WithMediaEmbedder`, a CLIP/SigLIP/CLAP model; `media.NewOpenAIMediaEmbedder` speaks infinity's `/embeddings` with `modality`, `CORTEXDB_MEDIA_EMBED_*`) an image, each video frame and, when the model takes sound, a recording are also embedded into that model's space: the vectors live in `media_vectors` (one space per model and width, `_media_embedded_by`), written with the chunks and deleted with the document, never in the text index. `knowledge_search` adds the media hits for its text query: the text answer keeps its order (a hit there only gains `media_score`), a chunk found by media alone joins at its rank, and a media hit must reach the floor (`WithMediaScoreFloor`, 0.2) and 85% of the best one; an explicit `lexical` search skips it. `search_media` (`GraphRAGToolbox.SearchMedia`) searches the media space alone, by `query` or by an image in `data`.

Chinese (and other CJK) questions work in lexical mode as written. A sentence such as `微信机器人为什么从来不主动给我发提醒` is cut at function words (的, 了, 为什么, 那个, …), broken into character bigrams, matched by substring and ranked with BM25, then merged beside the word-index results — for memory, `SearchKnowledge`, `SearchTextOnly` and the `search_text` tool alike, on both backends, and inside the authorization gate. A row is returned only when it matches more than one word of the question (two separate stretches, or one of four characters or more, or the whole of a one-word question) and covers at least 30% of the question's content characters, so a question the store knows nothing about still returns nothing.

## Knowledge Graph APIs

High-level APIs live in `pkg/cortexdb`:

- `UpsertKnowledgeGraph`
- `FindKnowledgeGraph`
- `DeleteKnowledgeGraph`
- `ImportKnowledgeGraph`
- `ExportKnowledgeGraph`
- `QueryKnowledgeGraph`
- `ValidateKnowledgeGraphSHACL`
- `RefreshKnowledgeGraphInference`
- `SummarizeKnowledgeGraphInference`
- `ExplainKnowledgeGraphInference`
- `ExplainKnowledgeGraphInferenceMatch`

```go
_, _ = db.UpsertKnowledgeGraph(ctx, cortexdb.KnowledgeGraphUpsertRequest{
    Triples: []cortexdb.KnowledgeGraphTriple{
        {
            Subject:   graph.NewIRI("https://example.com/alice"),
            Predicate: graph.NewIRI(graph.RDFType),
            Object:    graph.NewIRI("https://example.com/Person"),
        },
    },
})

result, _ := db.QueryKnowledgeGraph(ctx, cortexdb.KnowledgeGraphQueryRequest{
    Query: `SELECT ?o WHERE { <https://example.com/alice> ?p ?o . }`,
})
_ = result
```

SPARQL is SPARQL 1.1 and 1.2, measured against the W3C test suites: SELECT (DISTINCT, REDUCED, `(expr AS ?v)`), ASK, CONSTRUCT (GRAPH blocks in templates produce quads), DESCRIBE; FROM / FROM NAMED; update forms (INSERT/DELETE DATA, DELETE WHERE, DELETE…INSERT…WHERE, WITH, USING, USING NAMED, and ADD/COPY/MOVE/CLEAR/DROP/CREATE); GRAPH, OPTIONAL, UNION, MINUS, VALUES, BIND, FILTER, EXISTS, NOT EXISTS, subqueries; every property path (`^p`, `p/q`, `p|q`, `p+`, `p*`, `p?`, `!(p|^q)`, grouped); the SPARQL 1.1 function library (term tests, strings with character positions, numerics, dates, hashes) and XSD casts (`xsd:integer(?x)`); aggregates with DISTINCT, GROUP BY, HAVING; ORDER BY by value on expressions and aliases. A per-row type error drops the row in FILTER and leaves the variable unbound in BIND. Without FROM the default graph is the unnamed graph plus the property-graph projection. `SERVICE` answers only through a handler the embedding application sets (`GraphStore.SetSPARQLServiceHandler`); `LOAD` is refused — the store never fetches. Results can be written as SPARQL JSON/XML/CSV/TSV (`SPARQLResult.WriteResults`), and RDF/XML can be imported.

RDF 1.2 and SPARQL 1.2: triple terms `<<( s p o )>>` (object position only), reified triples `<< s p o ~ r >>`, `{| |}` annotations and base-directed literals (`"x"@ar--rtl`) in N-Triples / N-Quads / Turtle / TriG, and SPARQL triple-term patterns with `TRIPLE`, `isTRIPLE`, `SUBJECT`, `PREDICATE`, `OBJECT`, `LANGDIR`, `hasLANG`, `hasLANGDIR`, `STRLANGDIR`. Use them to say things about a fact — its source, its confidence — and query that back:

```sparql
INSERT DATA { _:r rdf:reifies <<( :alice :worksFor :acme )>> ; :source <doc1> ; :confidence 0.9 }
```

JSON-LD export refuses triple terms rather than flattening them.

**Cypher.** `graph_cypher_query` / `db.QueryCypher` runs a read-only openCypher / GQL subset over the property graph: MATCH, OPTIONAL MATCH, WITH, UNWIND, RETURN, UNION; labels are node types, relationship types are edge types; variable-length paths `*m..n` capped at 6 hops; aggregates including `stDev`, `stDevP`, `percentileCont` and `percentileDisc`, about 60 functions, `$params`. Dates bucket: `date(x)` / `datetime(x)` read `YYYY-MM-DD` and RFC 3339 strings (text that is not a date is an error), have components (`.year`, `.quarter`, `.month`, `.week`, `.dayOfWeek`, `.hour`), truncate with `date.truncate('week'|'month'|'quarter'|'year', d)`, and combine with `duration('P30D')`, `duration.between` and `duration.inDays`; they sort and group as dates and come back as ISO strings. `n.name` falls back to `title`; `n.created_at`, `n.updated_at` and `r.created_at` read the row's stored timestamps as RFC 3339 UTC strings unless a property has that name. Write clauses are refused by design, as are CALL, shortestPath, pattern predicates and named time zones. Call `graph_schema` first.

```cypher
MATCH (p:project)-[:depends_on]->(c {name: 'CortexDB'}) RETURN p.name
```

**The property graph is readable as RDF.** Everything extraction, `upsert_entities` and `upsert_relations` write also answers SPARQL, inference and SHACL, as read-only triples in graph `<urn:cortexdb:graph:property>` — nothing is copied, so nothing goes stale:

| Property graph | Triple |
|---|---|
| node `X` | `cxn:X` (id percent-encoded exactly: `entity:abc` → `cxn:entity%3Aabc`) |
| node type `T` | `cxn:X a cxt:T` |
| edge of type `R` | `cxn:A cxr:R cxn:B` |
| scalar property `k` | `cxn:X cxp:k "value"` (JSON numbers and booleans keep their XSD type) |
| `name`, else `title` | `cxn:X rdfs:label "…"` |

```sparql
SELECT ?who WHERE { ?x cxr:depends_on ?y . ?y rdfs:label "CortexDB" . ?x rdfs:label ?who }
```

Call `graph_schema` first to learn which types and relations exist. Non-ASCII ids need the full `<urn:cortexdb:node:…>` form. Deleting or inserting projected triples is refused; change the property graph through its own APIs. `GraphStore.SetPropertyGraphProjection(false)` turns the projection off; exports leave it out.

Import and export speak N-Triples, N-Quads, Turtle, TriG and JSON-LD 1.1 (`jsonld`, also accepted as `json-ld`). JSON-LD import never fetches a remote `@context`: schema.org's is answered from memory, any other URL is refused with an error naming it, so inline the context instead.

Inference is semi-naive materialization over RDFS (`rdfs:subClassOf`, `rdfs:subPropertyOf`, `rdfs:domain`, `rdfs:range`) and OWL 2 RL (`owl:inverseOf`, `owl:SymmetricProperty`, `owl:TransitiveProperty`, `owl:equivalentClass`, `owl:equivalentProperty`, `owl:sameAs`, and the class expressions `owl:someValuesFrom`, `owl:allValuesFrom`, `owl:hasValue`, `owl:intersectionOf`, `owl:unionOf`, `owl:oneOf`, max cardinality). Every inferred triple records its rule and supports, so `knowledge_graph_infer_explain` traces it back to explicit triples. Declared over the projection, the OWL rules fix what extraction gets wrong: `cxt:host owl:equivalentClass cxt:Host` unifies spellings, `cxr:depends_on owl:inverseOf cxr:depended_on_by` answers the reverse question, `cxn:entity%3Anode_e owl:sameAs cxn:entity%3Asds_e` merges one machine stored under two names. A sameAs class larger than `MaxSameAsClassSize` (default 32) is reported in `OversizedSameAsClasses`, never half-materialized. OWL 2 RL keys and chains too: `owl:FunctionalProperty` / `owl:InverseFunctionalProperty` / `owl:hasKey` derive `sameAs` (the same e-mail is the same person), and `owl:propertyChainAxiom` (an RDF list, length ≥ 2) derives the chain. Contradictions — `owl:disjointWith` / `owl:AllDisjointClasses`, `owl:propertyDisjointWith` / `owl:AllDisjointProperties`, two different values of a functional property, `owl:differentFrom` / `owl:AllDifferent` against a derived `sameAs`, irreflexive and asymmetric properties, negative property assertions, `owl:complementOf`, `owl:Nothing`, a max cardinality of 0 — are reported in `inconsistencies` / `inconsistency_count` with the conflicting triple ids, never resolved; a `sameAs` class contradicted by `differentFrom` is not materialized.

Inference stays current by itself (on by default; `WithAutoInference(false)` turns it off). Every committed change is read from the change feed and applied with delete-and-rederive, asynchronously, so writers pay nothing; `db.WaitForInference(ctx)` waits until your own writes' consequences are in. With no RDFS/OWL axioms declared it is dormant and costs nothing. It never touches triples a SHACL rule produced; re-run the rules after a manual full refresh, which clears them.

**Change feed.** Every committed write to nodes, edges, triples, memories, knowledge and ontology schemas is appended to `change_log` in the same transaction — in commit order, exactly once, nothing from a rolled-back transaction. Read it by cursor with `changes_since` / `db.Changes(ctx, after, limit)` (resume from the last `seq` you saw; `pruned` says the cursor fell behind retention, so rebuild from current state), or `db.SubscribeChanges` in-process. Retention defaults to 7 days or 500k events.

```go
_, _ = db.QueryKnowledgeGraph(ctx, cortexdb.KnowledgeGraphQueryRequest{
    Query: `INSERT DATA { cxr:depends_on owl:inverseOf cxr:depended_on_by }`,
})
_, _ = db.RefreshKnowledgeGraphInference(ctx, cortexdb.KnowledgeGraphInferenceRefreshRequest{})
```

Incremental refresh:

```go
refresh, _ := db.RefreshKnowledgeGraphInference(ctx, cortexdb.KnowledgeGraphInferenceRefreshRequest{
    Mode: cortexdb.KnowledgeGraphInferenceRefreshModeIncremental,
    Triples: []cortexdb.KnowledgeGraphTriple{
        {
            Subject:   graph.NewIRI("https://example.com/Employee"),
            Predicate: graph.NewIRI("http://www.w3.org/2000/01/rdf-schema#subClassOf"),
            Object:    graph.NewIRI("https://example.com/Person"),
        },
    },
})
_ = refresh
```

SHACL supports targets `sh:targetClass` (with subclasses), `sh:targetNode`, `sh:targetSubjectsOf`, `sh:targetObjectsOf`; `sh:property` with any SHACL property path (sequence, `sh:alternativePath`, `sh:inversePath`, `sh:zeroOrMorePath`, `sh:oneOrMorePath`, `sh:zeroOrOnePath`); implicit class targets (a shape that is also an `rdfs:Class`); `sh:class`, `sh:datatype`, `sh:nodeKind`, `sh:minCount`, `sh:maxCount`, `sh:min/maxInclusive`, `sh:min/maxExclusive`, `sh:minLength`, `sh:maxLength`, `sh:pattern` + `sh:flags`, `sh:languageIn`, `sh:uniqueLang`, `sh:in`, `sh:hasValue`, `sh:equals`, `sh:disjoint`, `sh:node`, `sh:not`, `sh:and`, `sh:or`, `sh:xone`, `sh:closed` + `sh:ignoredProperties`, `sh:lessThan`, `sh:lessThanOrEquals`, `sh:qualifiedValueShape` + `sh:qualifiedMinCount` / `sh:qualifiedMaxCount` / `sh:qualifiedValueShapesDisjoint`, `sh:deactivated`, `sh:severity`, `sh:message`, on node and property shapes alike — all of SHACL Core (the W3C Core suite passes 98/98). SHACL-SPARQL too: `sh:sparql` SELECT constraints and SPARQL-based constraint components (`sh:ConstraintComponent` with `sh:parameter` and ASK/SELECT validators, `$PATH`), with `$this`, `$value`, `$currentShape` and parameters pre-bound. Results carry the constraint component IRI. Recursive shapes are refused with an error; any result makes `conforms` false, whatever its severity. Over the projection it is a quality gate for extracted graphs, e.g. every `cxr:runs_on` must point at an `sh:class cxt:host`. SHACL-AF rules: `knowledge_graph_shacl_rules` / `db.ApplyKnowledgeGraphSHACLRules` runs `sh:TripleRule` — with `sh:condition`, `sh:order`, `sh:deactivated` and node expressions `sh:this`, constants, `sh:path` (incl. `sh:inversePath`), `sh:filterShape`, `sh:intersection`, `sh:union` — to a fixpoint. Results are explainable inferred triples named `shacl_triple_rule:*`, and the shapes passed are the whole rule set: a rule left out is retracted on the next run.

```go
report, _ := db.ValidateKnowledgeGraphSHACL(ctx, cortexdb.KnowledgeGraphSHACLValidateRequest{
    Shapes: []cortexdb.KnowledgeGraphTriple{
        {Subject: graph.NewIRI("https://example.com/PersonShape"), Predicate: graph.NewIRI(graph.RDFType), Object: graph.NewIRI(graph.SHACLNodeShape)},
        {Subject: graph.NewIRI("https://example.com/PersonShape"), Predicate: graph.NewIRI(graph.SHACLTargetClass), Object: graph.NewIRI("https://example.com/Person")},
    },
})
_ = report
```

### What is actually in the graph, by type

`db.Graph()` reports the graph's own vocabulary, so an ontology or drift check
never has to query `graph_nodes` / `graph_edges` directly. Raw SQL against those
tables is pinned to one schema and one dialect and fails silently when either
moves; these go through the same dialect-aware path as the rest of the package
and are covered by the SQLite/PostgreSQL parity suite.

```go
nodeTypes, _ := db.Graph().NodeTypeCounts(ctx) // map[string]int, untyped under ""
edgeTypes, _ := db.Graph().EdgeTypeCounts(ctx)

// Which type shapes the edges really have — how a declared relation is wrong.
shapes, _ := db.Graph().EdgeShapes(ctx, "uses")
// []EdgeShape{{EdgeType, FromType, ToType, Count}}

// Which nodes those edges run through — what is wrong.
pairs, _ := db.Graph().EdgeEndpointPairs(ctx, "uses")
// []EdgeEndpointPair{{EdgeType, From, To EdgeEndpoint{ID, NodeType, Content}, Count}}
```

Both edge queries take optional edge types, matched exactly as stored; passing
none reports the whole graph.

## Decision ledger

`fact_provenance` and the knowledge contract say how a *fact* is known. The
ledger says why an *action* was taken: which facts it rested on, who took it,
what it replaced, and what else was decided the same way.

A decision is a graph record, not a side table. It is a node `decision:<id>`
typed `Decision`, whose content is the note and whose properties are `kind`,
`actor`, `at`, `verdict`, `subject` plus the knowledge contract keys — so
`contract_tally` counts a decision without being told about decisions, and
`expand_graph`, `render_graph_html`, the live view and SPARQL all see it. Three
edge types explain it: `based_on` (a premise), `about` (the subject) and
`supersedes` (the decision it replaces).

```go
rec, err := db.RecordDecision(ctx, cortexdb.DecisionRecordRequest{
    Kind:     cortexdb.DecisionKindReview, // load | review | action | assert (open vocabulary)
    Actor:    "liliang",
    Note:     "Held the ledger-svc release: riskd's rule source is unverified.",
    Verdict:  "hold",
    Subject:  "svc:ledger",
    Premises: []string{"svc:riskd", "fact:ledger-depends-on-riskd"}, // node ids and edge ids
})

chain, _ := db.DecisionChain(ctx, rec.ID, 0)     // premises with each one's grade and source
prior, _ := db.Precedents(ctx, cortexdb.PrecedentsQuery{Kind: "review", Subject: "svc:ledger"})
mine, _ := db.DecisionsBy(ctx, "liliang", 20)
_, _, _, _ = chain, prior, mine, err
```

It fails closed and it fails before writing anything: an empty actor, an empty
note, a premise or subject that does not exist, a supersedes target that is not
a decision, or metadata `ValidateContract` refuses. By default a decision is
stamped `_grade=verified`, `_producer=human`, `_by=<actor>` — a named actor
signed it — and an agent recording its own decision says so with `Producer` and
`Grade`.

A premise that is a **fact** is an edge, and `graph_edges` declares a foreign
key on `to_node_id`, enforced on both backends. So the `based_on` edge is
anchored on the fact's subject node and names the fact in its own
`premise_edge_id` property; `DecisionChain` resolves it back and reports the
**edge's** grade, not the anchor node's.

Tools (in-process and MCP), and the mirroring `cortexdb.v1.DecisionService`:

- `decision_record` — writes (read-only keys are refused it)
- `decision_chain` — reads
- `decision_precedents` — reads

## Execution graph

An agent's own record of a task: one `AgentRun` node per run and one node per
step — `LLMCall`, `ToolCall`, `Retrieval`, `DecisionPoint`, `Validation` or a
kind of your own, which is also the node type and Cypher label — joined by
`HAS_STEP` (run → step), `TRIGGERED` (a step → a step that consumed its output)
and `SPAWNED` (a step → a sub-agent's run). Steps need no vector.

```go
run, _ := db.StartRun(ctx, cortexdb.RunStart{Task: "checkout p99 alert", Agent: "devops-agent"})
plan, _ := db.RecordStep(ctx, cortexdb.StepStart{RunID: run.ID, Kind: cortexdb.StepKindLLMCall, Name: "plan"},
    cortexdb.StepEnd{Output: "check deps", Tokens: 640, CostUSD: 0.004})

// Two-phase: begin before the work (written as running, with its TRIGGERED
// edges), end after. A crash still leaves what was attempted.
st, _ := db.BeginStep(ctx, cortexdb.StepStart{RunID: run.ID, Kind: cortexdb.StepKindToolCall, Name: "restart_pool", Parents: []string{plan.ID}})
_, _ = db.EndStep(ctx, st.ID, cortexdb.StepEnd{Output: "pool recycled"}) // latency measured from begin
_, _ = db.FinishRun(ctx, run.ID, cortexdb.RunEnd{Outcome: "resolved"})

sum, _ := db.SummarizeRun(ctx, run.ID)                                // tokens, cost, open/failed steps, critical path, least confident step
up, _ := db.StepLineage(ctx, st.ID, cortexdb.LineageUpstream, 0)      // everything the action depended on
then, _ := db.ReplayRun(ctx, run.ID, someInstant)                     // the run as it stood then, from history
_, _, _ = sum, up, then
```

Every write fails before writing anything when the run is not running, a
parent does not exist, the kind cannot be a label, or an attribute reuses a
name the graph writes itself. A step ends once; a run finishes once. Steps are
ordinary graph records, so Cypher, `RecordDecision` premises, `expand_graph`
and the change feed all read them. Keep many runs in a file of their own if
step nodes should not appear in a knowledge graph's schema.

Tools (in-process and MCP): `execution_run_start`, `execution_step_begin`,
`execution_step_end`, `execution_step_record`, `execution_run_finish` — write;
`execution_run_get`, `execution_runs_list`, `execution_step_lineage`,
`execution_run_replay` — read.

## Workflow graph store

The state half of an agent's harness. A workflow graph says what the agent
should do; a runtime (Agent-Go's `cortexbridge.WorkflowRunner`, or anything
that speaks MCP) runs it, and CortexDB holds everything the run needs to be
inspectable, resumable and checked:

- **The graph as state.** A definition (versioned), an instance pinned to it,
  and every node's state — pending, ready, running, committing, done, failed,
  skipped, cancelled — with its attempts, input, output, and why it waits.
- **A named policy.** `sequential`, `parallel` and `replanning` are built in;
  `SaveWorkflowPolicy` saves your own (versioned): order (topological or
  priority), overall and per-kind concurrency, attempts and backoff, lease
  length, `on_failure` (fail_instance / skip_downstream) and
  `on_validation_fail` (fail_instance / rework from a named node). Every claim
  and report applies it in one transaction under the instance's lock.
- **A typed tool registry.** `RegisterWorkflowTool`: kind (api, graph_write,
  model), effect (read, write, external), input and output JSON Schemas. A node
  names the tools it may call, pinned at save; arguments and results are
  checked around the call.
- **Typed memory.** A node declares reads (recall, expand, cypher, find),
  resolved into its input at claim, and writes (memory, knowledge, entities,
  relations), applied after its report through an outbox with stable ids
  (`wf:<instance>:<node>:<attempt>:<i>`) and the node's provenance.
- **A schema validator.** Bindings (`input.<path>`, `<node>.output.<path>`) are
  type-checked against the upstream output schema when the graph is saved or
  patched; input and output are checked again at claim and report.
- **An append-only record.** `workflow_observations` (UPDATE and DELETE refused
  by triggers on both databases), mirrored into the execution graph: the
  instance is a run, each attempt a step, each tool call and memory op a child.

```go
db.RegisterWorkflowTool(ctx, cortexdb.WorkflowTool{Name: "llm.plan", Kind: cortexdb.WorkflowToolModel,
    InputSchema: map[string]any{"type": "object"}})
db.SaveWorkflowDefinition(ctx, cortexdb.WorkflowDefinition{ID: "triage", Policy: "parallel", Nodes: []cortexdb.WorkflowNode{
    {ID: "plan", Kind: cortexdb.WorkflowReasoning, Tools: []string{"llm.plan"},
        OutputSchema: map[string]any{"type": "object", "properties": map[string]any{"risk": map[string]any{"type": "string"}}, "required": []any{"risk"}}},
    {ID: "route", Kind: cortexdb.WorkflowDecision, After: []string{"plan"},
        Branches: map[string][]string{"page": {"page"}, "ticket": {"ticket"}}},
    {ID: "page", Kind: cortexdb.WorkflowExecution, After: []string{"route"}, Tools: []string{"pager.send"}},
    {ID: "ticket", Kind: cortexdb.WorkflowExecution, After: []string{"route"}, Tools: []string{"tracker.open"}},
}})
inst, _ := db.StartWorkflow(ctx, cortexdb.WorkflowStartRequest{Workflow: "triage"})
claims, _ := db.ClaimWorkflowNodes(ctx, cortexdb.WorkflowClaimRequest{InstanceID: inst.ID, Worker: "w1", Max: 4})
for _, c := range claims.Claims {
    // ... call the model / tools between StartWorkflowToolCall and EndWorkflowToolCall ...
    db.ReportWorkflowNode(ctx, cortexdb.WorkflowReportRequest{InstanceID: c.InstanceID, NodeID: c.NodeID, Lease: c.Lease,
        Output: map[string]any{"risk": "high"}})
}
```

A decision reports one of its declared branches; the others are skipped by
cascade, and a join after them runs when any parent finished. A validation
gates every node below the nodes it validates. Under `replanning`, a reasoning
node may report a `patch` (add, replace or cancel nodes that have not
started); it is checked like a saved graph and written as a new revision. A
report that does not meet its contract is refused (`ErrWorkflowRefused`) and
counts as a failed attempt. A lease that lapses is a failed attempt too.

Tools (in-process and MCP): `workflow_tool_register`, `workflow_policy_save`,
`workflow_save`, `workflow_start`, `workflow_claim`, `workflow_report`,
`workflow_tool_call_start`, `workflow_tool_call_end`, `workflow_tool_invoke`,
`workflow_cancel` — write; `workflow_get`, `workflow_list`,
`workflow_observations`, `workflow_tools_list`, `workflow_policies_list`,
`workflow_definition_get` — read. CLI: `cortexdb workflow list | get | log`.

## Declared inference rules

`apply_inference` composes two hops. That is one rule shape; the engine behind
it takes any Horn clause over graph edges — any number of premises, variables
bound across them — forward-chained to a bounded fixpoint. `apply_inference`
keeps its name and behaviour and now runs through that engine, so there is one
derivation path and one explanation for both.

```go
// Written the way a person writes it. Keywords are case-insensitive; a term
// starting with ? is a variable.
_, _ = db.SaveRules(ctx, cortexdb.RulesSaveRequest{Rules: []cortexdb.RuleDefinition{{
    ID:         "mortality",
    Text:       "IF instance_of(?x, ?c) AND subclass_of(?c, ?d) THEN instance_of(?x, ?d)",
    Confidence: 0.9,
}}})

// Dry run first; with neither rule_ids nor rules, every enabled rule runs.
plan, _ := db.ApplyRules(ctx, cortexdb.RulesApplyRequest{DryRun: true})
applied, _ := db.ApplyRules(ctx, cortexdb.RulesApplyRequest{})
_ = plan

// Why is that edge there?
why, _ := db.ExplainInference(ctx, cortexdb.InferenceExplainRequest{EdgeID: applied.CreatedEdgeIDs[0]})
// why.Explanation names the rule and its text; why.Trace is the premise chain,
// flattened in preorder.
_ = why
```

**Literal terms.** A term starting with `?` is a variable. Anything else is a
literal, resolved against the stored nodes in this order: an exact node id
first; otherwise `Type:Name`, matching every node whose `node_type` equals
`Type` and whose name (the `name` property, or the node content) equals `Name`,
both case-insensitively; otherwise a bare name matched the same way across all
types. A literal matching several nodes matches all of them; one matching none
is returned in `unresolved_terms`, so a rule that can never fire says so.

**Derived edges** carry `inferred=true`, `provenance=rule`, `rule_id`,
`rule_text`, the exact `support_edge_ids`, and `confidence` = the minimum
premise confidence times the rule's own. Re-running derives nothing new: an edge
already there from the same rule is reported in `unchanged_edge_ids`, not
rewritten.

**Caps.** Chaining stops at 16 rounds and 50 000 derived edges by default
(`max_iterations`, `max_derived`). Hitting either is an error —
`graph.ErrRuleCapExceeded` — and **nothing is written**, because a half-built
closure in the graph is worse than none.

Rules persist in their own `kg_rules` table, not as graph nodes: a rule is
configuration for the engine, not a fact about the world the graph describes,
and a `rule:` node would show up in `find_nodes`, `expand_graph` and every
export. The table is created the first time a rule is saved.

Tools: `rules_save`, `rules_list`, `rules_delete`, `rules_apply` (with
`dry_run`), `inference_explain`. Engine: `pkg/graph/rules*.go`; facade:
`pkg/cortexdb/rules*.go`.

## Asking about the whole store

Retrieval answers "what is relevant to this query". Three APIs answer questions
about the collection instead, and all three work identically on SQLite and
PostgreSQL.

**A threshold instead of a K.** `RangeSearchVector` / `RangeSearchText` return
every row within a distance of the query, and nothing outside it. Top-K always
returns K rows however weak the last ones are; a range query returns what
clears the bar and nothing when nothing does. That is the honest answer for
"find all the near-duplicates of this", "does the store hold anything like this
at all", and any threshold-driven decision.

```go
near, err := db.RangeSearchText(ctx, "the backup vault is offline",
    cortexdb.VectorRangeOptions{Radius: 0.15})
```

`Radius` is a distance in the store's metric, not a similarity: under the
default cosine it is `1 - similarity`, so roughly 0.1 for near-identical text
and 0.5 for loosely related. `MaxResults` 0 means every match. Tool:
`search_vector_range`, which caps at 100 by default and reports `truncated`
when the radius reached further than the cap — a trimmed range answer is
otherwise indistinguishable from a complete one, which would make it an
unlabelled top-K.

**Counting.** `Aggregate` runs count, sum, avg, min, max and group_by over a
metadata field, optionally filtered and scoped to a collection. A `group_by` is
also how to ask what values a field takes and how often. For analysis, one
request takes several `Measures` per group (count, sum, avg, min, max, median,
pNN / percentile, stddev), a `TimeBucket` (day, week, month, year, on the
record's stored time or a metadata timestamp), `CreatedSince` / `CreatedBefore`,
and filters whose value is an operator object (`{"gte": 0.5}`, `{"in": [...]}`,
also `eq`, `neq`, `gt`, `lt`, `lte`, `exists`); each result then carries
`values` by measure alias, and `skipped` counts the non-numeric values a
measure left out instead of reading them as 0. Tool: `aggregate_metadata`.

```go
byKind, err := db.Aggregate(ctx, core.AggregationRequest{
    Type: core.AggregationGroupBy, GroupBy: []string{"kind"}, OrderBy: "count",
})
```

Metadata names in these requests are column references, not values, and cannot
be bound as parameters — so they are checked against a conservative identifier
shape and refused otherwise, rather than escaped. A name inside a JSON path may
carry dots and hyphens (`user.id`, `content-type`); one that becomes bare SQL —
`GroupBy`, which is aliased by its own text, plus `OrderBy` and the `Having`
keys — may not.

**Aggregating the vectors.** `VectorAggregate` reduces the vectors themselves:

| Kind | Returns | Use it for |
| --- | --- | --- |
| `centroid` | a computed point | the group's average direction; dragged by outliers |
| `geometric_median` | a computed point | the same idea, robust — it minimises the sum of distances rather than of squared distances, so one far member barely moves it |
| `medoid` | **a stored record** | "which of these near-duplicates is the canonical one", "give me the one record that represents this cluster" |

The medoid is the one worth reaching for: it names a row that exists, with its
text, so the answer can be read and traced rather than only measured. It
answers the consolidation question arithmetically, with no model in the loop.
Tool: `representative_records` — medoid only, because a synthetic point can only
reach a model as several hundred floats it can do nothing with.

**Facets.** `SearchWithFacets` filters a vector search by typed, nestable
metadata facets and can return the per-value counts beside the hits. It is
program-only on purpose: the filter language is a lot of schema for a model to
get right, and the facet question a model actually has — what values, how many
— is `aggregate_metadata` with a `group_by`.

## Asking the graph about itself

Retrieval says what is relevant to a query; these say what the graph *is*. All
work on both backends.

**Its observed schema.** `GraphSchema` reports which node and edge types exist
and how many of each, which node-type pairs every edge type actually connects,
and which property keys each node type carries. `GraphPropertyValues` reports
what values one key actually takes. Call both before writing a traversal or a
SPARQL query against a graph you have not inspected: a query naming a type the
graph does not have still runs, matches nothing, and reads as an answer — and
stored values are routinely codes, so a filter written from a key's *name*
(`color == "black"` against rows that say `BLK`) returns nothing and looks like
a fact. `ontology_get` answers the *declared* schema, which is opt-in and
usually absent on graphs built by extraction; this is measured from the rows.
The response carries a rendered `text` field, because this is read in a prompt.
Tools: `graph_schema`, `graph_property_values`.

**Its shape and its centres.** `GraphPageRank` ranks nodes by structural
importance — what a knowledge base is about, rather than what it says most
often — with each node's label and type beside the score. `GraphStatistics`
reports node and edge counts, average degree, density and connected components;
a component count far above 1 means entities were written and never linked.
`GraphPredictEdges` lists nodes one node is not connected to but arguably should
be, which is two findings in one shape: a missing fact, or one entity stored
twice. Read `tied_at_top` first — several unrelated nodes tied at exactly 1.0
means this graph's vectors cannot tell them apart, which is what short lexical
hashes do to short entity names. Tools: `rank_graph_nodes`, `graph_statistics`,
`predict_graph_edges`.

`rank_graph_nodes` reads a cached ranking. Scores live in a side table
(`graph_pagerank_scores`) with the time they were computed; a call on an
unchanged graph is an indexed `LIMIT` read (on a 2000-node graph: 0.11ms p50
against 16ms recomputing), and a change to the graph's nodes or edges is
detected in the database — on SQLite by rowid maxima plus triggers on deletes
and endpoint rewrites, so writes from another process count; on PostgreSQL by
a topology aggregate — and triggers a recompute. The answer carries `cached`,
`computed_at`, `stale`, `stale_reason`; `refresh` forces a recompute,
`allow_stale` serves an out-of-date ranking without paying for one,
`max_age_seconds` bounds its age. From Go: `GraphPageRankOptions.Cache`
(`PageRankCacheAuto` / `Refresh` / `AllowStale`; the zero value computes fresh
as before), `RefreshPageRankCache`, `InvalidatePageRankCache`, and
`StartPageRankRefresher(ctx, interval, …)` to keep it warm on a timer.

**Whole-corpus questions (GraphRAG global search).** `global_search` answers
what retrieval cannot — "what are the main themes", "what does this brain
cover" — by map-reducing over community reports. The caller chooses it; no
query is routed to it by its wording. `build_community_hierarchy` detects the
entity graph's communities with Leiden — every community connected at every level, which Louvain does not guarantee; `HierarchyOptions.Algorithm` selects Louvain — and keeps every level (0 = finest,
each level up merges the one below), then writes a report per community
bottom-up: level 0 from its entities, relations and the source passages its
members were found in (up to 8 chunks), higher levels from their
children's reports. `global_search` takes a `level` (default: the coarsest,
fewest reports, cheapest map) and builds the hierarchy on first use. With a
model (`graphflow.JSONGenerator`; in the MCP binary `CORTEXDB_LLM_*`) reports
and answer are the model's, and the reports of one level are written
concurrently (`HierarchyOptions.Concurrency`, default 4); without one reports
are assembled deterministically, carrying excerpts of those passages, and `global_search` returns the lexically most relevant
reports unsynthesised (`mode: "no_model"`). Go: `graphflow.BuildCommunityHierarchy`,
`graphflow.GlobalSearch(…, GlobalSearchOptions{Level: &l})`,
`graph.GraphStore.HierarchicalCommunities`. Registered by
`graphflow.AddGlobalSearchMCPTools` in `cortexdb-mcp-stdio` (local mode) and in
`graphflow.NewMCPServer`. A shared brain (`cortexdb-grpc`) serves both with no
model: `global_search` there never builds (it is a read), so a read-write key
runs `build_community_hierarchy` first; a confined key is refused both, as the
reports span every collection.

**Disambiguating a name against the graph.** `DisambiguateMentions` resolves an
ambiguous name using the other names given with it: it finds the shortest paths
between this mention's candidates and the others', renders each as a sentence,
and ranks by that support. Steps one to four are deterministic and live here;
the choice is the caller's, so a caller with no model takes the top rank and one
with a model reads the evidence — and either way can say afterwards why. A
mention nothing connects to is `unresolved`, never the nearest string match, and
a bound that stopped the search is reported apart from an absence.

```go
res, err := db.DisambiguateMentions(ctx, []string{"Claude", "MCP", "OpenClaw"},
    cortexdb.DisambiguationOptions{NodeTypes: []string{"entity", "project", "protocol", "tool"}})
```

Pass `NodeTypes` on any brain that keeps documents and chunks as graph nodes.
Without it, one document title holding two of the mentions matches both by
substring and scores a perfect 1.0 for each — a coincidence of two words that
ties with the real entity and resolves nothing. Tool: `disambiguate_mentions`.

**Resolving duplicate entities: link first, merge later.**
`graphflow.ResolveEntities` scores each candidate pair on name similarity,
shared neighbours and type agreement (plus the model's grouping, if an LLM is
given). Only a score of 0.95 or more merges; 0.85–0.95 writes a `possiblySame`
edge carrying that evidence, graded `held`, which `contract_needs_attention`
lists. Grade the edge `verified` and the next pass merges it; `refused` keeps
the pair apart. Spelling alone never merges two differently spelled names, and
two entities with the same name and no neighbour in common (two `main.go`
files, Mercury the planet and the element) are linked, not merged.
`ResolveOptions{Mode: graphflow.ResolveMergeAll}` is the old unscored merge.

**Why a fact ended.** Every row that leaves the live graph — superseded,
retracted, merged, removed with its document — lands in
`graph_node_history`/`graph_edge_history` with `reason`, `superseded_by` and
`producer`. Read it with `db.NodeHistory` / `db.EdgeHistory`, or from the
`invalidation` on each retracted or changed row of `graph_diff`. A caller that
knows more than the default says so with `graph.WithInvalidation(ctx, …)`.

**Path retrieval for multi-hop questions.** Chunk search ranks passages by how
much they look like the question; for "how is Alice Chen connected to Kestrel?"
the passage stating the middle link ("Borealis Labs built Kestrel") does not
look like it, and one that merely shares its words does. `SearchPaths` walks
the graph between the entities the question names — bounded breadth-first
search, at most `MaxDepth` edges (default 3), scored `decay^(hops-1)` times the
product of relation weights — and returns each chain as edges that cite the
chunk they were extracted from (`chunk_ids` / `source_chunk_id` on the edge).
With one seed it returns the paths leaving it, which is the shape of "the city
of the company Alice works for". Paths never run through chunk or document
nodes unless `IncludeBookkeeping` is set: a shared chunk is a co-mention, not a
relation.

```go
resp, err := db.SearchPaths(ctx, cortexdb.ToolSearchPathsRequest{
    EntityNames:      []string{"Alice Chen", "Kestrel"},
    RelationPolicies: graph.RelationPolicies{"co_occurs_with": {Weight: 0.2, MaxDepth: 1}},
    WithText:         true,
})
// resp.Paths[i].Edges[j].ChunkIDs — the evidence, link by link; resp.ChunkIDs — all of it, in path order
```

`GraphRAGQueryOptions.ReturnPaths` (`return_paths` on `search_graphrag_lexical`
and `knowledge_search`) adds the same chains to a GraphRAG result, seeded by the
plan's entity names, else by the entities the question names, else by the
entities the top three chunks mention; chunks and context are unchanged. Tool:
`search_paths`.

`knowledge_search` relates the entities a question names. When it names two or
more that are not hubs, the result gets the chunk where each is said to be
related to what they share ("both worked at Oracle"), and any named entity no
result chunk mentions gets its best chunk, within the same chunk limits.
Recall's graph facts lead with the facts relating them.

**Per-relation-type weight and depth.** `graph.RelationPolicies` maps a relation
type to `{Weight, MaxDepth}` — weight multiplies a path's score (0 = 1.0,
negative = never follow), max depth is the farthest hop from the start at which
the type is still followed — with `"*"` for every unlisted type. It is accepted
by `SearchPaths`, `expand_graph` (`relation_policies`; the response then carries
a score per node and a support, the edges the caller is served that give the
node that score on the walk, even when `node_types` leaves the nodes on the way
out of the subgraph; ties on score rank by distance, then by support, and
`limit` keeps the best), `Neighbors`/`ScoredNeighbors`
(`TraversalOptions.Relations`) and `HybridSearch` (`GraphFilter.Relations`,
where `GraphScore` becomes the relation-weight product over `distance+1`).
Unset, every one of them behaves exactly as before.

## Widening a hit to its neighbours

`GraphRAGQueryOptions.ChunkWindow` (and `chunk_window` on the search tools)
returns each hit's neighbouring chunks in the same document alongside it. Off by
default, and the neighbours are context rather than hits: never scored, never
reranked, never displacing a match, and tagged `+context` in the assembled text
so a reader can tell what matched from what came along.

It is for the failure chunking guarantees. A real retrieval over a book chapter
returned a hit whose first word was `ance.` — *importance*, cut at a chunk
boundary — and the question, about two steps of a process, was only answerable
at `ChunkWindow: 2`, when both steps were finally in the context. Overlapping
windows merge into one span, and the existing `MaxContextChars` budget is
respected: hits are charged first and never refused.

## Ontology

`pkg/cortexdb` models a Palantir-style ontology on the same file. One schema is
active at a time and validates every write.

```go
_, err := db.SaveOntologySchema(ctx, cortexdb.OntologySaveRequest{
    Schema: cortexdb.OntologySchema{
        SchemaID: "aviation",
        InterfaceTypes: []cortexdb.OntologyInterfaceType{{APIName: "Facility"}},
        ObjectTypes: []cortexdb.OntologyObjectType{{
            APIName:       "Airport",
            PrimaryKey:    "iataCode",   // mandatory
            TitleProperty: "facilityName",
            Implements:    []string{"Facility"},
            Properties: []cortexdb.OntologyProperty{
                {APIName: "iataCode", DataType: cortexdb.OntologyDataType{Kind: cortexdb.OntologyDataString}, Required: true},
                {APIName: "facilityName", DataType: cortexdb.OntologyDataType{Kind: cortexdb.OntologyDataString}, Required: true, Searchable: true},
            },
        }},
        LinkTypes: []cortexdb.OntologyLinkType{{
            APIName: "flightDeparture",
            A: cortexdb.OntologyLinkSide{APIName: "departures", ObjectTypeAPIName: "Airport", Cardinality: cortexdb.OntologyCardinalityMany},
            B: cortexdb.OntologyLinkSide{APIName: "origin", ObjectTypeAPIName: "Flight", Cardinality: cortexdb.OntologyCardinalityOne, ForeignKeyProperty: "originIata"},
        }},
    },
    Activate: true,
})
```

Key points:

- Every object type needs a `primary_key`. Node identity becomes `entity:<objectType>:<primaryKey>`; with no active schema the older name-derived IDs still apply.
- Link cardinality is per side (`ONE` / `MANY`); only a `ONE` side may carry a `foreign_key_property`.
- Interfaces give polymorphic retrieval — querying `Facility` returns every implementor. Multiple inheritance is allowed; cycles are rejected.
- `shared_properties` are declared once and reused by name; storage keeps them unexpanded, so read paths that care about types expand them first.

Object sets compose retrieval (`db.ResolveObjectSetObjects`): kinds `base`,
`interface_base`, `static`, `reference`, `filter`, `search_around`, `union`,
`intersect`, `subtract`; predicates `eq`/`lt`/`lte`/`gt`/`gte`/`in`/`is_null`/
`contains`/`starts_with`/`contains_all_terms`/`contains_any_term`/
`nearest_neighbors` plus `and`/`or`/`not`. Vector, full-text and graph
traversal are peers in one expression. At most 3 chained `search_around` hops.

Action types are governed, audited writes (`db.ApplyAction`): typed parameters,
edit rules, submission criteria, `validate_only` / `return_edits` (mutually
exclusive). `strict_actions: true` on the schema closes the generic upsert
tools so actions are the only write path.

Two schema-lifecycle helpers:

```go
tools, _ := db.GenerateOntologyTools(ctx, cortexdb.OntologyToolGenOptions{IncludeObjectTypes: true})
diff, _ := db.DiffOntologySchema(ctx, cortexdb.OntologyDiffRequest{SchemaID: "aviation", Candidate: candidate})
```

`GenerateOntologyTools` emits typed tool definitions from the active schema —
one per action type, optionally one list tool per object type. The result is
capped (32 by default) and is **not** registered with `NewMCPServer`: every
extra tool is paid for in the agent's context window on every request, so
exposing them is an explicit caller decision.

`DiffOntologySchema` reports what a candidate would change and flags the
breaking classes: removed object/link type, removed property, changed property
data type, property became required, new required property, changed primary
key, retargeted link side, cardinality tightened `MANY` -> `ONE`.

Writes MERGE: an upsert updates the properties it names and leaves the rest
alone, so naming an object a document merely mentions no longer erases what a
fuller write established. There is no way to remove a property by omitting it;
use `delete_entities`.

The extractor's untyped output is bookkeeping and is exempt from schema
validation, so an active strict ontology no longer blocks `SaveKnowledge` with
an embedder. A schema that itself declares an object type named `entity` keeps
its own validation. The exemption keys on the type name alone, so a CALLER-
supplied extractor can write a bare name-keyed node under strict enforcement;
the `upsert_entities` and `SaveKnowledge` entity doors are unaffected.

An object type's `aliases` resolve: a write naming one is stored under the
type's api name on the node it already had, and a type or interface filter
also matches nodes stored under the aliases. An alias that is another type's
name, an interface's, or a second type's alias refuses the schema. A primary
key named `name` re-keys entities to `entity:<type>:<name>` under strict
enforcement; under vocabulary an entity that states no key keeps its
name-keyed node, so activating a vocabulary moves nothing.

A property declared `vectorized` is embedded on write when an embedder is
configured: the object's node vector becomes the embedding of its vectorized
text (name first, then each vectorized property), so the `nearest_neighbors`
object-set predicate answers by meaning. With no embedder the node keeps the
lexical hash vector and the write still goes through. A search hit names the
objects its chunks mention whatever their object type, in auto mode as well as
graph mode; an explicit lexical mode or `disable_graph` still leaves the graph
untouched. Hybrid results carry each retriever's score and rank beside the
fused score, which is relative to the other results: right to order by and
wrong to read.

Known limitation: `modify_object` does not rewrite a node's stored display
title. Foundry's
function runtime, branches/proposals, dynamic row-level security and backing
datasources are deliberately not modelled.

## MemoryFlow

Use `pkg/memoryflow` for agent memory workflows:

```go
flow, _ := memoryflow.New(db, planner, extractor)

_, _ = flow.IngestTranscript(ctx, memoryflow.IngestTranscriptRequest{
    Transcript: memoryflow.Transcript{
        SessionID: "session-1",
        UserID:    "user-1",
        Source:    "chat",
        Turns: []memoryflow.TranscriptTurn{
            {Role: "user", Content: "Apollo ships on Friday."},
            {Role: "assistant", Content: "Captured."},
        },
    },
    Scope:     cortexdb.MemoryScopeSession,
    Namespace: "assistant",
})

layers, _ := flow.WakeUpLayers(ctx, memoryflow.WakeUpLayersRequest{
    Identity: "You are the Apollo project assistant.",
    Recall: memoryflow.RecallRequest{
        Query:     "startup context",
        SessionID: "session-1",
        Scope:     cortexdb.MemoryScopeSession,
        Namespace: "assistant",
    },
})
_ = layers
```

LLM-dependent interfaces:

- `QueryPlanner`
- `SessionExtractor`
- `PromotionPolicy`

Optional Hindsight recall strategy plugin:

```go
flow, _ := memoryflow.New(
    db,
    planner,
    extractor,
    memoryflow.WithRecallStrategy(hindsight.NewStrategy(db, hindsight.StrategyOptions{
        BankID:      "apollo-agent",
        EntityNames: []string{"Apollo"},
        Keywords:    []string{"deadline"},
        UseKG:       true,
    })),
)
```

## GraphFlow

Use `pkg/graphflow` for corpus-to-graph workflows:

```go
extraction := graphflow.ExtractionResult{ /* nodes + edges */ }
_, _ = graphflow.Build(ctx, db, []graphflow.ExtractionResult{extraction}, graphflow.BuildOptions{})
analysis, _ := graphflow.Analyze(ctx, db, graphflow.AnalyzeRequest{TopN: 10})
report, _ := graphflow.RenderReport(ctx, analysis)
_, _ = graphflow.Export(ctx, db, graphflow.ExportRequest{OutputDir: "graphflow-out", Analysis: analysis, Report: report})
_, _ = graphflow.ExportHTML(ctx, db, graphflow.ExportRequest{OutputDir: "graphflow-out", Analysis: analysis})
```

LLM extraction uses only this interface:

```go
type JSONGenerator interface {
    GenerateJSON(ctx context.Context, systemPrompt string, userPrompt string) ([]byte, error)
}
```

The example `examples/05_graphflow` uses `github.com/openai/openai-go/v3` with JSON Schema structured output:

```env
OPENAI_API_KEY=...
OPENAI_BASE_URL=https://api.openai.com/v1
OPENAI_MODEL=<your-model>
```

## ImportFlow

Use `pkg/importflow` to import external structured data (CSV, MySQL/PostgreSQL dumps)
into RAG + knowledge-graph foundations in one pass:

```go
src, _ := importflow.NewSQLDumpSource(strings.NewReader(dump), importflow.DumpOptions{Dialect: importflow.DialectMySQL})
defer src.Close()
// or importflow.NewCSVSource(reader, importflow.CSVOptions{Table: "people"})

im := importflow.New(db)
plan := importflow.MappingPlan{Tables: map[string]importflow.TablePlan{
    "people": {
        RAG: &importflow.RAGPlan{ContentTmpl: "{name}: {bio}", IDColumn: "id"},
        KG:  &importflow.KGPlan{Entities: []importflow.EntityMap{{Ref: "p", Type: "Person", IDTmpl: "{id}", LabelTmpl: "{name}"}}},
    },
}}
rep, _ := im.Run(ctx, src, plan) // rep.RowsRead/ChunksIndexed/TriplesCreated/UnparsedStatements
```

AI is optional and injected via interfaces — `WithMappingInferer` (infers the plan from
the schema), `WithTextRefiner`, `WithExtractor` (graphflow triple extraction). With an
inferer, `im.AutoImport(ctx, src, importflow.Goal{BuildRAG: true, BuildKG: true})` does
plan + run in one step. RAG works with no embedder (lexical FTS5). The mapping inferer
reuses the same `graphflow.JSONGenerator` interface.

To aggregate or join imported rows (totals, `GROUP BY`, joins), keep the table as a
table: `Table: &importflow.TableStorePlan{}` in a `TablePlan`, `importflow.KeepTables(plan,
schemas)` for every table, `Goal{BuildTables: true}`, or `"keep_tables": true` on
`importflow_run`. Then `db.QueryImportedTables(ctx, cortexdb.ImportedTableQueryRequest{SQL: ...})`
or the `imported_tables_list` / `imported_tables_describe` / `imported_tables_query` tools
run one read-only SQLite `SELECT` that can read the imported tables and nothing else in
the store (enforced by SQLite's authorizer, not by inspecting the SQL). Re-importing a
table replaces its rows. SQLite stores only; PostgreSQL returns `ErrImportedTablesUnsupported`.

An agent runs the import itself through the stock binaries: `importflow_plan` (or
`importflow_ddl_plan` from `CREATE TABLE`) → `importflow_run` with `"keep_tables": true`
(`{"tables": {}}` is plan enough for tables alone) → `imported_tables_list` / `_describe` /
`_query`. `cortexdb-mcp-stdio` registers the four import tools in local mode
(`importflow.AddMCPTools`, with `importflow.WithLocalFiles()` so a call may name a `path`) and
`cortexdb-grpc` serves them to a shared brain through `rpcserver.Options.ExtraTools`. Source
text is sent inline as `data`, at most 1 MiB per call (`importflow.MaxInlineBytes`); a shared
brain refuses `path`. No model is needed: without one `importflow_plan` answers
`"mode": "no_model"` from the column list and `importflow_ddl_plan_ai` returns the baseline
with `"llm_used": false`. `importflow_run` needs a read-write key; a confined key is refused
all four tools.

`importflow.MappingFromDDL(ddl, importflow.DDLMappingOptions{})` turns a `CREATE TABLE`
DDL subset (Postgres/MySQL) into a reviewable `MappingPlan` **deterministically, no LLM** —
tables→entity classes, PK→entity id, FK→relations, columns→RAG content + props (no
`ALTER`/views). `importflow.ParseDDL` returns the raw parsed tables. Review the plan, then
feed it to `im.Run` / the connector to build the graph.

`importflow.MappingFromDDLWithLLM(ctx, ddl, gen, opts)` is the LLM-enhanced sibling:
it computes that deterministic baseline, then has the `graphflow.JSONGenerator` refine it
(semantic relation names, implicit relations, free-text→`text_extract`, junction-table
collapse), with graceful fallback to the baseline on any LLM error and a deterministic
executability guard (a refined table is adopted only when its relations bind to declared
entities; dropped tables are unioned back from the baseline). It returns
`(plan, tables, llmUsed, err)`.

## Data connector (privacy / desensitization)

`pkg/connector` is a privacy gate in front of ImportFlow: connect to a live
PostgreSQL/MySQL DB (or wrap any `importflow.Source`), introspect schema, classify PII
(rule-based + optional LLM), and apply a **human-signed** `MaskingPlan` before any bulk
data moves (schema-first, data-second):

```go
src, _ := connector.NewPostgresSource(dsn, connector.SourceOptions{}) // or NewCSVSource, NewMySQLSource, ...
plan, _ := connector.BuildMaskingPlan(ctx, src, connector.NewRuleClassifier(), connector.PlanOptions{ScanTextColumns: true})
plan.Sign("you", time.Now()) // Run refuses an unsigned plan
vault, _ := connector.OpenSQLiteVault("tenant.vault.db")
d, _ := connector.NewDesensitizer(plan, connector.DesensitizerOptions{Tenant: "acme", KeyProvider: kp, Vault: vault})
rep, _ := importflow.New(db).Run(ctx, connector.Desensitized(src, d), mapping)
```

Default-deny: a column not covered by the signed plan is dropped, never silently passed
through (the desensitizer fails closed). Per-column actions are
`drop`/`redact`/`mask`/`generalize`/`hash`/`pseudonymize`, plus in-place free-text PII
redaction. Pseudonyms are reversible via a *separate* AES-256-GCM token vault keyed per
tenant; the RAG/LLM path never reads the vault and `connector.Unmask` is the only reverse
path. Quasi-identifier re-identification risk is reduced, not zero.

The desensitizer is an `importflow.Source` decorator, so the same masked records feed
**both RAG and the knowledge graph** — pseudonymized join keys become deterministic tokens,
so KG entity IRIs and `bought`/etc. edges survive while the original PII never enters the
graph. See `examples/09_connector` (RAG) and the `e2e_test.go` KG case.

Agent surface: `connector.NewToolbox(db, ToolboxOptions{Vault, KeyProvider, Tenant})` →
`connector.NewMCPServer(tb, opts)` / `connector.RunMCPStdio(ctx, tb, opts)`, or
`connector.RegisterMCPTools(server, tb)` to ride an existing MCP server (e.g. importflow's).
The `cmd/cortexdb-connector-mcp` binary runs the four tools over stdio (config via
`CORTEXDB_PATH`, `CONNECTOR_VAULT_PATH`, `CONNECTOR_TENANT`, `CONNECTOR_KEY_FILE`).

### Near-real-time sync (CDC)

A `Watcher` keeps a knowledge base continuously in sync with a live DB **through
the same privacy gate** — it consumes row-level `ChangeEvent`s and applies
idempotent upserts (and hard deletes) to RAG + KG. Three change sources feed
it; true CDC (hard-delete capture, continuous streaming) is available for **both
Postgres and MySQL**.

**Route A (polling, `NewPollingChangeSource`):** polls
`WHERE <cursor> > <watermark>` per table on demand, is DB-agnostic
(PG/MySQL/Neon), resumes from a checkpoint in the knowledge DB. **Library API
only** — `w.Run(ctx)` does one pass and the caller schedules it (loop / cron).
Needs a monotonic cursor column (e.g. `updated_at`) and **cannot see hard
deletes**.

```go
src, _ := connector.NewPollingChangeSource("postgres", dsn, connector.PollingOptions{
    Tables: []connector.TableCursor{{Table: "orders", CursorColumn: "updated_at", KeyColumns: []string{"id"}}},
})
w, _ := connector.NewWatcher(db, src, connector.WatcherOptions{
    SourceKey: "orders", Desensitizer: d, Checkpoint: cp,
    Mapping: importflow.MappingPlan{Tables: map[string]importflow.TablePlan{
        "orders": {RAG: &importflow.RAGPlan{ContentTmpl: "{name}", IDColumn: "id"}},
    }},
})
_ = w.Run(ctx) // schedule on an interval; resumes from the checkpoint
```

**Route B-PG (Postgres logical replication, `NewPostgresCDCSource`):** a true
CDC source over `pgoutput` that **captures hard deletes** and **streams
continuously** — `w.Run(ctx)` blocks until ctx is cancelled and resumes by LSN
from the checkpoint (`Checkpoint.Position`). Prerequisites: `wal_level=logical`,
a publication (`CREATE PUBLICATION cdc_pub FOR TABLE ...`), and a replication
slot (auto-created); default `REPLICA IDENTITY` (PK) carries the delete key.

```go
src, _ := connector.NewPostgresCDCSource(dsn, connector.PostgresCDCOptions{
    Publication: "cdc_pub", Slot: "cdc_slot",
    Tables: map[string][]string{"orders": {"id"}},
})
w, _ := connector.NewWatcher(db, src, connector.WatcherOptions{
    SourceKey: "orders-cdc", Desensitizer: d, Checkpoint: cp,
    Mapping: importflow.MappingPlan{Tables: map[string]importflow.TablePlan{
        "orders": {RAG: &importflow.RAGPlan{ContentTmpl: "{name}", IDColumn: "id"}},
    }},
})
go w.Run(ctx) // streams insert/update/delete continuously; resumes by LSN
```

**Route B-MySQL (MySQL binlog, `NewMySQLBinlogSource`):** a true CDC source
reading the ROW-format binlog (via go-mysql canal). Like Route B-PG it
**captures hard deletes** and **streams continuously** — `w.Run(ctx)` blocks
until ctx is cancelled and resumes by binlog position (`Checkpoint.Position`).
Prerequisites: MySQL `binlog_format=ROW`, `binlog_row_image=FULL` (defaults in
MySQL 8), a user with `REPLICATION SLAVE, REPLICATION CLIENT`, and a unique
`ServerID`.

```go
src, _ := connector.NewMySQLBinlogSource(dsn, connector.MySQLBinlogOptions{
    ServerID: 1101, Tables: map[string][]string{"orders": {"id"}},
})
w, _ := connector.NewWatcher(db, src, connector.WatcherOptions{
    SourceKey: "orders-binlog", Desensitizer: d, Checkpoint: cp,
    Mapping: importflow.MappingPlan{Tables: map[string]importflow.TablePlan{
        "orders": {RAG: &importflow.RAGPlan{ContentTmpl: "{name}", IDColumn: "id"}},
    }},
})
go w.Run(ctx) // streams insert/update/delete; resumes by binlog position
```

Precondition (all routes): every RAG table's `MappingPlan` must key on the
primary key (`RAGPlan.IDColumn`) so updates/deletes hit the right chunk —
`NewWatcher` errors otherwise. Privacy is unchanged: every streamed row still
passes the signed `MaskingPlan`, raw PII never enters RAG/KG, and pseudonymized
keys become the same deterministic tokens so KG edges survive.

## History: every version, and which one is in effect

**Entity profiles** (`entity_profiles`, history in `entity_profile_history`)
are the kept account of an entity: its relations with their times and one cited
sentence per source document, or the reflector's text when one is set. Recall
puts the profiles of the entities the query names ahead of the chunks
(`profiles`, `[PROFILES]`; two mentioning documents needed unless the caller
names the entity), `expand_entity_context` returns them, and a profile is
rebuilt on read once a write changed its entity's edges. Profiles have their own budget, `max_profile_chars` (default 1500 in total, on top of `max_context_chars`; -1 for none).

**Event time** (when a relation was true in the world, as its source says) is
not the graph's validity columns, which record when the store held a row. It
lives in the relation edge's `valid_from`/`valid_to` properties (RFC 3339,
`[valid_from, valid_to)`): set by `valid_from`/`valid_to`/`at` on a relation
(`upsert_relations`, `knowledge_save`, `GraphRelationship`, graphflow's
`ExtractionEdge`), else read from the sentence naming both ends when it states
one time. graphflow's `SaveTemporalFact`/`QueryFactsAsOf` use the same keys.
Recall's graph facts carry the interval, list a subject's facts of one relation
in time order, and `as_of` on recall leaves out knowledge saved and facts
recorded after it.

Nothing that changes is overwritten silently, and the read tools can ask for
the versions, for an instant, and for the reason a version is the one in effect.
No model is involved.

- **Entities and relations** are bitemporal (`valid_from`/`valid_to`,
  `recorded_at`/`retracted_at`). A closed version moves to
  `graph_node_history` / `graph_edge_history` with `reason`, `superseded_by`,
  `producer`. `graph_history` (`db.GraphHistory`; inputs `entity`, `relation`,
  `from`, `to`, `as_of`, `limit`, `max_versions`, `cursor`) returns the entity's
  versions oldest first, with its edges grouped into one line per subject,
  predicate and direction, so "Leo lives_in Beijing" then "Chengdu" is one line of
  two versions. A version carries its interval, status (`current`, `superseded`,
  `retracted`, `merged`, `ended`), reason, `superseded_by`, producer, the schema
  id and version that decided its closure, and its provenance. A version in
  effect (now, or at `as_of`) carries `in_effect`: `only_version`, `replaced`
  (with the rule: single-valued link in schema vN, explicit supersede,
  retraction), `revised` (rewritten in place), `merge_survivor`, or
  `several_in_effect` (several live values; it states the schema's opinion,
  `multi_valued`, `no_opinion` or `single_valued_unenforced`, and names no
  winner).
- **Write-time supersession**: when the active ontology gives a link a `ONE`
  side, `upsert_relations` and graphflow close the old value in the same
  transaction as the new one. Where the schema says nothing, nothing is closed.
  Relations extracted from documents are not superseded at write time; both
  values stay live and read as `several_in_effect`.
- **Triples**: a deleted triple moves to `kg_triples_history`. `as_of` (RFC 3339)
  on `knowledge_graph_query`, `knowledge_graph_find`, `expand_graph` and
  `graph_cypher_query` reads the graph as it stood (`cortexdb.AsOf(ctx, t)` in
  Go); a write, including a SPARQL Update, under `as_of` is refused, and a
  malformed instant is an error, never now. `knowledge_graph_history` lists the
  versions of a `subject`'s triples. `vacuum_graph` is the only call that destroys
  history, triples included.
- **Ontology**: every save appends to `ontology_schema_versions`; activation
  intervals are in `ontology_activations`. `ontology_history` lists versions with
  change summaries, saver and active intervals; `ontology_get` takes `version` or
  `as_of`; `ontology_diff` takes `from_version` / `to_version`;
  `ontology_action_audit` takes `schema_id` / `schema_version`. A rollback is a
  save of the old definition, which appends a new version. A deleted schema keeps
  its history.
- **Access**: ordinary tools through `CallTool`; a read-only key may call the
  three history tools, a key confined to a collection or user is refused them.
- **Live view**: History on a selected node opens the timeline (one rail per
  relation and direction, `in_effect` in words, "several values in effect"
  marked); the As of field pins the page to an instant and find and expand follow
  it; the Ontology page's Versions tab (`/ontology?tab=versions`, old
  `/ontology-history` redirects) lists a schema's versions and diffs any two. Routes:
  `/api/history`, `/api/ontology/history`, `/api/ontology/diff`, `as_of` on
  `/api/find` and `/api/expand`; a malformed instant is a 400.
- **Limits**: document-extracted relations are not superseded; triples and schemas
  from before this release have a single starting version; an inferred triple's
  rule shown is the latest one; a partly bound triple-term pattern read as of the
  past misses terms no current triple uses; a pinned find matches names as they are
  today.

## Tools and MCP

In-process tool calls:

```go
tools := db.GraphRAGTools()
defs := tools.Definitions()
resp, err := tools.Call(ctx, "knowledge_graph_query", payload)
_, _, _ = defs, resp, err
```

MCP server:

```go
server := db.NewMCPServer(cortexdb.MCPServerOptions{})
_ = server
```

Every tool carries MCP annotations from its definition (`ToolDefinition.MCPAnnotations`):
a read has `readOnlyHint` and `idempotentHint`; a write has `idempotentHint` when a repeat
with the same arguments changes nothing more (an upsert on a stated id, a delete) and
`destructiveHint` when it may delete or overwrite. Remote mode passes them through from
`ListTools`.

Agents are shown 17 everyday tools by default. A tool named in this skill that is not in your list is still there: find it with `find_tools`, then run it by name with `call_read_tool`, or `call_write_tool` if it changes anything. `CORTEXDB_TOOLS=all` (or `serve --tools all`) lists them all.

From a shell, `cortexdb` (`cmd/cortexdb`) reaches every tool through the same MCP server
`cortexdb serve` runs, connected in memory: `cortexdb tool list|describe|call`, with
`--arg key=value` typed by the tool's schema, `--json`, and `--yes` for a destructive tool;
`search`, `remember` and `get` are shortcuts for `knowledge_memory_recall`, `memory_save` and
`memory_get`. The modes of `cortexdb-mcp-stdio` are its subcommands (`doctor`, `graph html`,
`memory export`, `hook recall`, …), and `cortexdb-mcp-stdio --<mode>` still works. Both
binaries are built from `internal/cli`, whose command table drives dispatch, flag checks,
help and completion. Common flags: `--db`, `--remote`, `--remote-token-file`,
`--format text|json`, `--quiet`; a wrong command line exits 2.

Important tools:

- GraphRAG: `ingest_document`, `ingest_media`, `search_media`, `search_text`, `expand_graph`, `build_context`
- Knowledge/memory: `knowledge_save`, `knowledge_search`, `memory_save`, `memory_search`
- Knowledge graph: `knowledge_graph_upsert`, `knowledge_graph_query`, `knowledge_graph_shacl_validate`, `knowledge_graph_infer_refresh`
- KnowledgeMemory: `knowledge_memory_recall`, `knowledge_memory_build_context_pack`, `knowledge_memory_reflect`, `knowledge_memory_consolidate`
- Ontology: `ontology_save`, `ontology_get`, `ontology_list`, `ontology_delete`, `ontology_diff`, `ontology_history`, `ontology_action_list`, `ontology_action_apply`, `object_set_resolve`
- Inference: `apply_inference`, `rules_save`, `rules_list`, `rules_delete`, `rules_apply`, `inference_explain`
- Decision ledger: `decision_record`, `decision_chain`, `decision_precedents`
- Execution graph: `execution_run_start`, `execution_step_begin`, `execution_step_end`, `execution_step_record`, `execution_run_finish`, `execution_run_get`, `execution_runs_list`, `execution_step_lineage`, `execution_run_replay`
- Workflow graph store: `workflow_tool_register`, `workflow_tools_list`, `workflow_policy_save`, `workflow_policies_list`, `workflow_save`, `workflow_definition_get`, `workflow_start`, `workflow_claim`, `workflow_report`, `workflow_tool_call_start`, `workflow_tool_call_end`, `workflow_tool_invoke`, `workflow_cancel`, `workflow_get`, `workflow_list`, `workflow_observations`
- History: `graph_history`, `knowledge_graph_history`, `ontology_history`; `as_of` on `knowledge_graph_query`, `knowledge_graph_find`, `expand_graph`, `graph_cypher_query`
- Aggregates and thresholds: `aggregate_metadata`, `representative_records`, `search_vector_range`
- Graph introspection: `graph_schema`, `graph_property_values`, `graph_statistics`, `graph_health`
- Brain stats: `brain_stats` (rows per store, size on disk, vector index, process memory; also the gauges on `cortexdb-grpc`'s `/metrics` and the live view's `/stats` page)
- Imported tables (SQLite only): `imported_tables_list`, `imported_tables_describe`, `imported_tables_query` — read-only SQL (`GROUP BY`, joins, window functions) over tables `importflow` kept as tables
- Claim checking: `verify_claims`, `fact_provenance`, `uncited_facts`, `check_against_sources`
- Graph analytics: `rank_graph_nodes`, `predict_graph_edges`
- Disambiguation: `disambiguate_mentions`
- Path retrieval: `search_paths` (and `return_paths` on `search_graphrag_lexical`, `relation_policies` on `expand_graph`)
- Side graphs (`cortexdb-mcp-stdio` only, kept on the local machine): `side_graph_write`, `side_graph_read`, `side_graph_list`, `side_graph_drop`

Separate workflow toolboxes:

- memoryflow: `memoryflow_resolve_taxonomy`, `memoryflow_ingest_transcript`, `memoryflow_recall`, `memoryflow_wake_up_layers`, `memoryflow_close_session`, `memoryflow_list_episodes`, `memoryflow_get_transcript`, `memoryflow_append_diary`, `memoryflow_list_diary`, `memoryflow_prepare_reply`, `memoryflow_apply_memory_edits`
- graphflow: `graphflow_build`, `graphflow_analyze`, `graphflow_report`, `graphflow_export`, `graphflow_run`, `global_search`, `build_community_hierarchy`
- importflow: `importflow_plan`, `importflow_run`, `importflow_ddl_plan` (deterministic `CREATE TABLE` DDL → reviewable knowledge-graph MappingPlan, no LLM), `importflow_ddl_plan_ai` (LLM-refined DDL→KG plan; returns refined plan + deterministic baseline + `llm_used`; without an `LLMInferer` it returns the baseline) (via `importflow.NewToolbox(im)`, `importflow.AddMCPTools(server, toolbox)`, or `importflow.NewMCPServer(im, opts)` / `importflow.RunMCPStdio(ctx, im, opts)`; also served by `cortexdb-mcp-stdio` and, for a shared brain, by `cortexdb-grpc`)
- connector: `connector_introspect`, `connector_plan`, `connector_run`, `connector_unmask` — privacy gate over a live DB/source feeding RAG + KG. Wire via `connector.NewMCPServer(tb, opts)` / `connector.RunMCPStdio(ctx, tb, opts)`, `connector.RegisterMCPTools(server, tb)` to ride another server, or run `cmd/cortexdb-connector-mcp`.

### Shared brain — one CortexDB, many agents and machines

By default every agent opens its own SQLite file. Point them at one central
`cortexdb-grpc` instead and Claude Code, Codex, OpenClaw and agents in other VMs
read and write the **same** memory and knowledge graph.

On the host that owns the database:

```bash
CORTEXDB_PATH=$HOME/.cortexdb/cortexdb.db \
CORTEXDB_GRPC_ADDR=10.0.0.5:47821 \
CORTEXDB_GRPC_TOKEN=<token> cortexdb-grpc
```

On every client:

```bash
export CORTEXDB_REMOTE="10.0.0.5:47821"
export CORTEXDB_GRPC_TOKEN="<the same token>"
```

That is the whole change. The MCP server then opens no local database: it
discovers the tool surface from the server at startup and proxies every call, so
all tools — current and future — work identically. The `UserPromptSubmit`
auto-recall hook follows the same remote, so injected memories come from the
same brain the tools write to. So do `--memory-html`, `--export-memory`,
`--memory-usage` and `--sync-memory`: all four route through one shared
remote-fetch path that walks the brain a `memory_list_all` page at a time
rather than asking for everything in one call, so none of them stop working
once a brain no longer fits in one gRPC message.

Transport is plaintext by design — run it over loopback, a trusted LAN, or
Tailscale, or publish it as `https://host` behind a TLS-terminating proxy
(`CORTEXDB_REMOTE=https://host`; see `pkg/rpc/endpoint.go`). With a single
token, **the token is the access control**: anyone holding it has full
read/write access. For finer control, give the server a key file
(`CORTEXDB_KEY_FILE` or `-keys`): each key is `read-only` or `read-write` and
can be confined to user ids, memory scopes, namespaces and collections. The
server reads the file again when it changes, so a key added or removed applies
without a restart; a change that does not load leaves the keys in force and is
logged. Embedder and LLM settings live on the server, not the
clients. `--graph-html`, `--recall-eval` and `--capture-session` follow the
remote too. Some one-shot modes are local-only by design — `--learn-path`,
`--reembed-memories`, `--graph-cleanup` and `cortexdb graph
clear-chunk-vectors` among them; the last three need direct database access, so
they run where the database lives.

The graph view is also an MCP tool, `render_graph_html`. It is one of the few
tools that are **not** proxied to the shared brain — with `serve_graph_3d`,
`side_graph_*` and `import_agent_memory`, it runs where the MCP server runs. The
graph is read remotely, but the HTML is rendered and written locally, because the caller needs the
file on its own filesystem to open or attach it — a server-side render would
land it on the brain's host, out of reach of whatever asked. Set
`CORTEXDB_VIEW_DIR` to choose where renders go.

`serve_graph_3d` serves the live 3D view, and the view can be asked, not only
looked at. Its Explore bar finds a node by name anywhere in the store (not only
in the drawn core), asks the brain a question and lights up what the answer
names, and runs read-only Cypher; any node can be expanded to its neighbours,
including ones outside the core, and the inspector works on a shared brain too.
Everything it runs is on a fixed list of read-only tools (`liveview.ExploreTools`,
held against the catalogue's `Mutates` by a test); SPARQL is not on it, because
`knowledge_graph_query` also runs updates. A view opens wherever its link says —
`?focus=ID|name&hops=N`, `?find=`, `?ask=`, `?cypher=`, `?q=`, `?type=`,
`?edge=`, `?explore=0`, `?mode=light|dark|auto` (light by default) — and embedders can drive it with `postMessage`
(`cortexdb:focus`, `cortexdb:find`, `cortexdb:ask`, `cortexdb:cypher`). On a
phone the inspector is a bottom sheet and the other panels start folded; a
focused node is framed in the part of the screen the panels leave uncovered.
Relations are directed and coloured by predicate; `co_occurs` is grey and hidden
by default. Beside the graph, **Changes** lists every fact added, replaced,
retracted or merged, newest first and in words, filtered by kind, op, producer
and entity (`/api/changes`), and **Entity** (`/entity?id=`) shows one entity's
relations by predicate, why each current value is in effect and what it
replaced (`/api/entity`); **Activity** shows the tool calls when the MCP server
serves the view. All of it updates over one SSE stream, `/api/stream`
(`snapshot`, `delta`, `activity`, `change` with its seq as the event id); a page
that reconnects sends `Last-Event-ID` and is replayed what it missed from the
change log, exactly once, or told to `reset` (`pruned`, `behind`, `ahead`,
`unavailable`) and sent a fresh snapshot. The view mounts under a prefix of
another mux (`http.StripPrefix`), a host can leave pages out of it
(`liveview.WithoutPages`: gone from the navigation and router, their paths and
the API routes only they read answer 404), and `changes_since` takes `before` (read
backwards) and `explain` (add `superseded_by`, `replaces` and the schema to node
and edge events). The same server draws the brain as a library, a view of the graph page (`library_url` in the result, `/?view=library`, or `view=library`; old `/library` links redirect there): each memory is a book on the shelf of the project it names, shelves group into wings by their projects' relations, an entity is an index card listing every book that mentions it, and a book opens on a lectern with its text, index and see-also.

`import_agent_memory` brings in the memory a person already has, so a new brain does not start empty. By default it imports Claude Code's memory notes (`~/.claude/projects/*/memory/*.md`), `CLAUDE.md` / `AGENTS.md`, and Codex's own memories (`~/.codex/memories_1.sqlite` and the notes in `~/.codex/memories`). With `sources: ["claude_sessions", "codex_sessions", "dsh_sessions"]` it also distils past transcripts into memories (DeepSeek Harness sessions are read from `$DSH_HOME`, default `~/.dsh`), the way a session is captured when it ends. Each transcript is a model call (`CORTEXDB_LLM_*`), so one call does `max_sessions` (default 5) and says how many are left; `since` limits the window (`30d`, `2026-09-01`), and `~/.cortexdb/imported-sessions.json` keeps a transcript from being read twice. Like `render_graph_html` it runs where the MCP server runs, because that is where the files are, and writes to whichever brain the server uses, local or shared. `dry_run` counts first; ids are stable, so running it again refreshes rather than duplicates. From a shell: `cortexdb-mcp --import-agent-memory [--sessions] [--since 30d] [--max N] [--dry-run]`.

A capture also retires what it made untrue. Each fact a session yields is looked up in the brain, and one more model call is asked which existing memories it contradicts — the same thing with a different current value, not merely the same topic. Those are saved as superseded by the new memory (`supersedes`): kept, exported, stamped `superseded_by` / `superseded_at`, and no longer recalled as current, so a wrong call is undone by clearing one key. The later date wins: a fact from a session imported months late does not retire newer memories, and is dropped if one already contradicts it. At most five memories are retired per pass, and a failed check saves everything and retires nothing. The SessionEnd capture, the cortexdb-live mod and `import_agent_memory`'s session import all do this.

Recall can return an index instead of every hit whole: `knowledge_memory_recall` with `detail: "index"` returns the same hits in the same order, each cut to its first line with its id and date, and a context pack that lists them. Pick what to read, then fetch those whole with `memory_get` `memory_ids` (several ids at once, in the order given; unknown ids come back in `missing`) or `knowledge_get` `knowledge_ids` (the same for documents). Use it for broad questions where most hits will not be read.

What a capture sends to the model and saves is scrubbed: text between `<private>` and `</private>` is removed, credentials in the shapes they are issued in (API keys, GitHub/AWS/Slack/Google/npm tokens, `Bearer` tokens, PEM private keys, `password=`-style settings) become `[REDACTED]`, and a fact that repeats a current memory word for word is not saved again. A Claude Code capture is also shown the project's file memory (`~/.claude/projects/<slug>/memory/*.md`, beside the transcript) as already recorded, and extracts only what those notes lack, since they are in context every session already; a project without one is captured as before. A Claude Code capture also lists the files the session read and modified, named from their repository root, and links each memory to the files it is about as entities of type `file`. The plugin's hooks read that back: SessionStart adds the standing rules (`memory_standing_rules`: global memories of type `preference` or `rule` with importance 0.8 or more, still current, most important first, capped at 16 rules and 2,400 characters; recall puts any it finds in a `rules` context-pack section ahead of everything else) and an index of the most recent memories about the project the session starts in (`cortexdb-mcp --session-context`), and a PreToolUse hook on Read/Edit/Write adds the memories about a file before the agent opens it, once per file per session (`--file-context`). Every hook block stays under 9,000 characters, cut whole entries at a time, because Claude Code replaces a larger one with a short preview.

With an active ontology, a capture is told its object types: the active schema is read once per run (on a shared brain through `ontology_list`), each declared type's `api_name`, a one-line description and its aliases are listed in the prompt — at most 60 types, 160-character descriptions, 5 aliases, so a large schema cannot crowd out the transcript — and the model types each entity with one of those api names or leaves the type empty. An alias is saved as its api name, an undeclared type as the generic `entity`, and `file` entities keep their type. graphflow's `LLMExtractor` does the same under `Pipeline.Run` (undeclared → `graphflow_node`). With no active schema, or when it cannot be read, the prompts are byte for byte what they were, and a failed read never fails the capture.

Both bulk listings behind these views are paged: `memory_list_all` (default
limit 500) and `graph_list_all` (default limit 2000) each take `limit` and
`cursor`. `memory_list_all` always pairs `truncated` with `next_cursor` —
never one without the other — so a caller resumes exactly where it left off
instead of restarting the walk. `graph_list_all` has two modes, and only one of
them makes that same pairing: with no `cursor` and no `order` it keeps the
most-connected core, which is what makes a large graph renderable, and sets
`truncated` alone — degree ranking has no stable page boundary to resume from,
so there is no `next_cursor` to give. `order: "id"` — or simply supplying a
`cursor` — switches to a stable, resumable walk of the whole graph instead,
where `truncated` and `next_cursor` pair the same way `memory_list_all`'s do; a
page's edges may reference nodes that land on a later page, so the subgraph is
complete only once the walk finishes. Cursors are opaque and tagged with the
listing that produced them, so handing a `memory_list_all` cursor to
`graph_list_all`, or the reverse, fails loudly rather than silently returning
the wrong page.

## OpenClaw, Hermes, DeepSeek Harness and Obsidian Plugins

Native host-memory adapters live under `plugins/`:

- `plugins/openclaw-cortexdb-memory` registers OpenClaw's exclusive `memory`
  capability and CortexDB recall/store/delete tools.
- `plugins/hermes-cortexdb-memory` registers Hermes Agent's `MemoryProvider`
  with automatic prefetch and completed-turn synchronization.
- `plugins/dsh-cortexdb-memory` (package `cortexdb-dsh-memory`, installed
  from this repository's release tags) is a DeepSeek
  Harness cordis bundle: recall on `agent/pre-step` for each typed prompt,
  session capture through `cortexdb-mcp --capture-session` (memories under
  `auto:dsh-<session>:`), and `cortexdb_memory_search` / `_store` / `_forget`
  tools. It speaks gRPC over `node:http2` with no runtime dependencies, because
  dsh installs plugins with pnpm, which refuses unapproved build scripts such
  as protobufjs's. Past dsh sessions import through `import_agent_memory`'s
  `dsh_sessions` source.
- `plugins/obsidian-cortexdb` (Obsidian plugin id `cortexdb`, desktop only,
  released as `cortexdb-obsidian.zip`) bundles the dsh plugin's gRPC client: a
  side panel recalls on the open note with `knowledge_memory_recall` (memories,
  knowledge, entity chips); commands save a selection with `memory_save` and
  notes with `knowledge_save` as `obsidian:<vault>/<path>`, re-sending only
  changed notes and deleting removed ones; *Export the brain* writes
  `memory_list_all` and `graph_list_all` (id walk) into a folder of memory and
  entity notes linked by wikilinks, whose edited bodies go back through
  `memory_update`. The token is an Obsidian `SecretStorage` secret, never in
  the vault.

All adapters call the existing gRPC `ToolsService` and prefer
`knowledge_memory_recall`; do not implement a separate retrieval or storage path
inside an agent plugin. The `skills/cortexdb-memory-*` directories remain the
lighter explicit-tool integration.

## Memory grades

- `memory_save` / `knowledge_memory_remember` / `memory_update` take `grade`
  (`verified`, `self_consistent`, `asserted`, `held`, `refused`) and
  `grade_why`, stored as the contract keys `_grade` / `_why`
  (`pkg/cortexdb/memory_grade.go`). `verified`, `held` and `refused` need
  `grade_why`. No grade is untagged, kept apart from `asserted`.
- `MemoryRecord.Grade` / `GradeWhy` come back on every read. `min_grade` on
  `memory_search` and `knowledge_memory_recall` filters every retriever
  (`memoryFilteredBy`), and on recall documents by `_grade` too.
- The context pack puts `asserted` / `held` memories in an
  `unverified_memories` section; auto-recall blocks mark them
  `UNVERIFIED (…)`; capture grades facts and lessons and leaves preferences and
  decisions untagged; `--export-memory` writes the grade, `--sync-memory`
  reads it back, `--min-grade` exports only what was checked.

## Memory changes

- `memory_save` `supersedes` stamps the old memories `superseded_by` /
  `superseded_at`; recall hides them (`memoryFilteredBy`). A hit that
  superseded others carries `replaces` (id, excerpt, saved_at, superseded_at,
  superseded_by, written_by, source; oldest first, at most 4 steps / 6
  memories, the caller's scope only), read through the
  `idx_messages_superseded_by` expression index
  (`pkg/cortexdb/memory_supersession.go`). The context pack line of such a hit
  ends `[changed <date>; before: "<previous value>"]` within the memory budget;
  the auto-recall line ends `(changed <date>; before: …)`.
- `memory_get` of a replaced memory sets `superseded_by` and `current_id` (the
  end of the chain).
- `as_of` (RFC 3339) on `memory_search`, `knowledge_memory_recall` and
  `knowledge_memory_build_context_pack`: memories saved after it are dropped
  (`after_as_of`), supersession and expiry are judged at it. Memory half only;
  read-only. Typed gRPC `SearchMemory` takes `as_of` and returns `replaces`.
- No word lists decide what changed: supersession stays explicit.

## Observability

- Request ids: every call carries `x-request-id` (gRPC metadata / REST header;
  MCP results carry it in `_meta` as `cortexdb/request_id`), from the MCP server
  through gRPC to the trace record. `pkg/observability.Call` holds it with the
  key, the client's host/project/agent and what a recall reported; clients send
  one (`rpc.CallInterceptor`, the Node/Python clients) or the server mints it.
- Flow traces (W3C Trace Context): a call that arrives with `traceparent`
  (gRPC metadata, HTTP header, MCP `params._meta.traceparent`; `tracestate`
  passed through) runs as a child span of it, otherwise it starts a trace; a
  malformed value is dropped, never logged. The server returns its own span in
  `traceparent` (MCP: result `_meta` `cortexdb/traceparent`). Outbound gRPC,
  embedder, LLM, reranker and SPARQL SERVICE calls forward it. Library callers:
  `observability.WithTraceparent(ctx, tp, ts)`; read with `TraceID(ctx)`,
  `SpanID(ctx)`, `Traceparent(ctx)`, `LogArgs(ctx, …)`. Log lines, trace records
  and recall-log rows carry `trace_id`/`span_id`; `recall_log_list` and
  `/recalls?trace=<id>` filter by it.
- Logs: `log/slog` (`CORTEXDB_LOG_FORMAT=text|json`, `CORTEXDB_LOG_LEVEL`). The
  trace record (`CORTEXDB_TRACE`, `CORTEXDB_SLOW_MS`, `CORTEXDB_TRACE_FILE`)
  carries the request id, reply bytes and a recall's explain record; the file
  rotates (`CORTEXDB_TRACE_MAX_MB`, `CORTEXDB_TRACE_KEEP`, `CORTEXDB_TRACE_MAX_AGE_DAYS`).
- Recall explain: `knowledge_memory_recall` with `explain: true` returns
  `RecallExplain` — plan (with the caller's `planner`), per-retriever candidates
  with raw scores, fused list, floor/filter drops, final hits. `degraded` is on
  every recall, memory search and knowledge search response
  (`embedder_unreachable`, `vector_search_failed`, `keyword_search_failed`).
- Metrics and health: embedder reachability/latency/probe
  (`CORTEXDB_EMBED_PROBE_SECONDS`), recalls per tool and key, empty and degraded
  recalls, floor drops, reply-size histogram; `/healthz` is `ok` or `degraded`
  (503 only with `?strict=1`).
- Recall log (opt-in, `CORTEXDB_RECALL_LOG=1`, `CORTEXDB_RECALL_LOG_DAYS`,
  `CORTEXDB_RECALL_LOG_MAX_ROWS`): tables `recall_log`, `recall_log_hits`,
  `recall_feedback`; tools `recall_log_list`, `recall_log_get`,
  `recall_log_stats`, `recall_feedback`, `recall_feedback_export` (golden-set
  JSONL), held to the calling key. The live view's `/recalls` page reads it;
  the graph page shades by it (`?color=recalls`) and replays one (`?replay=<id>`).
  An open view follows the log's head, so every client's recall reaches the
  graph, the activity feed and the timeline as it happens.

## gRPC Sidecar + Rust / Python / Node clients

The full facade is also served over gRPC for non-Go callers:

- Server binary: `cmd/cortexdb-grpc` (env/flags: `CORTEXDB_PATH` / `-db`,
  `CORTEXDB_GRPC_ADDR` / `-addr` default `127.0.0.1:47821`, `CORTEXDB_GRPC_TOKEN` /
  `-token` enables bearer auth, `CORTEXDB_KEY_FILE` / `-keys` a JSON file of scoped
  API keys that replaces the single token, `CORTEXDB_BACKUP_DIR` / `-backup-dir`
  where `AdminService.Backup` may write, `CORTEXDB_HTTP_ADDR` / `-http-addr` also
  serves REST + `/metrics` + `/healthz` + `/debug/vars`, `CORTEXDB_TLS_CERT` + `CORTEXDB_TLS_KEY`
  / `-tls-cert` + `-tls-key` serve TLS, `CORTEXDB_ALLOW_NO_AUTH` / `-allow-no-auth`
  allows listening past loopback with no token or keys, `OPENAI_BASE_URL`/`OPENAI_API_KEY`/`CORTEXDB_EMBED_MODEL`/
  `CORTEXDB_EMBED_DIM` wire an OpenAI-compatible embedder; unset → lexical mode).
  Flags override the environment, which overrides the defaults. `-health`
  probes a server already running at `-addr` and exits non-zero when it is not
  serving, so the binary is its own liveness check; a wildcard listen address is
  probed on loopback. Running it as a service: `deploy/` has the systemd unit,
  the container image (whose `HEALTHCHECK` is `cortexdb-grpc -health`) and the
  compose file, plus backup/upgrade notes.
- Proto contract: `proto/cortexdb/v1/` — services `KnowledgeService`,
  `MemoryService`, `KnowledgeGraphService`, `GraphRagService`, `ToolsService`
  (generic `CallTool(name, json)` over the same toolbox as MCP), `ContractService`,
  `DecisionService`, `AdminService`.
- Go layers: generated stubs in `pkg/rpc/v1`, conversion-only handlers in
  `pkg/rpcserver` (no business logic there). Regenerate via `scripts/gen-proto.sh`.
- Clients (all published under the name `cortexdb-client`, mirroring the same
  `knowledge`/`memory`/`graph`/`graphrag`/`tools`/`admin` sub-clients + bearer token):
  - Rust — `clients/rust/` (crates.io): `cargo add cortexdb-client`;
    `CortexClient::builder(endpoint).token(t).connect()`; optional
    `managed-server` feature downloads/spawns the sidecar with an auto token
    (`Sidecar::ensure().spawn(db)`). Generated code committed (`src/gen/`).
  - Python — `clients/python/` (PyPI): `pip install cortexdb-client`;
    `CortexClient.connect(endpoint, token=t)`. Target for Python agents (Hermes).
  - Node — `clients/node/` (npm): `npm install cortexdb-client`;
    `CortexClient.connect(endpoint, { token })`, promise-based. Target for Node
    agents (OpenClaw); protos loaded at runtime, no build step.
- Single-node by design: one sidecar process owns one SQLite file; isolate
  multi-user data with memory scopes / KG namespaces / collections.
- Agent Skills: `skills/cortexdb-memory-hermes` (Python) and
  `skills/cortexdb-memory-openclaw` (Node) are agentskills.io-format skills that
  wire CortexDB in as agent memory + KG. Published to ClawHub
  (`clawhub skill install cortexdb-agent-memory`) and installable from git /
  skills.sh (`hermes skills install git:liliang-cn/cortexdb@main`,
  `npx skills add liliang-cn/cortexdb`).

## Optional Semantic Router

`pkg/semantic-router` is optional. Use it before CortexDB tools when you need intent routing.

No-embedder lexical router:

```go
router, _ := semanticrouter.NewLexicalRouter(semanticrouter.WithSparseThreshold(0.1))
_ = router.Add(&semanticrouter.SparseRoute{Name: "memory_save", Utterances: []string{"remember this", "save to memory"}})
route, _ := router.Route(ctx, "please remember this")
_ = route.RouteName
```

## Examples

The examples are architecture-oriented:

```bash
go run ./examples/01_core
go run ./examples/02_rag
go run ./examples/03_memoryflow
go run ./examples/04_knowledge_graph
go run ./examples/05_graphflow
go run ./examples/06_tools_mcp
go run ./examples/07_importflow
go run ./examples/08_self_knowledge_graph   # docs -> graphflow -> KG of this project; qa_test.go answers from graph edges
go run ./examples/16_ontology               # typed object types, actions, object sets, typed tools, schema diff
```

Use `examples/05_graphflow` to verify OpenAI-compatible LLM graph extraction with structured output.

## Checks

When changing CortexDB, run:

```bash
go build ./...
go test ./...
```
