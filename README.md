# CortexDB

[![Go Reference](https://pkg.go.dev/badge/github.com/liliang-cn/cortexdb/v2.svg)](https://pkg.go.dev/github.com/liliang-cn/cortexdb/v2) [![CI](https://github.com/liliang-cn/cortexdb/actions/workflows/ci.yml/badge.svg)](https://github.com/liliang-cn/cortexdb/actions/workflows/ci.yml) [![codecov](https://codecov.io/gh/liliang-cn/cortexdb/branch/main/graph/badge.svg)](https://codecov.io/gh/liliang-cn/cortexdb) [![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](https://opensource.org/licenses/MIT)

Memory your coding agents share. Tell Claude Code something once, and Codex, your other machines and next week's session already know it.

![The CortexDB live view: two recalls light up the graph, then the Recalls and Ontology pages and the Library view](docs/assets/img/live-view-en.gif)

## Install

```sh
brew install liliang-cn/tap/cortexdb    # Windows: winget install liliang-cn.CortexDB
cortexdb setup
```

`setup` connects Claude Code, Codex and Grok Build, turns on search by meaning and imports the notes they already keep. It asks before each step.

Try it: tell Claude Code *"remember that deploys happen on Tuesday"*, then ask Codex *"when do we deploy?"*

**A second machine**, with the brain served by [`cortexdb-grpc`](docs/GUIDE.md#shared-brain--one-cortexdb-many-agents-and-machines):

```sh
cortexdb --remote HOST:47821 --remote-token-file token.txt setup
```

<details>
<summary>Without the CLI, and other agents</summary>

Claude Code:

```
claude plugin marketplace add liliang-cn/cortexdb --sparse .claude-plugin plugins/cortexdb plugins/cortexdb-live
claude plugin install cortexdb@cortexdb
```

Codex:

```
codex plugin marketplace add liliang-cn/cortexdb --sparse .agents --sparse plugins/cortexdb
codex plugin add cortexdb@cortexdb
```

In Codex CLI, `/statusline` → CortexDB shows the connected endpoint, recall counts, latency, saves and capture state in the footer.

Grok Build:

```
grok plugin marketplace add liliang-cn/cortexdb && grok plugin install cortexdb --trust
```

Antigravity (`agy`), from a clone of this repo:

```
agy plugin install ./plugins/cortexdb
```

Cursor loads the same plugin from `.cursor-plugin/plugin.json`. Pi, OpenClaw and Hermes have adapters under `plugins/pi-cortexdb`, `plugins/openclaw-cortexdb-memory` and `plugins/hermes-cortexdb-memory`. Also for [DeepSeek Harness](plugins/dsh-cortexdb-memory/README.md) and [Obsidian](plugins/obsidian-cortexdb/README.md), with Rust, Python and Node clients (`cortexdb-client`).

</details>

## How well it finds things

[LongMemEval](https://github.com/xiaowu0162/LongMemEval), all 470 questions that have an answer to find, with no model and no API key:

| | first 5 | first 10 |
| --- | --- | --- |
| Questions with a right session among the results | 94.5% | 95.3% |
| Right sessions found (recall) | 87.1% | 90.4% |

These score retrieval, not generated answers, so they do not compare with answer-accuracy scores. Reproduce: `go run ./cmd/cortexdb-bench --fetch --dataset longmemeval --mode auto`

[CortexDB beside claude-mem, mem0, Hindsight and Basic Memory](https://liliang-cn.github.io/cortexdb/compare.html)

## What you get

- **Agents remember, and notice stale code.** Preferences, decisions and project facts are captured as you work and recalled before the next prompt. Memories tied to git files flag when those files change (with the `git diff` command), and `recall_feedback` pushes useful records up and noise down.
- **One brain, many agents — even offline.** Point every agent and machine at one `cortexdb-grpc` server. If the server is unreachable, the MCP server still starts, queues `memory_save` and `knowledge_save` locally, and flushes them in order when it returns (`cortexdb outbox list` / `outbox send`; `CORTEXDB_REMOTE_COPY=1` keeps a local read copy).
- **Small tool footprint.** `cortexdb serve` lists 20 everyday MCP tools instead of ~180 (~45k tokens); `find_tools`, `call_read_tool` and `call_write_tool` reach the rest (`CORTEXDB_TOOLS=all` lists all of them).
- **See what it knows.** A live web view of the graph, every recall and every change, on desktop or phone.
- **No model required.** Search works by words from the start. `cortexdb model use multilingual` (or `english`) adds vector+keyword score fusion with an embedding model running in-process in pure Go, no API key or sidecar service.
- **Agent workflows with a record.** Reasoning, execution, decision and validation nodes in a DAG, advanced under a named policy, with typed tools, typed memory reads and writes, and an append-only record of every call.
- **A real knowledge graph.** SPARQL, Cypher, ontology, inference and history, if you want to go deeper.

## In Go

```
go get github.com/liliang-cn/cortexdb/v2
```

```go
db, _ := cortexdb.Open(cortexdb.DefaultConfig("brain.db"))
brain := db.KnowledgeMemory()
brain.Remember(ctx, cortexdb.KnowledgeMemoryRememberRequest{MemoryID: "tabs", UserID: "alice", Content: "Alice prefers tabs."})
rec, _ := brain.Recall(ctx, cortexdb.KnowledgeMemoryRecallRequest{Query: "what does Alice prefer?", UserID: "alice"})
fmt.Println(rec.ContextPack.Text)
```

## From a shell

```
cortexdb remember "the deploy key rotates weekly"
cortexdb search what did we decide about the deploy key
cortexdb tool list
```

Every MCP tool is callable from a shell; see [Command line](docs/GUIDE.md#command-line).

## Docs

[Guide](docs/GUIDE.md) · [Plugin](plugins/cortexdb/README.md) · [Live view](docs/GUIDE.md#the-live-view) · [Claude Code mod](docs/GUIDE.md#claude-code-mod) · [Environment variables](docs/GUIDE.md#environment) · [Integrating your agent](docs/INTEGRATION.md) · [Examples](examples/README.md) · [Changelog](CHANGELOG.md) · [中文](README_CN.md)

MIT
