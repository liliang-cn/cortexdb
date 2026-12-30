# CortexDB

[![Go Reference](https://pkg.go.dev/badge/github.com/liliang-cn/cortexdb/v2.svg)](https://pkg.go.dev/github.com/liliang-cn/cortexdb/v2) [![CI](https://github.com/liliang-cn/cortexdb/actions/workflows/ci.yml/badge.svg)](https://github.com/liliang-cn/cortexdb/actions/workflows/ci.yml) [![codecov](https://codecov.io/gh/liliang-cn/cortexdb/branch/main/graph/badge.svg)](https://codecov.io/gh/liliang-cn/cortexdb) [![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

让你的编程 agent 共用一份记忆。跟 Claude Code 说一次，Codex、你的其他机器、下周的新会话就都知道了。

![CortexDB 实时视图：两次召回点亮图谱，然后是召回、本体页面和图书馆视图](docs/assets/img/live-view-zh.gif)

## 安装

```sh
brew install liliang-cn/tap/cortexdb    # Windows：winget install liliang-cn.CortexDB
cortexdb setup
```

`setup` 会连上 Claude Code、Codex 和 Grok Build，打开语义搜索，并导入它们已有的笔记。每一步都会先问你。

试一下：对 Claude Code 说「记住：我们每周二发布」，再问 Codex「我们哪天发布？」

**第二台机器**，大脑由 [`cortexdb-grpc`](docs/GUIDE_CN.md#共享大脑--一个-cortexdb多个-agent-和机器) 提供：

```sh
cortexdb --remote HOST:47821 --remote-token-file token.txt setup
```

<details>
<summary>不装 CLI，以及其他 agent</summary>

Claude Code：

```
claude plugin marketplace add liliang-cn/cortexdb --sparse .claude-plugin plugins/cortexdb plugins/cortexdb-live
claude plugin install cortexdb@cortexdb
```

Codex：

```
codex plugin marketplace add liliang-cn/cortexdb --sparse .agents --sparse plugins/cortexdb
codex plugin add cortexdb@cortexdb
```

在 Codex CLI 里打开 `/statusline` 选 CortexDB，底栏会显示连接的地址、召回条数、耗时、保存和捕获状态。

Grok Build：

```
grok plugin marketplace add liliang-cn/cortexdb && grok plugin install cortexdb --trust
```

Antigravity（`agy`），从本仓库 clone 安装：

```
agy plugin install ./plugins/cortexdb
```

Cursor 从 `.cursor-plugin/plugin.json` 加载同一插件。Pi、OpenClaw 和 Hermes 各自有适配器：`plugins/pi-cortexdb`、`plugins/openclaw-cortexdb-memory`、`plugins/hermes-cortexdb-memory`。另有 [DeepSeek Harness](plugins/dsh-cortexdb-memory/README.md)、[Obsidian](plugins/obsidian-cortexdb/README.md) 插件，以及 Rust、Python、Node 客户端（`cortexdb-client`）。

</details>

## 找得准不准

[LongMemEval](https://github.com/xiaowu0162/LongMemEval) 里全部 470 个有答案可找的问题，不用模型，不用 API key：

| | 前 5 条 | 前 10 条 |
| --- | --- | --- |
| 结果里有正确会话的问题 | 94.5% | 95.3% |
| 找到的正确会话（recall） | 87.1% | 90.4% |

这是检索得分，不是回答正确率，两者不能直接比。复现：`go run ./cmd/cortexdb-bench --fetch --dataset longmemeval --mode auto`

[和 claude-mem、mem0、Hindsight、Basic Memory 的对比（英文）](https://liliang-cn.github.io/cortexdb/compare.html)

## 能做什么

- **agent 记得住，代码改了还会提醒。** 偏好、决定、项目事实边做边记，下次提问前自动召回；关联了 git 文件的记忆在文件变动时会标出 `git diff` 命令；用 `recall_feedback` 标有用或噪音会影响后续排序。
- **一个大脑，多个 agent，断网也能写。** 所有 agent 和机器连同一个 `cortexdb-grpc`。服务端连不上时 MCP 照常启动，`memory_save` / `knowledge_save` 先落本地队列，恢复后按顺序补发（`cortexdb outbox list` / `outbox send`；开 `CORTEXDB_REMOTE_COPY=1` 会留一份本地只读副本）。
- **不占太多上下文。** `cortexdb serve` 默认只暴露 20 个常用 MCP 工具，而不是把 180 个定义（约 4.5 万 token）全塞进首轮；其余工具走 `find_tools`、`call_read_tool`、`call_write_tool`（设 `CORTEXDB_TOOLS=all` 可全部列出）。
- **看得见它记了什么。** 网页实时视图：图谱、每一次召回、每一处改动，手机上也能看。
- **不需要外部模型。** 不配 embedding 就能按词搜。要按语义搜，运行 `cortexdb model use multilingual`（或 `english`）：纯 Go 进程内跑嵌入模型并做按分融合，不需要 API key 或额外服务。
- **带记录的 agent 工作流。** 推理、执行、决策、校验节点组成 DAG，按命名策略推进，工具和记忆读写都有类型约束，每次调用都写进只追加的记录。
- **真正的知识图谱。** SPARQL、Cypher、本体、推理、历史版本，想深入就有。

## 在 Go 里用

```
go get github.com/liliang-cn/cortexdb/v2
```

```go
db, _ := cortexdb.Open(cortexdb.DefaultConfig("brain.db"))
brain := db.KnowledgeMemory()
brain.Remember(ctx, cortexdb.KnowledgeMemoryRememberRequest{MemoryID: "tabs", UserID: "alice", Content: "Alice 喜欢用 tab。"})
rec, _ := brain.Recall(ctx, cortexdb.KnowledgeMemoryRecallRequest{Query: "Alice 喜欢什么？", UserID: "alice"})
fmt.Println(rec.ContextPack.Text)
```

## 在 shell 里用

```
cortexdb remember "部署 key 每周轮换"
cortexdb search 部署 key 是怎么定的
cortexdb tool list
```

每个 MCP 工具都能在 shell 里调用，见[命令行](docs/GUIDE_CN.md#命令行)。

## 文档

[指南](docs/GUIDE_CN.md) · [插件](plugins/cortexdb/README.md) · [实时视图](docs/GUIDE_CN.md#实时视图) · [Claude Code mod](docs/GUIDE_CN.md#claude-code-mod) · [环境变量](docs/GUIDE_CN.md#环境变量) · [接入你的 agent](docs/INTEGRATION_CN.md) · [示例](examples/README.md) · [更新日志](CHANGELOG.md) · [English](README.md)

MIT
