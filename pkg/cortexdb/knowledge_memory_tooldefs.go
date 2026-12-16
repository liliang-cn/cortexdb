package cortexdb

import "github.com/liliang-cn/cortexdb/v2/pkg/graph"

func KnowledgeMemoryToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "knowledge_save",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Store or replace a durable knowledge item. This is the preferred high-level write API for documents, notes, facts, and structured knowledge. An entity or relation endpoint named, or found in the content, by an alias entity resolution recorded lands on the entity that carries it, as in upsert_entities and upsert_relations.",
			InputSchema: toolObjectSchema(
				[]string{"knowledge_id", "content"},
				map[string]any{
					"knowledge_id":  toolStringSchema("Stable knowledge/document ID."),
					"title":         toolStringSchema("Optional title."),
					"content":       toolStringSchema("Full knowledge content."),
					"source_url":    toolStringSchema("Optional source URL."),
					"author":        toolStringSchema("Optional author."),
					"collection":    toolStringSchema("Optional chunk collection."),
					"chunk_size":    toolIntegerSchema("Optional chunk size in words."),
					"chunk_overlap": toolIntegerSchema("Optional chunk overlap in words."),
					"expires_at":    toolStringSchema("Optional RFC 3339 instant after which the item is left out of every search and removed by `cortexdb-mcp-stdio --sweep-expired`. This field alone sets it; a metadata key of the same name is yours and is not read."),
					"metadata":      toolMapSchema("Optional metadata."),
					"review_status": toolEnumSchema("Optional review decision: proposed, accepted or rejected. Left out, the stored decision is kept, whatever this call does with metadata; a decision is never cleared. "+ReviewGateNote, ReviewProposed, ReviewAccepted, ReviewRejected),
					"reviewed_by":   toolStringSchema("Who accepted or rejected. The calling key when the server runs with keys, and another name is refused; required otherwise. Not taken with proposed."),
					"reviewed_at":   toolStringSchema("Optional RFC 3339 instant of an acceptance or a rejection. Left out: now, or the stored instant when the same reviewer repeats the same decision. Not taken with proposed."),
					"entities":      toolEntityArraySchema(),
					"relations":     toolRelationArraySchema(),
				},
			),
		},
		{
			Name:        "knowledge_update",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Update a durable knowledge item. If content, title, collection, or metadata changes, the underlying chunks and graph artifacts are refreshed.",
			InputSchema: toolObjectSchema(
				[]string{"knowledge_id"},
				map[string]any{
					"knowledge_id":  toolStringSchema("Stable knowledge/document ID."),
					"title":         toolStringSchema("Optional new title."),
					"content":       toolStringSchema("Optional full replacement content."),
					"source_url":    toolStringSchema("Optional new source URL."),
					"author":        toolStringSchema("Optional new author."),
					"collection":    toolStringSchema("Optional new chunk collection."),
					"chunk_size":    toolIntegerSchema("Optional chunk size for refreshed content."),
					"chunk_overlap": toolIntegerSchema("Optional chunk overlap for refreshed content."),
					"expires_at":    toolStringSchema("Optional RFC 3339 instant after which the item is left out of every search and removed by the sweep. An empty string removes the expiry; when absent, the stored expiry is kept, whatever metadata does."),
					"metadata":      toolMapSchema("Optional replacement metadata. The engine's own keys (_expires_at, _review_status, _reviewed_by, _reviewed_at, the content marks) are carried whatever this map says."),
					"review_status": toolEnumSchema("Optional review decision: proposed, accepted or rejected. Left out, the stored decision is kept, whatever this call does with metadata; a decision is never cleared. "+ReviewGateNote, ReviewProposed, ReviewAccepted, ReviewRejected),
					"reviewed_by":   toolStringSchema("Who accepted or rejected. The calling key when the server runs with keys, and another name is refused; required otherwise. Not taken with proposed."),
					"reviewed_at":   toolStringSchema("Optional RFC 3339 instant of an acceptance or a rejection. Left out: now, or the stored instant when the same reviewer repeats the same decision. Not taken with proposed."),
					"entities":      toolEntityArraySchema(),
					"relations":     toolRelationArraySchema(),
				},
			),
		},
		{
			Name:        "knowledge_get",
			Description: "Fetch one durable knowledge item by ID, or several at once with knowledge_ids (at most 100, in the order given, each once; ids that name no document the caller may read are listed in missing).",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"knowledge_id":  toolStringSchema("Stable knowledge/document ID."),
					"knowledge_ids": toolStringArraySchema("Several knowledge/document IDs, e.g. the ones an aggregate_metadata group_by document_id listed."),
				},
			),
		},
		{
			Name:        "knowledge_search",
			Description: "Search durable knowledge. Prefer sending a structured retrieval plan. When no embedder is available, first expand the user's goal into keywords, aliases, synonyms, abbreviations, and multilingual variants.",
			InputSchema: toolObjectSchema(
				[]string{"query"},
				map[string]any{
					"query":                  toolStringSchema("User goal or natural-language question."),
					"collection":             toolStringSchema("Optional chunk collection."),
					"project":                toolStringSchema("Optional active project name. Documents tagged with another project are excluded from pure graph hops and downweighted unless the query mentions that project."),
					"top_k":                  toolIntegerSchema("Seed chunk count."),
					"max_hops":               toolIntegerSchema("Graph expansion depth."),
					"max_related_chunks":     toolIntegerSchema("Maximum graph-expanded chunks."),
					"max_context_chunks":     toolIntegerSchema("Maximum chunks in final context."),
					"max_context_chars":      toolIntegerSchema("Maximum context character budget."),
					"per_document_limit":     toolIntegerSchema("Maximum chunks per document."),
					"chunk_window":           toolIntegerSchema("Widen each retrieved chunk to this many neighbouring chunks either side, in the same document, so an answer split across a chunk boundary arrives whole. 0 (default) is off. Neighbours are context, not matches: they are never scored and never displace a hit."),
					"diversity_lambda":       toolNumberSchema("Rerank diversity weight between 0 and 1."),
					"entity_names":           toolStringArraySchema("Optional entities from structured planning."),
					"keywords":               toolStringArraySchema("LLM-generated keyword bank derived from the goal."),
					"alternate_queries":      toolStringArraySchema("Alternate phrasings generated from the same goal."),
					"retrieval_mode":         toolEnumSchema("Preferred retrieval strategy. Without an embedder, auto walks the graph as ppr does when the query names an entity, and stays lexical when it names none."+walkModeDescription+pprModeDescription, RetrievalModeAuto, RetrievalModeLexical, RetrievalModeGraph, RetrievalModePPR),
					"disable_graph":          toolBooleanSchema(walkDisableDescription),
					"graph_light":            toolBooleanSchema("Enable lighter graph traversal defaults for lower latency."),
					"max_expansion_seeds":    toolIntegerSchema("Optional cap on how many seed chunks will be expanded through the graph."),
					"max_traversal_nodes":    toolIntegerSchema("Optional cap on how many graph nodes will be inspected during expansion."),
					"max_entities_per_chunk": toolIntegerSchema("Optional cap on graph-derived entities attached to each chunk."),
					"ppr":                    toolPPROptionsSchema(),
					"plan":                   toolRetrievalPlanSchema("Preferred structured retrieval plan produced by the external LLM before search."),
					"include_proposed":       toolBooleanSchema(includeProposedDescription),
					"return_paths":           toolBooleanSchema("Also return the shortest relation paths between the entities the question names (or, naming none, those of its top chunks). The chunks are the same either way."),
					"path_max_depth":         toolIntegerSchema("Hops a returned path may take (default 3)."),
					"max_paths":              toolIntegerSchema("Paths returned at most (default 10)."),
				},
			),
		},
		{
			Name:        "knowledge_delete",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Delete a durable knowledge item and its chunk/document graph artifacts.",
			InputSchema: toolObjectSchema(
				[]string{"knowledge_id"},
				map[string]any{
					"knowledge_id": toolStringSchema("Stable knowledge/document ID."),
				},
			),
		},
		{
			Name:        "knowledge_graph_namespace_upsert",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Register or update a namespace prefix used by the RDF knowledge graph.",
			InputSchema: toolObjectSchema(
				[]string{"prefix", "uri"},
				map[string]any{
					"prefix": toolStringSchema("Namespace prefix such as schema or ex."),
					"uri":    toolStringSchema("Namespace base URI."),
				},
			),
		},
		{
			Name:        "knowledge_graph_namespace_list",
			Description: "List visible RDF namespaces, including built-ins and user-defined prefixes.",
			InputSchema: toolObjectSchema(nil, map[string]any{}),
		},
		{
			Name:        "knowledge_graph_upsert",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Insert or update RDF triples/quads in the embedded knowledge graph.",
			InputSchema: toolObjectSchema(
				[]string{"triples"},
				map[string]any{
					"triples": toolKnowledgeGraphTripleArraySchema(),
				},
			),
		},
		{
			Name:        "knowledge_graph_find",
			Description: "Find RDF triples/quads by subject, predicate, object, and/or graph pattern.",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"pattern": toolKnowledgeGraphTriplePatternSchema(),
					"as_of":   toolStringSchema("Find the triples that held at this RFC 3339 instant, deleted ones included."),
				},
			),
		},
		{
			Name:        "knowledge_graph_delete",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Delete RDF triples/quads by IDs, explicit triples, or a pattern.",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"triple_ids": toolStringArraySchema("Optional triple IDs to delete."),
					"triples":    toolKnowledgeGraphTripleArraySchema(),
					"pattern":    toolKnowledgeGraphTriplePatternSchema(),
				},
			),
		},
		{
			Name:        "knowledge_graph_import",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Import RDF content into the embedded knowledge graph. N-Triples, N-Quads, Turtle and TriG are read at RDF 1.2: triple terms <<( s p o )>> (object position only), reified triples << s p o ~ r >>, annotations s p o {| q z |}, and literals with a base direction such as \"text\"@ar--rtl. The whole document is parsed before anything is stored, so a syntax error imports nothing.",
			InputSchema: toolObjectSchema(
				[]string{"content"},
				map[string]any{
					"format":  toolEnumSchema("RDF import format.", KnowledgeGraphFormatNTriples, KnowledgeGraphFormatNQuads, KnowledgeGraphFormatTurtle, KnowledgeGraphFormatTriG, KnowledgeGraphFormatJSONLD),
					"content": toolStringSchema("RDF payload to import. For jsonld, a remote @context URL is never fetched: schema.org's is known, any other must be inlined as an object."),
				},
			),
		},
		{
			Name:        "knowledge_graph_export",
			Description: "Export the embedded knowledge graph as RDF text. RDF 1.2 triple terms are written as <<( s p o )>> by ntriples, nquads, turtle and trig; jsonld has no triple terms, so exporting a graph that holds one as jsonld fails instead of dropping or garbling it.",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"format": toolEnumSchema("RDF export format.", KnowledgeGraphFormatNTriples, KnowledgeGraphFormatNQuads, KnowledgeGraphFormatTurtle, KnowledgeGraphFormatTriG, KnowledgeGraphFormatJSONLD),
				},
			),
		},
		{
			Name: "knowledge_graph_query",
			// The one entry in this file whose name is actively misleading.
			// CortexDB's SPARQL subset is not query-only: INSERT DATA,
			// DELETE DATA, DELETE WHERE and DELETE/INSERT/WHERE all execute
			// here, as the description below says in full. Reading the name
			// and classifying it as a read would hand every read-only key a
			// way to rewrite the graph.
			Mutates:     true,
			Destructive: true,
			Description: "Execute SPARQL 1.1/1.2 queries (SELECT/ASK/CONSTRUCT/DESCRIBE) and updates over the embedded knowledge graph. The property graph that extraction and upsert_entities/upsert_relations write is readable here too, as read-only triples in graph <urn:cortexdb:graph:property>: nodes are cxn:<id>, node types cxt:<type> (via rdf:type / a), relations cxr:<edge_type>, node properties cxp:<key>, and a node's name (or title) is rdfs:label. Ids and type names are percent-encoded exactly (entity:abc → cxn:entity%3Aabc); non-ASCII ids need the full <urn:cortexdb:node:…> form. Example — who depends on CortexDB: SELECT ?who WHERE { ?x cxr:depends_on ?y . ?y rdfs:label \"CortexDB\" . ?x rdfs:label ?who }. Call graph_schema first to learn which types and relations exist. Deleting or inserting projected triples is refused; change the property graph through its own tools. SPARQL 1.2 triple terms state facts about facts — provenance, confidence, time: PREFIX ex: <http://example.org/> INSERT DATA { ex:alice ex:worksFor ex:acme {| ex:source ex:doc1 ; ex:confidence 0.9 |} } stores the fact plus a reifier, and PREFIX ex: <http://example.org/> SELECT ?org ?doc WHERE { ?r rdf:reifies <<( ex:alice ex:worksFor ?org )>> ; ex:source ?doc } reads it back.",
			InputSchema: toolObjectSchema(
				[]string{"query"},
				map[string]any{
					"query": toolStringSchema("SPARQL 1.1/1.2 query text. SPARQL 1.2: triple term patterns <<( ?s ?p ?o )>> (matched, bound, constructed, and in VALUES and BIND), reified triples << s p o ~ ?r >>, annotations s p o ~ ?r {| q z |} in patterns and CONSTRUCT/INSERT templates, functions TRIPLE, isTRIPLE, SUBJECT, PREDICATE, OBJECT, LANGDIR, hasLANG, hasLANGDIR, STRLANGDIR, literals with a base direction (\"x\"@en--ltr), VERSION. Also blank nodes _:b and [ ... ], collections ( ... ), and several update operations separated by ';'. Supports PREFIX, BASE; SELECT (DISTINCT, REDUCED, (expr AS ?v)), ASK, CONSTRUCT (GRAPH blocks in the template produce quads), DESCRIBE; FROM and FROM NAMED; INSERT DATA, INSERT ... WHERE, DELETE DATA, DELETE WHERE, DELETE ... INSERT ... WHERE, WITH, USING, USING NAMED, ADD, COPY, MOVE, CLEAR, DROP, CREATE; GRAPH, OPTIONAL, UNION, MINUS, VALUES, BIND, FILTER, EXISTS, NOT EXISTS, subqueries; every property path (^p, p/q, p|q, p+, p*, p?, !(p|^q), grouped); XSD casts xsd:string/boolean/integer/decimal/float/double/dateTime(?x); IN, NOT IN, arithmetic, && || !; functions BOUND, IF, COALESCE, sameTerm, isIRI, isBlank, isLiteral, isNumeric, STR, LANG, LANGMATCHES, DATATYPE, IRI, BNODE, STRDT, STRLANG, UUID, STRUUID, STRLEN, SUBSTR, UCASE, LCASE, STRSTARTS, STRENDS, CONTAINS, STRBEFORE, STRAFTER, ENCODE_FOR_URI, CONCAT, REGEX, REPLACE, ABS, ROUND, CEIL, FLOOR, RAND, NOW, YEAR, MONTH, DAY, HOURS, MINUTES, SECONDS, TIMEZONE, TZ, MD5, SHA1, SHA256, SHA384, SHA512; aggregates COUNT, SUM, AVG, MIN, MAX, SAMPLE, GROUP_CONCAT (all with DISTINCT); GROUP BY, HAVING, ORDER BY ASC/DESC on expressions and aliases, LIMIT, OFFSET. Without FROM the default graph is the unnamed graph plus the property-graph projection. SERVICE answers only if the embedding application set a service handler; LOAD is refused (the store never fetches)."),
					"as_of": toolStringSchema("Answer as of this RFC 3339 instant: triples deleted since are still seen, ones added since are not. Reading the past is read-only, so SPARQL Update is refused with as_of."),
				},
			),
		},
		{
			Name:        "knowledge_graph_shacl_validate",
			Description: "Validate the embedded knowledge graph (including the property graph as cxt:/cxr:/cxp: triples) against supplied SHACL shape triples. Supported: sh:targetClass (with subclasses), sh:targetNode, sh:targetSubjectsOf, sh:targetObjectsOf; sh:property with any SHACL path (sequence, sh:alternativePath, sh:inversePath, sh:zeroOrMorePath, sh:oneOrMorePath, sh:zeroOrOnePath); implicit class targets; sh:class, sh:datatype, sh:nodeKind; sh:minCount, sh:maxCount; sh:minInclusive, sh:maxInclusive, sh:minExclusive, sh:maxExclusive; sh:minLength, sh:maxLength, sh:pattern with sh:flags, sh:languageIn, sh:uniqueLang; sh:in, sh:hasValue; sh:equals, sh:disjoint; sh:node, sh:not, sh:and, sh:or, sh:xone; sh:closed with sh:ignoredProperties; sh:lessThan, sh:lessThanOrEquals; sh:qualifiedValueShape with sh:qualifiedMinCount/sh:qualifiedMaxCount/sh:qualifiedValueShapesDisjoint; sh:deactivated; sh:severity and sh:message; SHACL-SPARQL sh:sparql SELECT constraints and SPARQL-based constraint components (sh:ConstraintComponent, sh:parameter, ASK/SELECT validators, $PATH), with $this, $value, $currentShape and parameters pre-bound. Recursive shapes are refused with an error. Any result makes conforms false, whatever its severity.",
			InputSchema: toolObjectSchema(
				[]string{"shapes"},
				map[string]any{
					"shapes": toolKnowledgeGraphTripleArraySchema(),
				},
			),
		},
		{
			Name: "knowledge_graph_shacl_rules",
			// Writes inferred triples and retracts the ones an earlier run
			// inferred that no longer hold, unless dry_run is set.
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Run SHACL-AF triple rules (sh:rule with a sh:TripleRule) over the embedded knowledge graph, including the property graph as cxn:/cxt:/cxr:/cxp: triples, until nothing new is inferred, and store the results as inferred triples explainable with knowledge_graph_infer_explain (rule name shacl_triple_rule:<rule IRI or shape>). Focus nodes come from the shape's targets (sh:targetClass, sh:targetNode, sh:targetSubjectsOf, sh:targetObjectsOf, or a shape that is also an rdfs:Class). sh:subject / sh:predicate / sh:object are node expressions: sh:this, a constant IRI or literal, [ sh:path p ] or [ sh:path [ sh:inversePath p ] ] with optional sh:nodes, [ sh:filterShape S ; sh:nodes E ], [ sh:intersection (E1 E2 …) ], [ sh:union (E1 E2 …) ]. sh:condition shapes (SHACL Core subset of knowledge_graph_shacl_validate) must hold for the focus node; sh:order orders rules and shapes; sh:deactivated true skips them. sh:SPARQLRule and function expressions are refused. The shapes passed are the whole rule set: triples a previous run inferred that this run does not are retracted. Use dry_run to preview. Example — every service that runs on a node-type host is in the openclaw cluster: ex:S sh:targetSubjectsOf cxr:runs_on ; sh:rule [ a sh:TripleRule ; sh:subject sh:this ; sh:predicate cxr:in_cluster ; sh:object cxn:openclaw ; sh:condition [ sh:property [ sh:path cxr:runs_on ; sh:class cxt:host ] ] ]. A full knowledge_graph_infer_refresh clears these triples; run the rules again after one.",
			InputSchema: toolObjectSchema(
				[]string{"shapes"},
				map[string]any{
					"shapes":         toolKnowledgeGraphTripleArraySchema(),
					"dry_run":        toolBooleanSchema("Compute and return the inferred triples without storing or retracting anything."),
					"max_iterations": toolIntegerSchema("Most passes over all rules before giving up without storing anything. Default 64."),
					"limit":          toolIntegerSchema("Most inferred triples listed in the response (counts are always complete). Default 100; negative lists all."),
				},
			),
		},
		{
			Name: "knowledge_graph_infer_refresh",
			// Recomputes and persists the RDFS-lite inferred triples. The
			// _summary and _explain tools beside it only read what this wrote.
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Recompute persisted inferred triples: RDFS (rdfs:subClassOf, rdfs:subPropertyOf, rdfs:domain, rdfs:range) and OWL 2 RL (owl:inverseOf, owl:SymmetricProperty, owl:TransitiveProperty, owl:equivalentClass, owl:equivalentProperty, owl:sameAs, owl:FunctionalProperty, owl:InverseFunctionalProperty and owl:hasKey as keys that derive owl:sameAs, owl:propertyChainAxiom over an RDF list of two or more properties, and the class expressions owl:someValuesFrom, owl:allValuesFrom, owl:hasValue over owl:onProperty, owl:intersectionOf, owl:unionOf, owl:oneOf, owl:maxCardinality / owl:maxQualifiedCardinality). Declare axioms with knowledge_graph_query INSERT DATA first — they apply to the property graph too, e.g. cxt:host owl:equivalentClass cxt:Host, cxr:depends_on owl:inverseOf cxr:depended_on_by, cxn:entity%3Anode_e owl:sameAs cxn:entity%3Asds_e to merge an entity stored twice, cxr:deployed_on a owl:FunctionalProperty to merge the duplicate names of one host, or cxr:ultimately_hosted_on owl:propertyChainAxiom (cxr:runs_on cxr:hostedOn). Contradictions are reported in inconsistencies (with inconsistency_count), never resolved: owl:disjointWith (cax-dw), owl:propertyDisjointWith (prp-pdw), two different literal values of a functional property (prp-fp), owl:differentFrom or owl:AllDifferent between terms that sameAs reasoning would merge (eq-diff1, eq-diff2; that class's sameAs reasoning is suspended), owl:AllDisjointClasses (cax-adc), owl:AllDisjointProperties (prp-adp), irreflexive (prp-irp) and asymmetric (prp-asyp) properties, negative property assertions (prp-npa), owl:complementOf (cls-com), owl:Nothing (cls-nothing2) and a max cardinality of 0 (cls-maxc). Each lists the conflicting triples with their ids. Every inferred triple is explainable with knowledge_graph_infer_explain. An owl:sameAs class larger than max_same_as_class_size is reported in oversized_same_as_classes, not materialized. Defaults to a full rebuild; can also run incrementally for affected triples, IDs, or a pattern.",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"mode":                   toolEnumSchema("Inference refresh mode.", KnowledgeGraphInferenceRefreshModeFull, KnowledgeGraphInferenceRefreshModeIncremental),
					"triple_ids":             toolStringArraySchema("Optional changed triple IDs for incremental refresh."),
					"triples":                toolKnowledgeGraphTripleArraySchema(),
					"pattern":                toolKnowledgeGraphTriplePatternSchema(),
					"max_same_as_class_size": toolIntegerSchema("Largest owl:sameAs class to materialize; larger classes are reported instead. Default 32."),
				},
			),
		},
		{
			Name:        "knowledge_graph_infer_summary",
			Description: "Return explicit/inferred triple counts and a breakdown by inference rule.",
			InputSchema: toolObjectSchema(nil, map[string]any{}),
		},
		{
			Name:        "knowledge_graph_infer_explain",
			Description: "Explain why a triple exists by returning whether it is explicit or inferred, plus its immediate support chain.",
			InputSchema: toolObjectSchema(
				[]string{"triple_id"},
				map[string]any{
					"triple_id": toolStringSchema("Stable triple ID to explain."),
					"depth":     toolIntegerSchema("Optional recursive explanation depth."),
				},
			),
		},
		{
			Name:        "knowledge_graph_infer_explain_match",
			Description: "Explain every triple matched by a pattern, optionally including recursive support traces.",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"pattern": toolKnowledgeGraphTriplePatternSchema(),
					"depth":   toolIntegerSchema("Optional recursive explanation depth."),
				},
			),
		},
		{
			Name:        "memory_save",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Store a memory item in a dedicated memory bucket. Use scope=user/session/global to control where the memory lives. Pass entities and relations to record what the memory is about in the same call, so it lands in the knowledge graph too.",
			InputSchema: toolObjectSchema(
				[]string{"memory_id", "content"},
				map[string]any{
					"memory_id":     toolStringSchema("Stable memory ID."),
					"user_id":       toolStringSchema("Optional user ID for user-scoped memory."),
					"session_id":    toolStringSchema("Optional session ID for session-scoped memory."),
					"scope":         toolEnumSchema("Memory scope.", MemoryScopeGlobal, MemoryScopeUser, MemoryScopeSession),
					"namespace":     toolStringSchema("Optional memory namespace."),
					"role":          toolStringSchema("Optional message role. Defaults to memory."),
					"content":       toolStringSchema("Memory text content."),
					"metadata":      toolMapSchema("Optional metadata."),
					"importance":    toolNumberSchema("Optional importance score."),
					"ttl_seconds":   toolIntegerSchema("Optional TTL in seconds."),
					"review_status": toolEnumSchema("Optional review decision: proposed, accepted or rejected. Left out, the stored decision is kept, whatever this call does with metadata; a decision is never cleared. "+ReviewGateNote, ReviewProposed, ReviewAccepted, ReviewRejected),
					"reviewed_by":   toolStringSchema("Who accepted or rejected. The calling key when the server runs with keys, and another name is refused; required otherwise. Not taken with proposed."),
					"reviewed_at":   toolStringSchema("Optional RFC 3339 instant of an acceptance or a rejection. Left out: now, or the stored instant when the same reviewer repeats the same decision. Not taken with proposed."),
					"supersedes":    toolStringArraySchema("Memory IDs this memory replaces. They stay stored and exported, but recall stops returning them as current. A guess later confirmed is saved as a new verified memory that supersedes it."),
					"entities":      toolEntityArraySchema(),
					"grade":         toolEnumSchema("How the memory is known. verified: something outside the writer checked it (a test that ran, a measurement, a reproduced bug, a person) — needs grade_why naming it. asserted: said but not checked — a guess, a suspected root cause, an untested fix; write it as one. self_consistent: follows from what is already stored. held / refused (need grade_why). Left out: untagged.", GradeVerified, GradeSelfConsistent, GradeAsserted, GradeHeld, GradeRefused),
					"grade_why":     toolStringSchema("The evidence for the grade: the command and its output, the test, the commit, the URL or the person. Required for verified, held and refused."),
					"relations":     toolRelationArraySchema(),
				},
			),
		},
		{
			Name:        "memory_update",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Update a stored memory item.",
			InputSchema: toolObjectSchema(
				[]string{"memory_id"},
				map[string]any{
					"memory_id":     toolStringSchema("Stable memory ID."),
					"content":       toolStringSchema("Optional replacement content."),
					"metadata":      toolMapSchema("Optional metadata fields to merge."),
					"importance":    toolNumberSchema("Optional updated importance score."),
					"ttl_seconds":   toolIntegerSchema("Optional updated TTL in seconds."),
					"review_status": toolEnumSchema("Optional review decision: proposed, accepted or rejected. Left out, the stored decision is kept, whatever this call does with metadata; a decision is never cleared. "+ReviewGateNote, ReviewProposed, ReviewAccepted, ReviewRejected),
					"reviewed_by":   toolStringSchema("Who accepted or rejected. The calling key when the server runs with keys, and another name is refused; required otherwise. Not taken with proposed."),
					"reviewed_at":   toolStringSchema("Optional RFC 3339 instant of an acceptance or a rejection. Left out: now, or the stored instant when the same reviewer repeats the same decision. Not taken with proposed."),
					"grade":         toolEnumSchema("How the memory is known. verified: something outside the writer checked it (a test that ran, a measurement, a reproduced bug, a person) — needs grade_why naming it. asserted: said but not checked — a guess, a suspected root cause, an untested fix; write it as one. self_consistent: follows from what is already stored. held / refused (need grade_why). Left out: untagged.", GradeVerified, GradeSelfConsistent, GradeAsserted, GradeHeld, GradeRefused),
					"grade_why":     toolStringSchema("The evidence for the grade: the command and its output, the test, the commit, the URL or the person. Required for verified, held and refused."),
				},
			),
		},
		{
			Name:        "memory_list_all",
			Description: "List stored memories, newest first, one page at a time. When the response sets truncated it also returns next_cursor — pass it back to get the rest. For dashboards and exports that need the whole set; use memory_search to find specific memories.",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"limit":  map[string]any{"type": "integer", "description": "Maximum records in this page (default 500)."},
					"cursor": map[string]any{"type": "string", "description": "Resume point from a previous page's next_cursor. Omit for the first page."},
				},
			),
		},
		{
			Name:        "memory_standing_rules",
			Description: "The standing rules: current global memories of type preference or rule saved with importance 0.8 or more (superseded, expired and rejected ones left out), most important first, capped by count and characters. They hold for every task whatever the prompt says, so a session start hands them to the agent before any recall; text is the block to inject.",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"project":        toolStringSchema("The project the session works in. Rules whose metadata names a project are given only when it matches (case and punctuation ignored); untagged rules always are."),
					"types":          toolStringArraySchema("Memory types that count as rules. Default [\"preference\", \"rule\"]."),
					"min_importance": toolNumberSchema("Lowest importance that counts. Default 0.8."),
					"max_rules":      toolIntegerSchema("At most this many rules (default 16)."),
					"max_chars":      toolIntegerSchema("At most this many characters of text (default 2400)."),
					"all":            toolBooleanSchema("Also list every rule that qualifies with where it stands (ranked: injected, over_budget, other_project), the current global memories one field short of a rule (near_misses: a rule type under the minimum importance), and the caps (chars, max_rules, max_chars). Default false."),
				},
			),
		},
		{
			Name:        "graph_list_all",
			Description: "List the entity knowledge graph — every non-chunk node and the edges between them. By default returns the most-connected core, which is what makes a large graph renderable; pass order \"id\" with a cursor to walk all of it. Use expand_graph or find_nodes when you already know where to start.",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"limit":  map[string]any{"type": "integer", "description": "Maximum nodes in this page (default 2000)."},
					"cursor": map[string]any{"type": "string", "description": "Resume point from a previous page's next_cursor. Supplying it implies order \"id\"."},
					"order":  toolEnumSchema("\"\" (default) returns the most-connected core, best for rendering. \"id\" walks the whole graph in a stable order, resumable with cursor; a page's edges may reference nodes from a later page, so the subgraph is complete only once the walk finishes. Any other value is rejected.", "", "id"),
				},
			),
		},
		{
			Name:        "graph_export_page",
			Description: "Read the entity knowledge graph a page at a time with everything an export needs: each node's type, content and properties, each edge's id, ends, type, weight and properties (no vectors). Walk kind \"nodes\" and then kind \"edges\", passing next_cursor back until it comes back empty. Chunks and the edges that touch them are left out, as in graph_list_all. For a view of the graph use graph_list_all; `cortexdb graph export-neo4j` uses this to write the graph for Neo4j.",
			InputSchema: toolObjectSchema(
				[]string{"kind"},
				map[string]any{
					"kind":   toolEnumSchema("Which walk: \"nodes\" or \"edges\".", "nodes", "edges"),
					"cursor": toolStringSchema("Resume point from the previous page's next_cursor, of the same kind."),
					"limit":  toolIntegerSchema("Rows in this page (default 500, at most 2000)."),
				},
			),
		},
		{
			Name:        "memory_get",
			Description: "Fetch a memory by ID, or several at once with memory_ids (at most 100, in the order given, each once; ids that do not exist are listed in missing). A memory a newer one superseded names it in superseded_by, and the memory that holds the current value in current_id.",
			InputSchema: toolObjectSchema(
				nil,
				map[string]any{
					"memory_id":  toolStringSchema("Stable memory ID."),
					"memory_ids": toolStringArraySchema("Several memory IDs, e.g. the ones picked from a recall with detail \"index\"."),
				},
			),
		},
		{
			Name:        "memory_search",
			Description: "Search memories in a resolved memory bucket. Prefer sending a structured retrieval plan. Expand the goal into keywords, aliases, and alternate phrasings before lexical retrieval. Pass entity_names when you know what the question is about: memories saved with entities are reachable through the graph even when their wording shares nothing with the query. " + memoryChangeToolNote,
			InputSchema: toolObjectSchema(
				[]string{"query"},
				map[string]any{
					"query":             toolStringSchema("User goal or natural-language question."),
					"user_id":           toolStringSchema("Optional user ID for user-scoped memory."),
					"session_id":        toolStringSchema("Optional session ID for session-scoped memory."),
					"scope":             toolEnumSchema("Memory scope.", MemoryScopeGlobal, MemoryScopeUser, MemoryScopeSession),
					"namespace":         toolStringSchema("Optional memory namespace."),
					"project":           toolStringSchema("Optional active project name. Memories tagged with another project are excluded from pure graph hops and downweighted unless the query mentions that project."),
					"top_k":             toolIntegerSchema("Maximum number of memories to return."),
					"keywords":          toolStringArraySchema("LLM-generated keyword bank derived from the goal."),
					"alternate_queries": toolStringArraySchema("Alternate phrasings generated from the same goal."),
					"entity_names":      toolStringArraySchema("Entities the question is about. Routes the search through the graph, which finds memories whose wording does not match the query."),
					"retrieval_mode":    toolEnumSchema("Preferred retrieval strategy. Auto uses semantic session search when an embedder is available, and the graph when entity_names are given."+walkModeDescription+pprModeDescription, RetrievalModeAuto, RetrievalModeLexical, RetrievalModeGraph, RetrievalModePPR),
					"disable_graph":     toolBooleanSchema(walkDisableDescription),
					"ppr":               toolPPROptionsSchema(),
					"plan":              toolRetrievalPlanSchema("Preferred structured retrieval plan produced by the external LLM before search."),
					"min_grade":         toolEnumSchema("Leave out what is known less well than this: verified > self_consistent > asserted (= untagged) > held > refused. Use verified when the answer will be acted on.", GradeVerified, GradeSelfConsistent, GradeAsserted, GradeHeld, GradeRefused),
					"as_of":             toolStringSchema(memoryAsOfDescription),
				},
			),
		},
		{
			Name:        "memory_delete",
			Mutates:     true,
			Idempotent:  true,
			Destructive: true,
			Description: "Delete one memory item by ID.",
			InputSchema: toolObjectSchema(
				[]string{"memory_id"},
				map[string]any{
					"memory_id": toolStringSchema("Stable memory ID."),
				},
			),
		},
	}
}

func toolEntityArraySchema() map[string]any {
	return map[string]any{
		"type": "array",
		"items": toolObjectSchema(
			[]string{"name"},
			map[string]any{
				"id":          toolStringSchema("Optional explicit entity node ID."),
				"name":        toolStringSchema("Entity display name."),
				"type":        toolStringSchema("Optional entity type."),
				"description": toolStringSchema("Optional entity description."),
				"chunk_ids":   toolStringArraySchema("Chunk IDs that mention this entity."),
				"metadata":    toolMapSchema("Optional metadata."),
			},
		),
	}
}

func toolRelationArraySchema() map[string]any {
	return map[string]any{
		"type": "array",
		"items": toolObjectSchema(
			[]string{"from", "to"},
			map[string]any{
				"from":             toolStringSchema("Source entity name or entity node ID."),
				"to":               toolStringSchema("Target entity name or entity node ID."),
				"type":             toolStringSchema("Optional relation type."),
				"weight":           toolNumberSchema("Optional edge weight."),
				"chunk_ids":        toolStringArraySchema("Optional supporting chunk IDs."),
				"metadata":         toolMapSchema("Optional metadata."),
				"inferred":         toolBooleanSchema("Set true when this relation is inferred rather than explicit."),
				"provenance":       toolStringSchema("Optional provenance source such as rule or llm."),
				"rule_id":          toolStringSchema("Optional rule or inference identifier."),
				"support_edge_ids": toolStringArraySchema("Optional supporting relation edge IDs for provenance."),
				"valid_from":       toolStringSchema("When the relation began to be true: RFC 3339, YYYY-MM-DD, YYYY-MM or YYYY."),
				"valid_to":         toolStringSchema("When it stopped being true, exclusive, in the same forms. Leave out while it still holds."),
				"at":               toolStringSchema("The period it happened in (2006, 2006-02, 2006-02-14), instead of valid_from/valid_to."),
				"polarity":         toolStringSchema("Optional relation polarity: 'positive' (default) or 'negative' for negated/prohibited constraints."),
			},
		),
	}
}

func toolKnowledgeGraphTermSchema() map[string]any {
	return toolObjectSchema(
		[]string{"kind", "value"},
		map[string]any{
			"kind":     toolEnumSchema("RDF term kind.", graph.RDFTermIRI, graph.RDFTermBlankNode, graph.RDFTermLiteral),
			"value":    toolStringSchema("RDF term value."),
			"datatype": toolStringSchema("Optional literal datatype IRI."),
			"language": toolStringSchema("Optional literal language tag."),
		},
	)
}

func toolKnowledgeGraphTripleSchema() map[string]any {
	return toolObjectSchema(
		[]string{"subject", "predicate", "object"},
		map[string]any{
			"id":        toolStringSchema("Optional stable triple ID."),
			"subject":   toolKnowledgeGraphTermSchema(),
			"predicate": toolKnowledgeGraphTermSchema(),
			"object":    toolKnowledgeGraphTermSchema(),
			"graph":     toolKnowledgeGraphTermSchema(),
		},
	)
}

func toolKnowledgeGraphTripleArraySchema() map[string]any {
	return map[string]any{
		"type":  "array",
		"items": toolKnowledgeGraphTripleSchema(),
	}
}

func toolKnowledgeGraphTriplePatternSchema() map[string]any {
	return toolObjectSchema(
		nil,
		map[string]any{
			"subject":   toolKnowledgeGraphTermSchema(),
			"predicate": toolKnowledgeGraphTermSchema(),
			"object":    toolKnowledgeGraphTermSchema(),
			"graph":     toolKnowledgeGraphTermSchema(),
			"limit":     toolIntegerSchema("Optional result limit."),
		},
	)
}
