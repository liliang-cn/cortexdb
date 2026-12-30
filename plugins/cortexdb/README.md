# CortexDB — Claude Code, Codex, Antigravity & Grok Build plugin

Local-first AI memory and knowledge graph, packaged for **Claude Code**, **Codex** and **Antigravity** (`agy`) from one plugin directory. It bundles:

- **Skill** (`skills/cortexdb`) — guidance on CortexDB's layered API (`pkg/cortexdb`, `pkg/memoryflow`, `pkg/graphflow`, `pkg/importflow`, `pkg/connector`, `pkg/graph`, `pkg/core`), RAG, knowledge-graph, SPARQL/RDFS/SHACL, and MCP usage.
- **MCP server** — runs `cmd/cortexdb-mcp-stdio`, exposing live tools: `knowledge_save`, `knowledge_search`, `memory_save`, `memory_search`, `knowledge_graph_upsert`, `knowledge_graph_query`, `knowledge_graph_shacl_validate`, `knowledge_memory_recall`, `build_context`, and more.

The single directory carries four manifests — `.claude-plugin/plugin.json` (Claude Code), `.codex-plugin/plugin.json` (Codex), `.antigravity-plugin/plugin.json` (Antigravity) and `.grok-plugin/plugin.json` (Grok Build) — and a per-host MCP config (`.mcp.json` for Claude Code, `.mcp.codex.json` for Codex, `mcp_config.json` for Antigravity, `.mcp.grok.json` for Grok Build). The skill is shared.

**No Go toolchain required.** Both MCP configs invoke a launcher (`bin/cortexdb-mcp`) that, on first run, downloads the prebuilt MCP server binary for your OS/arch from the GitHub release, caches it in the plugin data dir, and execs it. Prebuilt targets: macOS (amd64, arm64), Windows (amd64, arm64), Linux (amd64, arm64).

## Install — Claude Code

With the `cortexdb` CLI, `cortexdb setup`. Or from the marketplace (this repository):

```shell
claude plugin marketplace add liliang-cn/cortexdb --sparse .claude-plugin plugins/cortexdb plugins/cortexdb-live
claude plugin install cortexdb@cortexdb
```

Or test locally without installing:

```bash
claude --plugin-dir ./plugins/cortexdb
```

## Install — Codex

The repo also ships a Codex marketplace at `.agents/plugins/marketplace.json`:

```bash
codex plugin marketplace add liliang-cn/cortexdb --sparse .agents --sparse plugins/cortexdb
codex plugin add cortexdb@cortexdb
```

In Codex, open `/hooks` and review and trust the CortexDB hooks to enable
session directives and automatic recall. Installing the plugin enables its MCP
tools, but does not automatically trust its hooks. Hooks that change after an
update need review again. See the [Codex hook documentation](https://learn.chatgpt.com/docs/hooks).

### Codex feedback

In the Codex CLI, open `/statusline`, choose **Choose a status line provider**, then **CortexDB**. Alternatively, set `status_line_provider = { server = "cortexdb", tool = "codex_activity" }` under `[tui]`. The footer shows model, reasoning, context usage, remaining five-hour and weekly limits when available, and the remote host and port or a local label. For a loopback tunnel, set `CORTEXDB_STATUS_ENDPOINT` to the upstream IP and port for display only. It adds the displayed thread’s latest recall counts, latency, save and capture status as hooks report them. Refreshes read local events only. Choose **Default status line** to switch back.

With trusted hooks and auto-recall enabled, Codex shows counts after deduplication and context limits, plus elapsed time. Successful direct MCP memory saves, updates and knowledge saves show a short scrubbed preview. Offline writes show pending sync. Session capture requires a configured model and at least three user turns. It runs in the background and reports once at the next enabled session start after completion.

Ask CortexDB “最近召回了什么”, “最近保存了什么”, “共享大脑状态” or “打开知识图谱”. You can also search for memories and request edits or deletion by ID. The read-only `codex_activity` tool keeps the latest 30 events per kind in the OS user cache under `cortexdb/codex-activity`, grouped by brain and remote credential. It stores IDs, timestamps and summaries without prompt or record text. Set `CORTEXDB_CODEX_FEEDBACK=0` to stop notices and new activity recording. Configure hooks and MCP with the same brain settings. Optional server variables `CORTEXDB_CLUSTER_NAME` and `CORTEXDB_NODE_NAME` supply labels for `brain_stats`.

For a source checkout, build with `go build -o /tmp/cortexdb-mcp ./cmd/cortexdb-mcp-stdio` and set `CORTEXDB_MCP_BIN` to that binary for both hooks and MCP. Released plugins use the matching versioned binary.

## Install — Antigravity

From a clone of this repository:

```bash
agy plugin install ./plugins/cortexdb
```

Antigravity loads this plugin through `.antigravity-plugin/plugin.json`, getting the skill, the MCP tools (`mcp_config.json`), `rules/AGENTS.md`, and the native root hook file `hooks.json` (backed by `bin/cortexdb-agy-hook`; `hooks/hooks.json` stays the Claude Code one):

- `SessionStart` injects the standing directive, the standing rules, and an index of this project's memories. The first session on a machine asks once whether to turn auto-recall on; `bin/cortexdb-recall --enable` records the answer.
- `PreInvocation` runs automatic recall on the first model call of each turn (`invocationNum == 0`) using `lastUserInput`, the previous reply from `transcriptPath`, and session-level deduplication (`conversationId`). Follow-up tool-loop invocations and image prompts are skipped.
- `Stop` converts Antigravity's `transcript.jsonl` into the capture format and launches `bin/cortexdb-session-end` in the background when `CORTEXDB_LLM_*` is set (debounced to every 3 new user turns or after 5 minutes with new turns, so turns are never blocked).

Antigravity runs plugin hooks outside the MCP server process, so `bin/cortexdb-agy-hook` reads `CORTEXDB_REMOTE`, `CORTEXDB_GRPC_TOKEN`, `CORTEXDB_MCP_BIN`, and `CORTEXDB_LLM_*` from the plugin's `mcp_config.json` (falling back to `~/.gemini/config/mcp_config.json` and `~/.claude/settings.json`) when the process does not already have them. Run `/hooks` in `agy` to verify that `cortexdb-memory` is active. Note that Antigravity's skill loader reads only the first 24,000 bytes of `SKILL.md`.

## Install — Grok Build

The repo ships a Grok marketplace at `.grok-plugin/marketplace.json`:

```bash
grok plugin marketplace add liliang-cn/cortexdb
grok plugin install cortexdb --trust
```

From a clone, without publishing:

```bash
grok plugin install ./plugins/cortexdb --trust
```

Grok Build's CLI loads the skill, the slash commands, and the MCP server (`bin/cortexdb-mcp`, same prebuilt binary as the other hosts). That CLI does not deliver `SessionStart` or `UserPromptSubmit` hook output into the prompt, so recall there is the agent calling `knowledge_memory_recall` (or `/recall`) and `memory_standing_rules`, not an injected context block. The Grok hook file (`hooks/hooks.grok.json`) still runs session-end capture and the file-context hook. File context follows the same on/off switch as auto-recall; turn it on with `bin/cortexdb-recall --enable`, because the one-time question is not shown.

## Install — Cursor

Cursor loads this plugin through `.cursor-plugin/plugin.json`. The hook file is `hooks/hooks.cursor.json` (Cursor's own format; `hooks/hooks.json` stays the Claude Code one):

- `sessionStart` injects the standing directive, the standing rules, and an index of this project's memories. The first session on a machine asks once whether to turn that on; `bin/cortexdb-recall --enable` records the answer.
- `postToolUse` on Read and Write adds what the brain already knows about that file. Cursor's `preToolUse` cannot inject context, so this runs after the read.
- `sessionEnd` captures the transcript into memories when `CORTEXDB_LLM_*` is set.

Cursor does not pass the MCP server's environment into a hook, so the Cursor wrappers read `CORTEXDB_REMOTE`, `CORTEXDB_GRPC_TOKEN`, and `CORTEXDB_LLM_*` from `~/.cursor/mcp.json` and `~/.claude/settings.json` when the process does not already have them. A prompt-by-prompt recall is not injected: Cursor's `beforeSubmitPrompt` hook can block a prompt and cannot add context. The session-start block tells the agent to call `knowledge_memory_recall` for that.

Pi, OpenClaw and Hermes use their own adapters: `plugins/pi-cortexdb`, `plugins/openclaw-cortexdb-memory` and `plugins/hermes-cortexdb-memory`.

To attach only the MCP server, without the plugin:

```bash
grok mcp add cortexdb -- /path/to/cortexdb-mcp
```

## Requirements

**No Go toolchain — ever.** The Claude Code, Codex, and Grok Build configs invoke the same launcher (`bin/cortexdb-mcp`), which fetches a static, prebuilt binary from the GitHub release (no CGO, no external services; storage is a single SQLite file). It needs only `curl` or `wget` on macOS/Linux and PowerShell on Windows (built in). If neither downloader is present, it prints the exact manual-download command and exits — it never requires or invokes Go.

### Windows

`.mcp.json` and `.mcp.grok.json` point at `bin/cortexdb-mcp` (the POSIX launcher), which covers macOS and Linux out of the box. On Windows, set the MCP server command to the bundled batch launcher instead:

```
${CLAUDE_PLUGIN_ROOT}/bin/cortexdb-mcp.cmd
```

## Configuration

| Env var | Default | Purpose |
| --- | --- | --- |
| `CORTEXDB_PATH` | `~/.cortexdb/cortexdb.db` | Path to the SQLite database file the MCP server opens. Defaults to a single **global** store shared by every project on the machine (the directory is created automatically; SQLite WAL makes concurrent sessions safe). Export it — e.g. to a project-local `.cortexdb/cortexdb.db` — to use a different file; it is inherited by the launched server. |
| `CORTEXDB_MCP_BIN` | _(unset)_ | Path to a local MCP server binary to run instead of downloading (e.g. a dev build). |
| `CORTEXDB_REMOTE` | _(unset)_ | `host:port` of a central `cortexdb-grpc` (plaintext, for loopback, a LAN or a tailnet), or `https://host[:port]` for one published behind a TLS-terminating proxy (port 443 by default). **Setting it switches the MCP server into shared-brain client mode**: it opens no local database and forwards every tool call to that one server, so Claude Code, Codex, VMs and other machines all use the same brain. See [Shared brain](#shared-brain-one-cortexdb-many-agents-and-machines). |
| `CORTEXDB_REMOTE_COPY` | _(unset)_ | `1` keeps a copy of the shared brain on this machine, to read while the brain cannot be reached. |
| `CORTEXDB_GRPC_TOKEN` | _(unset)_ | Bearer token for `CORTEXDB_REMOTE`; must match the token the server was started with. |
| `CORTEXDB_TOOLS` | `core` | Tools the MCP server lists: `core` (17 everyday tools, and `find_tools`, `call_read_tool`, `call_write_tool` to reach the others), `all`, or names and patterns such as `core,workflow_*`. |
| `CORTEXDB_RECALL_TOPK` | `3` | How many matched memories the auto-recall hook injects per prompt (see below). |
| `CORTEXDB_SESSION_CONTEXT_MAX` | `30` | How many of the project's memories the SessionStart index lists (see [Proactive memory](#proactive-memory-sessionstart)). |
| `CORTEXDB_SESSION_RULES_CHARS` | `2400` | How many characters the standing rules take at SessionStart. |
| `CORTEXDB_EMBED_BASE_URL` | _(unset)_ | OpenAI-compatible `/embeddings` base URL. **Setting it turns on semantic retrieval** (hybrid vector + lexical). Point it at any provider, including a local Ollama: `http://localhost:11434/v1`. `OPENAI_BASE_URL` is accepted as a fallback (parity with `cortexdb-grpc`). |
| `CORTEXDB_EMBED_MODEL` | `text-embedding-3-small` | Embedding model name (e.g. `embeddinggemma` for a local Ollama). |
| `CORTEXDB_EMBED_DIM` | `1536` | Embedding dimension — must match the model (e.g. `768` for `embeddinggemma`). |
| `CORTEXDB_EMBED_API_KEY` | _(unset)_ | API key for the embeddings endpoint (Ollama accepts any value). `OPENAI_API_KEY` is accepted as a fallback. |
| `CORTEXDB_LLM_BASE_URL` | _(unset)_ | Chat endpoint for **LLM graph distillation** and session capture; `cli://claude` uses your own `claude` command, with no API key. When set, `/cortexdb-graph` and `/cortexdb-import-memory` use an LLM to extract clean, typed entities and only explicitly-stated relations, instead of the deterministic heuristic (which can surface noisy candidates). A bare Ollama host (`http://localhost:11434`) uses the native `/api/chat` with `think:false` — fast and well-formed for reasoning models like `qwen3.5`; a `/v1` base uses OpenAI-compatible `/chat/completions`. |
| `CORTEXDB_LLM_MODEL` | `qwen3.5` | Chat model for graph distillation. |
| `CORTEXDB_LLM_API_KEY` | _(unset)_ | Bearer token for the OpenAI-compatible chat path (Ollama needs none). |
| `CORTEXDB_RERANK_BASE_URL` | _(unset)_ | Cross-encoder **reranker** endpoint. When set, retrieval (SearchKnowledge / GraphRAG / hybrid) reorders candidates with a real cross-encoder before the built-in MMR diversity pass — a semantic upgrade to the default lexical-overlap rerank. Calls the `/rerank` shape shared by Cohere, Jina, vLLM, and Hugging Face TEI, so a local `bge-reranker` via TEI (`http://localhost:8080`) or a hosted reranker both work. |
| `CORTEXDB_RERANK_MODEL` | _(unset)_ | Reranker model name (sent when set; TEI ignores it). |
| `CORTEXDB_RERANK_API_KEY` | _(unset)_ | Bearer token for the reranker endpoint (local TEI needs none). |
| `CORTEXDB_QUERY_REWRITE` | _(unset)_ | Set to `1`/`true` to enable **pre-retrieval query transformation** (multi-query rewrite + HyDE). When on **and** a chat LLM is configured (`CORTEXDB_LLM_BASE_URL`), `SearchKnowledge` expands the raw query into alternate phrasings and keywords (fused into lexical + graph recall) plus a hypothetical answer passage; with an embedder set, the semantic query vector is derived from that passage (HyDE) instead of the literal question. Best-effort: an LLM error silently falls back to the raw query. |

The server runs in **no-embedder (lexical) mode** by default — no API key required. RAG, knowledge graph, and memory tools all work without an embedder via lexical retrieval. Set `CORTEXDB_EMBED_BASE_URL` (plus model/dim) to enable semantic hybrid retrieval — e.g. against a local Ollama:

```bash
export CORTEXDB_EMBED_BASE_URL="http://localhost:11434/v1"
export CORTEXDB_EMBED_MODEL="embeddinggemma"
export CORTEXDB_EMBED_DIM="768"
export CORTEXDB_EMBED_API_KEY="ollama"   # any placeholder
```

Add an LLM to distill a **clean, typed knowledge graph** (used by `/cortexdb-graph` and `/cortexdb-import-memory`) instead of the deterministic extractor — e.g. `qwen3.5` on a local Ollama:

```bash
export CORTEXDB_LLM_BASE_URL="http://localhost:11434"   # native /api/chat, think:false
export CORTEXDB_LLM_MODEL="qwen3.5"
```

To make the global store explicit in a shell or MCP config, use:

```bash
export CORTEXDB_PATH="$HOME/.cortexdb/cortexdb.db"
```

## Shared brain — one CortexDB, many agents and machines

By default the MCP server opens a **local SQLite file**. Several processes on *one* machine (Claude Code + Codex + a script) share that file safely — SQLite runs in WAL mode. That does **not** extend across machines: a SQLite file on a network mount (NFS/SMB/virtiofs) is a corruption hazard, not a shared brain.

To give **Claude Code, Codex, a Lima VM, and agents in other VMs one shared brain**, run the database in exactly one place and let everyone else talk to it:

```
        ┌──────────────────────────────────────────────┐
        │  host that owns the file (e.g. your Mac)      │
        │  cortexdb-grpc  ──►  ~/.cortexdb/cortexdb.db  │
        └───────────────────────┬──────────────────────┘
                    gRPC (bearer token, over Tailscale/LAN/loopback)
        ┌───────────┬───────────┼───────────┬─────────────┐
   Claude Code    Codex     Lima VM    VM on Proxmox   any client
   (mcp --remote) (--remote) (--remote)  (OpenClaw)    (Rust/Py/Node)
```

**1. On the host that owns the database**, start the server (bind to a private address — loopback, LAN, or a Tailscale IP; never a public one):

```bash
export CORTEXDB_PATH="$HOME/.cortexdb/cortexdb.db"
export CORTEXDB_GRPC_ADDR="100.x.y.z:47821"   # Tailscale IP, or 127.0.0.1 for same-host only
export CORTEXDB_GRPC_TOKEN="$(openssl rand -hex 32)"   # keep this; every client needs it
cortexdb-grpc
```

**2. On every agent/machine**, point the MCP server at it instead of a local file:

```bash
export CORTEXDB_REMOTE="100.x.y.z:47821"
export CORTEXDB_GRPC_TOKEN="…the same token…"
```

That is the whole change — no other config. In this mode the MCP server opens no local database; it discovers the tool surface from the server at startup and proxies every call, so **all tools (current and future) work identically**, and every agent reads and writes the same memory and knowledge graph.

Notes:
- **Transport is plaintext**, so run it over loopback, a trusted LAN, or Tailscale — the token is what stops others on that network from reading the brain. Anyone with the token has full read/write access.
- **Embedder/LLM config lives on the server**, not the clients: set `CORTEXDB_EMBED_*` / `CORTEXDB_LLM_*` where `cortexdb-grpc` runs.
- **Auto-recall follows the shared brain.** The `UserPromptSubmit` hook (`--recall`) queries the remote when `CORTEXDB_REMOTE` is set, so injected memories come from the same brain the tools write to. Before this it always opened the local file — a silent failure that looks like working software: memories are injected, they are just frozen at whenever the machine switched over.
- **`--memory-html` and `--export-memory` follow the shared brain too** — they fetch every record over gRPC, so the dashboard and the Markdown export show what the tools actually write.
- The remaining one-shot modes (`--graph-html`, `--learn-path`, …) still act on a **local** database; run them on the host that owns the file, or point `CORTEXDB_PATH` at it there.
- **The brain may be out of reach.** New memories and knowledge are kept on this machine and sent when it answers again (`cortexdb outbox list`); other writes fail and say so. `CORTEXDB_REMOTE_COPY=1` also keeps a copy to read from meanwhile. See [the guide](../../docs/GUIDE.md#shared-brain--one-cortexdb-many-agents-and-machines).
- Other languages can join the same brain directly with the Rust/Python/Node `cortexdb-client` packages.

## Slash commands

| Command | What it does |
| --- | --- |
| `/remember <text>` | Save a fact / preference / decision to the brain (`memory_save`, or `knowledge_save` for reference knowledge). |
| `/recall <query>` | Search the brain for relevant memories + knowledge (`knowledge_memory_recall`) and summarize. |
| `/cortexdb-graph` | Render the brain's knowledge graph (entities, relations, documents) to an interactive HTML page and open it. Exports to `~/.cortexdb/graph/`; backed by `cortexdb-mcp --graph-html`. |
| `/cortexdb-import-memory` | Import what Claude Code and Codex already remember (memory notes, `CLAUDE.md`/`AGENTS.md`, Codex's memories, optionally past sessions) into the brain — local or shared. Backed by the `import_agent_memory` tool. |
| `/cortexdb-import-code` | Turn a codebase (**any language** — you are the extractor) into a code knowledge graph in its own isolated database, then open an interactive view. Answers "who implements X / who calls Y / what depends on Z / any dependency cycle?" as graph queries. Backed by `cortexdb-mcp --import-code-graph`. |
| `/cortexdb-export-memory` | Export all memories to Markdown files (one per memory with frontmatter + a `MEMORY.md` index), mirroring Claude Code's memory layout — human-readable, diffable, backup-friendly. Backed by `cortexdb-mcp --export-memory`. |
| `/cortexdb-memory-view` | Render all memory **records** to an interactive HTML dashboard — cards grouped by scope, newest first, with importance/expiry and live search — and open it. Complements `/cortexdb-graph` (entity graph) and `/cortexdb-export-memory` (Markdown). Backed by `cortexdb-mcp --memory-html`. |
| `/cortexdb-learn` | Turn study material (physics / chemistry / math / a foreign language, **any subject** — you are the extractor) into a **prerequisite** knowledge graph, then get an ordered study plan: "what must I learn before X?", "what can I study now?", "why am I stuck?". Backed by `cortexdb-mcp --import-learning-graph` / `--learn-path` / `--learn-next` / `--learn-mastered`. |
| `/cortexdb-graph-update` | Reconcile new text against the existing graph with an LLM — **add, correct and retract** facts, not just append. Shows the model the relevant existing subgraph (found lexically, **no embedder needed**) and applies the resulting edits. Always dry-run first; deletes need `--allow-delete`. Backed by `cortexdb-mcp --graph-update`. |
| `/cortexdb-global-search` | Answer whole-corpus / thematic questions ("what are the main themes?") via GraphRAG **global search**: detect the entity community hierarchy, write a report per community bottom-up, then map-reduce one level's reports into an answer. With `CORTEXDB_LLM_*` the reports and answer are the model's; without it the reports are deterministic and returned unsynthesised. Backed by the `global_search` MCP tool, or `cortexdb-mcp --global-search [--level N]`. |
| `/cortexdb-resolve-entities` | Resolve duplicate/alias entities: pairs scoring ≥ 0.95 (name similarity, shared neighbours, type agreement) are merged; 0.85–0.95 get a `possiblySame` edge held for review in `contract_needs_attention`. Acronyms/synonyms as candidates with `CORTEXDB_LLM_*`; `--merge-all` for the old unscored merge. Use `--dry-run` to preview. Backed by `cortexdb-mcp --resolve-entities`. |
| `/cortexdb-multi-hop` | Answer complex, multi-step questions that need chaining evidence ("who leads the team that owns X?") via **multi-hop retrieval**: retrieve → reason → retrieve, where the LLM decides each hop whether it has enough or issues a focused follow-up query. Needs `CORTEXDB_LLM_*`. Backed by `cortexdb-mcp --multi-hop`. |
| `/cortexdb-facts-asof` | Query the temporal knowledge graph "as of" a point in time: shows relation facts whose validity interval (`valid_from`..`valid_to`) contains the given RFC3339 instant (default now), optionally scoped by `--from` subject / `--type` predicate. Superseded/expired facts drop out. Backed by `cortexdb-mcp --facts-as-of`. |

## Proactive memory (SessionStart)

When auto-recall is enabled, a `SessionStart` hook injects a short standing directive each session so the assistant uses the brain **proactively** — recall relevant context before answering, and save durable preferences/decisions/facts without being asked. It respects the same on/off switch as auto-recall, so it stays silent on machines where you declined.

With it comes an index of what the brain knows about the project the session starts in (`cortexdb-mcp --session-context`): the project is the graph node of type `project` named like the working directory or its git repository (case and punctuation ignored, so `cortex-db` finds `CortexDB`), and the index lists the memories that mention it, newest first, one line each — id, date, first line — leaving out superseded ones. The first prompt of a session ("carry on", "what's left?") gives the per-prompt recall nothing to search on; this is what the agent knows before it. It is an index on purpose: the agent fetches the ones it needs whole with `memory_get` `memory_ids`. At most `CORTEXDB_SESSION_CONTEXT_MAX` (default 30) entries.

Before that index come the standing rules (`memory_standing_rules`): global memories of type `preference` or `rule` saved with importance 0.8 or more, still current, most important first, within `CORTEXDB_SESSION_RULES_CHARS` (default 2400) — "never use port 8080" reaches the agent when the prompt is "start a dev server", which shares none of its words. Rules tagged with another project are left out. The per-prompt recall does not repeat them, and when it finds a rule anyway it lists it first, marked `STANDING RULE`. A brain older than the tool gives no rules block and the rest is unchanged.

## Auto-recall (Claude Code and Codex)

The plugin ships a `UserPromptSubmit` hook (`hooks/hooks.json` → `bin/cortexdb-recall`) that searches the configured local or remote brain for memories relevant to what you just typed and injects the top matches into context. In Codex it runs after you trust the hook through `/hooks`.

It is built to stay out of the way:

- **Local or remote.** It uses `CORTEXDB_REMOTE` when configured, without requiring a local database. In local mode it looks for `$CORTEXDB_PATH` (else the global `~/.cortexdb/cortexdb.db`) and stays silent if that file does not exist.
- **Asked once.** The first time it runs on a machine with a database present, it asks (via Claude) whether you want auto-recall, and remembers your answer in `${XDG_CACHE_HOME:-~/.cache}/cortexdb/autorecall`.
- **Never blocks.** Any error — missing binary, query failure, no matches — exits silently so your prompt is never delayed.
- **Asked by what you typed, in its place.** The query is your prompt, the project the session works in, and the start of the last reply, so a follow-up such as "？" or "go ahead" is recalled for what it answers. A prompt with an image attached (`[Image #1]` in the CLI, an image block in the desktop app) is not recalled for: the hook cannot see the picture.
- **Bounded.** Injects at most `CORTEXDB_RECALL_TOPK` (default 3) snippets, and no hook's block exceeds 9,000 characters: Claude Code replaces a larger `additionalContext` with a short preview, so the model would receive none of it. Entries are dropped whole from the end, and the block says how many were left out.
- **Not repeated.** A memory the session was already given is not injected again for the next 20 prompts: whatever matches the project matches every prompt of a session about it, and the assistant still has the first copy. The record is per session, under the user cache directory (`cortexdb/recall-seen`), and is removed a week after the session's last prompt. The cortexdb-live mod does the same.

Toggle it any time:

```bash
${CLAUDE_PLUGIN_ROOT}/bin/cortexdb-recall --enable    # turn on
${CLAUDE_PLUGIN_ROOT}/bin/cortexdb-recall --disable   # turn off
```

## Search by meaning

By default the brain is searched by words. One command adds search by meaning, with a model that runs on your machine and needs no API key (219 MB, 12 languages including Chinese and English):

```bash
cortexdb model use multilingual
```

Without the `cortexdb` command, use the plugin's own: `/path/to/cortexdb/bin/cortexdb-mcp model use multilingual`. Restart your agent sessions afterwards. For a shared brain, run it where the server runs.

## Saving what a session decided (SessionEnd)

When a session ends, `bin/cortexdb-session-end` can have a model read its transcript and save the decisions, facts and preferences in it, so later sessions know them. It needs a model, and is off until there is one:

- **Your own `claude` command.** In Claude Code the plugin asks once whether to turn this on. No API key is needed: Haiku reads the scrubbed transcript through `claude`, one or two calls a session, counted against your plan. The yes covers Claude Code sessions only; Cursor, Codex and Grok sessions are not sent.
- **Any other model**, for every host: set `CORTEXDB_LLM_BASE_URL` and `CORTEXDB_LLM_MODEL`. It is used in place of the `claude` command.

```bash
${CLAUDE_PLUGIN_ROOT}/bin/cortexdb-session-end --enable cli://claude          # Haiku
${CLAUDE_PLUGIN_ROOT}/bin/cortexdb-session-end --enable cli://claude sonnet   # another model
${CLAUDE_PLUGIN_ROOT}/bin/cortexdb-session-end --disable                      # off, whatever is configured
```

The answer is kept in `${XDG_CACHE_HOME:-~/.cache}/cortexdb/autocapture`, and `cortexdb doctor` shows it under `capture`. The capture runs in the background after the session has ended and never delays the exit.

## Memories about files (PreToolUse)

A capture lists the files the session read and modified, named from their repository root (`pkg/cortexdb/brain.go`), and links each memory to the files it is about as entities of type `file`. A `PreToolUse` hook on `Read`, `Edit` and `Write` (`bin/cortexdb-file-context` → `cortexdb-mcp --file-context`) then hands the agent the current memories about a file before it opens it — "the race in CachedEmbedder was fixed with a mutex on 2026-10-13" before it reads the code, not after it has worked it out again. Each file is looked up once per session, a file the brain knows nothing about adds nothing, and the block is capped at 3,000 characters. It follows the auto-recall switch.

## Privacy: `<private>` and credentials

A memory also remembers what its files held when it was saved. When one of them is different now, the recall and the file's list of memories say `CODE CHANGED since`, with the `git diff` command that shows what changed.

What a capture sends to the model that distils it, and what it saves, is scrubbed first:

- **`<private>…</private>`** — anything you wrap in these tags is removed before the session is distilled, in your messages and the assistant's. An unclosed tag hides the rest of that message.
- **Credentials** in the shapes they are issued in — `sk-…` API keys, GitHub `ghp_`/`github_pat_` tokens, AWS `AKIA…` keys, Slack `xox…`, Google `AIza…`, npm tokens, `Bearer` tokens, PEM private keys, and `password=`/`token:`/`API_KEY="…"` settings — become `[REDACTED]`; the setting's name is kept. Commit hashes and UUIDs are left alone.

The same scrubbing covers Codex and DeepSeek Harness sessions, `import_agent_memory`'s session import, and the cortexdb-live mod's capture. A fact that repeats a current memory word for word (case and punctuation aside) is not saved again.

## Diagnose startup and memory

Run the installed plugin's launcher (replace the path with your plugin directory):

```bash
/path/to/cortexdb/bin/cortexdb-mcp --doctor
/path/to/cortexdb/bin/cortexdb-mcp --doctor --self-test
```

The JSON report shows the running binary version, resolved local database or
remote address, auto-recall setting, and database integrity or authenticated
remote tool discovery. Tokens are never printed. A missing local brain is
reported as `not_initialized` and is not created. Connection or database errors
exit nonzero. `--self-test` additionally checks memory write, close, reopen and
lexical recall in a temporary database, leaving the configured brain untouched.
Hook trust is set in Codex `/hooks`.
This command requires v2.119.0 or a newer release binary.

## Usage

Once installed, the skill auto-activates when you work with CortexDB, embeddings, RAG, knowledge graphs, SPARQL, or MCP memory tools. The MCP tools appear under the `cortexdb` server and are callable directly by Claude.
