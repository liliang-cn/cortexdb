# CortexDB v2.185.0 全面性能优化与缺陷修复计划

> 日期：2026-12-17  
> 基线版本：`v2.185.0` (`1e9248a5`)  
> 执行方式：4 个独立 Agent 按无重叠包边界并行推进 + 性能基准对比观测

---

## 一、优化项总览（按优先级）

### P0：近期提交与并发中的正确性/召回质量缺陷

1. **图别名扩展二次调用静默失效（`#304` 召回质量 Bug + 全表扫描）**
   - 文件：`pkg/cortexdb/lexical_graph_aliases.go`、`pkg/cortexdb/graph_answer_cache.go`
   - 根因：`lexicalAliasIndex.byKey` 为未导出字段，`cachedGraphAnswer` 使用 `json.Marshal` 序列化为 `"{}"`，同一图版本第 2 次及之后查询反序列化得到空 `byKey`；另 `WHERE LOWER(COALESCE(e.edge_type, '')) IN (...)` 绕过 `idx_graph_edges_type`。
   - 方案：改用图版本化的进程内只读指针缓存（零 JSON 编解码开销），并将 `edge_type` 条件改为可命中索引形式，补回归测试验证连续多次调用均能命中别名。

2. **时序记忆覆盖遗漏文本推断时间 + `properties LIKE` 全表扫描（`#305`）**
   - 文件：`pkg/cortexdb/memory_api.go`、`pkg/cortexdb/memory_temporal_graph.go`
   - 根因：`saveMemoryGraphWithStats` 仅在局部 `relations` 切片上推断 `statedEventTime`，`SaveMemory` 传入 `closeSupersededMemoryEdges` 的仍是原始 `req`，导致替换边起始时间丢失并出现时间重叠；另候选边查询对所有实体边执行未索引的 `properties LIKE` 且逐条 `loadMemoryRow`。
   - 方案：返回已推断并解析端点的 `relations` 给 `closeSupersededMemoryEdges`；通过 `oldNodeIDs` 的 `mentions` 索引缩小实体集合再走覆盖索引查询候选边，并批量加载佐证记忆状态。

3. **批写 N+1 查 `collections` + `sync.RWMutex` 递归 `RLock` 死锁风险**
   - 文件：`pkg/core/store_crud.go`、`pkg/core/store_tx.go`、`pkg/core/store_postgres.go`、`pkg/core/store_postgres_read.go`、`pkg/core/advanced_search.go`
   - 根因：`SQLiteStore.UpsertBatch` / `Upsert` 与 `HybridSearch` 在已持有 `s.mu.RLock()` 时递归获取 `s.mu.RLock()`（存在 Go `RWMutex` 死锁风险），且批写每行执行一次 `SELECT ... FROM collections`；Postgres 批写未合并多行语句（2N 次网络往返）。
   - 方案：批前去重解析一次 collection ID 映射表，移除递归 `RLock`，Postgres 批写改为多行批插。

---

### P1：召回与检索热路径延迟（消除 N+1 与全表扫描）

4. **`collectGraphFacts` 每次 `BrainRecall` 触发上百次 N+1 SQL 查询**
   - 文件：`pkg/cortexdb/brain_graph_facts.go`
   - 根因：对最多 16 个种子逐一调用未过滤 `GetEdges`（扫出大量 `mentions` 边及向量/属性），在截断 `maxGraphFacts=25` 前逐条 `GetNode`。
   - 方案：live 读（`asOf.IsZero()`）使用 `IN (...)` 批量走 `idx_edges_walk_from/to` 并限定 `entity:` 前缀，先排序截断再批量查 `SELECT id, content FROM graph_nodes WHERE id IN (...)`。

5. **单次 `Recall` 重复 4~5 次 N+1 `GetDocument`（拉回整篇文档正文）**
   - 文件：`pkg/cortexdb/lexical_field_boost.go`、`pkg/cortexdb/recall_project.go`、`pkg/cortexdb/relevance_floors.go`、`pkg/cortexdb/retrieval_vector_graph.go`、`pkg/cortexdb/knowledge_helpers.go`
   - 根因：多处逐条 `GetDocument` 仅取 `title`/`metadata`；`searchKnowledgeTitleChunks` 扫出并解码命中文档全部 chunk 向量只留 1 条。
   - 方案：提供批量 `documentSummariesBatch(ctx, docIDs)`（不查 `content`）并在单次召回上下文内复用；标题召回每文档仅取首 chunk。

6. **CJK 检索每次全表扫 `embeddings` + 词频/FTS 缓存抖动与锁竞争**
   - 文件：`pkg/cortexdb/lexical_cjk.go`、`pkg/cortexdb/lexical_memory_stats.go`、`pkg/cortexdb/lexical_cjk_index.go`、`pkg/cortexdb/lexical_field_boost.go`
   - 根因：`searchTextCJK` 每次全表执行 `AVG(LENGTH(e.content))`；`memoryStatsByTrigrams` 重复算 `COUNT/AVG`；`cachedMemoryStatsFor` 用全局 `MAX(rowid)` 导致无关会话写使所有 bucket 缓存失效；CJK 与标题 FTS 索引共用一把锁在持锁期间探测 pending 表且 drain 未复用 prepared stmt。
   - 方案：按 collection 缓存 `(n, avgLen)`；`maxRowID` 按 `session_id` 作用域过滤；初始化后无锁探测 pending，drain 使用 prepared statement + 批量删除。

7. **`MemoryRecall` 与 `agentmem` 的 N+1、无事务逐条写、以及串行召回**
   - 文件：`pkg/cortexdb/retrieval_vector_graph.go`、`pkg/cortexdb/memory_api.go`、`pkg/cortexdb/brain.go`、`pkg/agentmem/search.go`、`pkg/agentmem/crud.go`
   - 根因：`fuseMemoryWithWalk`/`searchMemoryGraph` 逐条 `loadMemoryRow`；`recordMemoryRecallsTimes` 无事务逐条 `UPDATE`；`KnowledgeMemory.Recall` 串行执行 `SearchMemory` 与 `SearchKnowledge`；`agentmem` `searchInternal`/`scanAndAttach` 执行 `1+5N` / `1+4N` 条 SQL。
   - 方案：新增批量 `loadMemoryRowsBatch`（不读 `vector`）；单事务批量更新 recall 计数；并发跑 `SearchMemory`/`SearchKnowledge`；`agentmem` 改为批量加载主表与 4 张侧表（6 条固定 SQL）。

---

### P2：核心存储、SQLite 与向量索引

8. **HNSW 内存热路径与快照锁停顿**
   - 文件：`pkg/index/hnsw.go`、`pkg/quantization/scalar_quantization.go`、`internal/encoding/utils.go`
   - 根因：`searchLayer` 每层分配 `map[string]bool`、用 string 键寻址、每条边堆分配 `*heapItem`；`Search` 丢弃已算距离并重算且做 O(ef²) 排序；`selectNeighborsHeuristic` O(M²) 排序；`linkBack` 绕过 `decodeBufs` 池；`CosineDistance` 每次重算 query norm；`HNSW.Save` 持 `RLock` 做 `gob` 序列化与数秒 SQLite 落盘。
   - 方案：稠密 `uint32` 节点索引 + 复用 generation-stamped visited 数组 + 值切片堆；`searchLayer` 直接返回 `(idx, dist)`；预计算 query norm；兼容旧 `gob` 的同时写入紧凑二进制快照并缩短持锁时间。

9. **`sqlite_writelock.go` 取消监听 goroutine 与定时器开销**
   - 文件：`pkg/core/sqlite_writelock.go`
   - 根因：每条带超时的 SQL 语句均在 `watch(ctx)` 中起 goroutine + 分配 channel/mutex；`writeTurn.take` 无条件创建 `time.NewTimer`。
   - 方案：Go 1.25 下用 `context.AfterFunc` 替代 goroutine/channel；`writeTurn.take` 增加非阻塞 `select` fast path。

10. **缺失 SQLite 复合索引、全表拉入内存读路径与 IVF / `DeleteBatch` 瓶颈**
    - 文件：`pkg/core/store_init.go`、`pkg/core/chat.go`、`pkg/core/store_search.go`、`pkg/core/store_binary.go`、`pkg/core/store_query.go`、`pkg/core/advanced_filter.go`、`pkg/core/streaming.go`、`pkg/core/io.go`、`pkg/core/store_crud.go`、`pkg/index/ivf.go`
    - 方案：
      - 新增复合/部分索引：`messages(session_id, created_at DESC)`、`messages(session_id) WHERE vector IS NOT NULL`、`documents(author, created_at DESC)`、`documents(created_at DESC)`、`embeddings(doc_id, created_at)`、`embeddings(collection_id, created_at)`。
      - `SearchMessagesByUser` 复用 `sessionMessageVectors` + 有界最小堆（消除 O(N²) 排序与全量内存占用）。
      - 优化 `searchLinearTopK`、`reloadBinaryIndex`、`GetDocumentsByType`、`SearchWithAdvancedFilter`（预编译 LIKE 正则、避免逐行拷贝 map）、`StreamSearch`、`Dump` 流式化；`DeleteBatch` 单事务化 + 降级 `s.mu.RLock()`、`DeleteByFilter` 走 `RETURNING id`。
      - `IVF` 修复 k-means++ 为 O(N·K·D)、`Search` 有界堆、`Delete` O(cluster_size) swap-with-last。

---

### P3：图引擎、GraphFlow 与 HTTP/RPC 层

11. **RDF/SPARQL 命名空间缓存与 `kg_triples` 复合索引**
    - 文件：`pkg/graph/rdf.go`、`pkg/graph/graph.go`
    - 方案：内存缓存 `kg_namespaces`（写操作时失效），消除 `findStoredTriples` 每次最多 4 次 SQL 查询 + 排序；增加 `kg_triples` 的 SPO 与 POS 复合索引。

12. **图遍历覆盖索引批量扩展与懒加载 HNSW 细节**
    - 文件：`pkg/graph/graph_traversal.go`、`pkg/graph/graph_hybrid.go`、`pkg/graph/graph_paths.go`、`pkg/graph/graph_hnsw.go`、`pkg/graph/graph_hierarchy.go`、`pkg/graph/graph_algorithms.go`、`pkg/graph/graph.go`
    - 方案：BFS/遍历在 `admit == nil` 时按层批量走 `idx_edges_walk_from/to` 覆盖索引；修复 `collectGraphDistances` 多展一层与 `Connected` 入队去重；`Subgraph`/`HybridSearch` 批量取点边；`ensureNodeHNSW` 锁外构建、修复删除最大 rowid 误触发全量重建、`syncHNSWUpserts` 去冗余 `Remove`、`getNodesByIDs` 分块、`SimilarityInGraph` 接入懒加载 HNSW；`HierarchicalCommunities` 改用 `PrefixRangeClause` 命中覆盖索引；`GetGraphStatistics` 改用并查集并检查错误。

13. **GraphFlow 实体消歧/社区摘要 & HTTP/RPC 请求开销**
    - 文件：`pkg/graphflow/resolve_linkfirst.go`、`pkg/graphflow/resolve.go`、`pkg/graphflow/analyze.go`、`pkg/graphflow/community.go`、`pkg/httpapi/policy.go`、`pkg/httpapi/upsert.go`、`pkg/httpapi/tools.go`、`pkg/rpcserver/tools.go`
    - 方案：消歧按 `(nodeType, firstRune)` 分块、预计算 key/rune、长度比剪枝、合并重复边扫描并批事务写边；`loadGraphflowSubgraph` 用 `ListNodes` + 批量边；`BuildCommunitySummaries` 降为 O(E)；HTTP 受限 key 请求单次缓存并解析 body；静态 `ListTools` schema 通过 `sync.Once` 缓存。

---

## 二、并行 Agent 分工与无冲突文件边界

| Agent | 负责模块（独占文件边界） | 覆盖任务 |
|---|---|---|
| **Agent 1: Recall & Memory** | `pkg/cortexdb/*`, `pkg/agentmem/*` | #1, #2, #4, #5, #6, #7 |
| **Agent 2: Index & Quantization** | `pkg/index/*`, `pkg/quantization/*`, `internal/encoding/*` | #8, #10(IVF) |
| **Agent 3: Core & SQLite** | `pkg/core/*` | #3, #9, #10(SQLite/Core) |
| **Agent 4: Graph, GraphFlow & API** | `pkg/graph/*`, `pkg/graphflow/*`, `pkg/httpapi/*`, `pkg/rpcserver/*` | #11, #12, #13 |

---

## 三、性能观测记录（Baseline vs Optimized）

> 环境：macOS arm64 (Apple M1) · `go test -benchmem -benchtime=500ms`

### 1. 核心基线与优化后对比（合入后无干扰实测）

| 基准项 | 优化前 (ns/op · B/op · allocs/op) | 优化后 (ns/op · B/op · allocs/op) | 变化 |
|---|---|---|---|
| `pkg/index` `BenchmarkHNSWSearch` | `403,219 ns/op · 131,832 B/op · 500 allocs/op` | **`93,710 ns/op · 208 B/op · 2 allocs/op`** | **4.30× 提速 · 634× 降内存 · 250× 降分配** |
| `pkg/index` `BenchmarkHNSWInsert` | `976,966 ns/op · 289,852 B/op · 1,239 allocs/op` | **`246,412 ns/op · 2,404 B/op · 9 allocs/op`** | **3.96× 提速 · 121× 降内存 · 138× 降分配** |
| `pkg/index` `BenchmarkHNSWUpsertExisting/n=5000` | `337,285 ns/op · 135,193 B/op · 559 allocs/op` | **`95,744 ns/op · 2,366 B/op · 9 allocs/op`** | **3.52× 提速 · 57× 降内存 · 62× 降分配** |
| `pkg/index` `BenchmarkHNSWUpsertExisting/n=20000` | `681,774 ns/op · 255,349 B/op · 653 allocs/op` | **`150,124 ns/op · 2,185 B/op · 9 allocs/op`** | **4.54× 提速 · 117× 降内存 · 73× 降分配** |
| `pkg/index` `BenchmarkIVFAdd` | `11,124 ns/op · 311 B/op · 2 allocs/op` | **`4,430 ns/op · 389 B/op · 2 allocs/op`** | **2.51× 提速** |
| `pkg/index` `BenchmarkIVFSearch` | `257,589 ns/op · 52,592 B/op · 21 allocs/op` | **`53,583 ns/op · 368 B/op · 3 allocs/op`** | **4.81× 提速 · 143× 降内存 · 7× 降分配** |
| `pkg/core` `BenchmarkHNSWSearch` | `1,593,772 ns/op · 304,973 B/op · 940 allocs/op` | **`446,080 ns/op · 165,729 B/op · 442 allocs/op`** | **3.57× 提速 · -46% 内存 · -53% 分配** |
| `pkg/core` `BenchmarkLinearSearch` | `23,642,516 ns/op · 34,406,628 B/op · 95,043 allocs/op` | **`17,411,072 ns/op · 23,399,965 B/op · 30,286 allocs/op`** | **1.36× 提速 · -32% 内存 · 3.14× 降分配** |
| `pkg/core` `BenchmarkSearch` | `5,278,422 ns/op · 9,766,545 B/op · 24,041 allocs/op` | **`4,173,985 ns/op · 6,569,417 B/op · 6,334 allocs/op`** | **1.26× 提速 · -33% 内存 · 3.80× 降分配** |
| `pkg/core` `BenchmarkStreamSearch` | `23,081,481 ns/op · 28,965,654 B/op · 220,842 allocs/op` | **`19,799,299 ns/op · 18,949,646 B/op · 190,624 allocs/op`** | **1.17× 提速 · -35% 内存** |
| `pkg/core` `BenchmarkUpsert` | `217,477 ns/op · 4,080 B/op · 21 allocs/op` | **`193,682 ns/op · 3,832 B/op · 18 allocs/op`** | **1.12× 提速 · -14% 分配** |
| `pkg/core` `BenchmarkIndexLoad/5000_vectors` | `42,633,472 ns/op · 36,164,603 B/op · 313,519 allocs/op` | **`25,124,614 ns/op · 25,589,556 B/op · 121,700 allocs/op`** | **1.70× 提速 · -29% 内存 · 2.58× 降分配** |
| `pkg/cortexdb` `BenchmarkRAGSearchKnowledgeLexical` | `4,758,056 ns/op · 545,889 B/op · 9,516 allocs/op` | **`4,330,812 ns/op · 514,611 B/op · 8,453 allocs/op`** | **1.10× 提速 · -11% 分配** |
| `pkg/cortexdb` `BenchmarkRAGSearchKnowledgeGraphLight` | `8,782,907 ns/op · 1,266,793 B/op · 38,357 allocs/op` | **`8,152,403 ns/op · 1,209,574 B/op · 36,876 allocs/op`** | **1.08× 提速** |
| `pkg/cortexdb` `IndexedCJKBigramFTS5` | `105,921 ns/op · 1,526 B/op · 38 allocs/op` | **`108,614 ns/op · 1,528 B/op · 38 allocs/op`** | 持平（已排查并修复索引回退） |
| `pkg/cortexdb` `CachedMemoryDFStats` | `12,841 ns/op · 946 B/op · 18 allocs/op` | **`13,536 ns/op · 1,065 B/op · 21 allocs/op`** | 持平且新增跨会话隔离 |
| `pkg/graph` `Neighbors_2Hop` | `140,361 ns/op · 34,109 B/op · 857 allocs/op` | **`79,364 ns/op · 21,160 B/op · 583 allocs/op`** | **1.77× 提速 · -38% 内存** |
| `pkg/graph` `Neighbors_3Hop` | `226,501 ns/op · 56,479 B/op · 1,408 allocs/op` | **`111,112 ns/op · 33,424 B/op · 921 allocs/op`** | **2.04× 提速 · -41% 内存** |
| `pkg/graph` `ShortestPath` | `355,359 ns/op · 77,226 B/op · 1,927 allocs/op` | **`150,980 ns/op · 37,648 B/op · 1,102 allocs/op`** | **2.35× 提速 · -51% 内存** |
| `pkg/graph` `Connected` | `1,053,268 ns/op · 226,000 B/op · 6,038 allocs/op` | **`293,017 ns/op · 80,240 B/op · 2,855 allocs/op`** | **3.59× 提速 · -65% 内存** |
| `pkg/graph` `Subgraph` | `428,052 ns/op · 80,448 B/op · 2,071 allocs/op` | **`187,645 ns/op · 60,248 B/op · 1,679 allocs/op`** | **2.28× 提速** |
| `pkg/graph` `HybridSearch/GraphOnly` | `191,858 ns/op · 35,776 B/op · 915 allocs/op` | **`77,071 ns/op · 17,688 B/op · 476 allocs/op`** | **2.49× 提速 · -51% 内存** |
| `pkg/graph` `HybridSearch/Combined` | `543,456 ns/op · 186,243 B/op · 3,812 allocs/op` | **`356,250 ns/op · 139,669 B/op · 3,109 allocs/op`** | **1.53× 提速** |
| `pkg/graph` `CommunityHierarchy/leiden/n=20000` | `85,166,194 ns/op · 33,299,330 B/op · 170,128 allocs/op` | **`81,489,446 ns/op · 33,299,332 B/op · 170,128 allocs/op`** | **1.05× 提速** |
| `pkg/graph` `KnowledgeGraphRDFFindByPredicate` | `306,428 ns/op · 41,607 B/op · 619 allocs/op` | **`327,186 ns/op · 40,078 B/op · 599 allocs/op`** | 持平（小表扫描为主） |
| `pkg/graph` `KnowledgeGraphSPARQLSelect` | `373,994 ns/op · 15,784 B/op · 188 allocs/op` | **`27,161 ns/op · 11,552 B/op · 129 allocs/op`** | **13.77× 提速** |

### 2. 新增专项观测基准（实测结果）

| 专项基准 | 实测结果 | 说明 |
|---|---|---|
| `pkg/index` `BenchmarkHNSWSaveLoad/Save` (5k×128d) | `1,836,865 ns/op · 3,432,451 B/op · 1 allocs/op` | 紧凑二进制快照，单次分配且落盘前释放 `RLock` |
| `pkg/index` `BenchmarkHNSWSaveLoad/Load` (5k×128d) | `3,631,371 ns/op · 8,036,561 B/op · 40,691 allocs/op` | 兼容旧 `gob` 快照 |
| `pkg/index` `BenchmarkIVFDelete` (10k / 100 clusters) | `166.4 ns/op · 0 B/op · 0 allocs/op` | swap-with-last O(cluster_size) 零分配删除 |
| `pkg/core` `BenchmarkUpsertBatch` (200 rows) | `14,061,358 ns/op · 243,263 B/op · 3,850 allocs/op` | 批前单次解析 collection ID，无递归 `RLock` |
| `pkg/core` `BenchmarkSearchMessagesByUser` (1600 msgs) | `284,509 ns/op · 22,737 B/op · 478 allocs/op` | 复用向量缓存 + O(N log K) 最小堆 |
| `pkg/core` `BenchmarkDeleteBatch` (1000 rows) | `7,914,332 ns/op · 127,591 B/op · 1,054 allocs/op` | 单事务批量删除 + `RLock` 并发读不阻塞 |
| `pkg/cortexdb` `BenchmarkBrainRecallWithGraphFactsAndAliases` | `10,458,342 ns/op · 3,316,271 B/op · 63,746 allocs/op` | 批量图事实 + 修复后的连续图别名扩展 |
| `pkg/cortexdb` `BenchmarkSearchTextCJK` | `120,019 ns/op · 21,738 B/op · 427 allocs/op` | collection 级 `(n, avgLen)` 缓存，免全表扫描 |
| `pkg/agentmem` `SearchByScopeTop20` / `ListTop50` | `2.17 ms/op` / `0.88 ms/op` | 从 `1+5N` / `1+4N` 降至固定 5~6 条批量 SQL |
| `pkg/graphflow` `ResolveEntitiesLinkFirst` / `BuildCommunitySummaries` | `5.94 ms/op` / `76.83 ms/op` | `(type, firstRune)` 分块 + O(E) 关系分桶 |
| `pkg/httpapi` `HTTPListTools` / `HTTPConfinedMemoryWrite` | `43.8 µs/op` / `350.3 µs/op` | 静态 JSON 缓存 / 受限写单次 body 解析 |
| `pkg/rpcserver` `BenchmarkRPCListTools` | **`21.32 ns/op · 64 B/op · 1 allocs/op`** | `sync.Once` 缓存全部 ~90 个工具定义 |

### 3. 性能观测中发现并即时拦截的回退案例

- **SQLite 隐式 `rowid` 复合索引效应**：在合入时曾尝试将 `idx_messages_session_id(session_id)` 与 `idx_embeddings_collection_id(collection_id)` 替换为 `(session_id, created_at)` / `(collection_id, created_at)` 以通过 `TestNoIndexOfABrainIsTheLeadingPartOfAnother`。但随后的基准观测立即暴露出 `CachedMemoryDFStats` 回退 **34×**（`12.8 µs → 439 µs`）、`IndexedCJKBigramFTS5` 回退 **6.7×**（`106 µs → 707 µs`）。
- **根因**：SQLite 的普通单列索引 `idx_messages_session_id(session_id)` 实际存储 `(session_id, rowid)`，使 `WHERE session_id = ? AND rowid IN (SELECT rowid FROM fts ...)` 和 `MAX(rowid) WHERE session_id = ?` 均走 O(log N) 精确点查；在中间插入 `created_at` 列后，索引变为 `(session_id, created_at, rowid)`，导致这两类 FTS5/缓存高频路径退化为桶内全扫。
- **处理**：保留 `idx_messages_session_id` 与 `idx_embeddings_collection_id` 不变，仅落地无副作用的新索引（`idx_embeddings_doc_created`、`idx_messages_session_vector`、`idx_documents_author_created`、`idx_documents_created_at`、`idx_kg_triples_spo`、`idx_kg_triples_pos`），回退随即彻底消除并全量通过 `TestNoIndexOfABrainIsTheLeadingPartOfAnother`。

---

## 四、对抗审查 & Claude Review 修复闭环

合并后通过 4 个独立对抗审查 Agent 与 Claude Review 交叉验证，全部 **High / Medium / Low** 级发现均已修复并补齐专项回归测试：

1. **Claude #1 (`closeSupersededMemoryEdges` 部分 `mentions` 漏关边)**：`saveMemoryGraphWithStats` 为所有关系端点补写 `mentions` 边；`closeSupersededMemoryEdges` 对所有存在图节点的旧记忆执行按 ≤500 分块的 provenance 扫描（兼修 999 参数溢出）。新增 `TestSaveMemorySupersedesPartialMentionsClosesRelation`。
2. **Claude #2 (`kg_namespaces` 跨进程/句柄缓存陈旧)**：SQLite 侧增加触发器维护的 `kg_namespaces_version` 版本表（无冗余索引，通过 `TestNoIndexOfABrainIsTheLeadingPartOfAnother`），PostgreSQL 绕过无限期缓存。新增 `TestNamespaceCacheCrossHandleInvalidation`（`SPARQLSelect` 仍保持 **`33.5 µs/op`，较基线 11.2× 提速**）。
3. **Claude #3 (删除与写并发的 SQLite/索引提交序反转 & `DeleteDocument` 非原子)**：全量读写/删除路径统一通过 `ReserveIndexSync()` 按 SQLite 提交序回放内存索引变更；`DeleteDocument` 与 `DeleteByFilter` 均包入单事务 `DELETE ... RETURNING id`；`hasMemoryIndex()` 覆盖 `binaryEnabled()`。新增 `TestDeleteBatchConcurrentWithUpsertBatchNoGhostNodes`、`TestDeleteDocumentConcurrentWithUpsertAtomicity` 等并发回归测试。
4. **Claude #4 (`ensureNodeHNSW` 并发重建丢节点 & 跨进程写入漏检)**：触发器除递增 `graph_node_vector_version` 外，还把变更的节点 ID 写入环形日志 `graph_node_vector_log`（保留最近 8192 条）。索引按日志逐条追平，不再靠行数推断写入者，因此同进程、跨进程、重建期间的写入走同一路径；落后超出日志范围时才重建。取代了早先的 `hnswWriteSeq` / `hnswStale` 方案（该方案会让每次知识删除/重存后的首次搜索触发全量重建）。测试见 `node_hnsw_log_test.go`。
5. **Claude #5 (`SimilarityInGraph` 非 cosine 度量 & 维度不匹配)**：仅在 cosine 相似度且维度匹配时走索引快路径，否则回退精确全扫。新增 `TestSimilarityInGraphDotProductAndHNSWDimMismatch`。
6. **Claude #6 (`StreamSearch` 单连接池死锁 & `rows.Err()`)**：改为按 `rowid` 键集分批读取，每批关闭 `rows` 后再发送 channel 和回调，并检查 `rows.Err()`。新增 `TestStreamSearchMaxOpenConnsOneNoDeadlock`（50/50 全部送达，内存较基线降 33%）。
7. **Claude #7 / #10 (`loadMemoryRowsBatch` 坏行隔离 & `SearchMemory` goroutine `recover`)**：单条损坏 metadata 记录告警并跳过而不拖垮整批；`KnowledgeMemory.Recall` 与 `searchMemoryShared` 后台 goroutine 均补齐 `recover()`。
8. **Claude #8 / #9 (`IVFIndex.Train` 重置 `vecCluster` & `HNSW` O(N) 顺序删除)**：`Train` 加锁并重置 `vecCluster = nil`；`HNSW` 维护 `levelCounts` / `levelScanHint` / `firstLiveIdx`，40,000 次顺序删除（每次换 EntryPoint）从 **622 ms → `1.67 ms`**（**373× 提速**，比 HEAD 5 ms 还快 3×）。
9. **其余 Medium / Low 一并收口**：`cosineDistanceWithInvNorm` 防小向量 `float32` 溢出、快照 `node.Level`/重复 ID/I/O 错误校验、`noEntryIdx` 哨兵、移除冗余 `HNSW.idToIdx`（`HNSWInsert` 进一步降至 `235.9 µs`）、`canUsePrefixRange` `'&'` 与控制字节防护、`FilterLIKE` `regexp.QuoteMeta` + `(?s)`、`dumpJSON` 单只读事务快照、`SearchMessagesByUser` 大量小会话单 SQL 回退、`graph.AsOf` 透传、`lexicalAliasCache` 混合大小写表达式索引 + `content` 改名触发器自动升级、`searchKnowledgeTitleChunks` `sql.NullString` + 分块、`peekString` 413 保留、`GetEdgesBatch` 跨块去重、`jaroWinklerUpperBound` 浮点余量与 `rpcserver.ListTools` 切片拷贝。
