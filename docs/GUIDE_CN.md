# CortexDB

[![Go Reference](https://pkg.go.dev/badge/github.com/liliang-cn/cortexdb/v2.svg)](https://pkg.go.dev/github.com/liliang-cn/cortexdb/v2) [![CI](https://github.com/liliang-cn/cortexdb/actions/workflows/ci.yml/badge.svg)](https://github.com/liliang-cn/cortexdb/actions/workflows/ci.yml) [![codecov](https://codecov.io/gh/liliang-cn/cortexdb/branch/main/graph/badge.svg)](https://codecov.io/gh/liliang-cn/cortexdb) [![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

纯 Go、单文件的 AI memory 和知识图谱库与插件。你可以把 CortexDB 嵌入自己的 Go agent 项目，作为 memory/KG 层；也可以把它装进 Claude Code 和 Codex，作为跨项目共享的记忆大脑。SQLite 为存储内核——一个文件即承载向量、lexical/RAG 检索、分作用域的 agent memory、RDF/SPARQL/RDFS/SHACL 知识图谱，以及 MCP tools。支持无 embedder（lexical 模式）或任意 OpenAI 兼容的 embeddings 端点。

## 为什么选 CortexDB？

当你想给 agent 一个可嵌入、可审计、图谱感知的长期记忆层，又不想额外部署更多基础设施时，CortexDB 适合放进候选名单。

| 如果你正在考虑... | CortexDB 给你... | 取舍 |
| --- | --- | --- |
| `chromem-go` 或小型嵌入式向量库 | 一个 SQLite 文件里的向量、lexical 检索、durable knowledge、分作用域 memory、RDF/SPARQL 和 MCP tools | 如果只需要一个很小的向量集合，CortexDB 的表面积会更大 |
| `sqlite-vec` 或裸 SQLite 扩展 | 面向 RAG、memory、hybrid retrieval、graph facts 和 agent tools 的 Go facade | 不如自己拼扩展时那么底层可控 |
| Chroma、Qdrant、LanceDB 或托管向量库 | 无需单独服务、无需额外存储平面，lexical 模式也不需要 API key | 目标不是分布式向量数据库 |
| Fuseki、GraphDB、Stardog 或独立图数据库 | 足够支撑 local-first agent 工作流的 RDF/SPARQL/RDFS/SHACL，并且和文本、memory 存在同一文件 | 不是完整企业级 RDF server |
| 为 Claude Code/Codex 自己写 memory 表 | 打包好的插件、MCP server、auto-recall 路径，以及可复用的 memory/KG tools | 具体产品的记忆策略仍需要你自己定义 |

准备 launch 或社区发帖时，可看 [docs/LAUNCH_KIT.md](LAUNCH_KIT.md)，里面有可直接改的 Show HN、Reddit 和 demo 脚本。

## 功能一览

- **KnowledgeMemory 大脑门面** — `Recall` / `Remember` / `Reflect` / `Consolidate` / `PromoteToKnowledge` / 上下文包;融合检索横跨情景记忆、持久知识与 GraphRAG 分块;关系型问题以**图边事实**回答(`Alice —uses→ Apollo`),无 embedder 也可靠;确定性(不调 LLM)的 `extract_conversation`;记忆可内联携带实体/关系,存储与入图一次完成。
- **可组合检索** — `cortex_query`:vector / lexical / hybrid / graph 四条预取通道,RRF、加权 RRF 或 DBSF 融合,带元数据过滤与逐源打分调试;`Authorize` 回调在检索层对每个候选做 RBAC/ABAC 门禁;可插拔重排器。
- **向量 + 词法引擎** — FTS5、HNSW / IVF / Flat 索引、标量与乘积量化，以及 `IndexTypeBinary`：1 bit 编码（内存只占 1/32），按汉明距离粗筛，再用原始精度对候选精确重排——真实 768 维向量上，默认 8 倍过采样时 recall@10 为 0.979–0.996，10 万条向量时比精确扫描快约 110 倍；PostgreSQL 上用 pgvector 的 `binary_quantize`。小设备上用 `cortexdb.EmbeddedConfig`：HNSW 索引存成 SQ8 编码，SQLite 的缓存和连接数有上限（`core.ResourceConfig`），索引快照定期保存、按 4 MiB 分块读写——10 万条 768 维向量从快照打开 0.28 秒，堆内存 193 MB，峰值 RSS 297 MB。地理索引、语义查询路由。
- **外部召回通道** — 你已经在跑的搜索集群（Meilisearch、Weaviate…）可以通过 `QuerySource` 成为参与融合的一条 lane，而不必成为存储：它只点名候选 id，内容仍归大脑所有，过期的 id 会被丢弃而不是被编造成结果。
- **知识契约** — 每条记录都能回答*我怎么知道的*和*我多确定*：`_source`、`_chunk`、`_producer`，以及一个闭集里的 `_grade` —— `verified`（有名有姓的人留下的）、`self_consistent`（从已陈述的东西推导出来的）、`asserted`（模型或人说的，没人核过）、`held`、`refused`（被词汇表拒绝，附原因）。`contract_tally` 回答整个书架站在什么之上，未标注的行也算进去；`contract_needs_attention` 列出需要人看的 —— 包括实体消解在"两个名字可能是同一个实体"时写下的 `possiblySame` 链接，而不是凭猜测直接合并；`fact_provenance` 引出事实所来自的原文；`verify_claims` 拿 (主语, 关系, 宾语) 三元组对照图谱逐条判定 —— supported、contradicted（单值关系上当前是另一个值、有效期已结束、或有 `_contradicts` 记录否定它）或 absent —— 每条判定都附来源，全程不调模型。生产者写入前调 `ValidateContract`。[alchemy](https://github.com/liliang-cn/alchemy) 往这里入库的每张图都带契约 —— 它六个 sink 里唯一这么做的。
- **图片、音频和视频** — `ingest_media` 把照片、录音或视频存成文档，文字从文件里派生：图片的说明和图中可见的文字、录音的转写稿、视频的转写稿加上各帧说明，排在同一条时间线上。这些文字跟其他文档一样被检索，有没有嵌入模型都行，命中会给出文件和时间点（`media.spans`：`start_ms`/`end_ms`）。CortexDB 不调用任何模型：描述、转写和取帧都是接口，`pkg/media` 里有 Ollama、OpenAI 兼容（whisper.cpp）和 ffmpeg 的实现，调用方也可以自己派生文字再发过来。文件的哈希就是内容哈希：没变的文件不会被派生第二次，换了更好的模型只替换它自己的分块。
- **可换存储后端** — 默认 SQLite；把 DSN 换成 `postgres://` 就把同一个大脑搬到 **PostgreSQL + pgvector**，向量、混合检索、记忆和 RDF 图谱在两个后端上都跑。注册表是编译期的，不是插件系统（存储是热路径）。104 个 opt-in 的 PostgreSQL 测试，大多是 parity 测试：一份测试体、两个数据库、必须给出相同答案。
- **知识图谱** — 同一文件上的 RDF 三元组/四元组,**属性图也能当 RDF 读**:抽取和 `upsert_entities` 写进去的一切,都以只读三元组的形式参与 SPARQL、推理和 SHACL(`cxn:` 节点、`cxt:` 类型、`cxr:` 关系、`cxp:` 属性),不复制数据,也就没有同步问题。**RDF 1.2**:三元组项 `<<( s p o )>>`、具名化三元组和 `{| |}` 注解,于是"关于一条事实的事实"(谁说的、多大把握)本身也能查询;支持带书写方向的字面量。SPARQL 1.1 和 1.2——查询、带图管理(`ADD`/`COPY`/`MOVE`/`CLEAR`/`DROP`)的更新、全部属性路径、JSON/XML/CSV/TSV 结果格式,以及通过应用设置的处理器执行的 `SERVICE`——在两种后端上通过 W3C 官方测试:RDF 1.2 与 RDF/XML 全部通过,SPARQL 1.2 269/269,SPARQL 1.1 查询 329/331(两条是有意的宽松处理:`"1" + "2"` 得 3)、更新 157/157、结果格式和联邦查询全部通过。半朴素求值的物化推理,覆盖 RDFS 和 OWL 2 RL 规则——`inverseOf`、对称、传递、`equivalentClass`/`equivalentProperty`、`sameAs`、**键**(`FunctionalProperty` / `InverseFunctionalProperty` / `hasKey` 推出 `sameAs`:邮箱相同就是同一个人)、**属性链**,以及类表达式(`someValuesFrom`、`allValuesFrom`、`hasValue`、`intersectionOf`、`unionOf`、`oneOf`、最大基数)——事实变化时**自动**保持最新(删除再重推,异步执行,`WaitForInference` 可读到自己刚写入的结果),每条推理结果都能解释来源。矛盾(`disjointWith` 与 `AllDisjointClasses`、不相交属性、函数型属性出现两个值、`differentFrom` 与 `AllDifferent` 和推出的 `sameAs` 冲突、非自反和非对称属性、否定属性断言、`complementOf`、`owl:Nothing`、基数为 0)会连同冲突的三元组一起报告,绝不靠猜来消解。**完整的 SHACL Core**——全部属性路径、限定值形状、`sh:lessThan`、隐式类目标;W3C Core 测试 98/98——以及 **SHACL-SPARQL**(`sh:sparql` 约束和基于 SPARQL 的约束组件,支持预绑定;22 条通过 21 条,规范中可选的 `$shapesGraph` 除外),还有 **SHACL-AF 规则**(`sh:TripleRule`,支持条件、顺序和节点表达式,迭代到不动点,结果可解释)。属性图上的**只读 Cypher / GQL**(`graph_cypher_query`:MATCH / OPTIONAL MATCH / WITH / 最多 6 跳的变长路径 / 聚合;3,897 个 openCypher TCK 场景 0 错答——做不到的直接拒绝)。N-Triples/N-Quads/Turtle/TriG/JSON-LD 读写和 RDF/XML 导入(大多数 OWL 本体以此发布),JSON-LD 绝不拉取远程 context;属性图侧 `apply_inference` 物化两跳关系组合并带出处;实体记录断言文档,`delete_document_graph` 是按摄入形状做的删除。
- **Ontology(Palantir 风格)** — 带主键与基数的对象/链接/接口类型,对象集代数(union / intersect / filter / `search_around`),带审计的受治理**动作类型**,自动生成的类型化 agent 工具,以及破坏性变更的 schema diff;`strict` 与 `vocabulary` 两种执行模式。
- **历史** — 实体、关系、三元组、schema 的每个版本，以及现在生效的是哪一个：`graph_history`（按主语和谓词归成线，每个当前版本带 `in_effect` 原因）、`knowledge_graph_history`，SPARQL、查找、展开和 Cypher 工具上的 `as_of`，ontology 工具上的 `ontology_history` 与 `version` / `as_of` / `from_version`。实时视图有实体时间线、As of 固定时刻和 ontology 版本列表。详见下文“历史”一节。
- **流水线** — `memoryflow`(转录 → 召回 → 唤醒 → 晋升)、`graphflow`(语料 → 图 → HTML 报告)、`importflow`(CSV / SQL dump / 在线 Postgres-MySQL → RAG + KG,表本身也可以保留下来用 SQL 查)、`connector`(PII 脱敏、签名计划、可逆保险库、CDC 同步)。
- **工具与 MCP** — 100+ 工具,进程内与 MCP 同名同义,另有交互式图谱视图 `render_graph_html`,实时 3D 视图 `serve_graph_3d`(可在全库查找、提问、用 Cypher 查询、逐个节点展开邻居;只读、适配手机,每个视角都是可分享的链接:`?focus=`、`?ask=`、`?cypher=`;也可以切成按项目上架的记忆图书馆),`import_agent_memory`(把 Claude Code 和 Codex 已有的记忆导进来:记忆笔记、`CLAUDE.md` / `AGENTS.md`、Codex 的记忆库,按需把历史会话提炼成记忆),以及会分页的批量列举工具 `memory_list_all`、`graph_list_all`——`graph_list_all` 默认只给连接最密的核心子图,传 `order: "id"` 才会逐页走完整张图,像 `memory_list_all` 一样返回 `next_cursor`。
- **对整个库发问** — 检索回答"什么与这个查询相关"，这几个回答"里面有什么"。*范围*检索返回距离查询一定距离内的全部、以外的一个不要，当 top-K 只是在编造一个 K 时这才是诚实的答案（`search_vector_range`，而且响应会说明是否有匹配被上限挡住）。`Aggregate` 按元数据字段计数、求和、分组（`aggregate_metadata`）；做数据分析时，一次调用可以为每个分组同时算多个 `measures`（count、sum、avg、min、max、median、任意百分位、stddev），按 `time_bucket` 分桶（日、周、月、年，取记录的写入时间或某个元数据时间字段），用 `created_since` / `created_before` 限定时间，过滤条件支持运算符（`eq`、`neq`、`gt`、`gte`、`lt`、`lte`、`in`、`exists`）—— 见下面的例子。`VectorAggregate` 归约向量本身 —— 质心、几何中位数，以及 **medoid**：组内距离其余成员最近的那条**真实记录**，它用算术回答"这批近重复里哪条是正本""这一簇到底在讲什么"，全程不需要模型（`representative_records`）。两个后端行为一致，每种行为一份测试体、两边都跑。

  按月、按 kind 统计十月以来写入的 incident 和 note：条数、平均 score、p95 延迟：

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

  每条结果带 `keys`（`{"month": "2026-10", "kind": "incident"}`）、`count` 和 `values`（`{"count": 3, "avg_score": 0.7, "p95_latency_ms": 462}`）。这类请求里，measure 只读数值 —— JSON 数字，或整体是十进制数的字符串；其他值不参与计算，不会被当成 0，并按 measure 计入 `skipped`；没有任何数值可算时结果是 `null`。百分位是精确值（线性插值）；为此需要保留超过 2,000,000 个值、或分组超过 100,000 个的请求会被拒绝。只带单个 `type`、不用上述任何选项的请求和以前一样回答，包括把非数值当作 0 的旧行为。

- **图自己描述自己** — `graph_schema` 报告**观察到的** schema（有哪些节点类型和边类型、每种边实际连接哪对类型、每种节点带哪些属性键），`graph_property_values` 报告某个键实际取哪些值——因为照着键名写的过滤（`color == "black"` 而库里存的是 `BLK`）返回空，而空看起来像个事实。声明的本体是可选的，恰恰在"没人知道形状"的那些图上不存在；这个是从行里量出来的，还附带一份**可以直接贴进 prompt** 的文本形式。同组还有 `rank_graph_nodes`（这个大脑在结构上到底关于什么；结果带计算时间缓存，只在图变了之后才重算）、`graph_statistics`（连通分量远大于 1 说明实体写进去了却从没被连上）、`graph_health`（按 producer 的增长突增、度数长尾里的枢纽节点、每天的 supersede 次数、单值关系同时存在多个值）、`brain_stats`（每个存储的行数、磁盘占用、向量索引，以及持有存储的进程的内存——经 gRPC 时是服务器的）和 `predict_graph_edges`（缺的事实，或同一实体存了两份）。
- **整库问题** — `global_search` 把 GraphRAG 全局检索做成调用方显式选择的工具：`build_community_hierarchy` 用 Leiden 保留每一层社区（每一层的每个社区都内部连通，Louvain 保证不了这一点），自底向上写社区报告；`global_search` 在指定 `level` 的报告上做 map-reduce。有模型时由模型写报告和答案，没有模型时报告按确定性规则生成，按词面相关度排序后原样返回，不做综合。
- **沿着图走的检索** — `retrieval_mode: "ppr"` 从问题点名的实体出发做个性化 PageRank（HippoRAG 2 的做法），再和词法或混合检索的第一阶段结果按排名融合。没有 embedder 时，问题点名了足够具体的实体（不是大多数段落都提到的那种，比如对话里的说话人），`auto` 就走这条路，否则保持词法检索。有 embedder 时，`auto` 先做向量检索，再从排在前面的命中提到的实体出发遍历实体图，把向量和图两个排名融合：两边都有的段落，图的权重是 0.3（向量是 1），只有图找到的段落是 0.7（embeddinggemma 下 recall@5，改前 → 改后：2WikiMultiHopQA 0.661 → 0.775，MuSiQue 0.587 → 0.59，MuSiQue 单跳 0.887 → 0.91；在一份线上共享大脑快照的 51 条标注查询上，只用向量 MRR@5 0.643，加上图 0.664）；`knowledge_memory_recall` 从记忆和知识的命中一起只走一次。不管有没有 embedder，`SaveKnowledge` 都会建好这张实体图；读起来像名字的标题会关联到文档的每个分块。经 `SaveKnowledge`/`SearchKnowledge` 实测（`cortexdb-bench`，无 embedder），recall@5 词法 → `auto`：2WikiMultiHopQA 0.657 → 0.807，MuSiQue 0.457 → 0.542，LoCoMo 0.493 → 0.495，LongMemEval 0.861 → 0.862；p95 低于 30 ms。`graph` 模式按排名融合词法、实体关联和扩展出来的片段，精确的词法命中不会被图上的邻居挤下去。
- **变更事件流** — 对节点、边、三元组、记忆、知识和本体 schema 的每一次已提交写入，都在同一个事务里追加到 `change_log`：按提交顺序、恰好一次，回滚的事务不留任何记录。可以按游标读取（`changes_since`、`db.Changes`），也可以在进程内订阅；默认保留 7 天或 50 万条。推理结果就是靠它保持最新的，触发器和同步也可以建在它上面。
- **拿图给名字消歧** — `disambiguate_mentions` 用同句出现的其它名字来解析一个有歧义的名字：在候选之间找最短路径，每条渲染成一句话并带上 `edge_ids`。确定性的前四步归库，第五步"选哪个"归调用方——所以完全不需要模型也能用，而且任何时候都能说出为什么。连不上任何东西的提及标记为未解析，绝不退化成最接近的字符串。
- **多跳问题的路径检索** — `search_paths` 在问题点名的实体之间遍历图，返回把它们连起来的事实链，按长度和关系类型打分，每条边都带着它出自的 chunk；`return_paths` 把这些链加进一次 GraphRAG 查询。`relation_policies`（按关系类型设权重和最大深度）可用于 `search_paths`、`expand_graph` 和 `HybridSearch`，让 `co_occurs_with` 不再和 `works_at` 算一样重。在一个带"长得像但错误"干扰项的 10 题多跳集上，5 个 chunk 预算下完整证据命中率从 0.50（chunk 检索）升到 0.80，干扰项占比从 0.36–0.43 降到 0.20。
- **命中不再是半句话** — `chunk_window` 把命中块的邻块作为**上下文**带回来，明确标注、绝不当成命中。它治的是分块必然带来的那个毛病：一次真实检索返回的命中块第一个词是 `ance.`——*importance* 被切在块边界上。
- **质量是测出来的** — `pkg/eval` 用标注查询集走真实检索路径,recall@k / nDCG 回归下限进 CI;FTS5 / SPARQL / SQL-dump 解析器有 fuzz 测试。

## 安装与快速开始

```bash
go get github.com/liliang-cn/cortexdb/v2
```

```go
db, _ := cortexdb.Open(cortexdb.DefaultConfig("KnowledgeMemory.db"))
defer db.Close()

q := db.Quick()
_, _ = q.Add(ctx, []float32{0.1, 0.2, 0.9}, "SQLite is a single-file database.")
hits, _ := q.Search(ctx, []float32{0.1, 0.2, 0.8}, 1)

// 无 embedder 的 RAG（lexical）：
_, _ = db.SaveKnowledge(ctx, cortexdb.KnowledgeSaveRequest{
    KnowledgeID: "apollo", Content: "Alice owns Apollo. Apollo ships Friday."})
resp, _ := db.SearchKnowledge(ctx, cortexdb.KnowledgeSearchRequest{
    Query: "Who owns Apollo?", RetrievalMode: cortexdb.RetrievalModeLexical, TopK: 3})
```

## 分层 —— 选对层

```text
pkg/cortexdb   主 facade：向量、text/RAG 检索、knowledge、memory、KG、ontology、tools、MCP。  ← 从这里开始
               KnowledgeMemory 架在它之上：Recall / Remember / Reflect / Consolidate / context pack。
pkg/memoryflow Agent memory workflow：transcript ingest、recall、wake-up layers、promotion。
pkg/graphflow  语料 → 抽取 → build → analyze → report → export（HTML）。
pkg/importflow 导入 CSV / SQL dump / 线上 Postgres-MySQL 到 RAG + KG（DDL → 图谱）。
pkg/connector  importflow 之上的隐私闸门：PII 脱敏、人工签字方案、可逆金库、CDC 同步。
pkg/graph      底层 RDF/SPARQL/RDFS/SHACL + property graph。
pkg/core       存储引擎（默认 SQLite，按 DSN 可换 PostgreSQL + pgvector）、embeddings、FTS5、
               向量索引（HNSW/IVF/Flat）。
```

配套包：`pkg/eval`（检索质量评测 harness）、`pkg/rpcserver`（`cmd/cortexdb-grpc` 背后的 gRPC facade）、`pkg/agentmem` + `pkg/hindsight`（独立的 SQL agent memory bank，带 disposition 加权反思）、`pkg/semantic-router`（查询路由：基于 embedding、稀疏/词法或混合）、`pkg/quantization`（标量/二值向量压缩）、`pkg/geo`（地理空间索引）。

## 存储后端 —— SQLite 或 PostgreSQL

SQLite 是默认，也是这个库存在的理由：一个文件，不用起服务。当"一个文件"不再是
合适的形态时 —— 多台应用服务器共享一个大脑，或者数据库归运维统一备份和复制 ——
同一个大脑可以跑在 PostgreSQL + pgvector 上。**换后端只有 DSN 这一件事**：

```go
db, _ := cortexdb.Open(cortexdb.DefaultConfig("/var/lib/cortexdb/brain.db"))          // SQLite
db, _ = cortexdb.Open(cortexdb.DefaultConfig("postgres://u:pw@host:5432/cortex"))     // or PostgreSQL + pgvector
```

裸路径一直表示 SQLite 文件，现在依然如此 —— 已有配置不用知道这些改动也照常工作。
store 之上的一切都没变：向量、混合检索、记忆、RDF 图谱、SPARQL、ontology 和工具面
在两个后端上都跑，`PostgresStore` 满足与 SQLite 版本相同的 `BrainStore` 契约。

注册表（`core.RegisterStore`）**刻意是编译期的，不是插件系统**。存储是热路径 ——
每次召回都经过它 —— 进程边界意味着每次搜索多一次 IPC 往返和序列化，而且事务无从谈起。
它和 agent-go 的 `RegisterMemoryStore` 是同一个形状：已经会在那边换记忆后端的人，
在这里不用学任何新东西，变的只有 DSN。

### 真正的差异

三处，而且都写在代码里，不是脚注：

| 查询 | SQLite | PostgreSQL |
| --- | --- | --- |
| 非 CJK 全文 | FTS5 `unicode61` MATCH | `tsvector @@ plainto_tsquery('simple')` |
| CJK，3 字及以上 | FTS5 trigram 伴随表 | `LIKE`，由 `pg_trgm` 加速 |
| CJK，1–2 字 | `LIKE`，无索引 | `LIKE`，无索引 |

最后一行不是 PostgreSQL 的短板 —— 两个字的词在任何一边都产生不出 trigram。同样的
弱点落在同样的位置，这才使它可预期。用 `'simple'` 而不是 `'english'` 是有意的：
`unicode61` 不做词干还原也不去停用词，一个偷偷做词干化的后端会让同一个查询
因为跑在哪里而返回不同的行。

- **pgvector 的索引有维度上限。** 2000 维以内 CortexDB 建普通的 HNSW 索引；
  2001 到 4000 维建 `halfvec` 索引，需要 pgvector 0.7 或更高版本。更宽的模型
  （例如 4096 维）依然可用、结果依然正确 —— 只是退化成精确扫描，随表线性增长。
  store 会在日志里说明这件事，而不是让你从延迟曲线里推断。`IndexTypeBinary`
  可以为 embedding 和消息建最高 64,000 维的索引，但不覆盖图节点向量。
- **pgvector 是可选的。** CortexDB 连接用的账号未必有 `CREATE EXTENSION` 权限。
  扩展缺失时，图谱的向量检索降级回原本就有的 Go 内扫描并提示一次，而不是拒绝启动。
- **导入的表只支持 SQLite。** 对导入表的只读 SQL（`imported_tables_query`）靠 SQLite 的
  authorizer 限制范围。在 PostgreSQL 上，它和 `importflow` 的表 sink 都返回
  `ErrImportedTablesUnsupported`。

### 用验证代替相信

PostgreSQL 覆盖是 opt-in 的，而且**跳过时会大声说** —— 一次全绿永远不会被误当成
它并不具备的覆盖：

```bash
docker run -d --name cortexpg -e POSTGRES_PASSWORD=cortex -e POSTGRES_DB=cortex \
  -p 127.0.0.1:43516:5432 pgvector/pgvector:pg16
CORTEXDB_TEST_POSTGRES="postgres://postgres:cortex@127.0.0.1:43516/cortex?sslmode=disable" \
  go test ./...
```

这会打开 `pkg/core`、`pkg/graph`、`pkg/cortexdb`、`pkg/agentmem`、`pkg/graphflow`、
`pkg/sqldialect`、`internal/pgtest` 里的 PostgreSQL 测试；不设这个变量，同一次运行会
显式 skip 它们，并指名哪些没有被覆盖。（`pkg/connector` 的 PostgreSQL、MySQL 数据源/CDC
测试用的是自己的 DSN：`CONNECTOR_PG_DSN`、`CONNECTOR_PG_REPL_DSN` 和 `CONNECTOR_MYSQL_*`。）其中大部分是 parity 测试：一份测试体，在两个数据库上各跑一遍，
断言它们给出相同答案。这才是要紧的那道闸 —— 因为这里的失效方式是静默的：
可移植的 SQL 照样能解析、照样返回行，只是不再返回对的行。

### 什么不算存储后端

Neo4j、Qdrant 之类不在这个名单上，不是因为没顾上。这里的图就是两张表 ——
`graph_nodes` 和 `graph_edges` —— 和向量、分块、agent 记忆在同一个数据库里，
共用一个事务边界。SPARQL、RDFS 推理和 SHACL 校验都实现在这套 SQL 之上。把图搬到
Neo4j 意味着：图与向量分家且两者之间没有事务；GraphRAG 的"先检索再沿边扩展"变成
两次网络往返 + 应用层拼接；现有的 SPARQL/RDFS/SHACL 实现整套作废，改用 Cypher 重写。
`pkg/sqldialect` 在这里也帮不上忙：它只处理四件真实差异（占位符重绑定、
BLOB→BYTEA、"duplicate column" 错误文本、JSON 取值），SQL 文本原地保留 ——
它是方言适配，不是查询构造器，够不到 Cypher。

如果想用图数据库的查询语言处理这些数据，就导出过去，并让 CortexDB 继续做事实来源。
`knowledge_graph_export` 把 RDF 三元组输出为 N-Triples/N-Quads/Turtle/TriG/JSON-LD。
给 Neo4j 用的是 `cortexdb graph export-neo4j [输出目录]`，导出实体图（除 chunk 和连着 chunk
的边以外的所有节点和边）：

- 默认写 `nodes.csv` 和 `relationships.csv`，给 `neo4j-admin database import full` 导入空库。
  每个节点带 `CortexNode` 标签，节点类型作为第二个标签；边变成同类型的关系（没有类型的叫
  `RELATED_TO`），带上 id 和 weight。属性是带类型的列（`long`、`double`、`boolean`、`string`
  及其数组）；Neo4j 存不了的值（对象、混合类型的列表）以及各行类型不一致的列写成文本。
  命令会打印导入命令，带上这些文件需要的 `--array-delimiter=U+001F --multiline-fields=true`。
- 加 `--cypher` 则写 `import.cypher`，用 `cypher-shell -f` 导入正在运行的库：先建
  `CortexNode.id` 唯一约束，再分批 `UNWIND … MERGE`，所以重复执行是更新而不是重复写入。

向量不导出。设置了 `CORTEXDB_REMOTE` 时读共享大脑，经 `graph_export_page`
（`kind` 为 `nodes` 或 `edges`，`cursor`，`limit` 最大 2000）一页一页读，程序也可以自己调用；
Go 里是 `db.ExportNeo4j(ctx, cortexdb.Neo4jExportOptions{Dir: …})`。在节点读完之后才写入的端点，
其边会被略过并计数。6,393 个实体、13,829 条关系的大脑，CSV 导出不到 2 秒，`neo4j-admin`
导入 50 秒。

### 真正合适的接口：外部召回通道

你已经在跑的搜索引擎 —— Meilisearch、Weaviate，任何能给文本排序的东西 ——
当不了大脑，但确实有这个大脑没有的召回能力。这和"存储"是两个问题，它有自己的接口：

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

source 返回的是 **id 和分数**。内容、元数据、collection、doc id 全部来自大脑本身。
由此推出三件事，每一件都有对应的测试：

- source **无法**注入 CortexDB 从未存过的文本。
- 大脑里没有的 id 会被丢弃，而不是凭空造成一条结果。外部索引过期是常态，不是异常。
- 通道给出的候选照样过请求的 filter，照样走和内建 lane 相同的融合，并在
  `source_scores` 里带上通道名。

通道报错会让整个查询失败，而不是悄悄让结果集变少 —— 一条静默消失的召回路径
会在不声不响之间改变"搜索"的含义。

`examples/17_query_source` 用**纯 `net/http`** 对接了真实的 Meilisearch —— 不往
`pkg/` 里引任何 SDK，和把 LLM 客户端挡在外面是同一条规矩。它也给出了这么做的
诚实理由：一个拼错的词 `rollbak`，FTS5 正确地匹配不到，而带容错的引擎能匹配到。

## KnowledgeMemory —— 大脑 facade

`db.KnowledgeMemory()` 是最高层 API：一次调用融合 episodic memory、durable knowledge 和知识图谱，返回一个可直接粘贴、带来源归属的 context pack。

```go
brain := db.KnowledgeMemory()
_, _ = brain.Remember(ctx, cortexdb.KnowledgeMemoryRememberRequest{
    Content: "Alice prefers tabs over spaces.", Scope: "user"})
rec, _ := brain.Recall(ctx, cortexdb.KnowledgeMemoryRecallRequest{
    Query: "what does Alice prefer?", EntityNames: []string{"Alice"}})
fmt.Println(rec.ContextPack.Text) // sections + memory/knowledge/chunk ID + entities
```

- **`Recall` / `BuildContextPack`** —— 跨 memory、knowledge 与 GraphRAG chunk 的融合检索。关系型问题的答案以 **graph facts**（`Alice —uses→ Apollo`）形式返回，读的是图边而不是词法 chunk 匹配，所以"谁在用 X"这类问题即使没有 embedder 也能可靠回答。请求接受结构化检索计划：`keywords`、`alternate_queries`、`entity_names`、`retrieval_mode`。
- **`Reflect` / `Consolidate`** —— 对一次 recall 做反思（可插拔 `KnowledgeMemoryReflector`，默认确定性实现），并把摘要写回为一条整合后的 memory。
- **`PromoteToKnowledge`** —— 把 episodic memory 提升为持久、分块的 knowledge。
- **`ExpandEntityContext` / `Neighbors` / `ShortestPath`** —— 围绕实体的图谱探索。
- **`extract_conversation`** —— 确定性（无 LLM）地从会话文本或已存 session 中抽取实体、共现关系和摘要；`persist` 会写入 KG 与 durable knowledge。

`MemorySaveRequest` 可以内联携带 `entities`/`relations`，agent 写入的 memory 在存储的同一次调用里就落进图谱。以上全部也以 MCP 工具形式暴露：`knowledge_memory_*` 系列，外加 `extract_conversation`。

## 可组合检索

`db.Query`（工具名 `cortex_query`）是一次通用检索调用：具名 **prefetch lane**（`vector`、`lexical`、`hybrid`、`graph`），用 **RRF / 加权 RRF / DBSF** 融合，支持 metadata filter、可选打分公式，以及按来源的 rank/score 调试输出。

再往下，text search 接受 `Authorize` 回调——检索层的安全闸门（对每个候选做 RBAC/ABAC 判定；检索会不断放宽召回，直到能返回 TopK 条**已授权**结果）——以及可插拔的 `Reranker`，完成 recall→precision 的第二阶段。

## 知识契约 —— 一条记录怎么说明它凭什么

一个被多个生产者共用的大脑 —— 抽取管线、agent 的记忆工具、schema 导入 ——
以前各自用自己的措辞回答"我怎么知道这件事"，等于没回答。契约是一套词汇表，
写在每条记录本来就有的 metadata 里；有了它，这个库给出的答案才是可审计的，
而不只是自信的。

键全部带 `_` 前缀（`pkg/cortexdb/contract.go` 是可执行形式；规范文本在
`docs/superpowers/specs/2026-09-05-knowledge-contract-design.md`）：

| 键 | 含义 |
| --- | --- |
| `_source` | 来源 —— URL、文件、job、engagement。绝不是 DSN 或带凭据的路径：库是共享的，来源字符串谁都读得到 |
| `_chunk` | 在来源里的 chunk 序号，生产者没分块时为 `-1` |
| `_producer` | 怎么产出的：`llm-extract`、`ddl`、`tabular`、`graph-import`、`human`、`measured`、`compiled` |
| `_grade` | 它的真实性由哪一类东西确立 —— 下面的闭集 |
| `_state`、`_why` | 生产者自己对记录状态的说法，以及一次拒绝所附的原因 |
| `_by`、`_at` | 谁断言的、何时；`_producer` 为 `human` 时必填 |
| `_contradicts` | 与这条不能同时为真的记录 id，两边都写 |

五个 grade，越靠后越弱：

- **`verified`** —— 有名有姓的人复核后留下的。压过违规：复核者把投诉摆在面前
  仍然留下它，是一个决定；把它评成 `refused` 等于让词汇表推翻它被升级给的那个人。
- **`self_consistent`** —— 从已经陈述的东西（`CREATE TABLE`、既有图、表自己的行）
  确定性推导而来，没和自身之外的任何东西核对过。
- **`asserted`** —— 模型或人说的，没人核过。什么都不说的生产者默认得到它，
  因为"未经核实地到来"是犯错时安全的那个方向。
- **`held`** —— 等人处理。
- **`refused`** —— 词汇表拒绝了它，`_why` 说明是哪条规则。

生产者写入前调 `ValidateContract(meta)`；过不了契约的记录在写入时就被拒，
而不是事后在数据库浏览器里才被发现。

读回来是三个问题，各对应一个方法和一个工具：

```go
tally, _ := db.ContractTally(ctx)              // contract_tally
rows, _  := db.NeedsAttention(ctx, 20)         // contract_needs_attention
prov, _  := db.FactProvenanceFor(ctx, edgeID, true) // fact_provenance，带引文原文
```

生成的回答在转述之前可以先对照同一批记录核一遍。`VerifyClaims`（工具
`verify_claims`）接收按名字或 id 给出的 (主语, 关系, 宾语) 三元组，逐条返回
`supported`、`contradicted` 或 `absent`，附上判定所依据的边及其来源。contradicted
指：单值关系（本体里有 ONE 一侧，或调用方在 `SingleValued` 里声明）当前是另一个值、
事实的 `valid_to` 已过、或有一条当前边在 `_contradicts` 里点名否定它。确定性，不调模型。

```go
res, _ := db.VerifyClaims(ctx, []cortexdb.Claim{{Subject: "Leo", Relation: "lives_in", Object: "Beijing"}},
	cortexdb.VerifyClaimsOptions{SingleValued: []string{"born_in"}})
// res.Verdicts[0].Status == "contradicted", Reason == "single_valued_conflict"
```

`CheckAgainstSources`（工具 `check_against_sources`）核的是成段文字而不是三元组：
每句话注明它引用的文档或 chunk，调用返回这句话里哪些事实（数字，以及拉丁字母写的
名字和缩写）在所引来源里都找不到。数字只按整体匹配，名字只按来源里的整词匹配
（APIs 里有 API，metadata 里没有 Meta）；大小写和重音不区分，`equivalents` 可以声明
"48 kHz" 也算 "48kHz"。汉字、假名、谚文不检查。确定性，不调模型。

`GraphHealth`（工具 `graph_health`）是全书架层面的对应物：按 producer 的增长（带突增检测）、
入度/出度长尾、每天的 supersede 次数（关闭的事实、被替换的版本、撤回）、时间不变式
（单值关系上区间重叠，或区间结束早于开始）。每项检查都报告自己是否报警。

`ContractTally` 节点和边一起数 —— 图的断言大多是边，只数节点会把书架报得比实际
可靠得多 —— 并在五个 grade 之外报出 `untagged`。在早于契约的书架上，或者一个
生产者写、另一个不写的书架上，这是最大的那个数字；不画它的图表描述的是 3% 的
数据，却看起来像全部。

`alchemy` 往 CortexDB 入库的每张图都写契约：按各记录的 provenance 和本体的
发现评 grade，并把复核者解决的冲突写成 `_contradicts`。它六个 sink 里只有这一个
这么做；其余五个存下图、丢掉理由。

### 记忆说明自己凭什么

踩坑经验要能分享，读的人得分得清哪些验证过、哪些是猜测。记忆也带契约里的等级：`memory_save`、
`knowledge_memory_remember`、`memory_update` 接受 `grade` 和 `grade_why`（存为 `_grade` / `_why`，
所以也可以放在 `metadata` 里传）。

- `verified`——由写入者以外的东西核实过：跑过的测试、测量、复现的 bug、某个人。必须用 `grade_why`
  写明是什么核实的。
- `asserted`——说过但没核实：怀疑的根因、没测过的修复。
- `self_consistent`、`held`、`refused` 同其他记录（`held`、`refused` 需要 `grade_why`）。
- 不传等级就是 **untagged**：没人说明。它和 `asserted` 分开，所以有等级之前写的记忆读起来和以前一样。

召回会返回每条记忆的 `grade` 和 `grade_why`，解释记录和召回日志里也有。`memory_search` 和
`knowledge_memory_recall` 的 `min_grade` 去掉可信度低于它的内容（verified > self_consistent >
asserted = untagged > held > refused；召回时也作用于文档的 `_grade`）——答案要拿去执行时用
`min_grade: "verified"`。context pack 把猜测单独放：标了 `asserted` 或 `held` 的记忆进
`unverified_memories` 段，标题 "Unverified — said, not checked"；已验证的记忆那一行写明核实依据。
自动召回注入的文本里，猜测在括号最前面标 `UNVERIFIED (asserted)`，已验证的标 `verified: …`。

### 事实变了的时候

用 `supersedes: [旧 id]` 保存的记忆会让它点名的旧记忆退役：旧记忆仍然保存、仍然导出，打上
`superseded_by` 和 `superseded_at`，召回不再把它当作当前答案。现在召回还会说明变了什么：

- `memory_search`、`knowledge_memory_recall` 和 context pack 里，取代过其他记忆的命中带
  `replaces`：每条被取代的记忆给出 `id`、`excerpt`（摘录）、`saved_at`、`superseded_at`、
  `superseded_by`、`written_by` 和 `source`，最旧的在前，最多往回追四步、六条。调用方 scope
  读不到的被取代记忆不列出。
- context pack 在一行里写出这种事实，仍在原来的记忆预算内：`[orion-budget-v2] The Orion budget is
  45k EUR. [changed 2026-02-15; before: "The Orion budget is 30k EUR."]`（变过不止一次时加
  `; N earlier`）。预算紧时先截记忆正文，保留这段说明。自动召回注入的那一行加上
  `(changed <日期>; before: …)`。
- `memory_get` 读一条被取代的记忆时，`superseded_by` 是取代它的那条，`current_id` 是链条末端、
  保存当前值的那条。
- `memory_search`、`knowledge_memory_recall` 和 `knowledge_memory_build_context_pack` 的
  `as_of`（RFC 3339）按记忆在那个时刻的样子回答：之后才保存的记忆看不到（explain 里是
  `after_as_of`），之后才被取代的记忆在那时仍是当前的（按它的 `superseded_at` 判断）。和三元组的
  `as_of` 一样只读；召回时只作用于记忆这一半，知识和图谱事实按现在回答。

什么算“变了”从不靠文字猜：取代始终是写入者（或捕获的矛盾检查）明确做出的动作。gRPC 的
`SearchMemory` 接受 `as_of`、返回 `replaces`，`GetMemory` 返回 `superseded_by` 和 `current_id`。

### 常驻规则

常驻规则是 scope 为 global、`type` 为 `preference` 或 `rule`、importance 不低于 0.8、并且仍然有效
（没被取代、没过期、没被拒绝）的记忆——自动捕获把长期偏好存成 0.85 以上的 `preference`。
这类规则的字面很少和它约束的任务重合（"起个 dev server" 不会提到"端口"），所以不交给召回：

- `memory_standing_rules`（库里是 `db.StandingRules`）按重要度列出它们，受 `max_rules`（默认 16）
  和 `max_chars`（默认 2400）限制，每条截到 160 个字符（全文用 `memory_get`）。metadata 里写了
  `project` 的规则只在那个项目里给。`text` 是直接注入的文本块。加 `all: true` 时还列出每条达标规则
  及其位置（`ranked`：`injected`、`over_budget`、`other_project`）、差一个字段才算规则的全局记忆
  （`near_misses`：规则类型但重要度低于 0.8），以及
  预算（`chars`、`max_rules`、`max_chars`）。
- 插件的 SessionStart 钩子和 `cortexdb-live` mod 在会话开始时把这块放在项目索引前面，不看第一条
  prompt 是什么；之后 20 条 prompt 内的逐条召回不再重复这些规则。
- 召回命中规则时，context pack 把它放进 `rules` 段，排在图谱事实和其他记忆前面（文本里是
  `[RULES]`；index 级别也先列规则并保留该段的 id），自动召回注入的文本也先列它，标 `STANDING RULE`。
  召回日志记下哪些命中是规则（每条记忆命中上的 `rule`）。
- live view 召回页有 **规则** 标签页（`/recalls?tab=rules`，`r_project=` 选会话所在项目）：按注入顺序
  列出每条规则，标注入或超出预算，显示已用字符 / 2400，以及未达标的记忆。召回详情把规则单独成组放在最前。

没有 `type` 的记忆不算常驻规则：手写规则时带上 `metadata: {"type": "preference"}`，importance 给 0.85 以上。

自动捕获会给写入的记忆打等级：只有对话里看得到核实过程才标 `verified`，猜测标 `asserted`（内容里也写明），
偏好和决定不打等级——它们记录的是某人说了什么、选了什么。后来证实的猜测另存一条 verified 记忆并
`supersedes` 原来那条，历史里两条都在。`--export-memory` 把 `grade` 和 `grade_why` 写进每个文件，
`--sync-memory` 读回；`--export-memory <目录> --min-grade verified` 只导出验证过的，用来分享经验而不带猜测。

## 知识图谱

同一文件内嵌 RDF：triples/quads、namespaces、N-Triples/N-Quads/Turtle/TriG/JSON-LD 导入导出和 RDF/XML 导入（`RDFFormatRDFXML`），SPARQL 1.1 和 1.2（SELECT/ASK/CONSTRUCT/DESCRIBE、FROM/FROM NAMED、更新语句和图管理、OPTIONAL/UNION/MINUS/VALUES/BIND/FILTER、函数库与 XSD 类型转换、聚合、子查询、全部 property path `^p p/q p|q p+ p* p? !(p|^q)`、`SERVICE`），RDFS 加 OWL 2 RL 的物化推理，以及 SHACL Core 和 SHACL-SPARQL 校验。

一致性用 W3C 官方测试衡量，SQLite 和 PostgreSQL 结果相同：RDF 1.2 语法测试（N-Triples、N-Quads、Turtle、TriG、RDF/XML）和 RDF 1.1 RDF/XML 全部通过；SPARQL 1.2 269/269；SPARQL 1.1 查询 329/331、更新 157/157、CSV/TSV/JSON 结果 10/10、联邦查询 10/10；SHACL Core 98/98，SHACL-SPARQL 21/22。两条 SPARQL 失败是有意的宽松处理——看起来像数字的普通字符串可以参与运算，因为通过非 SPARQL API 写入的数据常把数字存成字符串；SHACL 那一条是规范里可选的 `$shapesGraph`。每套测试都有一个代表性子集在 CI 中运行；设置 `CORTEXDB_W3C_TESTS`（w3c/rdf-tests 的检出）和 `CORTEXDB_SHACL_TESTS`（w3c/data-shapes 的 data-shapes-test-suite/tests）即可跑全量。

`SPARQLResult.WriteResults` 把结果写成 SPARQL JSON、XML、CSV 或 TSV。`SERVICE` 自己绝不联网：由 `GraphStore.SetSPARQLServiceHandler` 决定有哪些端点，`HTTPSPARQLService` 是可直接使用或包在处理器里的 SPARQL 1.1 Protocol 客户端；没有处理器时 `SERVICE` 报错，`SERVICE SILENT` 跳过。出于同样的原因 `LOAD` 会被拒绝——自己读取文档后用 `ImportRDF`。

属性图——抽取、`upsert_entities`、`upsert_relations` 写入的内容——也在其中。`FindTriples`（因此 SPARQL、推理、SHACL 都一样）会同时返回属性图蕴含的三元组，只读，位于图 `<urn:cortexdb:graph:property>`：节点 `X` 是 `cxn:X`，类型 `T` 是 `cxn:X a cxt:T`，类型为 `R` 的边是 `cxr:R`，属性 `k` 是 `cxp:k`，节点的 `name`（没有就用 `title`）是它的 `rdfs:label`。id 做精确的百分号编码（`entity:abc` → `cxn:entity%3Aabc`）。不复制数据，所以不会过期；`GraphStore.SetPropertyGraphProjection(false)` 可以关掉，对它的写入会被拒绝。

```sparql
SELECT ?who WHERE { ?x cxr:depends_on ?y . ?y rdfs:label "CortexDB" . ?x rdfs:label ?who }
```

推理用半朴素求值（每轮只 join 新增的部分），覆盖 `rdfs:subClassOf`、`rdfs:subPropertyOf`、`rdfs:domain`、`rdfs:range`、`owl:inverseOf`、`owl:SymmetricProperty`、`owl:TransitiveProperty`、`owl:equivalentClass`、`owl:equivalentProperty`、`owl:sameAs`。在投影上声明这些公理，能修正 LLM 抽取的常见问题：`cxt:host owl:equivalentClass cxt:Host` 统一类型的不同拼写，`cxr:depends_on owl:inverseOf cxr:depended_on_by` 回答反方向的问题，`owl:sameAs` 合并以两个名字存下的同一实体。超过上限（默认 32）的 `sameAs` 类只报告、不物化。

键（`owl:FunctionalProperty` / `owl:InverseFunctionalProperty` / `owl:hasKey`）和最大基数为 1 的限制会推出 `sameAs`，`owl:propertyChainAxiom` 推出关系链。限制（`owl:onProperty` 上的 `owl:someValuesFrom`、`owl:allValuesFrom`、`owl:hasValue`）、`owl:intersectionOf`、`owl:unionOf` 和 `owl:oneOf` 给个体分类，模式规则推出限制之间的子类关系。矛盾——`owl:disjointWith`、`owl:AllDisjointClasses`、`owl:propertyDisjointWith`、`owl:AllDisjointProperties`、函数型属性出现两个值、`owl:differentFrom` 或 `owl:AllDifferent` 与推出的 `sameAs` 冲突、非自反和非对称属性、否定属性断言、`owl:complementOf`、`owl:Nothing`、最大基数为 0——连同三元组一起报告，绝不靠猜来消解。没有实现的规则是：对每个词项都成立的废话（`x sameAs x`、每个类是自己和 `owl:Thing` 的子类）、只含 RDFS 前提且实例层结论 RDFS 已经推出的模式重述、改写谓词的 `sameAs`，以及数据类型规则。推理结果由变更事件流自动维护（删除再重推，异步执行；`db.WaitForInference` 可读到自己写入的后果；`WithAutoInference(false)` 关闭），SHACL-AF 的 `sh:TripleRule` 规则通过 `knowledge_graph_shacl_rules` 运行。

RDF 1.2 的三元组项（`<<( s p o )>>`、具名化、`{| |}` 注解）和 SPARQL 1.2 让"关于事实的事实"可以查询。`graph_cypher_query` 在属性图上回答只读的 openCypher / GQL 查询。除了匹配，它也能统计：在 `count`、`sum`、`avg` 之外有 `stDev`、`stDevP`、`percentileCont`、`percentileDisc`，日期可以分桶——`MATCH (n:order) RETURN date.truncate('month', date(n.created)) AS month, count(*), avg(toFloat(n.amount)) ORDER BY month` 读取 `YYYY-MM-DD` 和 RFC 3339 格式的属性，返回 ISO 字符串。行上存的时间戳是 `n.created_at`、`n.updated_at` 和 `r.created_at`。

节点属性存为 JSON，对某个属性做筛选默认要读遍所有节点，除非给它建了索引。`GraphStore.IndexNodeProperty(ctx, "run_id")` 为单个属性建表达式索引（按键手动开启，每次写入都要付出维护代价；另有 `NodePropertyIndexes`、`DropNodePropertyIndex`）。对已索引键的等值和 `IN` 筛选——`GraphFilter.Properties`，以及 Cypher 里的 `WHERE s.run_id = $run` 或 `{run_id: $run}`——会变成索引查找，Cypher 也会像对待 `id(n) = …` 一样从它出发做连接；在 SQLite 上，数值范围（`s.latency_ms > 3000`）同样走索引。节点可以不带向量：结构性节点（agent 的执行步骤、run）不必带向量写入，也不会参与向量搜索。`examples/19_execution_graph` 把这些组合成一个 agent 的执行记录。

执行图有自己的 API。`db.StartRun` 开启一次运行（一个 `AgentRun` 节点）；`BeginStep` 在执行之前把步骤写成 running，并从它所消费输出的步骤连上 `TRIGGERED` 边；`EndStep` 用输出或错误、置信度、耗时（不填则从 begin 调用开始计算）、token 和费用重写这个步骤——事后补记一步用 `RecordStep` 一次完成——`FinishRun` 结束运行。步骤的种类（`LLMCall`、`ToolCall`、`Retrieval`、`DecisionPoint`、`Validation` 或自定义）就是节点类型，所以 Cypher 可以直接写 `(l:LLMCall)-[:TRIGGERED]->(t:ToolCall)`。`SummarizeRun` 汇总一次运行（按种类和状态计数、未结束和失败的步骤、token、费用、关键路径、置信度最低的步骤），`StepLineage` 向上游找出某个输出依赖的全部步骤，或向下游找出它影响的全部步骤，`ReplayRun` 从双时态历史中读出运行在任意时刻的状态。一个运行的步骤可以启动另一个运行（`RunStart.ParentStep`，一条 `SPAWNED` 边），用于子 agent。同样的九个操作也是 MCP 工具：`execution_run_start` … `execution_run_replay`。

工作流图存储把 agent 的工作流——由推理、执行、决策、校验节点组成的 DAG——保存为可检查的状态，由运行时去推进。`SaveWorkflowDefinition` 保存前先检查整张图：必须是 DAG；用到的每个工具都已注册（`RegisterWorkflowTool`，带输入和输出 JSON Schema、api / graph_write / model 三种类型之一和副作用级别）并钉住版本；决策和校验节点连线正确；每个绑定（`input.<路径>`、`<节点>.output.<路径>`）都按它读取的输出 schema 做类型检查。`StartWorkflow` 钉住定义和它的策略；`ClaimWorkflowNodes` 按策略（`sequential`、`parallel`、`replanning`，或保存的自定义策略：顺序、并发上限、重试次数、退避、租约时长，以及失败或校验不通过时怎么办）分发就绪节点，节点的输入由绑定和声明的记忆读取（recall、expand、cypher、find）解析出来，并按节点的契约检查；`ReportWorkflowNode` 检查输出、决策选的分支或校验的结论，把重规划的 patch 作为新修订版本应用，并通过 outbox 用稳定 id 写入节点声明的记忆写操作——报告和写入之间崩溃了，再应用一次即可修复。工具调用走 `StartWorkflowToolCall` / `EndWorkflowToolCall`，按工具的 schema 检查参数和结果；`InvokeWorkflowTool` 执行 CortexDB 自己的写操作。每次领取、报告、拒绝、工具调用、记忆操作、状态变化和修订都写进只追加的记录（`ListWorkflowObservations`；SQLite 和 PostgreSQL 上都有触发器拒绝 UPDATE 和 DELETE），并镜像到执行图：实例是一次运行，节点的每次尝试是对应种类的步骤，每次工具调用和记忆操作是它下面的子步骤。同样的操作也是 MCP 工具：`workflow_tool_register` … `workflow_observations`；在 shell 里用 `cortexdb workflow list | get | log` 查看。

检索：`retrieval_mode: "ppr"` 从问题点名的实体出发做个性化 PageRank，再与第一阶段结果按排名融合；没有 embedder 时，问题点名了实体，`auto` 就会用它；有 embedder 时，`auto` 从向量命中提到的实体出发遍历，再融合两个排名。每一次已提交的写入也会追加到变更事件流（`changes_since`、`db.Changes`）。

```go
db.UpsertKnowledgeGraph(ctx, cortexdb.KnowledgeGraphUpsertRequest{Triples: triples})
res, _ := db.QueryKnowledgeGraph(ctx, cortexdb.KnowledgeGraphQueryRequest{
    Query: `SELECT ?name WHERE { <https://example.com/alice> <https://schema.org/name> ?name }`})
```

RDFS 物化推理通过 `knowledge_graph_infer_refresh` / `_summary` / `_explain` / `_explain_match` 驱动。在 property graph 一侧，`ApplyInferenceRules`（工具名 `apply_inference`）把确定性的两跳关系组合——`A works_on B` + `B part_of C` ⇒ `A contributes_to C`——物化为带来源的可查询边。

GraphRAG 实体带有 provenance：`upsert_entities` 把每个断言过该实体的文档记录进 `source_document_ids`；`delete_document_graph` 是与 ingest 对称的删除——移除文档的 chunk/document 节点、关系边，以及只被它断言过的实体（被其他文档共享的实体只解除关联、不删除），并提供 `dry_run` 模式。

## Ontology（本体）

CortexDB 在同一个文件里建模 Palantir 风格的 ontology：带强制主键的类型化 object type、每侧独立基数的 link type、用于多态检索的 interface、可组合的 object set 代数，以及通过 action type 完成的受治理写入。完整可运行示例见 [`examples/16_ontology`](../examples/16_ontology)。

```go
_, err := db.SaveOntologySchema(ctx, cortexdb.OntologySaveRequest{
    Schema: cortexdb.OntologySchema{
        SchemaID: "aviation",
        InterfaceTypes: []cortexdb.OntologyInterfaceType{{APIName: "Facility"}},
        ObjectTypes: []cortexdb.OntologyObjectType{{
            APIName:       "Airport",
            PrimaryKey:    "iataCode",     // 必填：对象的身份就来自它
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

同一时刻只有一份 schema 处于 **active**。激活的效果取决于 schema 的 `enforcement`：

- `"strict"`（默认）校验调用方的每一次写入：未声明的 object type、未声明的属性、缺失的必填值、解析不了的值都会被拒绝。它不管库自己的簿记——内置抽取器产出的实体是无类型的，属于豁免范围，所以 active ontology 不会让 `SaveKnowledge` 变得不可用。这个豁免只认类型名，因此你自己提供的抽取器同样能写进一个仅以名字为键的裸节点。在它之下写入的节点身份是 `entity:<objectType>:<primaryKey>`；没有 active schema 时仍沿用旧的按名字推导的 ID。
- `"vocabulary"` 把 schema 当作共享词表，不阻拦写入：已声明类型的拼写会被规范化、interface 在检索时照常展开，但一个说不出主键的实体——LLM 从散文抽取实体时的常态——会回落到按名字推导的 ID 而不是被拒绝，未声明的类型和 link type 直接放行。主键只能从名字取的实体（主键叫 `name` 或以 `name` 结尾、metadata 里也没给）同样沿用按名字推导的 ID，所以在已有的图上激活 vocabulary 不会移动任何节点；只有明确给出主键的写入才会落到 `entity:<type>:<key>`。抽取管线用这个模式；strict 会逼它们在"激活 schema"和"保住实体"之间二选一。

object type 的 `aliases` 是写入方对它的其他叫法（比如 `merge_request` 上的 `"aliases": ["pr", "pull request", "mr"]`）。两种 enforcement 下都一样：写入时用别名，存的是这个类型自己的名字，节点还是按名字推导的那一个；按类型或它实现的 interface 查询时，schema 声明别名之前就以别名存下的节点也能查到。别名可以带空格；它不能是另一个类型的名字、一个 interface 的名字或另一个类型的别名，否则 schema 会被拒绝。只在大小写上和类型名不同的别名可以写，名字本来就不分大小写。

主键叫 `name`（或以 `name` 结尾）时，它的值取自实体的名字。strict 模式下，这种类型的实体会写到 `entity:<type>:<name>`，而不是原来按名字推导的节点；vocabulary 模式下，除非写入方明确给出主键，否则沿用按名字推导的节点（见上文）。要在已有按名字建立的实体的图上声明 strict schema、又不让它们挪位置，主键用 `id` 之类的字段，再设 `title_property: "name"`。

`strict_actions` 与 `enforcement: "vocabulary"` 互斥——一个关闭通用写入路径，另一个承诺永不关闭。

抽取器会拿到 active schema 的 object type。会话捕获（`--capture-session`、`import_agent_memory` 的会话导入）和 graphflow 的 `LLMExtractor`（经由 `Pipeline.Run`）每次运行读一次 active schema——共享大脑上走它自己的 `ontology_list` 工具——并在提示词里列出每个已声明类型的 `api_name`、一行 `description` 和别名（"also called …"），要求模型给实体用其中一个 api name 作类型，都不合适就留空。模型返回别名或大小写不同的拼写时按声明的 api name 保存；schema 没声明的类型按无类型保存（捕获是 `entity`，graphflow 是 `graphflow_node`），不再成为一种新拼写，捕获里的 `file` 实体保留其类型。列表有上限——最多 60 个类型（其余只计数不列出），描述截到 160 字符，每个类型最多 5 个别名——免得大 schema 把对话记录或文档挤出上下文；deprecated 类型不提供。没有 active schema 或读取失败时，提示词与以前逐字节相同，读取失败也不会让捕获失败。`db.ActiveExtractorVocabulary(ctx)` / `cortexdb.ExtractorVocabularyFromSchemas` 可为你自己的抽取器生成同样的列表。

**Object type** 带 `api_name`、`display_name`、`plural_display_name`、`description`、`status`、`visibility`、`primary_key`（必填）、`title_property`、`implements` 和类型化的 `properties`。数据类型：string、integer、long、double、decimal、boolean、date、timestamp、geopoint、geoshape、vector、array、struct、marking。属性可标记 `searchable`（进 FTS5）或 `vectorized`。`shared_properties` 让一个定义写一次、在多个 object type 与 interface 里按名字复用。

**Link type** 是双向的，两侧各有自己的 `api_name` 和 `ONE`/`MANY` 基数。一对多 = 一侧 `ONE` + 一侧 `MANY`；只有 `ONE` 侧可以声明 `foreign_key_property`。

**Interface** 提供多态：对 `Facility` 做 object set 或 `find_nodes` 查询会返回所有实现它的 object type。interface 可以多继承，object type 可以实现多个 interface，继承成环在保存时就被拒绝。interface 不能与 object type 同名——名字在同一命名空间里不区分大小写地解析，`Gateway` interface 和 `Gateway` object type 会成为一次歧义查找；`SaveOntologySchema` 在保存时就拒绝这种冲突。

**Object set** 组合检索——向量检索、全文检索与图遍历在同一个表达式里是同级算子，而不是三套 API：

```go
resolved, err := db.ResolveObjectSetObjects(ctx, cortexdb.ObjectSetResolveRequest{
    ObjectSet: cortexdb.ObjectSet{
        Kind:     cortexdb.ObjectSetIntersect,
        Operands: []cortexdb.ObjectSet{largeFacilities, airportsNearLondon},
    },
})
```

九种 kind：`base`、`interface_base`、`static`、`reference`（schema 上保存的具名集合）、`filter`、`search_around`、`union`、`intersect`、`subtract`。过滤谓词：`eq`、`lt`、`lte`、`gt`、`gte`、`in`、`is_null`、`contains`、`starts_with`、`contains_all_terms`、`contains_any_term`、`nearest_neighbors`，以及 `and`/`or`/`not`。`search_around` 最多串联 3 跳，与 Foundry 的限制一致。

**Action type** 是受治理、可审计的写入：类型化参数、编辑规则（`create_object`、`modify_object`、`create_or_modify_object`、`delete_object`、`create_link`、`delete_link`）和提交条件。`validate_only` 只校验参数和提交条件、不写入；`return_edits` 返回本次产生的图编辑——两者互斥。校验从不读图，所以它不会报主键冲突。每次成功执行都会写审计记录。schema 上设 `strict_actions: true` 会关掉通用 upsert 工具，让 action 成为唯一写入路径。

**类型化工具** 把 schema 变成 agent 可调用的界面——每个 action type 一个工具，可选每个 object type 一个列表工具，参数是真正的 JSON Schema 类型而不是一团自由文本：

```go
tools, err := db.GenerateOntologyTools(ctx, cortexdb.OntologyToolGenOptions{IncludeObjectTypes: true})
```

结果有数量上限（默认 32），并且**刻意不**注册进 `NewMCPServer`。OSDK 1.x 的生成代码随 ontology 线性膨胀；在这里同样的膨胀会落到 agent 每一次请求的 context window 上，所以是否暴露由调用方显式决定。

**Schema diff** 在应用新版本之前回答"它会让哪些已有数据失效"：

```go
diff, err := db.DiffOntologySchema(ctx, cortexdb.OntologyDiffRequest{SchemaID: "aviation", Candidate: candidate})
```

破坏性变更：删除 object type 或 link type、删除属性、属性数据类型改变、属性由可选变必填、新增必填属性、主键变更、link 一侧改指向、基数由 `MANY` 收紧为 `ONE`。非破坏性的新增与放宽也会被报告，并标记为安全。两侧都会先展开 shared property，所以改共享属性的类型是可见的。

工具：`ontology_save`、`ontology_get`、`ontology_list`、`ontology_delete`、`ontology_diff`、`ontology_history`、`ontology_draft`、`ontology_action_list`、`ontology_action_apply`、`object_set_resolve`。

### 当前限制

- **`vectorized` 需要 embedder 才有意义。** 配置了 embedder 时，类型声明了 vectorized 属性的对象，其节点向量就是这段文本的 embedding，`nearest_neighbors` 按语义作答。没有 embedder 时节点仍是词法哈希向量，用**文本**查询做 `nearest_neighbors` 就是在两个向量空间之间比较——这种情况要么显式传查询 `vector`，要么配置 embedder。
- **属性只能通过删除对象来移除。** upsert 只更新它点名的属性，其余保持不变——这正是"一篇只是提到某对象的文档不会把它抹掉"的原因——所以省略一个属性并不会清空它。要清就用 `delete_entities` 再写一次。ontology 改版后不再声明的属性，在输入侧会被拒绝，但改版之前写下的行上仍然留着。
- **`modify_object` 不会改写节点的显示标题。** 通过 modify 规则改 title 属性只更新属性本身，存储的标题不变，所以按名字解析端点仍会命中改名前的名字。
- **刻意不建模：** Foundry 的 function runtime、branch/proposal、动态行级安全、backing datasource。那些需要的是 CortexDB 无意成为的那种平台。

## 历史 —— 每个版本，以及现在生效的是哪一个

事实变了，旧的不会被悄悄覆盖。每一层都留下被替换的版本，读取时可以问：有哪些版本、某个时刻是什么样、现在生效的这个版本为什么是它。整个过程不调用模型。

**实体和关系。** 节点和边是双时态的：`valid_from` / `valid_to` 是事实在现实中成立的时间，`recorded_at` / `retracted_at` 是大脑记下它和不再认它的时间。一个版本结束后会移进 `graph_node_history` / `graph_edge_history`，附上 `reason`（`superseded`、`retracted`、`merged`、`document_deleted`、`orphaned`、`pruned`）、`superseded_by` 和 `producer`。`graph_snapshot` 读某个时刻的图，`graph_diff` 比较两个时刻。

`graph_history`（`db.GraphHistory`）是一个实体的日志，最旧的版本在前。输入是 `entity`（节点 id，或名字，精确匹配或规范化后匹配），可选 `relation`、`from` / `to` 时间窗、`as_of`、`limit`（每页多少条线）、`max_versions`（每条线最多读多少个版本，保留最新的）和 `cursor`。结果把该实体两个方向上的边按主语、谓词和方向归成**线**：“Leo lives_in Beijing”之后又写了“Leo lives_in Chengdu”，是两个边 id，但在这里是一条线上的两个版本。每个版本带有效区间、`recorded_at` / `retracted_at`、`status`（`current`、`superseded`、`retracted`、`merged`、`ended`）、`reason`、`superseded_by`、`producer`、决定它结束的 schema id 和版本，以及出处（文档、分块、规则、来源）。一页是若干条线，`next_cursor` 接着往下读。

处于生效状态的版本（当前，或 `as_of` 那一刻）带一个 `in_effect`，说明它为什么是有效的那个：

| `kind` | 含义 |
| --- | --- |
| `only_version` | 没有断言过别的值 |
| `replaced` | 它接替了更早的值，并说明依据的规则：schema vN 里的单值 link、某个 producer 明确的 supersede、撤回 |
| `revised` | 同一条边被原地改写，来自一次更正或一次文档重新摄入 |
| `merge_survivor` | 它所属的实体合并了另一个实体 |
| `several_in_effect` | 这个 link 上有多个值同时有效；结果列出这些值，并说明 schema 对此的态度（`multi_valued`、`no_opinion` 或 `single_valued_unenforced`），不会指定谁赢 |

**写入时的取代。** 当生效的 ontology 把某个 link 的一侧定为 `ONE`，`upsert_relations` 和 graphflow 会在写入新值的同一个事务里关闭旧值（`reason: superseded`，`superseded_by` 指向新边，被关闭的行上记下 schema id 和版本）。schema 对某个 link 没有说法时，什么都不关闭。从文档里抽取出来的关系在写入时不会被取代：两个值都保持有效，`graph_history` 把它们报告为 `several_in_effect`，并注明 `single_valued_unenforced` 或 `no_opinion`。`verify_claims` 和 `graph_health` 也会标出这类成对的值。

**三元组。** `kg_triples` 只放当前有效的三元组。删除、SPARQL Update 或推理刷新去掉一个三元组时，它会在同一个事务里移进 `kg_triples_history`，记下时间、原因和执行者。推导出来的三元组也保留，连同规则和支持，所以回看过去得到的是当时的大脑说过的话。`knowledge_graph_query`（SPARQL）、`knowledge_graph_find`、`expand_graph` 和 `graph_cypher_query` 都有可选的 `as_of`（RFC 3339）：在 T 时刻删掉的三元组，在 T 之前的时刻能查到，从 T 起查不到。SPARQL Update 以及任何写操作带 `as_of` 都会被拒绝。`knowledge_graph_history` 列出某个 `subject`（必填）的三元组的各个版本，最旧的在前，可用 `predicate`、`object`、`inferred`、`from`、`to` 收窄，用 `limit` 和 `cursor` 翻页。在 Go 里用 `cortexdb.AsOf(ctx, t)` 把时刻放到 context 上。格式不对的 `as_of` 在所有工具上都是错误，不会当成“现在”。`vacuum_graph` 是唯一会销毁历史的调用，它也会清理三元组的历史（`PurgeReport.Triples`）。

**Ontology 版本。** 每次保存 schema 都会往 `ontology_schema_versions` 追加一行（完整定义、`saved_at`、保存者，以及与上一版相比改了什么的摘要）；`ontology_activations` 记录某个 schema 的某个版本作为生效校验器的区间，以及是谁切换的。保存不会破坏更早的版本，删除 schema 后它的版本仍然保留。要回滚，就把旧定义再保存一次：这会追加一个内容与旧版相同的新版本。`ontology_history` 列出各版本（默认最新在前，`oldest_first` 反过来；可用 `limit`、`offset`），带变更摘要、生效标记和生效区间。`ontology_get` 接受 `version` 或 `as_of`（当时生效的 schema）。`ontology_diff` 接受 `from_version` 和 `to_version`，用来比较两个已保存的版本，而不是候选和当前版本。`ontology_action_audit` 的记录带有动作执行时的 schema id 和版本。

**事实记得自己是按哪个 schema 判断的。** 由 ontology 决定的关闭，会把 schema id 和版本记在历史行上，`in_effect` 引用的就是那个版本。之后 schema 再改，这条解释也不会被改写。

**实时视图。** 在图页面选中一个节点，点 History：出现一条竖向时间线，每个关系和方向一条轨道，每个版本像一次提交，显示有效区间、状态、被谁取代、出处，生效的版本还用文字写出 `in_effect` 的原因；“several values in effect”（多个值同时有效）会明确标出。图页面的 As of 输入框可以把整个页面固定在某个时刻（顶部横幅写明正在看过去，Now 回到现在），查找和展开也按这个时刻读。ontology 页面有一个 Versions 标签页（`/ontology?tab=versions`）：一个 schema 的各版本，带 saved_at、saved_by、变更摘要和生效区间，任选两个版本可以看差异。页面通过 `/api/history`（`entity`、`relation`、`as_of`、`from`、`to`、`limit`、`max_versions`、`cursor`）、`/api/find` 和 `/api/expand`（`as_of`）、`/api/ontology/history`（`schema`、`limit`、`offset`、`oldest_first`）以及 `/api/ontology/diff`（`schema`、`from`、`to`）读取。这些接口都只读，格式不对的时刻返回 400。

**gRPC 和 REST。** 历史工具是普通工具，和其他工具一样走 `ToolsService.CallTool`。只读 key 可以调用 `graph_history`、`knowledge_graph_history` 和 `ontology_history`；带 `as_of` 的写操作会被拒绝。限定在某个 collection 或 user 的 key 三个都不能用，因为历史表没有任何 scope 字段可以限定。

**限制。**

- 从文档抽取的关系保留两个值（见上），只有 `upsert_relations` 和 graphflow 会取代。
- 在本次发布之前写入的三元组没有 `recorded_at`，读起来是“从最初就在”。在此之前保存的 ontology schema 只有一个版本，没有变更摘要，也没有保存者。
- 推导出来的三元组在某个时刻是否存在是精确的；显示的规则和支持是最新的那一份。
- 对部分绑定的 RDF 1.2 triple term 模式（`<<( ?s :p ?o )>>`）做 as-of 读取，会漏掉当前没有任何三元组使用的 triple term。
- 图页面固定时刻后，查找按名字现在的样子匹配，再保留那个时刻已经存在的节点，所以当时叫另一个名字的节点用旧名字找不到。`/api/graph` 对格式不对的 `as_of` 返回 200，内容里写明固定失败，页面继续显示现在；其他历史接口返回 400。
- 服务器没有配置 key 时，`saved_by` 和 `activated_by` 是空的。
- 这些视图需要大脑带有这些工具；连到较旧的共享大脑时，历史面板会显示它返回的错误。

## Tools、MCP 与插件

```go
tools := db.GraphRAGTools()                             // 进程内 tool calling
server := db.NewMCPServer(cortexdb.MCPServerOptions{})  // MCP server
```

工具分组（100+ 个工具，进程内与 MCP 同名）：GraphRAG（`ingest_document`、`search_text`、`build_context`、`expand_graph`、`search_paths`、`find_nodes`、`delete_document_graph`）、统一检索（`cortex_query`）、knowledge/memory（`knowledge_save`、`memory_search` …）、KnowledgeMemory（`knowledge_memory_recall`、`_reflect`、`_consolidate`、`extract_conversation`）、KG（`knowledge_graph_query`、`_shacl_validate`、`apply_inference`）、ontology（`ontology_save`、`ontology_history`、`ontology_action_apply`、`object_set_resolve`）、历史（`graph_history`、`knowledge_graph_history`）、媒体（`ingest_media`、`search_media`）、导入的表（`imported_tables_list`、`_describe`、`_query`）、维护（`vector_dimension_repair`、`sweep_expired`）。`cortexdb-mcp-stdio` 这个二进制额外提供 `render_graph_html`（交互式知识图谱视图）、`serve_graph_3d`、`side_graph_*`、`import_agent_memory`、导入工具（`importflow_plan`、`importflow_run`、`importflow_ddl_plan`、`importflow_ddl_plan_ai`；共享大脑模式下由 `cortexdb-grpc` 提供），本地模式下还有 `global_search` / `build_community_hierarchy`；`db.NewMCPServer` 只提供 facade 自己的工具。`memoryflow`/`graphflow`/`importflow`/`connector` 各自也暴露自己的 toolbox。

### 按意思搜索，不需要外部服务

没有 embedding 模型时，大脑靠词和图来搜索。CortexDB 内置了两个模型，直接在自己的进程里运行：不需要 API key，不需要 Python，不需要别的服务，数据也不离开本机。

```bash
cortexdb model list
cortexdb model use multilingual   # 或者 english
```

| 名字 | 模型 | 下载大小 | 适合 |
| --- | --- | --- | --- |
| `multilingual` | `granite-embedding-107m-multilingual`（Apache-2.0） | 219 MB | 中文，或者内容不止一种语言。支持 12 种：阿拉伯语、中文、捷克语、荷兰语、英语、法语、德语、意大利语、日语、韩语、葡萄牙语、西班牙语 |
| `english` | `bge-small-en-v1.5`（MIT） | 133 MB | 内容全是英文 |

前十条结果里有正确段落的比例：

| | 只按词 | `multilingual` | `english` |
| --- | --- | --- | --- |
| 英文对话（LoCoMo，1,536 个问题） | 62.5% | 70.2% | 71.9% |
| 中文段落（MIRACL，200 个问题） | 70.0% | 96.5% | 62.0% |

内容不是英文时，`english` 模型的效果比只按词搜索还差。拿不准就用 `multilingual`。

`model use` 会按需下载并校验模型，为大脑里已有的内容生成向量，再把所用模型记进大脑。完成之前大脑照常工作，中途中断则什么都不会改变。之后每个打开这个大脑的程序都用这个模型，不管 `CORTEXDB_EMBED_*` 怎么设，因为两个模型的向量不能互相比较。正在运行的 agent 会话和服务需要重启；重启前它们只按词搜索，并且拒绝保存 knowledge。

- `cortexdb model use none` 回到只按词搜索。`cortexdb model use env` 用环境变量配置的 embedder 重新生成向量。
- `--dry-run` 只显示要处理多少内容。`cortexdb model install NAME --from DIR` 从文件夹安装，给不能上网的机器用。
- 模型放在 `~/.cortexdb/models`（`CORTEXDB_MODELS_DIR`）。机器上有大脑但没有它的模型时，按词搜索，`cortexdb doctor` 会说明该装哪个模型。
- 共享大脑要在服务所在的机器上运行这个命令，然后重启 `cortexdb-grpc`。容器里：`docker exec CONTAINER cortexdb model use multilingual`，再重启容器。
- 生成向量默认用一半的处理器，`CORTEXDB_EMBED_THREADS` 可以改。

在 Go 里，`localembed.Find("multilingual")` 取得模型，`Install` 和 `Open` 准备好它，`db.SwitchEmbedder` 把大脑换到这个模型。打开大脑时加上 `WithEmbedderResolver`，它就会使用自己记录的模型。

### 代码已经改过的记忆

关于 git 仓库里文件的记忆，会记下保存时这些文件的内容：每个文件一个短哈希，以及当时的 commit。
`memory_save` 和 `memory_update` 把文件写成 entity 时会这样做，会话捕获的记忆也会。以后在同一个仓库里
召回这条记忆时，如果文件已经不同，自动召回会说明，并给出查看差异的命令：

```
(CODE CHANGED since this was saved: pkg/store.go. Check it: git diff 1a2b3c4d5e6f -- pkg/store.go)
```

记忆仍会显示，因为文件变了不等于记忆错了。agent 读文件时得到的该文件记忆列表也有同样的标记。
更早版本保存的记忆不会检查。

### agent 看到哪些工具

`cortexdb serve` 默认只列出 17 个日常工具（召回、记忆和知识的读写、图查询、常驻规则、反馈），外加三个能找到其余工具的入口，这样会话开头就不用先装进约 45,000 token 的工具定义：

- `find_tools` 搜索全部工具：`query` 用几个词说想做什么，`names` 按名字取说明；都不给就列出所有工具的名字。
- `call_read_tool` 按名字运行一个工具，会改动数据的一律拒绝。
- `call_write_tool` 运行其余的。

工具一个都没有删。没列出来的工具，只要宿主允许，仍可直接用原名调用；`cortexdb tool` 也能用到全部。不管从哪条路进来，key 的权限都按实际运行的工具检查。用 `CORTEXDB_TOOLS` 或 `cortexdb serve --tools` 选择列表：`core`（默认）、`all`（全部列出），或名字与通配，例如 `core,workflow_*,ontology_get`。自己程序里的 `db.NewMCPServer` 仍列出全部。

### 命令行

`cortexdb` 是命令行工具：`go install github.com/liliang-cn/cortexdb/v2/cmd/cortexdb@latest`，或者下载 release 里的 `cortexdb-<os>-<arch>`。每个 MCP 工具都能在 shell 里调用，走的就是 `cortexdb serve` 跑的那个 server，所以工具列表、schema，以及共享大脑上 key 的拒绝规则，都和 agent 拿到的一样：

```bash
cortexdb tool list [--read-only]                 # 名字、作用（read-only、idempotent、writes、destructive）、简介
cortexdb tool describe memory_save               # 描述和参数
cortexdb tool call knowledge_search --arg query="deploy key" --arg top_k=5
cortexdb tool call memory_save --json '{"memory_id":"m1","content":"…"}' --yes
cortexdb search 部署 key 是怎么定的                # knowledge_memory_recall，每条命中一行；没有命中时列出最接近的几条
cortexdb remember "部署 key 每周轮换"              # 用新 id 调 memory_save，输出 Saved <id>
cortexdb get m1 m2                                # memory_get
cortexdb workflow get <实例>                                 # 工作流实例的每个节点、状态和等待原因
cortexdb workflow log <实例> [--node N]                      # 实例的只追加记录
```

`--arg key=value` 按工具的 schema 定类型（字符串还是字符串；数字、布尔、JSON 对象会解析；数组每个 `--arg` 加一个元素，或者直接给 JSON 数组），并且覆盖 `--json` 里的同名参数（`--json -` 从 stdin 读）。destructive 的工具要 `--yes`，或者在终端里回答 yes；没有终端就直接拒绝，脚本不会误删。

`cortexdb-mcp-stdio` 的各个模式都成了子命令：`cortexdb doctor`（给人看的文本；`--format json` 或 `--doctor` 输出 JSON）、`graph html|3d|export-neo4j|update|cleanup|resolve-entities`、`memory html|export|sync|usage|reembed`、`model list|use|install|remove`、`import agent-memory|code-graph|learning-graph`、`learn path|next|mastered`、`multi-hop`、`global-search`、`facts-as-of`、`recall-eval`、`sweep-expired`，agent 的 hook 在 `hook` 下面。`cortexdb-mcp-stdio --<模式>` 照旧能用，不带参数的 `cortexdb-mcp-stdio` 仍然是 MCP server（即 `cortexdb serve`）。

`cortexdb graph clear-chunk-vectors [--dry-run]` 用于 v2.192.0 及更早版本写入的大脑：那时每个 chunk 的向量存了两份，一份在 embedding 行（搜索读的就是它），一份在图节点上。只有 embedding 行里有向量时，它才清除图节点上的那份。在存放数据库的机器上运行，之后执行 `VACUUM`（PostgreSQL 用 `VACUUM FULL`）来缩小数据库。

所有命令都接受 `--db PATH`、`--remote HOST:PORT`、`--remote-token-file PATH`（token 不放在参数里）、`--format text|json` 和 `--quiet`；参数优先于对应的环境变量。`--format json` 只输出一个 JSON 值：工具的结构化结果，或者它返回的 JSON 文本，否则是 `{"text": …}`。每个命令都有 `-h`/`--help`；命令或参数打错了会以退出码 2 退出并给出建议，不会去启动 server。退出码：0 成功，1 失败，2 命令行有误。

补全：`source <(cortexdb completion bash)`、`source <(cortexdb completion zsh)`（在 `compinit` 之后），或 `cortexdb completion fish | source`。会补全命令、参数、工具名，以及 `--arg` 后面的工具参数名。

### 实时视图

`serve_graph_3d` 在大脑之上提供一个网页应用；在 shell 里用
`cortexdb-mcp-stdio --graph-3d`，或在自己的程序里用 `liveview.New`，效果相同。
默认浅色主题，可切换深色，手机和桌面都能用。所有页面统一说英文或中文：先看链接里的
`?lang=`，再看顶栏语言按钮的选择（在该浏览器里记住），最后看浏览器自己的语言。

视图默认只监听 127.0.0.1，谁能连上就给谁看。要放到这台机器之外、挂在反向代理后面，就给它
一个地址和访问令牌：`cortexdb-mcp-stdio --graph-3d --no-open --listen host:port`，令牌放在
`CORTEXDB_VIEW_TOKEN` 或 `--token-file path` 里（Go 里用 `liveview.StartAt` 加
`liveview.WithAccessToken`）。非回环地址没有令牌就拒绝启动。浏览器看到的是一个登录表单，
令牌放在请求体里提交、从不进 URL，换成一年有效的 HttpOnly cookie；脚本发
`Authorization: Bearer <token>`。换令牌会让所有浏览器重新登录。

- **Graph**：3D 图谱。关系带方向、按谓词着色；`co_occurs` 只说明两个名字一起出现过，
  显示为灰色且默认隐藏。查找、提问、Cypher 和展开都面向整个库。带 `?focus=<id>` 的链接
  打开时选中该节点，并把它放在面板没有遮住的那块屏幕正中。
- **Changes**：每一条被新增、取代、撤回或合并的事实，最新的在前，用文字写出来
  （"Leo lives_in Chengdu, replaced Beijing"），并标出决定取代的 schema。可按类型、操作、
  写入者和实体筛选；新变化提交后即时出现。
- **Entity**（`/entity?id=<id>`）：一个实体的关系，按谓词分组，分进和出两侧。每个当前值
  写明它为什么生效，下面列出它取代的旧版本，最后是它最近的变化。
- **Activity**：大脑处理的工具调用，每次读了什么、写了什么、连了什么。只有由 MCP server
  提供视图时才有，因为只有它能看到调用。

- **Recalls**（`/recalls`）：召回日志，见下文"可观测性"一节。新的召回记下来就出现在列表里。
- **Library**（Graph 页面的一个视图，`/?view=library`；旧的 `/library` 链接会跳转过去）：同一张图画成阅览室。记忆是它所属项目书架上的一本书，实体是一张
  索引卡，书在阅读台上打开。
- **Ontology**（`/ontology`）：把当前生效的 schema 按接口分成一条条泳道画出来，再对照记录
  实际带的类型；以某个类型的别名存下的节点算作那个类型，没有被声明的类型列在模型之外。存储自己写的种类（`memory`、`document`、`chunk`；`mentions`、`has_chunk`、`next`、`co_occurs`）单独列一行，不算作模式漏掉的，除非模式自己声明了其中某个。`?draft=1` 改画一份从库里已有词汇推出来的
  schema 草稿供审阅，页面上不会保存它。有 schema 保存时页面会自己重读。
- **Versions**（Ontology 页面的第二个标签页，`/ontology?tab=versions`）：一个 schema 保存过的各个版本；任选两个比较，这一对版本
  会写进链接（`&v_schema=&v_from=&v_to=`）。旧的 `/ontology-history` 链接会跳转到这里。
- **Analysis**（`/analysis`）：用数字看大脑。概览画出写入的记忆（按作用域）、新增的文档、召回次数
  和其中没有结果的次数、召回延迟（中位数和 p95）、变更日志里各类写入，以及图谱按类型的节点和边，
  范围可选 7、30、90 天或全部。每张图走的都是其他页面已经在用的读取途径；数据源没开（比如大脑
  没开召回日志）或者只能回溯到某一天时，图上会直接说明。探索用来拼一个 `aggregate_metadata`
  问题：对某个元数据字段计数、求和、取平均值、中位数、p95、最小值或最大值，按字段分组、按时间
  分桶，或两者都要，范围是文档或分块；结果同时画成图和表格，表格可以复制或下载为 CSV。整个问题
  都写在链接里。它读的是知识库；记忆在另一张表里，数量在概览中。
- **Stats**（`/stats`）：大脑装了什么、开着它要花多少。通过 `/api/stats/stream`（Server-Sent Events）实时推送，
  每 2 秒一份 `brain_stats` 读数；所有打开的页面共用一个读取者，没有页面打开时不读（`/api/stats` 返回单次读数）。内容：
  每个存储的行数、SQLite 文件和预写日志（页数、空闲页）或 PostgreSQL 数据库大小、向量索引，以及持有
  存储的进程的内存（存活堆、运行时从系统拿到的内存、栈、协程、GC），存活堆和运行时内存按页面打开以来的
  读数画成曲线。共享大脑时这个进程是服务器。

Recalls、Library、Analysis 和 Stats 支持中文和英文，按 `?lang=`，否则按浏览器语言。这六个页面在
第一次打开时才加载。

应用由一条 Server-Sent Events 流 `/api/stream` 驱动。连接后先发 `snapshot`，带着拍快照时
变更日志的游标；之后发 `delta`（图变了）、`activity` 和 `change` 事件，`change` 用自己的
seq 作 SSE 事件 id。浏览器重连时带上 `Last-Event-ID`（脚本可以传 `?after=<seq>`），服务端
从变更日志里补发这之后的变化，每条一次，然后转为实时；服务端重启也不会丢。日志补不上时先发
`reset` 说明原因，再发一份新快照：`pruned`（游标早于保留期）、`behind`（一次补发不完）、
`ahead`（游标来自更新的大脑）或 `unavailable`。用 `as_of` 固定在某个时刻的流不接收实时事件。

页面读的是 `/api/changes`（最新在前；`before` 往前翻页，`kind`、`op`、`producer`、`entity`
筛选，都可重复）和 `/api/entity?id=`，都只读。底下是 `changes_since` 的 `before`（从某个 seq
往回读）和 `explain`（补上 `superseded_by`、`replaces`、schema id 和版本，以及事件涉及节点的
名字），任何客户端都能调用同一个工具。

要在别的程序里提供这个视图，把它的 handler 挂在一个前缀下：

```go
sv, _ := liveview.New(ctx, src, 2*time.Second, false)
mux.Handle("/graph/", http.StripPrefix("/graph", sv.Handler()))
```

服务端会把应用的 `<base>` 改写成这个前缀，静态资源、API 和事件流都在 `/graph/` 下解析。

宿主不需要全部页面时，可以去掉其中一些：

```go
sv, _ := liveview.New(ctx, src, 2*time.Second, false,
	liveview.WithoutPages(liveview.PageRecalls, liveview.PageLibrary, liveview.PageOntology, liveview.PageVersions))
```

去掉的页面不出现在导航、命令面板和路由里，其他页面也不会再链接到它，访问它的路径返回 404。
只有它读的 API 也一起返回 404：去掉 Recalls 时是 `/api/recalls*`（图谱的"按召回着色"和召回回放
也一起去掉），去掉 Library 时是 `/api/library*`，去掉 Versions 时是 `/api/ontology/history` 和
`/api/ontology/diff`，Ontology 和 Versions 都去掉时才去掉 `/api/ontology`，去掉 Analysis 时是
`/api/analysis/*`，去掉 Stats 时是 `/api/stats` 和 `/api/stats/stream`。去掉 Changes 时
`/api/changes` 保留，因为图谱的检查面板和实体页要读它。可以去掉的页面是 `PageChanges`、
`PageActivity`、`PageRecalls`、`PageLibrary`、`PageOntology`、`PageVersions`、`PageAnalysis` 和 `PageStats`；图谱和实体页
不能去掉，传其他名字时 `New` 会报错。去掉 `PageLibrary` 后，Graph 页面不再有 Library 切换。`Start` 接受同样的选项。

前端源码在 `pkg/liveview/ui`，构建结果提交在 `pkg/liveview/dist` 并嵌入二进制，所以
`go install` 不需要 Node。

### 凭据不入库

`memory_save`、`memory_update`、`knowledge_save`、`knowledge_update` 和 `ingest_document` 会把要存的文本里的凭据换成 `[REDACTED]`：各家的 key（`sk-…`、`ghp_…`、`AKIA…`、`glpat-…` 等）、私钥块、Bearer 头。保存和更新的返回里用 `redacted_secrets` 报告换掉了几处。记忆会被召回进提示词，在共享大脑上还会被所有连着的 agent 读到，所以贴进一条记忆的 key 等于发给了所有 agent。只匹配凭据签发时的固定形状；commit 哈希、UUID、`max_tokens: 100000` 不会被动。确实要存凭据的库用 `cortexdb.WithoutCredentialRedaction()` 打开。此前已经存进去的内容不会被改写。

### 过期与清理

`ingest_document`、`knowledge_save`、`knowledge_update` 接受 `expires_at`（RFC 3339 时间）。过了这个时间，文档不再出现在任何搜索、分块工具、图遍历和统计里，但仍可按 id 读到（`knowledge_get`）。不传这个字段会保留原来的过期时间，所以从源头重新同步不会解除保留期限；传空值则去掉过期时间。引擎把它存在自己的 metadata 键 `_expires_at` 下；名为 `expires_at` 的 metadata 键属于调用方，引擎从不读取。

记忆仍然靠 `ttl_seconds` 过期。过期的行以前没人删：现在 `sweep_expired`（工具）、`DB.SweepExpired`（库）和 `cortexdb-mcp-stdio --sweep-expired [--dry-run] [--json]` 会删掉所有过期文档（记录、分块、图节点）和过期记忆，每一条在删除前再检查一次，列出之后又续期的会保留。设置了 `CORTEXDB_REMOTE` 时，命令通过工具清理共享大脑。`sweep_expired` 是写工具，任何读写 key 都能执行。

升级前用过 `_expires_at` 或 `_review_status` 这两个 metadata 键的库，第一次真正清理前先跑一次 `--dry-run`，确认要删的是哪些。

### 审核状态与审核门禁

`ingest_document`、`knowledge_save`、`knowledge_update`、`memory_save`、`memory_update`（以及使用 `memory_save` 请求的 `knowledge_memory_remember`）接受 `review_status`（`proposed`、`accepted`、`rejected`），批准或拒绝时可带 `reviewed_by` 和 `reviewed_at`。服务端启用 key 时，审核人就是调用方的 key，`reviewed_by` 写成别人会被拒绝；提议（proposed）不带这两个字段。没有给出审核决定的写入保留原来的决定。引擎把它存在自己的键 `_review_status`、`_reviewed_by`、`_reviewed_at` 下，只放在记录上；名为 `review_status` 的 metadata 键属于调用方，引擎从不读取。

服务端（或 `cortexdb-mcp-stdio`）设置 `CORTEXDB_REVIEW_GATE=1` 时，待审和被拒的文档、记忆不进任何搜索和召回、分块工具、统计，也不出现在从某个节点出发的图遍历里（`knowledge_memory_neighbors`、`knowledge_memory_expand_entity_context`、`expand_graph`、`get_nodes`、`search_paths`、`knowledge_memory_shortest_path`）。按原样读图的工具（`find_nodes`、`disambiguate_mentions`、`predict_graph_edges`、`rank_graph_nodes`、`graph_list_all`、`graph_cypher_query`）仍会返回，就像过期行在清理前仍会返回一样。不开门禁时只记录决定、不隐藏任何东西。门禁是整理用的过滤，不是权限控制：`knowledge_get` 和 `memory_get` 仍能按 id 读到被隐藏的行，任何写入方都能直接存为 `accepted`，`plan.filters.review_status` 也能让任何读取方列出某种状态的文档（记忆忽略这个过滤）。整理者用按 `_review_status` 过滤的 `aggregate_metadata` 列出待审内容，它读的是记录上的决定。在计划和统计里按 `accepted` 过滤时，也包括没有状态的文档。开门禁时，待审或被拒的记忆不会被提升为知识，对话摘要也不会包含它。引擎自己做的其他写入（整合、对话提取、导入）不带状态。

### 图片、音频和视频

`ingest_media` 接收图片、录音或视频。把文件作为 `data`（base64；默认上限 32 MiB，
`CORTEXDB_MEDIA_MAX_BYTES`）发过来，大脑会派生它的文字：图片由描述模型写说明并读出
图中文字（`CORTEXDB_MEDIA_VISION_URL` / `_MODEL`，Ollama 视觉模型），录音被转写成带
时间的片段（`CORTEXDB_MEDIA_TRANSCRIBE_URL` / `_MODEL`，任何 OpenAI 兼容接口，
whisper.cpp 的 `whisper-server` 也行），视频两样都有：转写稿，加上用 `ffmpeg` 每隔
`CORTEXDB_MEDIA_FRAME_INTERVAL` 秒取一帧写的说明，排在同一条时间线上，同一个画面
持续多帧只描述一次。也可以自己派生文字（能看图的 agent 自己就能写说明），带上文件的
`sha256` 发 `caption`、`text` 或 `segments`，不发字节。经 gRPC 和 REST 一次调用上限
4 MiB，所以共享大脑上的大文件走这条路。

派生出的文字切成分块（录音的一个分块最多 30 秒），走所有文档都走的路径：没有嵌入模型
时靠词和图谱找到，有嵌入模型时还能按语义找到。实体抽取跟 `knowledge_save` 一样，所以点名某个实体的 `graph` 或 `ppr` 检索能找到提到它的那个时间点；重新导入会重建这部分图谱。命中带 `media`：`media_type`、
`duration_ms`，以及命中分块的 `spans`，客户端可以直接打开文件跳到那个时间点；分块
记录上也有 `_start_ms`/`_end_ms`。文档记下 `_media_type`、`_media_size`、
`_media_duration_ms` 和派生它的模型（`_media_derived_by`），它的 `_content_sha256`
是文件的哈希：同一个文件用同样的模型再导入一次，不调用任何模型、什么也不写；换了新模型
会重新派生，只替换它自己的分块；`dedupe` 拒绝集合里已有的文件，`if_sha256` 比较的是
文件哈希。字节不入库，`source_url` 说明文件在哪。`examples/20_media` 用本地模型把一个
文件夹里的照片、录音和视频跑一遍。

配上媒体嵌入模型（`WithMediaEmbedder`；`CORTEXDB_MEDIA_EMBED_URL` / `_MODEL`，
infinity 等带 `modality` 的 `/embeddings` 接口后面的 CLIP、SigLIP 或 CLAP 模型）后，
图片、视频的每个取样帧，以及模型能处理声音时的录音，还会被嵌入到这个模型自己的向量空间，
没有任何说明文字描述的照片也能按画面内容被找到。这些向量不进文本索引：它们存在
`media_vectors` 里，每个模型和维度一个空间（`_media_embedded_by`），跟分块在同一个事务里
写入，随文档一起删除；分块本身跟没有它时完全一样。文字检索也把问题嵌入这个空间，把找到的
加进结果：文字检索已经找到的分块保持原来的顺序（其中的媒体命中只多一个 `media_score`），
只靠媒体向量找到的分块按自己的名次插进来。媒体命中要达到最低余弦（`0.2`，
`CORTEXDB_MEDIA_EMBED_MIN_SCORE`；CLIP 文字对图片的分数一般在 0.2 到 0.35），并且不低于
最佳媒体命中的 85%，所以没有图片相符的问题一张也找不到。明确要求的关键词检索
（`retrieval_mode: lexical`）保持不变；没有媒体的大脑回答跟以前一样。`search_media` 只查
这个空间，可以用 `query` 文字，也可以把图片作为 `data`，找出看起来像它的图片和视频帧。
没变的文件不会被再嵌入一次；换了模型会重新嵌入并替换它的向量。检索是精确扫描，适合一个
媒体库，不适合上百万张图片。

### 导入的表 —— 用 SQL 分析导入的数据

导入会把每一行变成可检索的文字和可遍历的事实，但这两样都回答不了"各地区每月的平均订单金额"：
那是对所有行做 `GROUP BY`，而检索只返回最相似的几条。所以 `importflow` 还可以把表原样保留成表。
在方案里按表声明，或者一次性对所有表声明：

```go
plan := importflow.MappingPlan{Tables: map[string]importflow.TablePlan{
    "orders": {RAG: &importflow.RAGPlan{ContentTmpl: "{note}"}, Table: &importflow.TableStorePlan{}},
}}
// 或：plan = importflow.KeepTables(plan, schemas)        方案没有跳过的每一张表
// 或：Plan / AutoImport 时用 importflow.Goal{BuildTables: true}；importflow_run 传 "keep_tables": true
rep, _ := importflow.New(db).Run(ctx, src, plan)           // rep.TablesStored、rep.TableRowsStored

res, _ := db.QueryImportedTables(ctx, cortexdb.ImportedTableQueryRequest{SQL: `
    SELECT region, strftime('%Y-%m', ordered_at) AS month, avg(total)
    FROM orders GROUP BY region, month ORDER BY region, month`})
```

列类型用的是数据源本来就报告的类型（`integer`、`number`、`text`、`timestamp`；CSV 从取值推断，
dump 读自 `CREATE TABLE`）。数字按数字存，空的数字单元格存成 NULL，时间戳按源里的文字存。
同一张表再导入一次，会在本次导入结束时**整表替换**，和 RAG、KG 两个 sink 的效果一致
（同一个 chunk id、同样的三元组）；导入中途失败，上一次导入的数据保持不变。

给 agent 用的是三个只读工具：`imported_tables_list`（表、列、类型、行数、来源）、
`imported_tables_describe`（一张表和它的前几行）、`imported_tables_query`（一条 SQLite `SELECT`：
连接、CTE、窗口函数都可以，`params` 对应 `?`，`max_rows` 默认 200、最多 10000，`timeout_ms` 默认
10 秒、最多 60 秒，结果被截断时带 `truncated`）。Go 里对应 `ListImportedTables`、
`DescribeImportedTable`、`QueryImportedTables`、`DropImportedTable`。

表也由 agent 自己导入，用发布的二进制就行，本地模式和共享大脑模式都一样。`importflow_plan`
根据数据给出方案（`build_tables`、`build_rag`、`build_kg`），`importflow_ddl_plan` 根据
`CREATE TABLE` 语句给出方案，`importflow_run` 执行方案：带上 `"keep_tables": true` 就把源里的
每一张表都保留下来，只想要表的话，方案写 `{"tables": {}}` 就够了。之后用 `imported_tables_list`、
`_describe`、`_query` 读。整个过程不需要模型：没有模型时 `importflow_plan` 只按列名给方案
（`"mode": "no_model"`），`importflow_ddl_plan_ai` 返回确定性的基线方案并带 `"llm_used": false`；
`cortexdb-mcp-stdio` 在设置了 `CORTEXDB_LLM_*` 时用模型做方案，`cortexdb-grpc` 不配置模型。

```json
{"name": "importflow_run", "arguments": {"format": "csv", "table": "orders",
  "data": "id,region,total\n1,eu,10.5\n2,us,5.25\n", "plan": {"tables": {}}, "keep_tables": true}}
{"name": "imported_tables_query", "arguments": {"sql": "SELECT region, sum(total) FROM orders GROUP BY region"}}
```

源数据的文本放在调用里，用 `data` 传，每次调用最多 1 MiB（gRPC 大脑接受的消息上限是 4 MiB）；
超过就整体拒绝，不会只导入一部分。没有分块上传，一张表也不能分几次传（再导入一次是整表替换），
更大的文件用 `path` 或者走 Go API。本地的 `cortexdb-mcp-stdio` 还接受 `path`，读它自己机器上的文件，
大小不限。共享大脑拒绝 `path`：那会打开服务器磁盘上的文件，对调用方没有用，还会让任何一个 key
都能读服务器的文件。`importflow_run` 是写操作，只读 key 不能调用，但仍可以调用三个做方案的工具；
受限的 key 四个都不能调用，和三个读工具一样，因为导入不受 scope 约束。Go 里对应
`importflow.NewToolbox(im)` 和 `importflow.AddMCPTools(server, toolbox)`
（`importflow.WithLocalFiles()` 打开 `path`）；gRPC 服务器通过 `rpcserver.Options.ExtraTools`
提供这些工具，以及任何定义在 facade 之上的工具。

查询不能写，也读不到大脑的其他数据，而且这不是靠检查 SQL 文本做到的。数据行放在名为
`imported_tbl_…` 的表里，在 `imported_tables` 注册表中按源里的名字登记；dump 里的名字从不直接
用作表名。一次查询期间，连接上挂着 SQLite 的 authorizer：只放行 `SELECT` 和对这些表的读取，
其他动作一律拒绝（写入、DDL、`PRAGMA`、`ATTACH`，以及读取 `messages`、`documents`、
`sqlite_master`、虚拟表），同时打开 `PRAGMA query_only`，并用 progress handler 执行时间上限；
SQL 文本必须恰好编译成一条只读语句。受限的 key（带 scope 的）不能调用这三个工具，因为导入的行
没有 scope。只支持 SQLite：在 PostgreSQL 上这些调用返回 `ErrImportedTablesUnsupported`，
不执行任何 SQL。

## Claude Code 和 Codex 插件

把持久记忆 + 知识图谱作为插件装进 Claude Code（和 Codex）。它打包了 `cortexdb` skill 和一个常驻 MCP server，默认跑无 embedder 的 **lexical 模式**（无需 API key、无需 Go 工具链——server 二进制从对应 release 自动下载），所有数据存在一个**全局** SQLite 文件里、被所有项目共用。

**安装** —— 连上这台机器上的所有 agent：

```bash
cortexdb setup             # 每一步都先问
cortexdb setup --dry-run   # 只看会做什么
```

它会运行下面这些命令，提供内置模型，回答自动召回的问题，并导入已有笔记。`--yes` 全部同意，`--agents claude,codex` 和 `--model english` 用来挑选；重复运行只补缺的部分。

**安装 — Claude Code** —— 在 shell 里运行：

```bash
claude plugin marketplace add liliang-cn/cortexdb --sparse .claude-plugin plugins/cortexdb plugins/cortexdb-live
claude plugin install cortexdb@cortexdb
```

**安装 — Codex** —— 在 shell 里运行：

```bash
codex plugin marketplace add liliang-cn/cortexdb --sparse .agents --sparse plugins/cortexdb
codex plugin add cortexdb@cortexdb
```

Codex 使用同一个默认全局大脑：`~/.cortexdb/cortexdb.db`。

**安装 — Grok Build** —— 在 shell 里运行：

```bash
grok plugin marketplace add liliang-cn/cortexdb
grok plugin install cortexdb --trust
```

Grok Build 用同一个默认全局大脑 `~/.cortexdb/cortexdb.db`，MCP 工具也相同。它不会把 `SessionStart` 或 `UserPromptSubmit` hook 的输出注入 prompt，所以召回靠 agent 自己调 `knowledge_memory_recall` 和 `/recall`。会话结束时的捕获和文件上下文 hook 仍然会跑，见 `plugins/cortexdb/README.md`。

**安装 — Cursor** —— 编辑器从本仓库的 `.cursor-plugin/plugin.json` 加载。hook 在会话开始时注入这个项目的记忆，读完文件后补上关于该文件的记忆，会话结束时记下这次对话。没法按每条 prompt 注入：`beforeSubmitPrompt` 不能添加上下文。见 `plugins/cortexdb/README.md`。

**使用** —— 直接跟 Claude 说话即可，它会替你调 MCP 工具（“记住我偏好……”、“你知道关于 X 的什么？”）；也可以用 slash 命令：`/remember <内容>`、`/recall <查询>`、`/cortexdb-graph`（交互式知识图谱查看），或 `/cortexdb` 唤起 skill。核心工具：`memory_save` / `memory_search`、`knowledge_save` / `knowledge_search`、`knowledge_graph_query`,以及统一的 `knowledge_memory_recall`。开启后，`SessionStart` 常驻指令 + `UserPromptSubmit` 自动召回 hook 会让 Claude 主动召回与保存（每台机器只问一次）。

**数据存哪** —— 默认 `~/.cortexdb/cortexdb.db`，记忆跨项目跟着你走（多会话共用,SQLite WAL 保证安全）。想按项目隔离就覆盖：

```bash
export CORTEXDB_PATH=.cortexdb/cortexdb.db   # 会被启动的 server 继承
```

如果想显式指定同一个全局大脑：

```bash
export CORTEXDB_PATH="$HOME/.cortexdb/cortexdb.db"
```

升级：`/plugin update cortexdb` 然后 `/reload-plugins`——server 二进制会自动刷新（按版本号缓存）。全部环境变量见 `plugins/cortexdb/README.md`。

### 共享大脑 —— 一个 CortexDB，多个 agent 和机器

默认每个 agent 各开一个 SQLite 文件。改成都指向同一个 `cortexdb-grpc`，
Claude Code、Codex、OpenClaw 以及其他 VM 里的 agent 就读写**同一份**记忆和知识图谱。

在持有数据库的那台机器上：

```bash
CORTEXDB_PATH=$HOME/.cortexdb/cortexdb.db \
CORTEXDB_GRPC_ADDR=10.0.0.5:47821 \
CORTEXDB_GRPC_TOKEN=<token> cortexdb-grpc
```

在每个客户端上，先把 token 放进一个文件：

```bash
cortexdb --remote 10.0.0.5:47821 --remote-token-file token.txt setup
```

`setup` 先确认大脑有响应，再把地址写进 `~/.cortexdb/config.json`，并在旁边存一份只有你能读的
token。这台机器上的所有 agent 下次启动就会用它；`cortexdb setup --local` 换回本地文件。
`CORTEXDB_REMOTE` 和 `CORTEXDB_GRPC_TOKEN`，或者 `CORTEXDB_PATH`，优先于保存的大脑。

改动就这些。MCP 服务器随后不再打开本地数据库：它在启动时向服务端查询工具清单并
转发每次调用，所以**现有的和将来新增的工具都自动可用**。`UserPromptSubmit`
自动召回 hook 走同一个远端，因此注入的记忆和工具写入的是同一个大脑；
`--memory-html` 和 `--export-memory` 同样如此。

除非给服务端一张证书（`-tls-cert` 和 `-tls-key`，或 `CORTEXDB_TLS_CERT` 和
`CORTEXDB_TLS_KEY`），传输是明文的；有证书时客户端用 `https://host:port`，并按系统
信任的根证书校验。没有证书时，只能跑在环回、可信 LAN 或 Tailscale 上，或者放在做 TLS
终结的反向代理后面。既没有 token 也没有 key 的服务端拒绝监听环回以外的地址，除非用
`-allow-no-auth` 启动。开启 `-http-addr` 后，`/metrics` 和 `/debug/vars` 需要一个不受
限定的 key；`/healthz` 不需要。只用单个 token 时，**token 就是
全部的访问控制**：拿到它就有完整读写权。要更细的控制，给服务端一个 key 文件
（`CORTEXDB_KEY_FILE` 或 `-keys`）：每个 key 是 `read-only` 或 `read-write`，还可以
限定在某些 user id、记忆 scope、namespace 和 collection 上。服务端会在 key 文件变化时
重新读取它，增加或删除的 key 无需重启即可生效；文件写入后的 2 秒内，每次请求都会重读并
比较内容，所以长度相同的密钥轮换也能被发现。读不出来的改动（文件无法读取、JSON 错误、
没有任何 key）不会生效：原有的 key 继续有效，并记录一条日志。embedder 和 LLM 配置在
服务端，不在客户端。`--graph-html` 和 `--export-memory` 同样读共享大脑；
`--learn-path` 仍作用于本地数据库。

**连不上大脑时**，MCP 服务器照样启动，提供大脑上一次列出的工具。

- `memory_save` 和 `knowledge_save` 先存在本机，等大脑恢复后按顺序发送：有 agent 在运行时半分钟内
  发送，否则随下一次写入发送。这种保存的返回结果会说明内容还没有进入共享大脑。会话捕获的记忆也一样。
- 如果这期间记录在大脑上被改过或删掉了，待发送的保存不会覆盖它，而是放到一边：
  `cortexdb outbox list` 列出它和原因，`cortexdb outbox send --refused` 强制发送。
- 其他写操作（例如更新、删除）会失败，并说明没有执行。
- 读取也会失败，除非设置了 `CORTEXDB_REMOTE_COPY=1`。这时 MCP 服务器在本机保留一份大脑的记忆和
  knowledge，每 30 秒更新一次，大脑不在时用它回答 `knowledge_memory_recall`、`memory_search`、
  `knowledge_search` 和按 id 的读取。这样的回答只按词和文本里的名字搜索，并注明副本的时间。副本包含该
  key 能读到的内容，文件只有你自己能打开。限定范围的 key 不能有副本；key 后来被撤销或限定时，下次连上
  就会删除副本。

两者都在 `~/.cortexdb/remote` 下。`cortexdb doctor` 会显示等待发送和被拒绝的保存各有多少。

手动跑起来足够试用；要让它常驻，[`deploy/`](../deploy/) 里有加固过的 systemd
unit、healthcheck 就是服务端二进制自己（`cortexdb-grpc -health`）的容器镜像和
compose 文件，以及配套的备份、升级和端口覆盖说明。**所有端口都有默认值，也都可以
覆盖**：`CORTEXDB_GRPC_ADDR`（或 `-addr`）改服务端口，`CORTEXDB_LIVE_PORT`
改实时图谱视图端口。

图谱视图也是一个 MCP 工具 `render_graph_html`。它和 `serve_graph_3d`、`side_graph_*`、
`import_agent_memory` 一样，是少数**不**代理到共享大脑、在 MCP 服务所在机器上执行的
工具：图谱数据从远端读，但 HTML 在本机渲染和落盘 —— 调用方需要
文件在自己的文件系统上才能打开或作为附件发出，服务端渲染会把文件留在大脑主机上，
请求它的一方根本够不到。用 `CORTEXDB_VIEW_DIR` 指定输出目录。

### 可观测性 —— 大脑做了什么、为什么

每次调用都带一个 **request id**，从 MCP server 经 gRPC 一直到服务端的 trace 记录，并原路返回：
gRPC metadata 和 REST header 里的 `x-request-id`，MCP 工具结果 `_meta` 里的
`cortexdb/request_id`，以及失败的工具结果文本里。客户端可以自带（`x-request-id`，最多 64 个字母、
数字、`.`、`_`、`:`、`-`），否则由第一个看到这次调用的服务端生成。Node 和 Python 客户端每次调用都会
发一个，并挂在错误上（`err.requestId`、`e.request_id`）；Rust crate 从响应或 status 的 metadata 里读。
回复不是 JSON 时，各插件和 `cortexdb-live` mod 报告实际收到了什么——大小、开头几个字节、request id——
而不是解析器的报错。

调用还属于一条**链路**（flow）：一个人发起的一次请求，经过的每个服务都串在一起，按 W3C Trace Context。
带着 `traceparent` 来的调用——gRPC metadata、HTTP header，或 MCP `tools/call` 的
`params._meta.traceparent`——作为它的子 span 运行（自己的 span id，调用方的 span 是父；`tracestate`
原样传下去）。没带，或者带的值解析不了，就自己开一条 trace；格式不对的值直接丢弃，从不写进日志。服务端
在响应 header/metadata 的 `traceparent` 里返回它跑这次调用的 span，MCP 工具结果在 `_meta` 的
`cortexdb/traceparent` 里返回，和 request id 放在一起。CortexDB 沿途发出的调用——MCP bridge 到大脑、
大脑到 embedder、LLM、reranker 或 SPARQL `SERVICE`——都会把链路带下去。日志行和 trace 记录在 request id
旁边带 `trace_id`、`span_id`、`parent_span_id`，召回日志的每行带 `trace_id` 和 `span_id`；
`recall_log_list` 加 `trace_id`（或 `/recalls?trace=<id>` 页面）回答"这条链路里大脑做了什么"，每次召回
都带解释记录。把 CortexDB 当库嵌入的程序用
`ctx = observability.WithTraceparent(ctx, traceparent, tracestate)` 把它接进自己的链路。

trace（`CORTEXDB_TRACE=1`，或超过 `CORTEXDB_SLOW_MS` 的慢请求）是结构化日志：`log/slog`，默认 logfmt，
`CORTEXDB_LOG_FORMAT=json` 输出 JSON，`CORTEXDB_LOG_LEVEL` 设级别。每条记录有 request id、key、工具、
客户端的 host 和 project、各阶段耗时、回复字节数。`CORTEXDB_TRACE_FILE` 把同样的记录写成 JSON lines，
超过 `CORTEXDB_TRACE_MAX_MB`（100）切分，保留 `CORTEXDB_TRACE_KEEP`（5）个旧文件，最长
`CORTEXDB_TRACE_MAX_AGE_DAYS`（30）天。

召回会解释自己。它的 trace 记录——以及请求带 `explain: true` 时的响应——包含检索计划（query、关键词、
实体、模式，以及 `planner`：调用方怎么做出的计划，如 `fallback: no answer from the planner`）、每个检索器
的前几名候选及原始分数（向量、关键词、图谱）、融合后的列表、每个阈值或过滤丢掉了什么及原因
（`memory_semantic_floor`、`memory_keyword_floor`、`keyword_one_word`、`knowledge_vector_floor`、
`knowledge_keyword_floor`、`expired`、`superseded`、`unreviewed`、`after_as_of`），以及最终命中。降级的回答会在响应里
说明：查询向量化失败、只用了关键词时是 `degraded: ["embedder_unreachable"]`（另有
`vector_search_failed`、`keyword_search_failed`）。

开启 `CORTEXDB_HTTP_ADDR` 后，`/metrics` 新增：

| 指标 | 回答的问题 |
| --- | --- |
| `cortexdb_embedder_up`、`cortexdb_embedder_requests_total{outcome,kind}`、`cortexdb_embedder_request_duration_seconds`、`cortexdb_embedder_probe_duration_seconds` | 向量服务连得上吗、多快 |
| `cortexdb_recall_degraded_total{reason}` | 退回关键词检索（`embedder_unreachable`）等不完整的回答 |
| `cortexdb_recalls_total{tool,key}`、`cortexdb_recalls_empty_total{tool,key}` | 按工具和 key 的召回次数，以及空结果的次数 |
| `cortexdb_recall_floor_dropped_total{floor}` | 每个相关性阈值去掉的候选数 |
| `cortexdb_grpc_response_bytes{grpc_method}` | 回复大小，在 MCP host 开始截断之前就能看到 |
| `cortexdb_go_heap_alloc_bytes`、`cortexdb_go_heap_inuse_bytes`、`cortexdb_go_stack_inuse_bytes`、`cortexdb_go_sys_bytes`、`cortexdb_go_heap_released_bytes`、`cortexdb_go_goroutines`、`cortexdb_go_gc_cycles`、`cortexdb_start_time_seconds` | 服务器进程的内存、协程、GC，以及启动时间 |
| `cortexdb_storage_bytes{part}`、`cortexdb_storage_freelist_pages` | 磁盘上的存储：`file`、`wal`、`total`（PostgreSQL 只有 `total`），以及 `VACUUM` 能回收的空闲页 |
| `cortexdb_records{kind}` | 每个存储的行数：记忆、文档、分块、节点、边、三元组、会话、集合 |
| `cortexdb_build_info{version,backend}` | 运行中的版本和存储后端 |

进程、存储和行数这几组指标就是 `brain_stats`，每次抓取时读取（每张表一次 `COUNT`）；读取失败时保留上一次的值。

`/healthz` 报告进程和向量服务：`ok`，或向量服务失败时的 `degraded`（都返回 200——大脑仍能按关键词回答；
加 `?strict=1` 则返回 503）。服务端每 `CORTEXDB_EMBED_PROBE_SECONDS`（60；`0` 关闭）探测一次向量服务，
所以向量主机睡眠了，不用等有人召回也能看到。

**召回日志**需要显式开启，因为它会保存查询文本：服务端（或本地大脑的 `cortexdb-mcp-stdio`）设
`CORTEXDB_RECALL_LOG=1`，保留 `CORTEXDB_RECALL_LOG_DAYS`（30）天、最多
`CORTEXDB_RECALL_LOG_MAX_ROWS`（100000）条。它是数据库文件里的一张表。每次召回记录提问方（key、host、
project、agent）、延迟、命中及每条的检索方式、分数、写入者和来源，以及解释记录。记录的有
`knowledge_memory_recall`，以及调用方经 MCP 或 gRPC 发起的 `memory_search`（像 SuperLeo 这样用它读记忆的
agent）；大脑自己内部做的检索不记。跑了图遍历时，解释记录里有遍历的起点实体及其权重、排得最高的实体、
图自己对段落的排名和融合后的列表，与向量、关键词两个排名并列。工具
`recall_log_list`、`recall_log_get`、`recall_log_stats`、`recall_feedback`、`recall_feedback_export`
用来读取、把命中标为有用或噪音，并把标记导出为 recall eval 的 golden 用例（`--recall-eval` 的 JSONL 格式）。
限定范围的 key 只能看到和标记自己的召回。

标记也会影响召回的顺序。标为有用的记录最多前移三位，标为噪音的最多后移三位：问题用词相同时影响最大，
其他问题只有一点影响。标记不会让记录进入或离开结果。限定范围的 key 只受它自己的标记影响。

live view 在 `/recalls` 读取它：召回时间线（带解释记录，每条命中可标有用/噪音，常驻规则单独成组排在最前）、
按记录的视图（最常被召回、从未被召回、到达某条记录的查询）、规则标签页（见"常驻规则"），以及
`golden.jsonl` 下载。图谱页的
**Colour by → Recalls**（`?color=recalls`）按被召回次数给节点着色，`?replay=<recall id>` 点亮某一次召回
返回的节点。

召回是实时出现的，不管是谁发起的。有页面开着时，live view 每次轮询都读一下日志的最新几条。大脑上任何
agent、hook 或机器的新召回，都会作为活动推给所有打开的页面：图谱点亮它返回的记录，活动流列出谁问了什么，
召回时间线立刻显示它。

### Claude Code mod

`cortexdb-live` 是一个可选的 [mod](https://code.claude.com/docs/en/plugins/mods/overview)，运行在 Claude Code 里，叠在 `cortexdb` 插件之上。装好插件后再装：

```
/plugin install cortexdb-live@cortexdb
```

mod 会自己调用插件的三个工具，而钩子里的调用不会弹权限确认，所以要在 `~/.claude/settings.json` 里允许一次（bypass 模式下不需要）：

```json
"permissions": {
  "allow": [
    "mcp__plugin_cortexdb_cortexdb__knowledge_memory_recall",
    "mcp__plugin_cortexdb_cortexdb__graph_statistics",
    "mcp__plugin_cortexdb_cortexdb__memory_save"
  ]
}
```

没加的话，状态栏会提示缺哪几条。

- **规划过的召回**：检索之前，haiku 先把每条 prompt 拆成中英文关键词、别名、实体名和检索方式。只是「好」「发」这类确认就不检索。输入框上方显示召回了什么，展开能看到查询规划和每一条结果。隐藏后，下一次召回会自动重新出现；想马上找回刚隐藏的那条，用 `/cortexdb-show`。
- **状态栏**：当前连的是哪个大脑、节点数、上次召回用时；连不上时显示原因。
- **自动记忆**：会话空闲 90 秒后，haiku 把新增的对话提炼成长期记忆（`auto:<会话>:<slug>`）。之后再提炼时，同一个 slug 是替换而不是重复写一条。新记忆推翻的旧记忆（换了主机、改了决定）会被标记为已替代：仍然保留，但不再作为当前事实被召回。项目在 Claude Code 里的文件记忆（`~/.claude/projects/<项目>/memory/`）会作为"已记录"交给 haiku，提炼时不会换个说法再记一遍。带图片的提问不做召回。

haiku 用的是 Claude Code 自己的模型额度，不需要 API key。语言：`/config` → `cortexdb-live` → `language`（`auto`、`zh`、`en`）。会话开始时，如果插件钩子没有给常驻规则，mod 会补上（大脑还没连上就随第一条 prompt 给）；召回面板里命中的规则排在最前。mod 认插件原有的开关：`cortexdb-recall --disable`、`cortexdb-session-end --disable` 会同时关掉两边的召回和记忆。mod 运行时，插件的 shell 召回和记忆钩子会自动让开，不会重复做。Codex 仍然用那两个钩子。mod 是 Claude Code 的早期功能。


## 环境变量

| 变量 | 含义 |
| --- | --- |
| `CORTEXDB_PATH` | 数据库文件（默认 `~/.cortexdb/cortexdb.db`） |
| `CORTEXDB_REMOTE` | 连到共享的 `cortexdb-grpc`，不用本地文件：`host:port` 是明文，`https://host` 走 TLS（放在反向代理后面时用） |
| `CORTEXDB_GRPC_TOKEN` | 该服务的 Bearer token |
| `CORTEXDB_TOOLS` | `cortexdb serve` 列出哪些工具：`core`（默认）、`all`，或名字与通配，如 `core,workflow_*`；其余的用 `find_tools` 找（见 [agent 看到哪些工具](#agent-看到哪些工具)） |
| `CORTEXDB_GRPC_ADDR` | 服务端监听地址（默认 `127.0.0.1:47821`） |
| `CORTEXDB_TLS_CERT` / `CORTEXDB_TLS_KEY` | 服务端：PEM 证书和私钥；设置后两个端口都走 TLS |
| `CORTEXDB_ALLOW_NO_AUTH` | 服务端：`1` 允许在没有 token 和 key 时监听环回以外的地址（默认关闭） |
| `CORTEXDB_EMBED_BASE_URL` / `CORTEXDB_EMBED_API_KEY` | `cortexdb-mcp-stdio`：OpenAI 兼容的 embeddings 端点和它的 key（没设时退回 `OPENAI_BASE_URL` / `OPENAI_API_KEY`）；不设就是词法模式 |
| `OPENAI_BASE_URL` / `OPENAI_API_KEY` | 服务端：embeddings 端点和 key（`cortexdb-grpc` 只读这两个，不读 `CORTEXDB_EMBED_BASE_URL`）；不设就是词法模式 |
| `CORTEXDB_EMBED_MODEL` / `CORTEXDB_EMBED_DIM` | embedding 模型和维度，两边都读（默认 `text-embedding-3-small` / `1536`） |
| `CORTEXDB_REMOTE_COPY` | `1` 在本机保留一份共享大脑的记忆和 knowledge，连不上大脑时用来读取（默认关闭） |
| `CORTEXDB_MODELS_DIR` / `CORTEXDB_EMBED_THREADS` | 内置模型：存放目录（默认 `~/.cortexdb/models`），以及使用的线程数（默认一半处理器）。见[按意思搜索，不需要外部服务](#按意思搜索不需要外部服务) |
| `CORTEXDB_REVIEW_GATE` | 服务端和 `cortexdb-mcp-stdio`：`1` 时待审和被拒的文档、记忆不进搜索和召回（默认关；这是整理用的过滤，不是权限控制） |
| `CORTEXDB_SLOW_MS` | 服务端：超过这个毫秒数的请求记日志，带各阶段耗时（默认 `1000`，`0` 不记） |
| `CORTEXDB_TRACE` / `CORTEXDB_TRACE_FILE` | 服务端：每个请求都记；同时把记录追加到 JSON lines 文件 |
| `CORTEXDB_LOG_FORMAT` / `CORTEXDB_LOG_LEVEL` | 服务端：`text`（logfmt，默认）或 `json`；`debug`、`info`（默认）、`warn`、`error` |
| `CORTEXDB_TRACE_MAX_MB` / `CORTEXDB_TRACE_KEEP` / `CORTEXDB_TRACE_MAX_AGE_DAYS` | 服务端：trace 文件到这个大小切分（`100`），保留这么多个旧文件（`5`），最长这么多天（`30`） |
| `CORTEXDB_EMBED_PROBE_SECONDS` | 服务端：每隔多少秒探测向量服务，供 `/healthz` 和 `/metrics`（默认 `60`，`0` 关闭） |
| `CORTEXDB_RECALL_LOG` | 服务端和 `cortexdb-mcp-stdio`：`1` 记录召回日志（含查询文本），供 `/recalls` 页面和 `recall_log_*` 工具（默认关闭） |
| `CORTEXDB_RECALL_LOG_DAYS` / `CORTEXDB_RECALL_LOG_MAX_ROWS` | 召回日志保留多久（`30` 天）、最多多少条（`100000`） |
| `CORTEXDB_MEDIA_VISION_URL` / `CORTEXDB_MEDIA_VISION_MODEL` | 服务端与 `cortexdb-mcp-stdio`：给 `ingest_media` 的图片和视频帧写说明的 Ollama 视觉模型（如 `http://localhost:11434` / `qwen3.5:4b`） |
| `CORTEXDB_MEDIA_TRANSCRIBE_URL` / `CORTEXDB_MEDIA_TRANSCRIBE_MODEL` / `CORTEXDB_MEDIA_TRANSCRIBE_API_KEY` | 转写音频和视频声音的 OpenAI 兼容 `…/v1` 接口（OpenAI，或 whisper.cpp 的 `whisper-server --inference-path /v1/audio/transcriptions --convert`） |
| `CORTEXDB_MEDIA_EMBED_URL` / `CORTEXDB_MEDIA_EMBED_MODEL` / `CORTEXDB_MEDIA_EMBED_API_KEY` | CLIP 类嵌入接口（infinity 带 `modality` 的 `/embeddings`），把图片、视频帧和文字放进同一个向量空间：图片能按画面内容被找到，`search_media` 能以图搜图 |
| `CORTEXDB_MEDIA_EMBED_AUDIO` / `CORTEXDB_MEDIA_EMBED_MIN_SCORE` | 该模型也能嵌入声音（CLAP）时设 `1`；媒体向量算作命中所需的最低余弦（`0.2`） |
| `CORTEXDB_MEDIA_FRAME_INTERVAL` / `CORTEXDB_MEDIA_MAX_BYTES` | 视频每隔几秒取一帧写说明（`10`，`0` 不取；需要 `ffmpeg`），单个文件的大小上限（32 MiB） |


<a id="pi-openclaw-hermes"></a>

## Pi、OpenClaw 与 Hermes

这三家各有自己的记忆适配器，连的是同一个大脑。一个宿主只用一个适配器：Pi 扩展自己会注册 MCP 服务，OpenClaw 的 memory 槽会换掉 `memory-core`。

- Pi：[`plugins/pi-cortexdb`](../plugins/pi-cortexdb) 在每轮开始前召回，读或写文件时补上关于该文件的记忆，会话结束时把对话记下来。内容放进名为 `cortexdb` 的系统提示段。扩展不返回 `systemPrompt`，Pi 1.5 及以后那样做会丢掉 `<mcp_servers>` 段。
- OpenClaw：[`liliang-cn/openclaw-cortexdb-memory`](https://github.com/liliang-cn/openclaw-cortexdb-memory)
  注册独占的 `memory` capability，以及召回、保存、删除工具。
- Hermes Agent：[`liliang-cn/hermes-cortexdb-memory`](https://github.com/liliang-cn/hermes-cortexdb-memory)
  注册 `MemoryProvider`，自动执行每轮前召回与完成轮次同步。

```bash
# Pi，从本仓库的克隆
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

OpenClaw 和 Hermes 连 `cortexdb-grpc`。Pi 用 `plugins/cortexdb/bin` 里的钩子脚本，自动召回开关和 Claude Code 相同（`cortexdb-recall --enable`）。现有 [`skills/`](../skills/) 仍适合提供显式工具指引，但 skill 本身不会替换宿主的原生记忆后端。

## 在其他语言中使用（gRPC sidecar）

想把 CortexDB 接进你自己的 agent，不管走哪条路（MCP、Go 库、这些客户端或 REST），见[把 CortexDB 接进你自己的 agent](INTEGRATION_CN.md)。

`cortexdb-grpc` 通过 gRPC 暴露完整 facade，并提供 Rust/Python/Node 的类型化客户端：

```bash
go install github.com/liliang-cn/cortexdb/v2/cmd/cortexdb-grpc@latest
CORTEXDB_PATH=my.db CORTEXDB_GRPC_TOKEN=s3cret cortexdb-grpc   # 127.0.0.1:47821
cargo add cortexdb-client   # pip install cortexdb-client   # npm install cortexdb-client
```

## 数据分析 —— DataFrame、CSV，或者直接读文件

进 pandas、DuckDB 或 notebook 有两条路：把工具返回的结果变成表，或者直接查那个 SQLite 文件。

**工具结果变成表（Python）。** `cortexdb_client.tabular` 把工具结果里成行的那部分——Cypher 查询的行、
`aggregate_metadata` 的分组、搜索和召回的命中、`memory_list_all` / `graph_list_all`——变成扁平记录、
DataFrame 或 CSV。嵌套对象变成带点的列（`metadata.project`），列表变成 JSON 文本；pandas 是可选依赖
（`pip install "cortexdb-client[pandas]"`）。

```python
import json
from cortexdb_client import CortexClient, proto, tabular

with CortexClient.connect("127.0.0.1:47821", token="s3cret") as client:
    res = client.tools.CallTool(proto.CallToolRequest(
        name="aggregate_metadata",
        args_json=json.dumps({"type": "group_by", "group_by": ["team", "year"]})))
rows = tabular.records(res)        # [{"team": "platform", "year": 2026, "value": 2, "count": 2}, …]
df = tabular.to_pandas(res)        # 同样的行，DataFrame 形式
tabular.to_csv(res, "groups.csv")  # 只用标准库
```

结果里有多个列表时按名字取：`graph_list_all` 用 `tabular.records(res, "edges")`，
`knowledge_memory_recall` 用 `"memories"` / `"knowledge"` / `"chunks"` / `"graph_facts"`。

### 直接分析数据库文件

SQLite 后端下整个大脑就是一个文件，所以 `sqlite3`、DuckDB 和 pandas 都能绕过 CortexDB 直接读。
在快照上分析，不要碰线上文件：

```bash
sqlite3 -readonly ~/.cortexdb/cortexdb.db ".backup analysis.db"
```

线上文件是 WAL 模式：最近的写入在 checkpoint 之前都还在 `cortexdb.db-wal` 里，只 `cp` 主文件可能漏掉它们，
也可能拷到写了一半的状态。`.backup` 在服务照常运行时拷出一个一致的状态；在 Go 里 `db.Backup(ctx, path)`
同样写出一致的副本。永远不要从外部写线上文件：CortexDB 在内存里维护向量索引和缓存，外部写入不会更新它们，
而且外部写入方会和它抢唯一的写锁。对线上文件开只读连接（`file:cortexdb.db?mode=ro`）临时看一眼没问题；
在上面跑长查询会拖住 checkpoint，让 WAL 一直变大。

什么在哪张表：

| 表 | 内容 | 值得知道的列 |
| --- | --- | --- |
| `messages` | 记忆（以及聊天消息） | `id`、`session_id`、`role`、`content`、`metadata`、`vector`、`created_at`。记忆的 `metadata.kind = "memory"`，另有 `scope`、`namespace`、`importance`，被召回过之后还有 `recall_count` / `last_recalled_at`；它的 `session_id` 是所在的桶 `memory:<scope>:[<user 或 session>:]<namespace>` |
| `documents` | 知识文档 | `id`、`title`、`content`、`source_url`、`author`、`metadata`、`created_at`、`updated_at` |
| `embeddings` | 这些文档的分块 | `id`、`doc_id`、`collection_id`、`content`、`metadata`、`vector`、`created_at`；`collections` 记录每个集合的名字和 `dimensions` |
| `graph_nodes`、`graph_edges` | 属性图的当前状态 | 节点：`id`、`node_type`、`content`、`properties`；边：`from_node_id`、`to_node_id`、`edge_type`、`weight`、`properties`。被替换掉的版本在 `graph_node_history` / `graph_edge_history` |
| `kg_triples` | RDF 三元组 | `subject_value`、`predicate_value`、`object_value`、`inferred` |
| `change_log` | 变更流（保留期以内的部分） | `seq`、`at`、`kind`（`node`、`edge`、`triple`、`memory`、`knowledge`、`ontology_schema`）、`op`、`entity_id`、`before_state`、`after_state` |
| `recall_log`、`recall_log_hits`、`recall_feedback` | 召回了什么，开了召回日志（`CORTEXDB_RECALL_LOG=1`）才有 | `recall_log`：`ts_ms`、`query`、`tool`、`project`、`latency_ms`、`hit_count`；`recall_log_hits`：`recall_id`、`kind`、`record_id`、`rank`、`ts_ms` |

`metadata`、`properties`、`before_state` 和 `after_state` 是 JSON，用 `json_extract` 取字段。同一列里有的行存成
TEXT、有的存成 BLOB，所以先 CAST——老版本 SQLite 不接受 BLOB 里的 JSON，DuckDB 不接受类型混杂的列。
`created_at` 是 UTC 的 `YYYY-MM-DD HH:MM:SS`，`change_log.at` 是 ISO-8601，`ts_ms` 是 Unix 毫秒。
名字里带 `_fts` 的表是全文索引，不是数据。

```sql
-- 每天、每个项目写入了多少条记忆
SELECT date(created_at) AS day,
       json_extract(CAST(metadata AS TEXT), '$.project') AS project,
       count(*) AS memories
FROM messages
WHERE json_extract(CAST(metadata AS TEXT), '$.kind') = 'memory'
GROUP BY day, project ORDER BY day, project;

-- 图里每种节点有多少（边用 graph_edges 的 edge_type）
SELECT node_type, count(*) AS nodes
FROM graph_nodes GROUP BY node_type ORDER BY nodes DESC;

-- 被召回最多的记录（需要召回日志）
SELECT h.kind, h.record_id,
       coalesce(d.title, substr(m.content, 1, 60)) AS what,
       count(*) AS recalls, min(h.rank) AS best_rank,
       datetime(max(h.ts_ms) / 1000, 'unixepoch') AS last_recalled
FROM recall_log_hits h
LEFT JOIN documents d ON h.kind = 'knowledge' AND d.id = h.record_id
LEFT JOIN messages  m ON h.kind = 'memory'    AND m.id = h.record_id
GROUP BY h.kind, h.record_id ORDER BY recalls DESC LIMIT 20;

-- 每天的写入，按写了什么、怎么写的分
SELECT substr("at", 1, 10) AS day, kind, op, count(*) AS changes
FROM change_log GROUP BY day, kind, op ORDER BY day, changes DESC;
```

**DuckDB** 通过 `sqlite` 扩展挂载这个文件。`sqlite_all_varchar` 让它把所有列都当文本读，类型混杂的 JSON 列和
图的时间戳列都需要它；`at` 在 DuckDB 里是关键字，所以上面加了引号。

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

**pandas** 走 Python 自带的 `sqlite3`：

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

**向量**（`messages.vector`、`embeddings.vector`、`graph_nodes.vector`）是 BLOB：一个小端 int32 的元素个数，
后面跟着这么多个小端 float32。没有 embedder 时保存的记忆，`messages.vector` 是 NULL。

```python
import struct

(blob,) = con.execute("SELECT vector FROM embeddings LIMIT 1").fetchone()
(n,) = struct.unpack_from("<i", blob)
vector = struct.unpack_from(f"<{n}f", blob, 4)   # numpy: np.frombuffer(blob, dtype="<f4", offset=4)
```

以上都是 SQLite 后端。

## 质量

检索质量是**被测量**的,不是假设的:`pkg/eval` 用标注查询集跑真实检索路径,报告 recall@k / precision@k / MRR / nDCG,并在 CI 里设回归下限(`go test ./pkg/eval -run TestLexicalRetrievalQuality -v`)。解析/检索面(FTS5、SPARQL、SQL dump 导入)有 Go fuzz 测试(`go test ./... -run Fuzz`),其保存的语料是永久回归种子。

## 示例与状态

`examples/01_core` … `19_execution_graph` 短小、面向架构（`go run ./examples/01_core`）；01-07/09/15/16/18/19 可独立运行，其余需要 LLM/embeddings/线上 DB——见 [examples/README.md](../examples/README.md)。

一个可嵌入的 local-first AI memory/KG 库——并非 Fuseki/GraphDB/Stardog 这类完整图数据库产品的替代品。一个文件、Go API、tool/MCP 接口，以及足够构建实用记忆工作流的 RDF/SPARQL/RDFS/SHACL 能力。
