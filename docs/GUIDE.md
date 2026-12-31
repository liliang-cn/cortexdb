# CortexDB

[![Go Reference](https://pkg.go.dev/badge/github.com/liliang-cn/cortexdb/v2.svg)](https://pkg.go.dev/github.com/liliang-cn/cortexdb/v2) [![CI](https://github.com/liliang-cn/cortexdb/actions/workflows/ci.yml/badge.svg)](https://github.com/liliang-cn/cortexdb/actions/workflows/ci.yml) [![codecov](https://codecov.io/gh/liliang-cn/cortexdb/branch/main/graph/badge.svg)](https://codecov.io/gh/liliang-cn/cortexdb) [![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

A pure-Go, single-file AI memory and knowledge graph library and plugin. Use CortexDB as an embedded memory/KG layer in your own Go agent projects, or install it as a shared memory brain for Claude Code and Codex. SQLite is the kernel — one file holds vectors, lexical/RAG search, scoped agent memory, an RDF/SPARQL/RDFS/SHACL knowledge graph, and MCP tools. Works with no embedder (lexical mode) or any OpenAI-compatible embeddings endpoint.

## Why CortexDB?

Use CortexDB when you want an agent memory layer that is embedded, inspectable, and graph-aware without standing up more infrastructure.

| If you were considering... | CortexDB gives you... | Trade-off |
| --- | --- | --- |
| `chromem-go` or a small embedded vector store | Vectors plus lexical search, durable knowledge, scoped memory, RDF/SPARQL, and MCP tools in one SQLite file | More surface area if all you need is a tiny vector collection |
| `sqlite-vec` or raw SQLite extensions | A Go facade for RAG, memory, hybrid retrieval, graph facts, and agent tools | Less low-level SQL control than wiring extensions yourself |
| Chroma, Qdrant, LanceDB, or a hosted vector DB | No service to run, no separate storage plane, and lexical mode with no API key | Not trying to be a distributed vector database |
| Fuseki, GraphDB, Stardog, or a standalone graph DB | Enough RDF/SPARQL/RDFS/SHACL for local-first agent workflows, next to the text and memory store | Not a full enterprise RDF server |
| Custom memory tables for Claude Code/Codex | A packaged plugin, MCP server, auto-recall path, and reusable memory/KG tools | Bring your own product-specific memory policy |

Planning a launch or community post? See [docs/LAUNCH_KIT.md](LAUNCH_KIT.md) for ready-to-edit Show HN, Reddit, and demo scripts.

## Feature reference

- **KnowledgeMemory brain facade** — `Recall` / `Remember` / `Reflect` / `Consolidate` / `PromoteToKnowledge` / context packs; fused retrieval across episodic memory, durable knowledge, and GraphRAG chunks; relational answers returned as **graph facts** (`Alice —uses→ Apollo`) read from edges, reliable even with no embedder; deterministic no-LLM `extract_conversation`; memories can carry inline entities/relations so one call stores and graphs them.
- **Composable retrieval** — `cortex_query`: vector / lexical / hybrid / graph prefetch lanes fused by RRF, weighted RRF, or DBSF, with metadata filters and per-source score debugging; an `Authorize` callback gates every candidate (RBAC/ABAC at the retrieval layer); pluggable reranker.
- **Vector + lexical engine** — FTS5, HNSW / IVF / Flat indexes, scalar and product quantization, and `IndexTypeBinary`: 1-bit codes (1/32 of the memory) searched by Hamming distance, then the shortlist rescored exactly — recall@10 0.979–0.996 on real 768-d embeddings at the default 8× oversample, ~110× faster than a flat scan at 100k vectors; on PostgreSQL it uses pgvector's `binary_quantize`. For small devices, `cortexdb.EmbeddedConfig` holds the HNSW index as SQ8 codes, bounds SQLite's caches and connections (`core.ResourceConfig`) and saves the index snapshot periodically, written and read in 4 MiB chunks: 100k 768-d vectors open from the snapshot in 0.28 s with a 193 MB heap and a 297 MB peak RSS. Geospatial indexing, semantic query routing.
- **External retrieval lanes** — a search cluster you already run (Meilisearch, Weaviate, …) can be one fused lane via `QuerySource`, without becoming the storage: it names candidate ids, the brain still owns the content, and a stale id is dropped rather than fabricated.
- **The knowledge contract** — every record can say *how it knows* and *how sure*: `_source`, `_chunk`, `_producer`, and a `_grade` from a closed set — `verified` (a named person kept it), `self_consistent` (derived from something that stated it), `asserted` (a model or a person said so, unchecked), `held`, `refused` (the vocabulary declined it, with why). `contract_tally` answers what the whole shelf stands on, counting the untagged rows too; `contract_needs_attention` lists what wants a person — including the `possiblySame` links entity resolution writes when two names *might* be one entity, instead of merging on a guess; `fact_provenance` cites the text a fact came from; `verify_claims` checks (subject, relation, object) triples against the graph — supported, contradicted (a single-valued link holds another value, the interval ended, or a `_contradicts` record denies it) or absent — each verdict with its provenance, no model involved. Producers call `ValidateContract` before they write. [alchemy](https://github.com/liliang-cn/alchemy) writes the contract for every graph it loads here — the one sink of its six that does.
- **Images, audio and video** — `ingest_media` stores a photo, a recording or a video as a document whose text is derived from the file: a caption and the text visible in an image, the transcript of a recording, a video's transcript and the captions of its frames on one timeline. The text is searched like any other, with or without an embedder, and a hit says the file and the moment (`media.spans`: `start_ms`/`end_ms`). CortexDB calls no model: describer, transcriber and frame sampler are interfaces, with an Ollama, an OpenAI-compatible (whisper.cpp) and an ffmpeg one in `pkg/media`, or the caller sends the text it derived. The file's hash is the content hash: an unchanged file is never derived twice, and a better model replaces exactly its chunks.
- **Swappable storage** — SQLite by default; a `postgres://` DSN moves the same brain to **PostgreSQL + pgvector**, with vectors, hybrid search, memory and the RDF graph all running on either. Compile-time backend registry, not a plugin system (storage is the hot path). 104 opt-in PostgreSQL tests, mostly parity: one test body, both databases, same answer required.
- **Knowledge graph** — RDF triples/quads on the same file, **and the property graph readable as RDF**: everything extraction and `upsert_entities` write answers SPARQL, inference and SHACL as read-only triples (`cxn:` nodes, `cxt:` types, `cxr:` relations, `cxp:` properties) with no copy to keep in sync. **RDF 1.2**: triple terms `<<( s p o )>>`, reified triples and `{| |}` annotations, so a statement about a fact — who said it, how sure — is itself queryable; base-directed literals. SPARQL 1.1 and 1.2 — queries, updates with graph management (`ADD`/`COPY`/`MOVE`/`CLEAR`/`DROP`), every property path, results as JSON/XML/CSV/TSV, and `SERVICE` through a handler the application sets — passing the W3C test suites on both backends: RDF 1.2 and RDF/XML in full, SPARQL 1.2 269/269, SPARQL 1.1 query 329/331 (the two are a deliberate leniency: `"1" + "2"` is 3), update 157/157, results formats and federation in full. Semi-naive materialized inference over RDFS and the OWL 2 RL rules — `inverseOf`, symmetric, transitive, `equivalentClass`/`equivalentProperty`, `sameAs`, **keys** (`FunctionalProperty` / `InverseFunctionalProperty` / `hasKey` derive `sameAs`: the same e-mail is the same person), **property chains**, and class expressions (`someValuesFrom`, `allValuesFrom`, `hasValue`, `intersectionOf`, `unionOf`, `oneOf`, max cardinality) — kept current **automatically** as facts change (delete-and-rederive, asynchronous, `WaitForInference` to read your own writes), every inferred triple explainable. Contradictions (`disjointWith` and `AllDisjointClasses`, disjoint properties, two values of a functional property, `differentFrom` and `AllDifferent` against a derived `sameAs`, irreflexive and asymmetric properties, negative property assertions, `complementOf`, `owl:Nothing`, a cardinality of 0) are reported with the conflicting triples, never resolved by guessing. **SHACL Core in full** — every property path, qualified value shapes, `sh:lessThan`, implicit class targets; the W3C Core suite passes 98/98 — and **SHACL-SPARQL** (`sh:sparql` constraints and SPARQL-based constraint components, with pre-binding; 21 of 22, the optional `$shapesGraph` aside), and **SHACL-AF rules** (`sh:TripleRule` with conditions, order and node expressions, run to a fixpoint, results explainable). **Read-only Cypher / GQL** over the property graph (`graph_cypher_query`: MATCH / OPTIONAL MATCH / WITH / variable-length paths up to 6 hops / aggregation; 0 wrong answers across 3,897 openCypher TCK scenarios — what it cannot do, it refuses). N-Triples/N-Quads/Turtle/TriG/JSON-LD I/O and RDF/XML import (how most OWL ontologies are published), where JSON-LD never fetches a remote context; property-graph `apply_inference` materializes two-hop relation compositions with provenance; entities track asserting documents, and `delete_document_graph` is deletion shaped like ingest.
- **Ontology (Palantir-style)** — typed object/link/interface types with primary keys and cardinality, an object-set algebra (union / intersect / filter / `search_around`), governed **action types** with audit trail, generated typed agent tools, and a breaking-change schema diff; `strict` or `vocabulary` enforcement.
- **History** — every version of an entity, relation, triple or schema, and which one is in effect: `graph_history` (one line per subject and predicate, with an `in_effect` reason on each current version), `knowledge_graph_history` and `as_of` on the SPARQL, find, expand and Cypher tools, `ontology_history` with `version` / `as_of` / `from_version` on the ontology tools. The live view has an entity timeline, an As of pin and an ontology version list. See History below.
- **Pipelines** — `memoryflow` (transcript → recall → wake-up → promotion), `graphflow` (corpus → graph → HTML report), `importflow` (CSV / SQL dumps / live Postgres-MySQL → RAG + KG, and the tables themselves kept queryable in SQL), `connector` (PII masking, signed plans, reversible vault, CDC sync).
- **Tools & MCP** — 100+ tools with the same names in-process and over MCP, plus `render_graph_html`, an interactive graph view, `serve_graph_3d`, a live 3D view you can search across the whole store, ask, query with Cypher and expand node by node (read-only, phone-friendly, every view a shareable link: `?focus=`, `?ask=`, `?cypher=`) or walk as a library of memories shelved by project, `import_agent_memory`, which brings in what Claude Code and Codex already remember (memory notes, `CLAUDE.md` / `AGENTS.md`, Codex's memories, and past sessions distilled on request), and paged bulk listings (`memory_list_all`, `graph_list_all`) — `graph_list_all` defaults to the most-connected core; `order: "id"` walks the whole graph instead, returning `next_cursor` page by page like `memory_list_all` does.
- **Questions about the whole store** — retrieval says what is relevant to a query; these say what is there. A *range* search returns everything within a distance of the query and nothing outside it, which is the honest answer when a top-K would invent a K (`search_vector_range`, and the response says when a cap hid matches). `Aggregate` counts, sums and groups by a metadata field (`aggregate_metadata`); for analysis questions one call takes several `measures` per group (count, sum, avg, min, max, median, any percentile, stddev), a `time_bucket` (day, week, month or year, on the record's stored time or on a metadata timestamp), `created_since` / `created_before`, and filters with operators (`eq`, `neq`, `gt`, `gte`, `lt`, `lte`, `in`, `exists`) — see the example below. And `VectorAggregate` reduces the vectors themselves — centroid, geometric median, and the **medoid**, the stored record closest to all the others in its group, which answers "which of these near-duplicates is canonical" and "what is this cluster about" arithmetically, with no model in the loop (`representative_records`). All identical on both backends, with one test body per behaviour run against each.

  Per month and per kind — count, average score and p95 latency — for incidents and notes stored since October:

  ```json
  {
    "measures": [
      {"type": "count"},
      {"type": "avg", "field": "score"},
      {"type": "p95", "field": "latency_ms"}
    ],
    "time_bucket": {"unit": "month"},
    "group_by": ["kind"],
    "filters": {"kind": {"in": ["incident", "note"]}},
    "created_since": "2026-10-01"
  }
  ```

  Each result carries `keys` (`{"month": "2026-10", "kind": "incident"}`), `count`, and `values` (`{"count": 3, "avg_score": 0.7, "p95_latency_ms": 462}`). In such a request a measure reads only values that are numbers — a JSON number or a string that is a decimal number in full; anything else is left out, never read as 0, and counted per measure in `skipped`, and a measure over no number is `null`. Percentiles are exact (linear interpolation); a request that would hold more than 2,000,000 values for them, or produce more than 100,000 groups, is refused. A single `type` request with none of these options is answered as before, including its older reading of a non-numeric value as 0.

- **The graph describing itself** — `graph_schema` reports the *observed* schema (which node and edge types exist, which type pairs each edge really connects, which property keys each type carries) and `graph_property_values` reports what values a key actually takes, because a filter written from a key's name — `color == "black"` against rows that say `BLK` — returns nothing and reads as a fact. A declared ontology is opt-in and absent on exactly the graphs whose shape nobody knows; this is measured from the rows, and comes with a rendered form meant to be pasted into a prompt. Alongside them `rank_graph_nodes` (what the brain is structurally about — cached with its computation time and recomputed only when the graph changed), `graph_statistics` (a component count far above 1 means entities were written and never linked), `graph_health` (growth spikes per producer, hub nodes in the degree tail, supersession churn per day, and single-valued links holding two values at once), `brain_stats` (rows per store, the size on disk, the vector index and the memory of the process holding the store — the server's, over gRPC) and `predict_graph_edges` (a missing fact, or one entity stored twice).
- **Whole-corpus questions** — `global_search` is GraphRAG global search as a tool the caller chooses: `build_community_hierarchy` runs Leiden — every community connected at every level, which Louvain does not guarantee — with every level kept and writes community reports bottom-up, and `global_search` map-reduces over the reports of the `level` asked for. Works with a model, and without one (deterministic reports, lexically ranked, unsynthesised).
- **Retrieval that walks the graph** — `retrieval_mode: "ppr"` runs Personalized PageRank (HippoRAG 2 style) from the entities a question names, rank-fused with the lexical or hybrid first stage. Without an embedder, `auto` takes that walk whenever the question names an entity specific enough to start from — not one most passages mention, like a conversation's speaker — and stays lexical otherwise. With an embedder, `auto` runs the vector search first, walks the entity graph from the entities its top hits mention, and rank-fuses the vector and graph rankings, the walk weighted 0.3 against the vector search's 1 for a passage both returned and 0.7 for one only the walk reached (recall@5 with embeddinggemma, before → after: 2WikiMultiHopQA 0.661 → 0.775, MuSiQue 0.587 → 0.59, MuSiQue single-hop 0.887 → 0.91; on 51 labelled queries against a snapshot of a live shared brain, MRR@5 0.643 for the vector search alone, 0.664 with the walk); `knowledge_memory_recall` walks once from the memory and knowledge hits together. `SaveKnowledge` builds the entity graph it walks with or without an embedder, and a title that reads as a name links every chunk of its document. Recall@5 through `SaveKnowledge`/`SearchKnowledge`, lexical → `auto`, no embedder (`cortexdb-bench`): 2WikiMultiHopQA 0.657 → 0.807, MuSiQue 0.457 → 0.542, LoCoMo 0.493 → 0.495, LongMemEval 0.861 → 0.862; p95 under 30 ms. `graph` mode fuses lexical, entity-linked and expanded chunks by rank, so an exact lexical match is never buried under graph neighbours.
- **A change feed** — every committed write to nodes, edges, triples, memories, knowledge and ontology schemas is appended to `change_log` in the same transaction: in commit order, exactly once, nothing from a rolled-back transaction. Read it by cursor (`changes_since`, `db.Changes`) or subscribe in-process; 7 days / 500k events retained by default. It is what keeps inference current, and what a trigger or sync builds on.
- **Disambiguation against the graph** — `disambiguate_mentions` resolves an ambiguous name using the names given with it: shortest paths between their candidates, each rendered as a sentence with its edge ids. The deterministic four steps are the library's; the choice is the caller's, so it works with no model at all and can always say why. A mention nothing connects to is unresolved, never the nearest string.
- **Path retrieval for multi-hop questions** — `search_paths` walks the graph between the entities a question names and returns the chains of facts that connect them, scored by length and by relation type, every edge citing the chunk it came from; `return_paths` adds them to a GraphRAG query. `relation_policies` (per relation type: weight and max depth) on `search_paths`, `expand_graph` and `HybridSearch` stops a `co_occurs_with` edge counting as much as `works_at`. On a 10-question multi-hop fixture with look-alike distractors, full-evidence hit rate at 5 chunks went from 0.50 (chunk retrieval) to 0.80, distractor share from 0.36–0.43 to 0.20.
- **A hit that arrives whole** — `chunk_window` returns each hit's neighbouring chunks as context, marked as context, never as matches. For the failure chunking guarantees: a real retrieval returned a hit beginning `ance.` — *importance*, cut at a boundary.
- **Quality, measured** — `pkg/eval` runs a labeled query set through the real retrieval path with recall@k / nDCG regression floors in CI; FTS5 / SPARQL / SQL-dump parsers are fuzz-tested.

## Install & Quick Start

```bash
go get github.com/liliang-cn/cortexdb/v2
```

```go
db, _ := cortexdb.Open(cortexdb.DefaultConfig("KnowledgeMemory.db"))
defer db.Close()

q := db.Quick()
_, _ = q.Add(ctx, []float32{0.1, 0.2, 0.9}, "SQLite is a single-file database.")
hits, _ := q.Search(ctx, []float32{0.1, 0.2, 0.8}, 1)

// No-embedder RAG (lexical):
_, _ = db.SaveKnowledge(ctx, cortexdb.KnowledgeSaveRequest{
    KnowledgeID: "apollo", Content: "Alice owns Apollo. Apollo ships Friday."})
resp, _ := db.SearchKnowledge(ctx, cortexdb.KnowledgeSearchRequest{
    Query: "Who owns Apollo?", RetrievalMode: cortexdb.RetrievalModeLexical, TopK: 3})
```

## Layers — pick the right one

```text
pkg/cortexdb   Main facade: vectors, text/RAG search, knowledge, memory, KG, ontology, tools, MCP.  ← start here
               KnowledgeMemory sits on top of it: Recall / Remember / Reflect / Consolidate / context packs.
pkg/memoryflow Agent memory workflow: transcript ingest, recall, wake-up layers, promotion.
pkg/graphflow  Corpus → extract → build → analyze → report → export (HTML).
pkg/importflow Import CSV / SQL dumps / live Postgres-MySQL into RAG + KG (DDL → graph).
pkg/connector  Privacy gate over importflow: PII masking, signed plan, reversible vault, CDC sync.
pkg/graph      Low-level RDF/SPARQL/RDFS/SHACL + property graph.
pkg/core       Storage engine (SQLite by default, PostgreSQL + pgvector by DSN), embeddings, FTS5,
               vector indexes (HNSW/IVF/Flat).
```

Supporting packages: `pkg/eval` (retrieval-quality harness), `pkg/rpcserver` (the gRPC facade behind `cmd/cortexdb-grpc`), `pkg/agentmem` + `pkg/hindsight` (a standalone SQL-backed agent memory bank with disposition-weighted reflection), `pkg/semantic-router` (query routing: embedding-based, sparse/lexical, or hybrid), `pkg/quantization` (scalar/binary vector compression), `pkg/geo` (geospatial indexing).

## Storage backends — SQLite or PostgreSQL

SQLite is the default and the reason this library exists: one file, no service.
When one file stops being the right shape — several application servers sharing
a brain, a database your operations team already backs up and replicates — the
same brain runs on PostgreSQL + pgvector. The DSN is the whole switch:

```go
db, _ := cortexdb.Open(cortexdb.DefaultConfig("/var/lib/cortexdb/brain.db"))          // SQLite
db, _ = cortexdb.Open(cortexdb.DefaultConfig("postgres://u:pw@host:5432/cortex"))     // or PostgreSQL + pgvector
```

A bare path has always meant a SQLite file, so it still does — an existing
configuration keeps working without being told any of this. Everything above the
store is unchanged: vectors, hybrid search, memory, the RDF graph, SPARQL,
ontology and the tool surface all run on either backend, and `PostgresStore`
satisfies the same `BrainStore` contract the SQLite one does.

The registry (`core.RegisterStore`) is deliberately **compile-time, not a plugin
system**. Storage is the hot path — every recall goes through it — and a process
boundary would cost an IPC round trip and serialization per search, on top of
making transactions impossible. It is the same shape as agent-go's
`RegisterMemoryStore`, so a host that already knows how to swap a memory store
there has nothing new to learn: only the DSN changes.

### What actually differs

Three things, and they are in the code rather than in a footnote:

| Query | SQLite | PostgreSQL |
| --- | --- | --- |
| non-CJK full text | FTS5 `unicode61` MATCH | `tsvector @@ plainto_tsquery('simple')` |
| CJK, 3+ characters | FTS5 trigram companion | `LIKE`, accelerated by `pg_trgm` |
| CJK, 1–2 characters | `LIKE`, unindexed | `LIKE`, unindexed |

The last row is not a PostgreSQL limitation — a two-character word produces no
trigrams on either side. Same weakness in the same place, which is what makes it
predictable. `'simple'` rather than `'english'` on purpose: `unicode61` does not
stem or drop stopwords, and a backend that quietly stemmed would return
different rows for the same query depending on where it ran.

- **pgvector's indexes have a width limit.** Up to 2000 dimensions CortexDB
  builds an ordinary HNSW index; from 2001 to 4000, a `halfvec` one, which needs
  pgvector 0.7 or later. A wider model, such as a 4096-dimensional one, still
  works and still returns correct results — as an exact scan, linear in table
  size. The store says so in its log rather than leaving you to infer it from a
  latency graph. `IndexTypeBinary` can index embeddings and messages up to
  64,000 dimensions, but not graph node vectors.
- **pgvector is optional.** The account CortexDB connects with may not be
  allowed to `CREATE EXTENSION`. A missing extension degrades the graph's vector
  search to the in-Go scan that was already there and says so once, rather than
  refusing to start.
- **Imported tables are SQLite only.** The read-only SQL over imported tables
  (`imported_tables_query`) is confined by SQLite's authorizer. On PostgreSQL it,
  and the table sink of `importflow`, return `ErrImportedTablesUnsupported`.

### Proving it, rather than believing it

PostgreSQL coverage is opt-in and *loudly* skipped, so a green run can never be
mistaken for coverage it does not have:

```bash
docker run -d --name cortexpg -e POSTGRES_PASSWORD=cortex -e POSTGRES_DB=cortex \
  -p 127.0.0.1:43516:5432 pgvector/pgvector:pg16
CORTEXDB_TEST_POSTGRES="postgres://postgres:cortex@127.0.0.1:43516/cortex?sslmode=disable" \
  go test ./...
```

That turns on the PostgreSQL tests in `pkg/core`, `pkg/graph`, `pkg/cortexdb`,
`pkg/agentmem`, `pkg/graphflow`, `pkg/sqldialect` and `internal/pgtest`; without
the variable the same run skips them explicitly, naming what is not covered.
(`pkg/connector`'s PostgreSQL and MySQL source/CDC tests take their own DSNs,
`CONNECTOR_PG_DSN`, `CONNECTOR_PG_REPL_DSN` and the `CONNECTOR_MYSQL_*` ones.)
Most of them are parity tests: one
body, run against both databases, asserting they answer the same. That is the
guard that matters, because the failure mode here is silent — portable SQL that
still parses and still returns rows, just not the right ones.

### What is not a storage backend

Neo4j, Qdrant and friends are not on this list, and not because nobody got to
them. The graph here is two tables — `graph_nodes` and `graph_edges` — in the
same database as the vectors, the chunks and the agent memory, inside one
transaction boundary. SPARQL, RDFS inference and SHACL validation are
implemented on top of that SQL. Moving the graph to Neo4j would split it from
the vectors with no transaction across the two, turn GraphRAG's
retrieve-then-expand into two network round trips joined in application code,
and discard the SPARQL/RDFS/SHACL implementation for a Cypher rewrite.
`pkg/sqldialect` does not help there either: it handles four real differences
(placeholder rebinding, BLOB→BYTEA, "duplicate column" error text, JSON
accessors) and leaves the SQL text in place — it is dialect adaptation, not a
query builder, and it does not reach as far as Cypher.

If you want a graph database's query language over this data, export to it and keep CortexDB
as the system of record. `knowledge_graph_export` emits the RDF triples as
N-Triples/N-Quads/Turtle/TriG/JSON-LD. For Neo4j, `cortexdb graph export-neo4j [out-dir]`
writes the entity graph (every node and edge but the chunks and the edges that touch them):

- by default `nodes.csv` and `relationships.csv` for `neo4j-admin database import full`, into
  an empty database. Every node has the label `CortexNode` and its type as a second label;
  edges become relationships of their type (`RELATED_TO` when they have none) with their id and
  weight. Properties are typed columns (`long`, `double`, `boolean`, `string` and their
  arrays); a value Neo4j cannot hold (an object, a list of mixed values) and a column whose
  values disagree in kind are written as text. The command prints the import line, with the
  `--array-delimiter=U+001F --multiline-fields=true` the files need.
- with `--cypher`, `import.cypher` for `cypher-shell -f`, into a running database: a
  uniqueness constraint on `CortexNode.id`, then `UNWIND … MERGE` batches, so a second run
  updates rather than duplicates.

Vectors are not written. With `CORTEXDB_REMOTE` set it reads the shared brain, a page at a time
through `graph_export_page` (`kind` `nodes` or `edges`, `cursor`, `limit` up to 2000), which a
program can also call itself; in Go, `db.ExportNeo4j(ctx, cortexdb.Neo4jExportOptions{Dir: …})`.
An edge whose end was written after the nodes were read is left out and counted. On a brain of
6,393 entities and 13,829 relationships the CSV export takes under 2 s and `neo4j-admin` loads
it in 50 s.

### The seam that does fit: external retrieval lanes

A search engine you already run — Meilisearch, Weaviate, anything that can rank
text — cannot be a brain, but it does have recall this one lacks. That is a
different question from storage, and it has its own interface:

```go
type QuerySource interface {
    Name() string
    Search(ctx context.Context, req QuerySourceRequest) ([]QuerySourceHit, error)
}

db, _ := cortexdb.Open(cfg, cortexdb.WithQuerySource(mySource))
resp, _ := db.Query(ctx, cortexdb.QueryRequest{
    Query: "rollbak",
    Prefetch: []cortexdb.QueryPrefetch{
        {Name: "lexical", Kind: cortexdb.QueryPrefetchLexical, Query: "rollbak"},
        {Kind: cortexdb.QueryPrefetchSource, Source: "meilisearch"},
    },
})
```

A source returns **ids and scores**. Content, metadata, collection and doc id
come from the brain, and three things follow from that, each of them a test:

- A source cannot inject text CortexDB never stored.
- An id the brain does not have is dropped, not fabricated into a result. Stale
  external indexes are the normal case, not an exception.
- The lane's candidates still pass the request's filter and still go through the
  same fusion as the built-in lanes, carrying the lane's name in `source_scores`.

A lane that errors fails the query rather than quietly shrinking the result set —
a retrieval path that disappears silently changes what a search means without
saying so.

`examples/17_query_source` implements this against a real Meilisearch using only
`net/http` — no SDK enters `pkg/`, the same rule that keeps LLM clients out. It
also shows the honest reason to do it: a typo, `rollbak`, which FTS5 correctly
does not match and a typo-tolerant engine does.

## KnowledgeMemory — the brain facade

`db.KnowledgeMemory()` is the highest-level API: one call fuses episodic memory, durable knowledge, and the knowledge graph, and returns a paste-ready context pack with source attribution.

```go
brain := db.KnowledgeMemory()
_, _ = brain.Remember(ctx, cortexdb.KnowledgeMemoryRememberRequest{
    Content: "Alice prefers tabs over spaces.", Scope: "user"})
rec, _ := brain.Recall(ctx, cortexdb.KnowledgeMemoryRecallRequest{
    Query: "what does Alice prefer?", EntityNames: []string{"Alice"}})
fmt.Println(rec.ContextPack.Text) // sections + memory/knowledge/chunk IDs + entities
```

- **`Recall` / `BuildContextPack`** — fused retrieval across memory, knowledge, and GraphRAG chunks. Relational answers come back as **graph facts** (`Alice —uses→ Apollo`) read from graph edges rather than lexical chunk matching, so "who uses X" is answered reliably even with no embedder. Requests accept a structured retrieval plan: `keywords`, `alternate_queries`, `entity_names`, `retrieval_mode`.
- **`Reflect` / `Consolidate`** — reflect over a recall (pluggable `KnowledgeMemoryReflector`, deterministic fallback) and write the summary back as a consolidated memory.
- **`PromoteToKnowledge`** — turn episodic memories into durable, chunked knowledge.
- **`ExpandEntityContext` / `Neighbors` / `ShortestPath`** — graph exploration around entities.
- **`extract_conversation`** — deterministic (no-LLM) extraction of entities, co-occurrence relations, and a summary from a conversation transcript or stored session; `persist` writes them into the KG and durable knowledge.

`MemorySaveRequest` can carry `entities`/`relations` inline, so an agent-written memory lands in the graph in the same call that stores it. Everything above is also exposed as MCP tools: the `knowledge_memory_*` family plus `extract_conversation`.

## Composable retrieval

`db.Query` (tool: `cortex_query`) is one universal retrieval call: named **prefetch lanes** (`vector`, `lexical`, `hybrid`, `graph`) fused by **RRF / weighted RRF / DBSF**, with metadata filters, an optional score formula, and per-source rank/score debugging output.

Underneath, text search takes an `Authorize` callback — a retrieval-layer security gate (RBAC/ABAC applied to every candidate; the search widens its recall until it can return TopK *authorized* rows) — and a pluggable `Reranker` for the recall→precision second stage.

## The knowledge contract — how a record says how it knows

A brain shared by several producers — an extraction pipeline, an agent's
memory tools, a schema import — used to answer "how do I know this" in each
producer's own words, which is the same as not answering. The contract is one
vocabulary, carried in the metadata every record already has, and it is what
makes an answer from this store auditable rather than merely confident.

Keys, all under the `_` prefix (`pkg/cortexdb/contract.go` is the executable
form; the normative text is `docs/superpowers/specs/2026-09-05-knowledge-contract-design.md`):

| key | meaning |
| --- | --- |
| `_source` | where it came from — a URL, a file, a job, an engagement. Never a DSN or a path with credentials: the store is shared and a source string is read by everyone who can read the record |
| `_chunk` | the chunk index within the source, `-1` when the producer did not chunk |
| `_producer` | how it was made: `llm-extract`, `ddl`, `tabular`, `graph-import`, `human`, `measured`, `compiled` |
| `_grade` | by what kind of thing its truth is established — the closed set below |
| `_state`, `_why` | the producer's own word for where the record stands, and the reason a refusal carries |
| `_by`, `_at` | who asserted it and when, required when `_producer` is `human` |
| `_contradicts` | ids of the records this one cannot both-be-true with, written on both |

The grades, weakest last:

- **`verified`** — a named person's review kept it. Outranks a violation: a
  reviewer who kept a record with the complaint in front of them made a
  decision, and grading it `refused` would let a vocabulary overrule the human
  it was escalated to.
- **`self_consistent`** — derived deterministically from something that already
  stated it (a `CREATE TABLE`, an existing graph, a table's own rows) and
  checked against nothing outside itself.
- **`asserted`** — a model or a person said so and nobody checked. The default
  for a producer that says nothing, because arriving unchecked is the safe
  direction to be wrong in.
- **`held`** — waiting on a person.
- **`refused`** — the vocabulary declined it; `_why` says which rule.

Producers call `ValidateContract(meta)` before writing; a record that would
fail it is refused at write, not discovered in a database browser later.

Reading it back is three questions, each a method and a tool:

```go
tally, _ := db.ContractTally(ctx)              // contract_tally
rows, _  := db.NeedsAttention(ctx, 20)         // contract_needs_attention
prov, _  := db.FactProvenanceFor(ctx, edgeID, true) // fact_provenance, with the cited text
```

A generated answer can be checked against the same records before it is
repeated. `VerifyClaims` (tool `verify_claims`) takes (subject, relation,
object) triples by name or id and returns, for each, `supported`,
`contradicted` or `absent` with the edges behind the verdict and their
provenance. Contradicted means a single-valued link (the ontology gives it a
ONE side, or the caller lists it in `SingleValued`) currently holds another
value, the fact's `valid_to` has passed, or a current edge names it in
`_contradicts`. Deterministic; no model.

```go
res, _ := db.VerifyClaims(ctx, []cortexdb.Claim{{Subject: "Leo", Relation: "lives_in", Object: "Beijing"}},
	cortexdb.VerifyClaimsOptions{SingleValued: []string{"born_in"}})
// res.Verdicts[0].Status == "contradicted", Reason == "single_valued_conflict"
```

`CheckAgainstSources` (tool `check_against_sources`) checks prose instead of
triples: each sentence names the documents or chunks it cites, and the call
lists the facts of the sentence (numbers, and names or acronyms written in
Latin script) that none of those sources contains. A number is found only
whole, a name only as a word of the source (APIs holds API; metadata does
not hold Meta); case and accents are folded, and `equivalents` lets a
caller say that "48 kHz" also stands for "48kHz". Han, kana and hangul runs
are not checked. Deterministic; no model.

`GraphHealth` (tool `graph_health`) is the shelf-wide counterpart: growth per
producer with spike detection, the high in/out-degree tail, supersessions
(closed facts, replaced versions, retractions) per day, and temporal
invariants — a single-valued link with overlapping intervals, or an interval
that ends before it starts. Each check reports whether it fired.

`ContractTally` counts nodes and edges alike — a graph's assertions are mostly
edges, and a tally over nodes alone would report a shelf far better established
than it is — and it reports `untagged` beside the five grades. On a shelf that
predates the contract, or that one producer writes and another does not, that
is the largest number, and a chart drawn without it describes 3% of the data
while looking like all of it.

`alchemy` writes the contract for every graph it loads into CortexDB, grading
each record from its provenance and the ontology's findings, and writing
`_contradicts` from the conflicts a reviewer resolved. It is the one of its six
sinks that does; the other five store the graph and lose the reason.

### Memories say how they are known

A lesson is worth sharing only when a reader can tell what was checked from
what was a guess. A memory carries the contract's grade too: `memory_save`,
`knowledge_memory_remember` and `memory_update` take `grade` and `grade_why`
(stored as `_grade` / `_why`, so they can also arrive in `metadata`).

- `verified` — something outside the writer checked it: a test that ran, a
  measurement, a reproduced bug, a person. Needs `grade_why` naming the check.
- `asserted` — said, not checked: a suspected root cause, an untested fix.
- `self_consistent`, `held`, `refused` as for any record (`held` and
  `refused` need `grade_why`).
- No grade is **untagged**: nobody said. It is kept apart from `asserted`, so
  a store written before grades existed reads as it always did.

Recall returns each memory's `grade` and `grade_why`, and so do the explain
record and the recall log. `min_grade` on `memory_search` and
`knowledge_memory_recall` leaves out what is known less well (verified >
self_consistent > asserted = untagged > held > refused; on recall it applies
to documents' `_grade` too) — `min_grade: "verified"` when the answer will be
acted on. The context pack sets guesses apart: memories graded `asserted` or
`held` go to an `unverified_memories` section titled "Unverified — said, not
checked", and a verified memory's line names its check. The auto-recall
block marks a guess first in its bracket (`UNVERIFIED (asserted)`) and a
checked one by its evidence (`verified: …`).

### When a fact changes

A memory saved with `supersedes: [old-id]` retires the memories it names: they
stay stored and exported, stamped `superseded_by` and `superseded_at`, and
recall stops returning them as current. Recall now also says what changed:

- A hit from `memory_search`, `knowledge_memory_recall` or the context pack
  that superseded other memories carries `replaces`: for each replaced memory
  its `id`, an `excerpt`, `saved_at`, `superseded_at`, `superseded_by`,
  `written_by` and `source`, oldest first, followed back at most four steps
  and six memories. A replaced memory outside the caller's scope is left out.
- The context pack writes such a fact on one line, inside the usual memory
  budget: `[orion-budget-v2] The Orion budget is 45k EUR. [changed 2026-02-15;
  before: "The Orion budget is 30k EUR."]` (`; N earlier` when it changed more
  than once). Under a tight budget the memory's text is cut before the note.
  The auto-recall block adds `(changed <date>; before: …)` to the line.
- `memory_get` of a replaced memory names the memory that replaced it in
  `superseded_by` and the end of the chain, which holds the current value, in
  `current_id`.
- `as_of` (RFC 3339) on `memory_search`, `knowledge_memory_recall` and
  `knowledge_memory_build_context_pack` answers as the memories stood at that
  instant: memories saved after it are not seen (explain: `after_as_of`), and a
  memory superseded after it is still current, judged by its `superseded_at`.
  It is read-only, as `as_of` is for triples; on recall it applies to the
  memory half, and knowledge and graph facts answer as now.

What counts as a change is never guessed from the words: supersession stays an
explicit act of the writer (or of the capture's contradiction check). The typed
gRPC `SearchMemory` takes `as_of` and returns `replaces`; `GetMemory` returns
`superseded_by` and `current_id`.

### Standing rules

A standing rule is a global memory saved with `type` `preference` or `rule`
and importance 0.8 or more that is still current (not superseded, expired or
rejected) — what the auto-capture writes for a standing preference, at 0.85+.
Its words rarely match the task it governs ("start a dev server" never says
"port"), so it is not left to recall:

- `memory_standing_rules` (and `db.StandingRules`) lists them, most important
  first, within `max_rules` (default 16) and `max_chars` (default 2400), each
  cut to 160 characters (`memory_get` has the rest). A rule whose metadata
  names a `project` is given only in that project. `text` is the block to
  inject. With `all: true` it also lists every qualifying rule with where it
  stands (`ranked`: `injected`, `over_budget`, `other_project`), the current
  global memories one field short of a rule (`near_misses`: a rule type under
  0.8) and the caps
  (`chars`, `max_rules`, `max_chars`).
- The plugin's SessionStart hook and the `cortexdb-live` mod put that block in
  the session before the project index, whatever the first prompt is, and the
  per-prompt recall does not repeat those rules for 20 prompts.
- When a recall does find a rule, the context pack puts it in a `rules`
  section ahead of graph facts and the other memories (`[RULES]` in the text;
  the index detail lists it first and keeps the section's ids), and the
  auto-recall block lists it first, marked `STANDING RULE`. The recall log
  keeps which hits were rules (`rule` on each memory hit).
- The live view's Recalls page has a **Rules** tab (`/recalls?tab=rules`,
  `r_project=` picks the session project): every rule in injection order,
  marked injected or over budget, the characters used against 2,400, and the
  near misses. A recall's detail lists its rules first, in their own group.

Rules without `type` metadata are not standing rules: give a hand-written rule
`metadata: {"type": "preference"}` and an importance of 0.85 or more.

Auto-capture grades what it writes: `verified` only when the transcript shows
the check, `asserted` for a guess (and the content says so), nothing for a
preference or a decision, which records what someone said or chose. A guess
later confirmed is saved as a new verified memory that `supersedes` it, so the
history keeps both. `--export-memory` writes `grade` and `grade_why` into each
file, `--sync-memory` reads them back, and `--export-memory <dir> --min-grade
verified` exports only what was checked, for sharing lessons without the
guesses.

## Knowledge Graph

Embedded RDF on the same file: triples/quads, namespaces, N-Triples/N-Quads/Turtle/TriG/JSON-LD I/O and RDF/XML import (`RDFFormatRDFXML`), SPARQL 1.1 and 1.2 (SELECT/ASK/CONSTRUCT/DESCRIBE, FROM/FROM NAMED, updates and graph management, OPTIONAL/UNION/MINUS/VALUES/BIND/FILTER, the function library and XSD casts, aggregates, subqueries, every property path `^p p/q p|q p+ p* p? !(p|^q)`, `SERVICE`), materialized RDFS + OWL 2 RL inference, and SHACL Core and SHACL-SPARQL validation.

Conformance is measured against the W3C test suites, on SQLite and PostgreSQL alike: the RDF 1.2 syntax suites (N-Triples, N-Quads, Turtle, TriG, RDF/XML) and RDF 1.1 RDF/XML pass in full; SPARQL 1.2 269/269; SPARQL 1.1 query 329/331, update 157/157, CSV/TSV/JSON results 10/10, federated query 10/10; SHACL Core 98/98 and SHACL-SPARQL 21/22. The two SPARQL failures are a deliberate leniency — a plain string that looks like a number takes part in arithmetic, because data written through the non-SPARQL APIs commonly stores numbers that way — and the SHACL one is `$shapesGraph`, which the spec makes optional. A representative subset of each suite runs in CI; the full suites run with `CORTEXDB_W3C_TESTS` (a w3c/rdf-tests checkout) and `CORTEXDB_SHACL_TESTS` (data-shapes-test-suite/tests of w3c/data-shapes) set.

`SPARQLResult.WriteResults` writes a result as SPARQL JSON, XML, CSV or TSV. `SERVICE` never reaches the network on its own: `GraphStore.SetSPARQLServiceHandler` decides which endpoints exist, and `HTTPSPARQLService` is a SPARQL 1.1 Protocol client to use as, or inside, that handler; without one, `SERVICE` fails and `SERVICE SILENT` is skipped. `LOAD` is refused for the same reason — read the document and use `ImportRDF`.

The property graph — what extraction, `upsert_entities` and `upsert_relations` write — is part of it. `FindTriples`, and so SPARQL, inference and SHACL, also return the triples it implies, read-only, in graph `<urn:cortexdb:graph:property>`: node `X` is `cxn:X`, its type `T` is `cxn:X a cxt:T`, an edge of type `R` is `cxr:R`, a property `k` is `cxp:k`, and a node's `name` (or `title`) is its `rdfs:label`. Ids are percent-encoded exactly (`entity:abc` → `cxn:entity%3Aabc`). Nothing is copied, so nothing goes stale; `GraphStore.SetPropertyGraphProjection(false)` turns it off, and writes to it are refused.

```sparql
SELECT ?who WHERE { ?x cxr:depends_on ?y . ?y rdfs:label "CortexDB" . ?x rdfs:label ?who }
```

Inference is semi-naive (each round joins only what is new) and covers `rdfs:subClassOf`, `rdfs:subPropertyOf`, `rdfs:domain`, `rdfs:range`, `owl:inverseOf`, `owl:SymmetricProperty`, `owl:TransitiveProperty`, `owl:equivalentClass`, `owl:equivalentProperty` and `owl:sameAs`. Declared over the projection, these fix what LLM extraction gets wrong: `cxt:host owl:equivalentClass cxt:Host` unifies type spellings, `cxr:depends_on owl:inverseOf cxr:depended_on_by` answers the reverse question, and `owl:sameAs` merges an entity stored under two names. A `sameAs` class above a cap (default 32) is reported, not materialized.

Keys (`owl:FunctionalProperty` / `owl:InverseFunctionalProperty` / `owl:hasKey`) and max-cardinality-1 restrictions derive `sameAs`, and `owl:propertyChainAxiom` derives chains. Restrictions (`owl:someValuesFrom`, `owl:allValuesFrom`, `owl:hasValue` over `owl:onProperty`), `owl:intersectionOf`, `owl:unionOf` and `owl:oneOf` classify individuals, and the schema rules relate restrictions to each other. Contradictions — `owl:disjointWith`, `owl:AllDisjointClasses`, `owl:propertyDisjointWith`, `owl:AllDisjointProperties`, two values of a functional property, `owl:differentFrom` or `owl:AllDifferent` against a derived `sameAs`, irreflexive and asymmetric properties, negative property assertions, `owl:complementOf`, `owl:Nothing`, a max cardinality of 0 — are reported with their triples, never resolved. The rules left out are the ones that state the obvious about every term (`x sameAs x`, every class a subclass of itself and of `owl:Thing`), RDFS-only schema restatements whose instance consequences RDFS already derives, `sameAs` rewriting predicates, and the datatype rules. Inference is maintained automatically from the change feed (delete-and-rederive, asynchronous; `db.WaitForInference` reads your own writes; `WithAutoInference(false)` turns it off), and SHACL-AF `sh:TripleRule` rules run through `knowledge_graph_shacl_rules`.

RDF 1.2 triple terms (`<<( s p o )>>`, reifiers, `{| |}` annotations) and SPARQL 1.2 make statements about a fact queryable. `graph_cypher_query` answers read-only openCypher / GQL over the property graph. It counts and measures as well as matches: `stDev`, `stDevP`, `percentileCont` and `percentileDisc` beside `count`, `sum` and `avg`, and dates that bucket — `MATCH (n:order) RETURN date.truncate('month', date(n.created)) AS month, count(*), avg(toFloat(n.amount)) ORDER BY month` reads `YYYY-MM-DD` and RFC 3339 properties and returns ISO strings. A row's stored timestamps are `n.created_at`, `n.updated_at` and `r.created_at`.

Node properties are JSON, so a filter on one reads every node unless the property is indexed. `GraphStore.IndexNodeProperty(ctx, "run_id")` adds an expression index (opt-in per key, paid for on every write; `NodePropertyIndexes`, `DropNodePropertyIndex`). Equality and `IN` filters on an indexed key — `GraphFilter.Properties`, and Cypher `WHERE s.run_id = $run` or `{run_id: $run}` — become index lookups, and Cypher starts its joins from them as it does from `id(n) = …`; on SQLite numeric ranges (`s.latency_ms > 3000`) use the index too. A node needs no vector: structural nodes (an agent's execution steps, runs) are written without one and never take part in vector search. `examples/19_execution_graph` puts these together into an agent's execution record.

The execution graph has an API of its own. `db.StartRun` opens a run (an `AgentRun` node); `BeginStep` writes a step as running, with `TRIGGERED` edges from the steps whose output it consumes, before the work happens, and `EndStep` rewrites it with the output or error, confidence, latency (measured from the begin call if not given), tokens and cost — `RecordStep` does both for a step logged after the fact — and `FinishRun` closes the run. A step's kind (`LLMCall`, `ToolCall`, `Retrieval`, `DecisionPoint`, `Validation`, or one of your own) is its node type, so Cypher reads `(l:LLMCall)-[:TRIGGERED]->(t:ToolCall)` directly. `SummarizeRun` adds a run up (steps by kind and status, open and failed steps, tokens, cost, the critical path, the least confident step), `StepLineage` walks upstream to everything an output depended on or downstream to everything it fed, and `ReplayRun` reads the run as it stood at any instant from the bitemporal history. A step of one run can start another (`RunStart.ParentStep`, a `SPAWNED` edge) for sub-agents. The same nine operations are MCP tools, `execution_run_start` … `execution_run_replay`.

The workflow graph store holds an agent's workflow — reasoning, execution, decision and validation nodes in a DAG — as inspectable state, for a runtime to advance. `SaveWorkflowDefinition` checks the graph before it saves it: a DAG, every tool registered (`RegisterWorkflowTool`, with input and output JSON Schemas, a kind of api, graph_write or model, and a side-effect class) and pinned to its version, decisions and validations wired, and every binding (`input.<path>`, `<node>.output.<path>`) typed against the output schema it reads. `StartWorkflow` pins the definition and its policy; `ClaimWorkflowNodes` hands out ready nodes under the policy (`sequential`, `parallel` or `replanning`, or a saved one with order, concurrency caps, attempts, backoff, lease length, and what a failure or a failed validation does) with their input resolved from bindings and declared memory reads (recall, expand, cypher, find) and checked against the node's contract; `ReportWorkflowNode` checks the output, a decision's branch or a validation's verdict, applies a replan's patch as a new revision, and applies the node's declared memory writes through an outbox with stable ids, so a crash between the report and the writes is mended by applying them again. Tool calls go through `StartWorkflowToolCall` / `EndWorkflowToolCall`, which check arguments and results against the tool's schemas; `InvokeWorkflowTool` runs CortexDB's own writes. Every claim, report, refusal, tool call, memory operation, state change and revision goes into an append-only record (`ListWorkflowObservations`; triggers refuse UPDATE and DELETE on SQLite and PostgreSQL), which is mirrored into the execution graph: the instance is a run, each node attempt a step of the matching kind, each tool call and memory operation a step under it. The same operations are MCP tools, `workflow_tool_register` … `workflow_observations`, and `cortexdb workflow list | get | log` reads them from a shell.

Retrieval: `retrieval_mode: "ppr"` is Personalized PageRank from the entities a question names, rank-fused with the first stage; without an embedder `auto` uses it when the question names an entity, and with one `auto` walks from the entities the vector hits mention and fuses both rankings. Document filters also bound the first-stage candidates, entity seed weights, hub degrees and PageRank transitions. SQLite ranks filtered FTS5 matches with BM25 over the eligible passages, using character length for normalization. Filtered vector searches score eligible vectors directly. A relation between shared entities needs an admitted source or admitted premises. `plan.filters.metadata` admits documents by their metadata before any of this: a tree of `{"key": k, "eq"|"ne"|"in"|"exists": …}` comparisons under `and`, `or` and `not`, values compared as text, a missing key failing `eq` and passing `ne`. `knowledge_search` and the knowledge side of a recall apply it to the passages of every lane, media included, and to the fill of `top_k` (a recall's graph facts and profiles are not filtered, as with `document_ids`); `memory_search` applies it to the document passages its graph walk crosses and never to memories; `search_text`, `search_graphrag_lexical` and `SearchGraphRAG` refuse it. Every committed write is also appended to a change feed (`changes_since`, `db.Changes`).

```go
db.UpsertKnowledgeGraph(ctx, cortexdb.KnowledgeGraphUpsertRequest{Triples: triples})
res, _ := db.QueryKnowledgeGraph(ctx, cortexdb.KnowledgeGraphQueryRequest{
    Query: `SELECT ?name WHERE { <https://example.com/alice> <https://schema.org/name> ?name }`})
```

The RDFS materializer is driven through `knowledge_graph_infer_refresh` / `_summary` / `_explain` / `_explain_match`. On the property-graph side, `ApplyInferenceRules` (tool: `apply_inference`) materializes deterministic two-hop relation compositions — `A works_on B` + `B part_of C` ⇒ `A contributes_to C` — as queryable edges with provenance.

GraphRAG entities carry provenance: `upsert_entities` records every asserting document in `source_document_ids`, and `delete_document_graph` is deletion shaped like ingest — it removes a document's chunk/document nodes, its relation edges, and the entities it alone asserted (shared entities are detached, not deleted), with a `dry_run` mode.

## Ontology

CortexDB models a Palantir-style ontology on the same file: typed object types with a mandatory primary key, link types with per-side cardinality, interfaces for polymorphic retrieval, a composable object set algebra, and governed writes through action types. Runnable end to end in [`examples/16_ontology`](../examples/16_ontology).

```go
_, err := db.SaveOntologySchema(ctx, cortexdb.OntologySaveRequest{
    Schema: cortexdb.OntologySchema{
        SchemaID: "aviation",
        InterfaceTypes: []cortexdb.OntologyInterfaceType{{APIName: "Facility"}},
        ObjectTypes: []cortexdb.OntologyObjectType{{
            APIName:       "Airport",
            PrimaryKey:    "iataCode",     // mandatory: it is what gives an object identity
            TitleProperty: "facilityName",
            Implements:    []string{"Facility"},
            Properties: []cortexdb.OntologyProperty{
                {APIName: "iataCode", DataType: cortexdb.OntologyDataType{Kind: cortexdb.OntologyDataString}, Required: true},
            },
        }},
    },
    Activate: true,
})
```

One schema at a time is **active**. What activation does depends on the schema's `enforcement`:

- `"strict"` (the default) validates every write a caller makes: unknown object types, unknown properties, missing required values and values that do not parse are rejected. It does not gate the library's own bookkeeping — what the built-in extractor produces is untyped and exempt, so an ontology does not make `SaveKnowledge` unusable. That exemption keys on the type name, so an extractor you supply yourself can also write a bare name-keyed node. Nodes written under it are identified as `entity:<objectType>:<primaryKey>`; with no active schema the older name-derived IDs still apply.
- `"vocabulary"` keeps the schema as a shared vocabulary without gating writes: declared type spellings are canonicalized and interfaces expand for retrieval, but an entity that cannot state its primary key — the normal case for LLM extraction from prose — falls back to the name-derived ID instead of being refused, and undeclared types and link types pass through. An entity whose key would only come from its name (a primary key named `name`, or ending in `name`, with nothing in its metadata) also keeps the name-derived ID, so activating a vocabulary over an existing graph moves no node; only a writer that states the key gets `entity:<type>:<key>`. Use this for extraction pipelines; strict enforcement would force them to choose between activating the schema and keeping their entities.

An object type's `aliases` are the other spellings writers use for it (`"aliases": ["pr", "pull request", "mr"]` on `merge_request`). Under either enforcement, a write naming an alias is stored under the type's own name, on the node its name already keys to. A query naming the type, or an interface it implements, also matches nodes stored under its aliases before the schema declared them. An alias may contain spaces. It must not be another type's name, an interface's name, or another type's alias, or the schema is refused. An alias that differs from the type's own name only in case is accepted, since names already fold case.

A primary key named `name` (or ending in `name`) is filled from the entity's name. Under strict enforcement an entity of that type is then written to `entity:<type>:<name>` instead of the name-keyed node it had before; under vocabulary enforcement it keeps the name-keyed node unless the writer states the key (see above). To declare a strict schema over a graph that already holds name-keyed entities without moving them, use a primary key such as `id` with `title_property: "name"`.

`strict_actions` and `enforcement: "vocabulary"` are mutually exclusive — one closes the generic write path, the other promises never to.

Extractors are told the active schema's object types. The session capture (`--capture-session`, `import_agent_memory`'s session import) and graphflow's `LLMExtractor` (through `Pipeline.Run`) read the active schema once per run — on a shared brain through its own `ontology_list` tool — and list each declared type's `api_name`, a one-line `description` and its aliases ("also called …") in the prompt, telling the model to type an entity with one of those api names or leave the type empty. A returned alias or a different case is saved as the declared api name; a type the schema does not declare is saved untyped (`entity` for a capture, `graphflow_node` for graphflow) instead of as a new spelling, while a capture's `file` entities keep their type. The list is bounded — at most 60 types (the rest are counted, not listed), descriptions cut to 160 characters, 5 aliases per type — so a large schema cannot crowd out the transcript or document; deprecated types are not offered. With no active schema, or when it cannot be read, the prompts are exactly what they were and a failed read never fails the capture. `db.ActiveExtractorVocabulary(ctx)` / `cortexdb.ExtractorVocabularyFromSchemas` build the same list for an extractor of your own.

**Object types** carry `api_name`, `display_name`, `plural_display_name`, `description`, `status`, `visibility`, `primary_key` (required), `title_property`, `implements` and typed `properties`. Data types: string, integer, long, double, decimal, boolean, date, timestamp, geopoint, geoshape, vector, array, struct, marking. A property may be marked `searchable` (routed into FTS5) or `vectorized`. `shared_properties` lets one definition be declared once and reused by name across object types and interfaces.

**Link types** are bidirectional, with two sides that each carry their own `api_name` and a `cardinality` of `ONE` or `MANY`. A one-to-many link is one `ONE` side and one `MANY` side; only the `ONE` side may name a `foreign_key_property`.

**Interfaces** give polymorphism: an object set or `find_nodes` query against `Facility` returns every implementing object type. Interfaces may extend other interfaces, an object type may implement several, and inheritance cycles are rejected at save time. An interface may not share a name with an object type — names resolve case-insensitively in one namespace, so `Gateway` the interface and `Gateway` the object type would be one ambiguous lookup; `SaveOntologySchema` rejects the collision at save time.

**Object sets** compose retrieval — vector search, full-text search and graph traversal as peers in one expression rather than three APIs:

```go
resolved, err := db.ResolveObjectSetObjects(ctx, cortexdb.ObjectSetResolveRequest{
    ObjectSet: cortexdb.ObjectSet{
        Kind:     cortexdb.ObjectSetIntersect,
        Operands: []cortexdb.ObjectSet{largeFacilities, airportsNearLondon},
    },
})
```

Kinds: `base`, `interface_base`, `static`, `reference` (a saved set on the schema), `filter`, `search_around`, `union`, `intersect`, `subtract`. Filter predicates: `eq`, `lt`, `lte`, `gt`, `gte`, `in`, `is_null`, `contains`, `starts_with`, `contains_all_terms`, `contains_any_term`, `nearest_neighbors`, and the boolean operators `and`, `or`, `not`. At most three chained `search_around` hops, matching Foundry's limit.

**Action types** are governed, auditable writes: typed parameters, edit rules (`create_object`, `modify_object`, `create_or_modify_object`, `delete_object`, `create_link`, `delete_link`), and submission criteria. Set `validate_only` to check parameters and criteria without writing, or `return_edits` to get the graph edits back — the two are mutually exclusive. Validation never consults the graph, so it cannot report a primary-key collision. Every applied action is recorded in an audit trail. Setting `strict_actions: true` on the schema closes the generic upsert tools, making actions the only write path.

**Typed tools** turn the schema into an agent-callable surface — one tool per action type, optionally one list tool per object type, with real JSON Schema types instead of a free-text blob:

```go
tools, err := db.GenerateOntologyTools(ctx, cortexdb.OntologyToolGenOptions{IncludeObjectTypes: true})
```

The result is capped (32 by default) and is deliberately **not** registered with `NewMCPServer`. OSDK 1.x grew generated code with the ontology; here the same growth would land on the agent's context window on every request, so exposing these is the caller's explicit decision.

**Schema diff** answers what applying a new version would invalidate, before it is applied:

```go
diff, err := db.DiffOntologySchema(ctx, cortexdb.OntologyDiffRequest{SchemaID: "aviation", Candidate: candidate})
```

Breaking: a removed object or link type, a removed property, a changed property data type, a property that became required, a new required property, a changed primary key, a retargeted link side, and a cardinality tightened from `MANY` to `ONE`. Non-breaking additions and relaxations are reported too, flagged as safe. Both sides are expanded through their shared properties first, so retyping a shared property is visible.

Tools: `ontology_save`, `ontology_get`, `ontology_list`, `ontology_delete`, `ontology_diff`, `ontology_history`, `ontology_draft`, `ontology_action_list`, `ontology_action_apply`, `object_set_resolve`.

### Current limitations

- **`vectorized` needs an embedder to mean anything.** With one configured, an object whose type declares a vectorized property gets its node vector from the embedding of that text and `nearest_neighbors` answers by meaning. Without one the node keeps a lexical hash vector, and a `nearest_neighbors` predicate over a *text* query then compares across two different vector spaces — pass an explicit query `vector` in that case, or configure an embedder.
- **A property is removed only by deleting the object.** An upsert updates the properties it names and leaves the rest alone — which is what stops a document that merely mentions an object from erasing it — so omitting a property does not clear it. Use `delete_entities` and write it again. A property an ontology revision no longer declares is refused on input but survives on rows written before the change.
- **`modify_object` does not rewrite the node's display title.** Changing the title property through a modify rule updates the property but leaves the stored title, so name-based endpoint resolution still finds the pre-rename name.
- **Deliberately not modelled:** Foundry's function runtime, branches and proposals, dynamic row-level security, and backing datasources. Those need a platform CortexDB is not trying to be.

## History — every version, and which one is in effect

A fact that changes is not overwritten. Each layer keeps what it replaced, and
a read can ask for the versions, for the state at an instant, and for the reason
the version in effect is the one in effect. None of it involves a model.

**Entities and relations.** Nodes and edges are bitemporal: `valid_from` /
`valid_to` say when a fact held in the world, `recorded_at` / `retracted_at`
when the brain came to hold it and stopped. A version that closes moves to
`graph_node_history` / `graph_edge_history` with its `reason` (`superseded`,
`retracted`, `merged`, `document_deleted`, `orphaned`, `pruned`),
`superseded_by` and `producer`. `graph_snapshot` and `graph_diff` read the graph
at one instant and between two.

`graph_history` (`db.GraphHistory`) is the log of one entity, oldest version
first. Its input is `entity` (a node id, or a name matched exactly or after
normalisation), and optionally `relation`, a `from` / `to` window, `as_of`,
`limit` (lines per page), `max_versions` (versions per line, the newest kept)
and `cursor`. The answer groups the entity's edges, in both directions, into
**lines** by subject, predicate and direction: "Leo lives_in Beijing" followed by
"Leo lives_in Chengdu" is two edge ids and one line of two versions. Each
version carries its valid interval, `recorded_at` / `retracted_at`, `status`
(`current`, `superseded`, `retracted`, `merged`, `ended`), `reason`,
`superseded_by`, `producer`, the schema id and version that decided its closure,
and its provenance (document, chunks, rule, source). A page is a number of
lines; `next_cursor` continues it.

Each version in effect, now or at `as_of`, carries `in_effect`, which says why
it is the one that holds:

| `kind` | meaning |
| --- | --- |
| `only_version` | nothing else has been asserted |
| `replaced` | it took over from an earlier value, by a named rule: a single-valued link in schema vN, an explicit supersede by a producer, a retraction |
| `revised` | the same edge was rewritten in place, by a correction or a document re-ingest |
| `merge_survivor` | the entity it belongs to absorbed another |
| `several_in_effect` | several values are live for this link; the answer lists them and says what the schema thinks of that (`multi_valued`, `no_opinion` or `single_valued_unenforced`), and names no winner |

**Write-time supersession.** When the active ontology gives a link a `ONE` side,
`upsert_relations` and graphflow close the old value in the transaction that
writes the new one (`reason: superseded`, `superseded_by` the new edge, the
schema id and version recorded on the closed row). Where the schema says
nothing about a link, nothing is closed. Relations extracted from documents are
not superseded at write time: both values stay live, and `graph_history` reports
them as `several_in_effect` with a `single_valued_unenforced` or `no_opinion`
note. `verify_claims` and `graph_health` flag the same pairs.

**Triples.** `kg_triples` holds the triples in effect. A delete, a SPARQL Update
or an inference refresh that drops a triple moves it to `kg_triples_history`
with the time, the reason and the producer, in the transaction that deletes it.
Inferred triples are kept too, with their rule and support, so a past read gives
what the store said then. An optional `as_of` (RFC 3339) on `knowledge_graph_query`
(SPARQL), `knowledge_graph_find`, `expand_graph` and `graph_cypher_query` reads
the graph as it stood: a triple deleted at T is returned for an instant before T
and absent from T on. A SPARQL Update, or any write, under `as_of` is refused.
`knowledge_graph_history` lists the versions of the triples of a `subject`
(required), oldest first, narrowed by `predicate`, `object`, `inferred`, `from`,
`to`, with `limit` and `cursor`.
In Go, `cortexdb.AsOf(ctx, t)` puts the instant on the context. A malformed
`as_of` is an error on every tool, never read as now. `vacuum_graph` is the one
call that destroys history, and it purges triple history together with the rest
(`PurgeReport.Triples`).

**Ontology versions.** Every save of a schema appends to `ontology_schema_versions`
(the definition, `saved_at`, who saved it and a summary of what it changed against
the previous version); `ontology_activations` records the intervals during which
a schema at a version was the active validator, and who switched it. Saving never
destroys an earlier version, and a deleted schema keeps its versions. To roll
back, save the old definition: that appends a new version equal to the old one.
`ontology_history` lists the versions (newest first, `oldest_first` reverses; `limit`,
`offset`) with their change summaries, the active marker and the activation
intervals. `ontology_get` takes `version` or `as_of` (the schema that was active
then). `ontology_diff` takes `from_version` and `to_version` to compare two stored
versions instead of a candidate. `ontology_action_audit` rows carry the schema id
and version the action ran under.

**Facts know the schema they were judged under.** A closure decided by an
ontology records the schema id and version on its history row, and `in_effect`
cites that version. A later schema change does not rewrite the explanation.

**Live view.** Select a node in the graph page and press History: a vertical
timeline with one rail per relation and direction, each version a commit with its
valid interval, status, what replaced it, its provenance and, on the versions in
effect, the `in_effect` reason in words; "several values in effect" is marked.
The As of field on the graph page pins the whole page to an instant (a banner
says it is showing the past and Now returns), and find and expand follow it. The
ontology page has a Versions tab (`/ontology?tab=versions`): the versions of a schema with saved_at,
saved_by, change summary and activation intervals, and a diff between any two.
The pages read through `/api/history` (`entity`, `relation`, `as_of`, `from`, `to`,
`limit`, `max_versions`, `cursor`), `/api/find` and `/api/expand` (`as_of`),
`/api/ontology/history` (`schema`, `limit`, `offset`, `oldest_first`) and
`/api/ontology/diff` (`schema`, `from`, `to`). All of them only read; a malformed
instant is a 400.

**gRPC and REST.** The history tools are ordinary tools, so they go through
`ToolsService.CallTool` like the rest. A read-only key may call
`graph_history`, `knowledge_graph_history` and `ontology_history`; a write
under `as_of` is refused. A key confined to a collection or a user is refused all
three, because the history tables are not confined by any scope field.

**Limits.**

- Relations extracted from documents keep both values (see above); only
  `upsert_relations` and graphflow supersede.
- Triples written before this release have no `recorded_at` and read as "since
  before the beginning". An ontology schema saved before it has one version, with
  no change summary and no saver.
- An inferred triple's membership at an instant is exact; the rule and support
  shown are the latest ones.
- An as-of read of a partly bound RDF 1.2 triple-term pattern (`<<( ?s :p ?o )>>`)
  misses a triple term that no current triple uses.
- In the graph page, find under a pin matches names as they are today and keeps
  the nodes that existed at the instant, so a node that was named differently then
  is not found by its old name. `/api/graph` answers a malformed `as_of` with a
  200 whose payload says the pin was refused and the page keeps showing now;
  the other history routes answer 400.
- `saved_by` and `activated_by` are empty when the server runs without keys.
- The views need a brain that has these tools; against an older shared brain the
  history panel shows the error it returned.

## Tools, MCP & Plugin

```go
tools := db.GraphRAGTools()                             // in-process tool calling
server := db.NewMCPServer(cortexdb.MCPServerOptions{})  // MCP server
```

Tool groups (100+ tools, same names in-process and over MCP): GraphRAG (`ingest_document`, `search_text`, `build_context`, `expand_graph`, `search_paths`, `find_nodes`, `delete_document_graph`), unified retrieval (`cortex_query`), knowledge/memory (`knowledge_save`, `memory_search`, …), KnowledgeMemory (`knowledge_memory_recall`, `_reflect`, `_consolidate`, `extract_conversation`), KG (`knowledge_graph_query`, `_shacl_validate`, `apply_inference`), ontology (`ontology_save`, `ontology_history`, `ontology_action_apply`, `object_set_resolve`), history (`graph_history`, `knowledge_graph_history`), media (`ingest_media`, `search_media`), imported tables (`imported_tables_list`, `_describe`, `_query`), and maintenance (`vector_dimension_repair`, `sweep_expired`). The `cortexdb-mcp-stdio` binary adds `render_graph_html` (an interactive knowledge-graph view), `serve_graph_3d`, `side_graph_*`, `import_agent_memory`, the import tools (`importflow_plan`, `importflow_run`, `importflow_ddl_plan`, `importflow_ddl_plan_ai`; in shared-brain mode `cortexdb-grpc` serves them), and `global_search` / `build_community_hierarchy` (in shared-brain mode `cortexdb-grpc` serves them with no model; there `global_search` never builds, and a confined key is refused both); `db.NewMCPServer` serves the facade's tools only. `memoryflow`/`graphflow`/`importflow`/`connector` expose their own toolboxes too.

### Search by meaning, without a service

Without an embedding model a brain is searched by its words and its graph. Two models are built in, and run inside the CortexDB process: no API key, no Python, no other server, and nothing leaves the machine.

```bash
cortexdb model list
cortexdb model use multilingual   # or: english
```

| Name | Model | Download | For |
| --- | --- | --- | --- |
| `multilingual` | `granite-embedding-107m-multilingual` (Apache-2.0) | 219 MB | Chinese, or a brain in more than one language. It covers 12: Arabic, Chinese, Czech, Dutch, English, French, German, Italian, Japanese, Korean, Portuguese and Spanish |
| `english` | `bge-small-en-v1.5` (MIT) | 133 MB | a brain that is all in English |

How often a right passage is among the first ten:

| | words only | `multilingual` | `english` |
| --- | --- | --- | --- |
| English conversations (LoCoMo, 1,536 questions) | 62.5% | 70.2% | 71.9% |
| Chinese passages (MIRACL, 200 questions) | 70.0% | 96.5% | 62.0% |

The `english` model makes other languages harder to find than words alone do. If in doubt, take `multilingual`.

`model use` downloads the model if needed, checks it, embeds what the brain holds, and records the model in the brain. Until it is done the brain works as before, and an interrupted run changes nothing. From then on every program that opens the brain uses that model, whatever `CORTEXDB_EMBED_*` says, because vectors of two models cannot be compared. Restart the agent sessions and servers that are running: until then they search by words, and refuse to save knowledge.

- `cortexdb model use none` goes back to words only. `cortexdb model use env` embeds the brain with the embedder the environment configures.
- `--dry-run` shows how much there is to embed. `cortexdb model install NAME --from DIR` takes the files from a folder, for a machine without internet access.
- Models are kept in `~/.cortexdb/models` (`CORTEXDB_MODELS_DIR`). On a machine that has the brain but not its model, search is by words, and `cortexdb doctor` says which model to install.
- For a shared brain, run it on the server's machine, then restart `cortexdb-grpc`. In the container: `docker exec CONTAINER cortexdb model use multilingual`, then restart the container.
- An embedding uses half the processors; `CORTEXDB_EMBED_THREADS` sets another number.

In Go, `localembed.Find("multilingual")` gives the model, `Install` and `Open` prepare it, and `db.SwitchEmbedder` moves a brain to it. Open the brain `WithEmbedderResolver` to have it use the model it names.

### Memories whose code has changed

A memory saved about files of a git repository remembers what those files held:
a short hash of each, and the commit. This covers `memory_save` and
`memory_update` calls that name files as entities, and captured sessions. When
such a memory is recalled in the same repository and a file is different now,
the automatic recall says so and gives the command that shows the difference:

```
(CODE CHANGED since this was saved: pkg/store.go. Check it: git diff 1a2b3c4d5e6f -- pkg/store.go)
```

The memory is still shown, because a changed file does not make it wrong. The
list of a file's memories that an agent gets when it reads the file marks them
the same way. Memories saved by an earlier version are not checked.

### Which tools an agent is shown

`cortexdb serve` lists 17 everyday tools (recall, saving and reading memories and knowledge, the graph queries, standing rules, feedback) and three that reach all the others, so a session does not start with some 45,000 tokens of tool definitions:

- `find_tools` searches the whole catalogue. `query` is a few words for what you want to do; `names` describes exactly those tools; with neither it names every tool.
- `call_read_tool` runs a tool by name and refuses one that changes anything.
- `call_write_tool` runs the rest.

Nothing is removed. A tool that is not listed still answers to its own name where the host allows calling it, and `cortexdb tool` reaches all of them. A key's permissions apply to the tool that runs, however it was reached. Choose the list with `CORTEXDB_TOOLS` or `cortexdb serve --tools`: `core` (the default), `all` for every tool, or names and patterns, as in `core,workflow_*,ontology_get`. `db.NewMCPServer` in your own program lists everything.

### Command line

`cortexdb` is the command line: `go install github.com/liliang-cn/cortexdb/v2/cmd/cortexdb@latest`, or the `cortexdb-<os>-<arch>` asset of a release. Every MCP tool is callable from a shell, through the same server `cortexdb serve` runs, so the list, the schemas and, on a shared brain, the key's refusals are the ones an agent gets:

```bash
cortexdb tool list [--read-only]                 # name, effect (read-only, idempotent, writes, destructive), summary
cortexdb tool describe memory_save               # description and arguments
cortexdb tool call knowledge_search --arg query="deploy key" --arg top_k=5
cortexdb tool call memory_save --json '{"memory_id":"m1","content":"…"}' --yes
cortexdb search what did we decide about the deploy key   # knowledge_memory_recall: one line per hit, or the closest when none is
cortexdb remember "the deploy key rotates weekly"           # memory_save under a new id; prints Saved <id>
cortexdb get m1 m2                                          # memory_get
cortexdb workflow get <instance>                            # every node of a workflow instance, its state and why it waits
cortexdb workflow log <instance> [--node N]                 # the instance's append-only record
```

`--arg key=value` is typed by the tool's schema (a string stays a string; numbers, booleans and JSON objects are parsed; an array grows by one element per `--arg` or takes a JSON array) and wins over `--json` (`--json -` reads stdin). A destructive tool runs with `--yes` or after a yes at a terminal; without a terminal it is refused, so a script never deletes by accident.

The modes of `cortexdb-mcp-stdio` are subcommands: `cortexdb doctor` (text; JSON with `--format json` or as `--doctor`), `graph html|3d|export-neo4j|update|cleanup|resolve-entities`, `memory html|export|sync|usage|reembed`, `model list|use|install|remove`, `import agent-memory|code-graph|learning-graph`, `learn path|next|mastered`, `multi-hop`, `global-search`, `facts-as-of`, `recall-eval`, `sweep-expired`, and the agent hooks under `hook`. `cortexdb-mcp-stdio --<mode>` keeps working, and `cortexdb-mcp-stdio` with no arguments is still the MCP server (`cortexdb serve`).

`cortexdb graph clear-chunk-vectors [--dry-run]` is for a brain written by v2.192.0 or earlier, which kept each chunk's vector twice: in its embedding row, which search reads, and on its graph node. It clears the second where the first exists. Run it on the machine that holds the database, then `VACUUM` (`VACUUM FULL` on PostgreSQL) to shrink it.

Every command takes `--db PATH`, `--remote HOST:PORT`, `--remote-token-file PATH` (the token is never an argument), `--format text|json` and `--quiet`; a flag wins over the environment variable it names. `--format json` prints one JSON value: a tool's structured result, or the JSON text it returned, or `{"text": …}`. `-h`/`--help` works on every command, and a mistyped command or flag exits 2 with a suggestion instead of starting the server. Exit codes: 0 done, 1 failed, 2 wrong command line.

Completion: `source <(cortexdb completion bash)`, `source <(cortexdb completion zsh)` (after `compinit`), or `cortexdb completion fish | source`. It completes commands, flags, tool names and, after `--arg`, the tool's argument names.

### The live view

`serve_graph_3d` serves a web app over the brain; so do
`cortexdb-mcp-stdio --graph-3d` from a shell and `liveview.New` in your own
program. It is light by default with a dark theme on the toggle, and works on a
phone as well as a desktop. Every page speaks English or Chinese: `?lang=` in a
link, then the language toggle in the top bar (remembered in that browser),
then the browser's own language.

The view listens on 127.0.0.1 and answers anyone who can reach it there. To
serve it past this machine, behind a reverse proxy, give it an address and an
access token: `cortexdb-mcp-stdio --graph-3d --no-open --listen host:port`
with the token in `CORTEXDB_VIEW_TOKEN` or `--token-file path`
(`liveview.StartAt` with `liveview.WithAccessToken` in Go). It refuses an
address other than loopback without a token. A browser gets a sign-in form
that posts the token in the request body, never the URL, and trades it for an
HttpOnly cookie good for a year; a script sends `Authorization: Bearer <token>`.
Changing the token signs every browser out.

- **Graph**: the 3D graph. Relations are directed and coloured by predicate;
  `co_occurs`, which only says two names appeared together, is grey and hidden
  until you ask for it. Find, ask, Cypher and expand run against the whole
  store. A link with `?focus=<id>` opens on that node and frames it in the part
  of the screen the panels leave uncovered.
- **Changes**: every fact added, replaced, retracted or merged, newest first,
  in words ("Leo lives_in Chengdu, replaced Beijing"), with the schema that
  decided a replacement. Filter by kind, op, producer and entity; new changes
  arrive as they are committed.
- **Entity** (`/entity?id=<id>`): one entity's relations grouped by predicate,
  incoming and outgoing. Each current value says why it is in effect, the
  versions it replaced are listed under it, and its recent changes follow.
- **Activity**: the tool calls the brain handles, what each read, wrote and
  linked. It is there when the MCP server serves the view, which sees the calls.

- **Recalls** (`/recalls`): the recall log, described under "Observability" below.
  A new recall joins the list as it is logged.
- **Library** (a view of the Graph page, `/?view=library`; old `/library`
  links redirect there): the same graph as a reading room. A memory is a
  book on its project's shelf, an entity is an index card, and a book opens on
  a lectern.
- **Ontology** (`/ontology`): the active schema drawn as lanes, one per
  interface, held against what the records are actually typed as; a node stored under
  one of a type's aliases counts as that type, and the types nothing declares
  are listed outside the model. The kinds the store writes for itself
  (`memory`, `document`, `chunk`; `mentions`, `has_chunk`, `next`,
  `co_occurs`) are counted on a line of their own and not as what the schema
  left out, unless the schema declares one. `?draft=1` draws instead a
  schema derived from the store's own vocabulary, for review; nothing on the
  page saves it. The page reads itself again when a schema is saved.
- **Versions** (the Ontology page's second tab, `/ontology?tab=versions`): a
  schema's saved versions; pick two to compare, and the pair stays in the link
  (`&v_schema=&v_from=&v_to=`). The old `/ontology-history` links redirect there.
- **Analysis** (`/analysis`): the brain in numbers. The overview charts memories
  written (by scope), documents added, recalls and how many returned nothing,
  recall latency (median and p95), writes by kind from the change feed, and the
  graph's nodes and edges by type, over 7, 30 or 90 days or all time. Each
  chart reads through a door another page already uses, and says so when its
  source is off (a brain without a recall log) or reaches back only so far.
  Explore builds one `aggregate_metadata` question: a count, sum, average,
  median, p95, minimum or maximum of a metadata field, grouped by a field, a
  time bucket or both, over documents or chunks, drawn as a chart and as a
  table that copies and downloads as CSV. The question is in the link. It
  reads the knowledge store; memories are a separate table and are counted in
  the overview.
- **Stats** (`/stats`): what the brain holds and what keeping it open costs,
  streamed over `/api/stats/stream` (Server-Sent Events, a `brain_stats`
  reading every 2 seconds; one reader for every open page and none while no
  page is open; `/api/stats` answers one reading): rows per
  store, the SQLite file and write-ahead log (pages, free pages) or the
  PostgreSQL database size, the vector index, and the memory of the process
  holding the store (live heap, runtime memory taken from the OS, stacks,
  goroutines, GC), with the heap and runtime memory drawn over the readings
  since the page opened. For a shared brain the process is the server.

Recalls, Library, Analysis and Stats speak Chinese and English, by `?lang=` or else
the browser's language. These six load when first visited.

The app is fed by one Server-Sent Events stream, `/api/stream`. It opens with a
`snapshot` that carries the change-log cursor it was taken at, then sends
`delta` (the graph changed), `activity` and `change` events; a `change` carries
its seq as the SSE event id. A browser that reconnects sends `Last-Event-ID`
(a script can pass `?after=<seq>`), and the server replays the changes after it
from the change log, each once, before going live; a restart of the server
loses nothing. When the log cannot catch a page up it sends `reset` with a
reason, then a fresh snapshot: `pruned` (the cursor is older than retention),
`behind` (too much happened for one replay), `ahead` (the cursor is from a
brain further along) or `unavailable`. A stream pinned with `as_of` gets no
live events.

The pages read through `/api/changes` (newest first; `before` pages back, and
`kind`, `op`, `producer` and `entity` filter, each repeatable) and
`/api/entity?id=`. Both only read. Under them is `changes_since` with `before`
(read backwards from a seq) and `explain` (add `superseded_by`, `replaces`, the
schema id and version, and labels for the nodes an event names), the same tool
any client can call.

To serve the view inside another program, mount its handler under a prefix:

```go
sv, _ := liveview.New(ctx, src, 2*time.Second, false)
mux.Handle("/graph/", http.StripPrefix("/graph", sv.Handler()))
```

The server rewrites the app's `<base>` to the prefix, so assets, the API and the
stream all resolve under `/graph/`.

A host that does not want every page leaves some out:

```go
sv, _ := liveview.New(ctx, src, 2*time.Second, false,
	liveview.WithoutPages(liveview.PageRecalls, liveview.PageLibrary, liveview.PageOntology, liveview.PageVersions))
```

A page left out is gone from the navigation, the command palette and the
router, no other page links to it, and its path answers 404. So do the API
routes only it reads: `/api/recalls*` with Recalls (which also takes the graph's
colour-by-recalls mode and recall replay), `/api/library*` with Library,
`/api/ontology/history` and `/api/ontology/diff` with Versions, and
`/api/ontology` once both Ontology and Versions are out, `/api/analysis/*`
with Analysis, and `/api/stats` and `/api/stats/stream` with Stats. `/api/changes` stays
when Changes is left out, because the graph's inspector and the entity page
read it. The pages that can be left out are `PageChanges`, `PageActivity`,
`PageRecalls`, `PageLibrary`, `PageOntology`, `PageVersions`,
`PageAnalysis` and `PageStats`; the graph and
the entity page cannot be, and `New` refuses any other name. Leaving out
`PageLibrary` leaves the Graph page without its Library switch. `Start` takes the
same options.

The frontend's source is in
`pkg/liveview/ui`; its build is committed to `pkg/liveview/dist` and embedded, so
`go install` needs no Node.

### Credentials are not stored

`memory_save`, `memory_update`, `knowledge_save`, `knowledge_update` and
`ingest_document` replace a credential in the text they store with
`[REDACTED]`: a provider key (`sk-…`, `ghp_…`, `AKIA…`, `glpat-…`, …), a
private key block, a bearer header. The save and update responses report the
count as `redacted_secrets`. A memory is recalled into prompts and, on a shared
brain, read by every agent connected to it, so a key pasted into one is a key
handed to all of them. Only the shapes credentials are issued in are matched; a
commit hash, a UUID or `max_tokens: 100000` is left alone. A store that is
meant to hold credentials opens with `cortexdb.WithoutCredentialRedaction()`.
What was stored before this is not rewritten.

### Expiry and the sweep

`ingest_document`, `knowledge_save` and `knowledge_update` take `expires_at`, an
RFC 3339 instant. Past it, the document is left out of every search, every chunk
tool, the graph walks and the aggregates; it stays readable by id
(`knowledge_get`). Absent, the field keeps the stored expiry, so a sync job that
re-ingests from the source does not lift a retention rule; empty, it removes it.
The engine keeps it under its own metadata key, `_expires_at`; a metadata key
named `expires_at` is yours and is never read.

Memories expire through `ttl_seconds`, as before. Nothing removed expired rows
until now: `sweep_expired` (tool), `DB.SweepExpired` (library) and
`cortexdb-mcp-stdio --sweep-expired [--dry-run] [--json]` delete every expired
document (record, chunks, graph nodes) and every expired memory, each checked
again just before its delete, so a row renewed after the listing is kept. With
`CORTEXDB_REMOTE` set, the command sweeps the shared brain through the tool.
`sweep_expired` is a write tool: any read-write key can run it.

If the store used the metadata keys `_expires_at` or `_review_status` before
upgrading, run `--sweep-expired --dry-run` before the first real sweep to see
what it would delete.

### Review status and the review gate

`ingest_document`, `knowledge_save`, `knowledge_update`, `memory_save` and
`memory_update` (and `knowledge_memory_remember`, which takes the request of
`memory_save`) take `review_status` (`proposed`, `accepted` or `rejected`),
with `reviewed_by` and `reviewed_at` on an acceptance or a rejection. When the
server runs with keys, the reviewer is the calling key, and a `reviewed_by` that
names someone else is refused; a proposal takes neither field. A write that
does not decide keeps the stored decision. The engine keeps it under its own
keys, `_review_status`, `_reviewed_by` and `_reviewed_at`, on the record only; a
metadata key named `review_status` is yours and is never read.

With `CORTEXDB_REVIEW_GATE=1` on the server (or on `cortexdb-mcp-stdio`), a
proposed or rejected document or memory is left out of every search and recall,
every chunk tool, the aggregates and the graph walks from a node
(`knowledge_memory_neighbors`, `knowledge_memory_expand_entity_context`,
`expand_graph`, `get_nodes`, `search_paths`, `knowledge_memory_shortest_path`).
The tools that read the stored graph as it is (`find_nodes`,
`disambiguate_mentions`, `predict_graph_edges`, `rank_graph_nodes`,
`graph_list_all`, `graph_cypher_query`) still serve it, as they serve an expired
row until the sweep. Without the gate, the decision is stored and nothing is
hidden. The gate is a curation filter, not access
control: `knowledge_get` and `memory_get` still read a hidden row by id, any
writer can save `accepted`, and `plan.filters.review_status` lists the documents
of a status to any reader (memories ignore that filter). A curator lists what
waits with `aggregate_metadata` filtered on `_review_status`, which reads the
decision on the record. A filter on `accepted` takes the documents with no
status too, in a plan and on the aggregates. Under the gate, a proposed or
rejected memory is not promoted to knowledge, and a conversation summary leaves
it out. The other writes the engine makes by itself (consolidation, conversation
extraction, imports) carry no status.

### Images, audio and video

`ingest_media` takes an image, a recording or a video. Send the file as `data`
(base64; 32 MiB by default, `CORTEXDB_MEDIA_MAX_BYTES`) and the brain derives
its text: an image is captioned and its visible text read by the describer
(`CORTEXDB_MEDIA_VISION_URL` / `_MODEL`, an Ollama vision model), a recording
is transcribed into timed segments (`CORTEXDB_MEDIA_TRANSCRIBE_URL` / `_MODEL`,
any OpenAI-compatible endpoint, whisper.cpp's `whisper-server` included), and a
video gets both: its transcript, and a caption of a frame every
`CORTEXDB_MEDIA_FRAME_INTERVAL` seconds taken with `ffmpeg`, on one timeline,
a scene that holds described once. Or derive the text yourself (an agent that
can see images can caption them) and send `caption`, `text` or `segments`
with the file's `sha256`, and no bytes. Over gRPC and REST one call is capped
at 4 MiB, so that is the way for large files on a shared brain.

The derived text becomes chunks (a chunk of a recording covers at most 30 s)
and takes the path every document takes, so it is found by words and the graph
without an embedder, and by meaning with one. Its entities are extracted as
`knowledge_save` extracts them, so a `graph` or `ppr` search that names one
reaches the moment it is spoken of; a re-ingest rebuilds that graph. A hit carries `media`: the
`media_type`, the `duration_ms`, and the `spans` of its matching chunks, so a
client can open the file at the right moment; the chunk rows carry
`_start_ms`/`_end_ms` too. The document records `_media_type`, `_media_size`,
`_media_duration_ms` and what derived it (`_media_derived_by`), and its
`_content_sha256` is the hash of the file: an unchanged file re-ingested with
the same derivers calls no model and writes nothing, a new model derives it
again and replaces only its chunks, `dedupe` refuses a file the collection
holds, and `if_sha256` compares file hashes. The bytes are not stored;
`source_url` says where the file is. `examples/20_media` runs a folder of
photos, recordings and videos through local models.

With a media embedder (`WithMediaEmbedder`; `CORTEXDB_MEDIA_EMBED_URL` /
`_MODEL`, a CLIP, SigLIP or CLAP model behind infinity's `/embeddings` with a
`modality`), an image, each sampled frame of a video, and a recording when the
model takes sound are also embedded into the model's own space, so a photo no
caption describes is found by what it shows. Those vectors are not the text
index's: they live in `media_vectors`, one space per model and width
(`_media_embedded_by`), written in the transaction that writes the chunks and
deleted with the document; the chunk rows are what they are without it. A
text search embeds the question into that space too and adds what it finds:
the chunks the text search found keep their order (a media hit among them only
gains `media_score`), and a chunk found by its media vectors alone joins at its
rank. A media hit must reach a cosine floor (`0.2`, `CORTEXDB_MEDIA_EMBED_MIN_SCORE`;
CLIP's text-to-image scores sit near 0.2 to 0.35) and 85% of the best media
hit's score, so a question no image matches finds none. A keyword search asked
for (`retrieval_mode: lexical`) stays one; a brain with no media answers as it
did. `search_media` searches that space alone, with `query` text or an image
as `data`, which finds the images and frames that look like it. An unchanged
file is not embedded again; another model embeds it again and replaces its
vectors. The scan is exact, which suits a media library, not millions of images.

### Imported tables — SQL over what was imported

An import turns each row into text to search and facts to walk. Neither answers
"average order value by region by month": that is a `GROUP BY` over every row, and
a search returns the few most similar ones. So `importflow` can also keep a table
as a table. Ask for it per table in the plan, or for every table at once:

```go
plan := importflow.MappingPlan{Tables: map[string]importflow.TablePlan{
    "orders": {RAG: &importflow.RAGPlan{ContentTmpl: "{note}"}, Table: &importflow.TableStorePlan{}},
}}
// or: plan = importflow.KeepTables(plan, schemas)        every table the plan does not skip
// or: importflow.Goal{BuildTables: true} with Plan / AutoImport; "keep_tables": true on importflow_run
rep, _ := importflow.New(db).Run(ctx, src, plan)           // rep.TablesStored, rep.TableRowsStored

res, _ := db.QueryImportedTables(ctx, cortexdb.ImportedTableQueryRequest{SQL: `
    SELECT region, strftime('%Y-%m', ordered_at) AS month, avg(total)
    FROM orders GROUP BY region, month ORDER BY region, month`})
```

Column types are the ones the source already reports (`integer`, `number`, `text`,
`timestamp`; a CSV's are inferred from its values, a dump's read from its `CREATE
TABLE`). Numbers are stored as numbers, an empty numeric cell as NULL, a timestamp
as the text the source held. Importing the same table again **replaces** its rows
when the run ends, which is what the RAG and KG sinks amount to (same chunk id,
same triples); a run that fails leaves the previous import in place.

Three read tools serve an agent: `imported_tables_list` (tables, columns, types,
row counts, source), `imported_tables_describe` (one table and its first rows) and
`imported_tables_query` (one SQLite `SELECT`: joins, CTEs, window functions,
`params` for `?`, `max_rows` default 200 and at most 10000, `timeout_ms` default
10 s and at most 60 s, `truncated` when rows were cut). In Go:
`ListImportedTables`, `DescribeImportedTable`, `QueryImportedTables`,
`DropImportedTable`.

An agent imports the table itself, through the stock binaries, in local mode and
against a shared brain alike. `importflow_plan` proposes a plan from the data
(`build_tables`, `build_rag`, `build_kg`), `importflow_ddl_plan` derives one from
`CREATE TABLE` statements, and `importflow_run` runs it: with `"keep_tables": true`
every table of the source is kept, and `{"tables": {}}` is plan enough when the
table is all that is wanted. Then `imported_tables_list`, `_describe` and `_query`
read it. None of this needs a model: without one `importflow_plan` answers from the
column list (`"mode": "no_model"`) and `importflow_ddl_plan_ai` returns the
deterministic baseline with `"llm_used": false`; `cortexdb-mcp-stdio` plans with
`CORTEXDB_LLM_*` when it is set, and `cortexdb-grpc` configures no model.

```json
{"name": "importflow_run", "arguments": {"format": "csv", "table": "orders",
  "data": "id,region,total\n1,eu,10.5\n2,us,5.25\n", "plan": {"tables": {}}, "keep_tables": true}}
{"name": "imported_tables_query", "arguments": {"sql": "SELECT region, sum(total) FROM orders GROUP BY region"}}
```

The source text travels in the call, as `data`, at most 1 MiB per call (a gRPC
brain takes messages up to 4 MiB, and the limit leaves room for the client's JSON
escaping); a larger text is refused whole. There is no chunked upload, and a table
cannot be sent in parts (a second import replaces it), so a larger file goes by
`path` or through the Go API. A local `cortexdb-mcp-stdio` takes `path`, a file on
its own machine of any size. A shared brain refuses `path`: it would
open the file on the server's disk, which helps no caller and would let any key
read the server's files. `importflow_run` writes, so a read-only key is refused it
and may still call the three planning tools; a confined key is refused all four,
as it is the read tools, because an import is not held to a scope. In Go the same
tools are `importflow.NewToolbox(im)` and `importflow.AddMCPTools(server, toolbox)`
(`importflow.WithLocalFiles()` turns `path` on), and a gRPC server offers them, or
any tool defined above the facade, through `rpcserver.Options.ExtraTools`.

The query cannot write and cannot read the rest of the brain, and that is not
decided by looking at the SQL. The rows live in tables named `imported_tbl_…`, listed
in the `imported_tables` registry under the name the source gave them; a name out
of a dump is never used as a table name. For the length of one query the
connection carries a SQLite authorizer that allows `SELECT` and reads of those
tables and denies every other action (writes, DDL, `PRAGMA`, `ATTACH`, reads of
`messages`, `documents`, `sqlite_master`, virtual tables), `PRAGMA query_only`, and
a progress handler for the deadline; the text must compile to exactly one
read-only statement. A confined key (one with a scope) is refused all three tools,
since imported rows carry no scope. SQLite only: on PostgreSQL the calls return
`ErrImportedTablesUnsupported` and run nothing.

## Claude Code and Codex plugin

Give Claude Code (and Codex) durable memory + a knowledge graph as a plugin. It bundles the `cortexdb` skill plus a live MCP server, runs in no-embedder **lexical mode** by default (no API key, no Go toolchain — the server binary is fetched from the matching release), and stores everything in one **global** SQLite file shared by every project.

**Install** — connect every agent on the machine:

```bash
cortexdb setup             # asks before each step
cortexdb setup --dry-run   # what it would do
```

It runs the commands below, offers the built-in model, answers the auto-recall question and imports existing notes. `--yes` takes every offer, `--agents claude,codex` and `--model english` choose, and running it again changes only what is missing.

**Install — Claude Code** — run in your shell:

```bash
claude plugin marketplace add liliang-cn/cortexdb --sparse .claude-plugin plugins/cortexdb plugins/cortexdb-live
claude plugin install cortexdb@cortexdb
```

**Install — Codex** — run in your shell:

```bash
codex plugin marketplace add liliang-cn/cortexdb --sparse .agents --sparse plugins/cortexdb
codex plugin add cortexdb@cortexdb
```

Codex uses the same default global brain at `~/.cortexdb/cortexdb.db`.

**Install — Antigravity** — from a clone of this repository:

```bash
agy plugin install ./plugins/cortexdb
```

Antigravity gets the skill, the MCP tools and a rule telling the agent to recall and save; the auto-recall hooks are Claude Code and Codex only for now.

**Install — Grok Build** — run in your shell:

```bash
grok plugin marketplace add liliang-cn/cortexdb
grok plugin install cortexdb --trust
```

Grok Build uses the same default global brain at `~/.cortexdb/cortexdb.db` and the same MCP tools. It does not inject `SessionStart` or `UserPromptSubmit` hook output, so the agent recalls by calling `knowledge_memory_recall` and `/recall`. Session-end capture and file-context hooks still run; see `plugins/cortexdb/README.md`.

**Install — Cursor** — the editor loads `.cursor-plugin/plugin.json` from this repository. Its hooks inject project memory at session start, add file memory after a read, and capture the session when it ends. A prompt-by-prompt injection is not available: `beforeSubmitPrompt` cannot add context. See `plugins/cortexdb/README.md`.

**Use** — just talk to Claude; it calls the MCP tools for you ("remember that I prefer …", "what do you know about X?"). Or use the slash commands: `/remember <text>`, `/recall <query>`, `/cortexdb-graph` (interactive knowledge-graph view), or `/cortexdb` for the skill. Key tools: `memory_save` / `memory_search`, `knowledge_save` / `knowledge_search`, `knowledge_graph_query`, and the unified `knowledge_memory_recall`. When enabled, a `SessionStart` directive + `UserPromptSubmit` auto-recall hook make Claude recall and save proactively (it asks once, per machine).

**Where data lives** — `~/.cortexdb/cortexdb.db` by default, so memory follows you across projects (multiple sessions share it safely via SQLite WAL). Override per project:

```bash
export CORTEXDB_PATH=.cortexdb/cortexdb.db   # inherited by the launched server
```

To force the same global brain explicitly, set:

```bash
export CORTEXDB_PATH="$HOME/.cortexdb/cortexdb.db"
```

To upgrade: `/plugin update cortexdb` then `/reload-plugins` — the server binary auto-refreshes (version-pinned cache). See `plugins/cortexdb/README.md` for all env vars.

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

On every client, with the token in a file:

```bash
cortexdb --remote 10.0.0.5:47821 --remote-token-file token.txt setup
```

`setup` checks that the brain answers, then saves the address in
`~/.cortexdb/config.json` and a copy of the token beside it, readable only by
you. Every agent on the machine uses it from its next start; `cortexdb setup
--local` goes back to the local file. `CORTEXDB_REMOTE` and
`CORTEXDB_GRPC_TOKEN`, or `CORTEXDB_PATH`, win over the saved brain.

That is the whole change. The MCP server then opens no local database: it
discovers the tool surface from the server at startup and proxies every call, so
all tools — current and future — work identically. The `UserPromptSubmit`
auto-recall hook follows the same remote, so injected memories come from the
same brain the tools write to, as do `--memory-html` and `--export-memory`.

Transport is plaintext unless the server is given a certificate
(`-tls-cert` and `-tls-key`, or `CORTEXDB_TLS_CERT` and `CORTEXDB_TLS_KEY`);
clients then use `https://host:port`, and check the certificate against the
system's trusted roots. Without one, run it over loopback, a trusted LAN or
Tailscale, or behind a TLS-terminating proxy. A server with no token and no
keys refuses to listen past loopback unless started with `-allow-no-auth`.
With `-http-addr`, `/metrics` and `/debug/vars` ask for a key that is confined
to nothing; `/healthz` answers without one.
With a single token, **the token is the access control**: anyone holding it has
full read/write access. For finer control, give the server a key file
(`CORTEXDB_KEY_FILE` or `-keys`): each key is `read-only` or `read-write` and can
be confined to user ids, memory scopes, namespaces and collections. The server
reads the file again when it changes, so a key added or removed applies without
a restart; a change that does not load leaves the keys in force and is logged.
Embedder and LLM settings live on the server, not the clients. `--graph-html` and
`--export-memory` read the shared brain too; `--learn-path` still acts on a
local database.

**When the brain cannot be reached**, the MCP server starts all the same, with
the tools the brain listed last.

- `memory_save` and `knowledge_save` are kept on this machine and sent, in
  order, when the brain answers again: within half a minute while an agent is
  running, or with the next write. The answer to such a save says that it is
  not in the shared brain yet. Captured sessions wait in the same way.
- A save does not overwrite a record that was changed or deleted on the brain
  in the meantime. It is set aside: `cortexdb outbox list` shows it with the
  reason, and `cortexdb outbox send --refused` sends it anyway.
- Every other write, an update or a deletion for example, fails and says that
  it was not done.
- Reads fail too, unless `CORTEXDB_REMOTE_COPY=1` is set. The MCP server then
  keeps a copy of the brain's memories and knowledge on this machine, renews it
  every 30 seconds, and answers `knowledge_memory_recall`, `memory_search`,
  `knowledge_search` and reads by id from it while the brain is away. Such an
  answer is by words and by the names in the texts, and says how old the copy
  is. The copy holds what the key can read, in a file only you can open. A key
  confined to a part of the brain cannot have one, and a key that is revoked or
  confined later loses it at the next contact.

Both are under `~/.cortexdb/remote`. `cortexdb doctor` counts the waiting and
the refused saves.

Running it by hand is fine for a trial; to keep it up, [`deploy/`](../deploy/)
has a hardened systemd unit, a container image whose healthcheck is the server
binary itself (`cortexdb-grpc -health`), and a compose file — plus the backup,
upgrade and port-override notes that go with them. Every port has a default and
every default is overridable: `CORTEXDB_GRPC_ADDR` (or `-addr`) moves the
server, `CORTEXDB_LIVE_PORT` moves the live graph view.

The graph view is also an MCP tool, `render_graph_html`. It is one of the few
tools that are **not** proxied to the shared brain — with `serve_graph_3d`,
`side_graph_*` and `import_agent_memory`, it runs where the MCP server runs. The
graph is read remotely, but the HTML is rendered and written locally, because the caller needs the
file on its own filesystem to open or attach it — a server-side render would
land it on the brain's host, out of reach of whatever asked. Set
`CORTEXDB_VIEW_DIR` to choose where renders go.

### Observability — what the brain did, and why

Every call carries a **request id**, from the MCP server through gRPC to the
server's trace record, and back: in `x-request-id` (gRPC metadata and the REST
header), in an MCP tool result's `_meta` as `cortexdb/request_id`, and in the
text of a failed tool result. A client may send its own (`x-request-id`, up to
64 letters, digits, `.`, `_`, `:`, `-`); otherwise the first server to see the
call mints one. The Node and Python clients send one per call and put it on
errors (`err.requestId`, `e.request_id`); the Rust crate reads it from the
response or status metadata. When a reply is not JSON, the plugins and the
`cortexdb-live` mod report what arrived — its size and first bytes, and the
request id — instead of the parser's message.

A call also belongs to a **flow**: one request a person makes, followed through
every service it reaches, as a W3C Trace Context. A call that arrives with a
`traceparent` — gRPC metadata or HTTP header, or `params._meta.traceparent` on an
MCP `tools/call` — runs as a child span of it (a span id of its own, the caller's
span as its parent; `tracestate` is passed on untouched). One without, or with a
value that does not parse, starts a trace of its own; a malformed value is
dropped, never logged. The server returns the span it ran the call in, in the
`traceparent` response header or metadata, and in a tool result's `_meta` as
`cortexdb/traceparent`, beside the request id. Calls CortexDB makes on the way —
the MCP bridge to the brain, the brain to its embedder, LLM, reranker or a
SPARQL `SERVICE` — forward the flow, so the embedder sees the brain's span as
its parent. Log lines and trace records carry `trace_id`, `span_id` and
`parent_span_id` next to the request id, recall-log rows carry `trace_id` and
`span_id`, and `recall_log_list` with `trace_id` (or the `/recalls?trace=<id>`
page) answers "what did the brain do for this flow", each recall with its
explain record. A program that embeds CortexDB joins it to its own flow with
`ctx = observability.WithTraceparent(ctx, traceparent, tracestate)`.

The trace (`CORTEXDB_TRACE=1`, or slow calls past `CORTEXDB_SLOW_MS`) is
structured: `log/slog`, logfmt by default or JSON with `CORTEXDB_LOG_FORMAT=json`,
`CORTEXDB_LOG_LEVEL` for the level. Each record has the request id, key, tool,
the client's host and project, the time per stage and the reply size in bytes.
`CORTEXDB_TRACE_FILE` keeps the same records as JSON lines, cut at
`CORTEXDB_TRACE_MAX_MB` (100) with `CORTEXDB_TRACE_KEEP` (5) old files kept for
at most `CORTEXDB_TRACE_MAX_AGE_DAYS` (30).

A recall explains itself. Its trace record — and its response, when it is
asked with `explain: true` — carries the plan (query, keywords, entities, mode,
and `planner`: how the caller made the plan, e.g. `fallback: no answer from the
planner`), each retriever's top candidates with their raw scores (vector,
keyword, graph), the fused list, what each floor or filter dropped and why
(`memory_semantic_floor`, `memory_keyword_floor`, `keyword_one_word`,
`knowledge_vector_floor`, `knowledge_keyword_floor`, `expired`, `superseded`,
`unreviewed`, `after_as_of`), and the final hits. A degraded answer says so in the response:
`degraded: ["embedder_unreachable"]` when the query could not be embedded and
the answer is keyword-only (also `vector_search_failed`, `keyword_search_failed`).

With `CORTEXDB_HTTP_ADDR`, `/metrics` adds:

| Metric | What it answers |
| --- | --- |
| `cortexdb_embedder_up`, `cortexdb_embedder_requests_total{outcome,kind}`, `cortexdb_embedder_request_duration_seconds`, `cortexdb_embedder_probe_duration_seconds` | Is the embedder reachable, and how fast |
| `cortexdb_recall_degraded_total{reason}` | Fallbacks to keyword search (`embedder_unreachable`) and other partial answers |
| `cortexdb_recalls_total{tool,key}`, `cortexdb_recalls_empty_total{tool,key}` | Recalls per tool and key, and the ones that returned nothing |
| `cortexdb_recall_floor_dropped_total{floor}` | Candidates each relevance floor removed |
| `cortexdb_grpc_response_bytes{grpc_method}` | Reply sizes, before an MCP host starts truncating them |
| `cortexdb_go_heap_alloc_bytes`, `cortexdb_go_heap_inuse_bytes`, `cortexdb_go_stack_inuse_bytes`, `cortexdb_go_sys_bytes`, `cortexdb_go_heap_released_bytes`, `cortexdb_go_goroutines`, `cortexdb_go_gc_cycles`, `cortexdb_start_time_seconds` | The server process's memory, goroutines and GC, and when it started |
| `cortexdb_storage_bytes{part}`, `cortexdb_storage_freelist_pages` | The store on disk: `file`, `wal` and `total` (PostgreSQL: `total`), and the free pages a `VACUUM` would reclaim |
| `cortexdb_records{kind}` | Rows per store: memories, documents, chunks, nodes, edges, triples, sessions, collections |
| `cortexdb_build_info{version,backend}` | The running version and storage backend |

The process, storage and record gauges are `brain_stats`, read at each scrape
(one `COUNT` per table); a read that fails keeps the previous values.

`/healthz` reports the process and the embedder: `ok`, or `degraded` while the
embedder fails (200 either way — the brain still answers by keyword — or 503
with `?strict=1`). The server probes the embedder every
`CORTEXDB_EMBED_PROBE_SECONDS` (60; `0` off), so an embedding host that went to
sleep shows up without anybody recalling.

**The recall log** is opt-in, because it stores queries:
`CORTEXDB_RECALL_LOG=1` on the server (or on `cortexdb-mcp-stdio` for a local
brain), kept `CORTEXDB_RECALL_LOG_DAYS` (30) and at most
`CORTEXDB_RECALL_LOG_MAX_ROWS` (100000) recalls. It is a table in the database
file. Each recall is kept with who asked (key, host, project, agent), latency,
its hits with how each was found, score, writer and source, and its explain
record. `knowledge_memory_recall` is logged, and so is `memory_search` asked by a
caller, over MCP or gRPC (an agent such as SuperLeo that reads its memory that
way); the searches the brain makes for itself are not. When the graph walk ran,
the explain record names the entities it started from with their weights, the
entities it ranked highest, its own ranking of the passages and the fused list,
beside the vector and keyword rankings. The tools `recall_log_list`, `recall_log_get`, `recall_log_stats`,
`recall_feedback` and `recall_feedback_export` read it, mark a hit as useful or
noise, and export the marks as recall-eval golden cases (the JSONL format of
`--recall-eval`). A key with a scope sees and marks only its own recalls.

Marks also change what is recalled. A record marked useful moves up to three
places forward in a recall, and one marked noise up to three back: most for a
question in the same words, a little for any other. A mark never adds a record
to the results or takes one out. A key confined to a scope is affected only by
its own marks.

The live view reads it at `/recalls`: a timeline of recalls with their explain
records and a useful/noise mark per hit (standing rules first, in their own
group), a per-record view (most recalled, never recalled, the queries that
reached a record), a Rules tab (see [Standing rules](#standing-rules)), and a
`golden.jsonl` download. On the graph page, **Colour by → Recalls** (`?color=recalls`) shades
nodes by how often recalls reached them, and `?replay=<recall id>` lights the
nodes one recall returned.

Recalls show up live, whoever made them. While a page is open, the view reads
the log's head on every poll. Each new recall, from any agent, hook or
machine on the brain, reaches every open page as activity: the graph lights the
records it returned, the activity feed lists who asked what, and the recalls
timeline shows it at once.

### Claude Code mod

`cortexdb-live` is an optional [mod](https://code.claude.com/docs/en/plugins/mods/overview) that runs inside Claude Code on top of the `cortexdb` plugin. Install it after the plugin:

```
/plugin install cortexdb-live@cortexdb
```

The mod calls three of the plugin's tools itself, and a hook gets no permission prompt, so allow them once in `~/.claude/settings.json` (not needed in bypass mode):

```json
"permissions": {
  "allow": [
    "mcp__plugin_cortexdb_cortexdb__knowledge_memory_recall",
    "mcp__plugin_cortexdb_cortexdb__graph_statistics",
    "mcp__plugin_cortexdb_cortexdb__memory_save"
  ]
}
```

Without them the status line names the missing rules.

- **Planned recall.** Before the brain is searched, haiku turns each prompt into keywords in Chinese and English, aliases, entity names and a retrieval mode. A bare "ok" or "go ahead" searches nothing. The band above the prompt shows what was recalled; expand it to see the plan and every hit. Hide lasts until the next recall; `/cortexdb-show` brings the hidden one back.
- **Status line.** Which brain the session uses, its node count and how long the last recall took, or why the brain can't be reached.
- **Capture.** 90 seconds after a session goes idle, haiku distils the new part of the conversation into durable memories (`auto:<session>:<slug>`). Each later pass replaces a memory under the same slug rather than adding a copy. Older memories a new one makes untrue (a host moved, a decision reversed) are marked superseded: kept, but no longer recalled as current. The project's Claude Code file memory (`~/.claude/projects/<project>/memory/`) is shown to haiku as already recorded, so a capture does not restate a note in other words. A prompt with an image attached is not recalled for.

Haiku runs on Claude Code's own model access, so no API key is needed. Language: `/config` → `cortexdb-live` → `language` (`auto`, `zh`, `en`). At session start the mod hands over the standing rules (see [Standing rules](#standing-rules)) when the plugin's hook did not, or with the first prompt when the brain was still connecting; the band lists a recalled rule first. The mod honours the plugin's own switches: `cortexdb-recall --disable` and `cortexdb-session-end --disable` turn recall and capture off for both. While the mod runs, the plugin's shell recall and capture hooks stand down, so nothing is done twice. Codex keeps those hooks. Mods are an early-access Claude Code feature.


## Environment

| Variable | Meaning |
| --- | --- |
| `CORTEXDB_PATH` | Database file (default `~/.cortexdb/cortexdb.db`) |
| `CORTEXDB_REMOTE` | Use a shared `cortexdb-grpc` at `host:port` (plaintext) or `https://host` (TLS, behind a proxy) instead of a local file |
| `CORTEXDB_GRPC_TOKEN` | Bearer token for that server |
| `CORTEXDB_TOOLS` | Tools `cortexdb serve` lists: `core` (default), `all`, or names and patterns such as `core,workflow_*`; the rest stay reachable through `find_tools` (see [Which tools an agent is shown](#which-tools-an-agent-is-shown)) |
| `CORTEXDB_GRPC_ADDR` | Server listen address (default `127.0.0.1:47821`) |
| `CORTEXDB_TLS_CERT` / `CORTEXDB_TLS_KEY` | Server: PEM certificate and key; both ports then serve TLS |
| `CORTEXDB_ALLOW_NO_AUTH` | Server: `1` lets it listen past loopback with no token and no keys (default off) |
| `CORTEXDB_EMBED_BASE_URL` / `CORTEXDB_EMBED_API_KEY` | `cortexdb-mcp-stdio`: OpenAI-compatible embeddings endpoint and its key (fall back to `OPENAI_BASE_URL` / `OPENAI_API_KEY`); unset = lexical mode |
| `OPENAI_BASE_URL` / `OPENAI_API_KEY` | Server: the embeddings endpoint and key (`cortexdb-grpc` reads only these, not `CORTEXDB_EMBED_BASE_URL`); unset = lexical mode |
| `CORTEXDB_EMBED_MODEL` / `CORTEXDB_EMBED_DIM` | Embedding model and dimension, for both (default `text-embedding-3-small` / `1536`) |
| `CORTEXDB_REMOTE_COPY` | `1` keeps a copy of the shared brain's memories and knowledge on this machine, to read while the brain cannot be reached (default off) |
| `CORTEXDB_MODELS_DIR` / `CORTEXDB_EMBED_THREADS` | Built-in models: the folder they are kept in (default `~/.cortexdb/models`), and the threads one uses (default half the processors). See [Search by meaning, without a service](#search-by-meaning-without-a-service) |
| `CORTEXDB_VECTOR_INDEX` / `CORTEXDB_BINARY_OVERSAMPLE` | Server: `hnsw` (default) or, on a SQLite store, `binary` (1-bit codes in memory, 1/32 of the vectors, each search rescored from the stored vectors, no snapshot); the oversample is the binary shortlist multiplier, from 1 to 1000 (default `8`) |
| `CORTEXDB_WAL_AUTOCHECKPOINT` | Server, SQLite store: when a commit folds the write-ahead log into the database and syncs the file. Unset = SQLite's default (past 1000 pages, 4 MB); a whole number of pages from `1` to `2147483647`; `off` = no commit does, the store's periodic checkpoint (every 30 s) and the close do, so the log holds up to a period of writes and a power cut can lose that period's commits. For writes of many megabytes each on a disk where a sync is slow |
| `CORTEXDB_REVIEW_GATE` | Server and `cortexdb-mcp-stdio`: `1` leaves proposed and rejected documents and memories out of search and recall (default off; a curation filter, not access control) |
| `CORTEXDB_SLOW_MS` | Server: log calls slower than this, with the time each stage took (default `1000`, `0` = none) |
| `CORTEXDB_TRACE` / `CORTEXDB_TRACE_FILE` | Server: log every call; also append the records to a JSON-lines file |
| `CORTEXDB_LOG_FORMAT` / `CORTEXDB_LOG_LEVEL` | Server: `text` (logfmt, default) or `json`; `debug`, `info` (default), `warn`, `error` |
| `CORTEXDB_TRACE_MAX_MB` / `CORTEXDB_TRACE_KEEP` / `CORTEXDB_TRACE_MAX_AGE_DAYS` | Server: rotate the trace file at this size (`100`), keep this many old files (`5`) for at most this many days (`30`) |
| `CORTEXDB_EMBED_PROBE_SECONDS` | Server: probe the embedder this often, for `/healthz` and `/metrics` (default `60`, `0` = off) |
| `CORTEXDB_RECALL_LOG` | Server and `cortexdb-mcp-stdio`: `1` keeps a log of recalls — queries included — for the `/recalls` page and the `recall_log_*` tools (default off) |
| `CORTEXDB_RECALL_LOG_DAYS` / `CORTEXDB_RECALL_LOG_MAX_ROWS` | How long (`30` days) and how many (`100000`) recalls the log keeps |
| `CORTEXDB_MEDIA_VISION_URL` / `CORTEXDB_MEDIA_VISION_MODEL` | Server and `cortexdb-mcp-stdio`: an Ollama vision model that captions images and video frames for `ingest_media` (e.g. `http://localhost:11434` / `qwen3.5:4b`) |
| `CORTEXDB_MEDIA_TRANSCRIBE_URL` / `CORTEXDB_MEDIA_TRANSCRIBE_MODEL` / `CORTEXDB_MEDIA_TRANSCRIBE_API_KEY` | An OpenAI-compatible `…/v1` transcription endpoint for audio and the sound of videos (OpenAI, or whisper.cpp's `whisper-server --inference-path /v1/audio/transcriptions --convert`) |
| `CORTEXDB_MEDIA_EMBED_URL` / `CORTEXDB_MEDIA_EMBED_MODEL` / `CORTEXDB_MEDIA_EMBED_API_KEY` | A CLIP-style embedding endpoint (infinity's `/embeddings` with `modality`) that puts images, video frames and text in one space, so an image is found by what it shows and `search_media` takes an image as the query |
| `CORTEXDB_MEDIA_EMBED_AUDIO` / `CORTEXDB_MEDIA_EMBED_MIN_SCORE` | `1` when that model embeds sound too (CLAP); the cosine a media vector must reach to be a hit (`0.2`) |
| `CORTEXDB_MEDIA_FRAME_INTERVAL` / `CORTEXDB_MEDIA_MAX_BYTES` | Seconds between the video frames captioned (`10`, `0` = none; needs `ffmpeg`), and the size cap of one file (32 MiB) |


## Pi, OpenClaw and Hermes

These hosts have their own memory adapters. Each one calls the same brain.
Use one adapter on a host: the Pi extension also registers the MCP server, and
OpenClaw's memory slot replaces `memory-core`.

- Pi: [`plugins/pi-cortexdb`](../plugins/pi-cortexdb) recalls before each turn,
  adds file memory when Pi reads or writes a file, and captures the session on
  shutdown. The block is a named `cortexdb` section. The extension does not
  return `systemPrompt`, which on Pi 1.5 and later would drop `<mcp_servers>`.
- OpenClaw: [`liliang-cn/openclaw-cortexdb-memory`](https://github.com/liliang-cn/openclaw-cortexdb-memory)
  registers the exclusive `memory` capability plus recall/store/delete tools.
- Hermes Agent: [`liliang-cn/hermes-cortexdb-memory`](https://github.com/liliang-cn/hermes-cortexdb-memory)
  registers a `MemoryProvider` with automatic pre-turn recall and completed-turn capture.

```bash
# Pi, from a clone of this repository
mkdir -p ~/.pi/agent/extensions
ln -s "$PWD/plugins/pi-cortexdb" ~/.pi/agent/extensions/cortexdb

# OpenClaw
openclaw plugins install npm:cortexdb-openclaw-memory@2.58.0
openclaw config set plugins.slots.memory cortexdb-memory
openclaw gateway restart

# Hermes Agent
hermes plugins install liliang-cn/hermes-cortexdb-memory --enable
hermes config set memory.provider cortexdb
hermes gateway restart
```

OpenClaw and Hermes talk to `cortexdb-grpc`. Pi uses the hook scripts in
`plugins/cortexdb/bin` and the same auto-recall switch as Claude Code
(`cortexdb-recall --enable`). The existing [`skills/`](../skills/) remain
useful for explicit tool instructions, but a skill alone does not replace the
host agent's native memory backend.

## Other languages (gRPC sidecar)

For wiring CortexDB into an agent of your own, whichever way in (MCP, the Go library, these clients or REST), see [Integrating CortexDB into your own agent](INTEGRATION.md).

`cortexdb-grpc` serves the full facade over gRPC, with typed clients for Rust/Python/Node:

```bash
go install github.com/liliang-cn/cortexdb/v2/cmd/cortexdb-grpc@latest
CORTEXDB_PATH=my.db CORTEXDB_GRPC_TOKEN=s3cret cortexdb-grpc   # 127.0.0.1:47821
cargo add cortexdb-client   # pip install cortexdb-client   # npm install cortexdb-client
```

## Data analysis — DataFrames, CSV, or the file itself

Two routes into pandas, DuckDB or a notebook: tabulate what a tool returned, or
query the SQLite file.

**Tool results as tables (Python).** `cortexdb_client.tabular` turns the
row-shaped part of a tool result — a Cypher query's rows, the groups of
`aggregate_metadata`, search and recall hits, `memory_list_all` /
`graph_list_all` — into flat records, a DataFrame or CSV. Nested objects become
dotted columns (`metadata.project`), lists become JSON text; pandas is an
optional extra (`pip install "cortexdb-client[pandas]"`).

```python
import json
from cortexdb_client import CortexClient, proto, tabular

with CortexClient.connect("127.0.0.1:47821", token="s3cret") as client:
    res = client.tools.CallTool(proto.CallToolRequest(
        name="aggregate_metadata",
        args_json=json.dumps({"type": "group_by", "group_by": ["team", "year"]})))
rows = tabular.records(res)        # [{"team": "platform", "year": 2026, "value": 2, "count": 2}, …]
df = tabular.to_pandas(res)        # same rows as a DataFrame
tabular.to_csv(res, "groups.csv")  # standard library only
```

A result with several lists is asked for by name: `tabular.records(res, "edges")`
for `graph_list_all`, `"memories"` / `"knowledge"` / `"chunks"` / `"graph_facts"`
for `knowledge_memory_recall`.

### Analysing the file directly

On the SQLite backend the whole brain is one file, so `sqlite3`, DuckDB and
pandas can read it without CortexDB in between. Work on a snapshot, not the live
file:

```bash
sqlite3 -readonly ~/.cortexdb/cortexdb.db ".backup analysis.db"
```

The live file runs in WAL mode: recent writes sit in `cortexdb.db-wal` until a
checkpoint, so `cp` of the main file alone can miss them or catch a half-written
state. `.backup` copies one consistent state while the server keeps running; from
Go, `db.Backup(ctx, path)` writes a consistent copy too. Never write to the live file from
outside: CortexDB keeps vector indexes and caches in memory that a foreign write
does not update, and an outside writer competes with it for the one write lock. A
read-only connection to the live file (`file:cortexdb.db?mode=ro`) is fine for a
quick look; a long-running query on it holds back checkpoints and lets the WAL
grow.

What is where:

| Table | Holds | Columns worth knowing |
| --- | --- | --- |
| `messages` | memories (and chat messages) | `id`, `session_id`, `role`, `content`, `metadata`, `vector`, `created_at`. A memory has `metadata.kind = "memory"` plus `scope`, `namespace`, `importance`, and `recall_count` / `last_recalled_at` once recalled; its `session_id` is the bucket `memory:<scope>:[<user or session>:]<namespace>` |
| `documents` | knowledge documents | `id`, `title`, `content`, `source_url`, `author`, `metadata`, `created_at`, `updated_at` |
| `embeddings` | the chunks of those documents | `id`, `doc_id`, `collection_id`, `content`, `metadata`, `vector`, `created_at`; `collections` names each collection and its `dimensions` |
| `graph_nodes`, `graph_edges` | the property graph as it is now | nodes: `id`, `node_type`, `content`, `properties`; edges: `from_node_id`, `to_node_id`, `edge_type`, `weight`, `properties`. Replaced versions are in `graph_node_history` / `graph_edge_history` |
| `kg_triples` | RDF triples | `subject_value`, `predicate_value`, `object_value`, `inferred` |
| `change_log` | the change feed, within its retention | `seq`, `at`, `kind` (`node`, `edge`, `triple`, `memory`, `knowledge`, `ontology_schema`), `op`, `entity_id`, `before_state`, `after_state` |
| `recall_log`, `recall_log_hits`, `recall_feedback` | what was recalled, when the recall log is on (`CORTEXDB_RECALL_LOG=1`) | `recall_log`: `ts_ms`, `query`, `tool`, `project`, `latency_ms`, `hit_count`; `recall_log_hits`: `recall_id`, `kind`, `record_id`, `rank`, `ts_ms` |

`metadata`, `properties`, `before_state` and `after_state` are JSON; read a field
with `json_extract`. The same column holds some rows as TEXT and some as BLOB,
so cast first — an older SQLite refuses JSON in a BLOB, and DuckDB refuses the
mixed column. `created_at` is UTC `YYYY-MM-DD HH:MM:SS`, `change_log.at` is
ISO-8601, `ts_ms` is Unix milliseconds. Tables with `_fts` in the name are full-text
indexes, not data.

```sql
-- memories written per day, per project
SELECT date(created_at) AS day,
       json_extract(CAST(metadata AS TEXT), '$.project') AS project,
       count(*) AS memories
FROM messages
WHERE json_extract(CAST(metadata AS TEXT), '$.kind') = 'memory'
GROUP BY day, project ORDER BY day, project;

-- the graph by node type (edge_type on graph_edges for the edges)
SELECT node_type, count(*) AS nodes
FROM graph_nodes GROUP BY node_type ORDER BY nodes DESC;

-- the records recall returns most (needs the recall log)
SELECT h.kind, h.record_id,
       coalesce(d.title, substr(m.content, 1, 60)) AS what,
       count(*) AS recalls, min(h.rank) AS best_rank,
       datetime(max(h.ts_ms) / 1000, 'unixepoch') AS last_recalled
FROM recall_log_hits h
LEFT JOIN documents d ON h.kind = 'knowledge' AND d.id = h.record_id
LEFT JOIN messages  m ON h.kind = 'memory'    AND m.id = h.record_id
GROUP BY h.kind, h.record_id ORDER BY recalls DESC LIMIT 20;

-- writes per day, by what was written and how
SELECT substr("at", 1, 10) AS day, kind, op, count(*) AS changes
FROM change_log GROUP BY day, kind, op ORDER BY day, changes DESC;
```

**DuckDB** attaches the file through its `sqlite` extension. `sqlite_all_varchar`
makes it read every column as text, which the mixed JSON columns and the graph's
timestamp columns need; `at` is a keyword there, hence the quotes above.

```sql
INSTALL sqlite; LOAD sqlite;
SET sqlite_all_varchar = true;
ATTACH 'analysis.db' AS brain (TYPE sqlite, READ_ONLY);

SELECT CAST(created_at AS DATE) AS day, metadata->>'$.project' AS project, count(*) AS memories
FROM brain.messages WHERE metadata->>'$.kind' = 'memory'
GROUP BY ALL ORDER BY day, project;

COPY (SELECT id, node_type, content, properties FROM brain.graph_nodes)
  TO 'nodes.parquet' (FORMAT parquet);
```

**pandas** reads through Python's own `sqlite3`:

```python
import sqlite3
import pandas as pd

con = sqlite3.connect("file:analysis.db?mode=ro", uri=True)
df = pd.read_sql(
    """SELECT id, created_at, content,
              json_extract(CAST(metadata AS TEXT), '$.project')    AS project,
              json_extract(CAST(metadata AS TEXT), '$.importance') AS importance
       FROM messages
       WHERE json_extract(CAST(metadata AS TEXT), '$.kind') = 'memory'""",
    con, parse_dates=["created_at"])
print(df.groupby([df.created_at.dt.date, "project"]).size())
```

**Vectors** (`messages.vector`, `embeddings.vector`, `graph_nodes.vector`) are
BLOBs: a little-endian int32 element count, then that many little-endian
float32 values. `messages.vector` is NULL for a memory saved without an embedder.

```python
import struct

(blob,) = con.execute("SELECT vector FROM embeddings LIMIT 1").fetchone()
(n,) = struct.unpack_from("<i", blob)
vector = struct.unpack_from(f"<{n}f", blob, 4)   # numpy: np.frombuffer(blob, dtype="<f4", offset=4)
```

All of this is the SQLite backend.

## Quality

Retrieval quality is measured, not assumed: `pkg/eval` runs a labeled query set through the real retrieval path and reports recall@k / precision@k / MRR / nDCG, with regression floors in CI (`go test ./pkg/eval -run TestLexicalRetrievalQuality -v`). Parser/search surfaces (FTS5, SPARQL, SQL-dump import) have Go fuzz tests (`go test ./... -run Fuzz`); their saved corpora are permanent regression seeds.

## Examples & Status

`examples/01_core` … `19_execution_graph` are small and architecture-oriented (`go run ./examples/01_core`); 01-07/09/15/16/18/19 run standalone, others need an LLM/embeddings/live DB — see [examples/README.md](../examples/README.md).

An embedded local-first AI memory/KG library — not a drop-in replacement for Fuseki/GraphDB/Stardog. One file, Go APIs, tool/MCP surfaces, and enough RDF/SPARQL/RDFS/SHACL to build real memory workflows.
