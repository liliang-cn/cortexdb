# CortexDB for Pi

Pi extension that recalls from the shared brain before each turn, adds what the brain knows about a file when Pi reads or writes it, and captures the session when Pi shuts it down.

The text goes into the `cortexdb` system-prompt section. The extension does not return `systemPrompt`: on Pi 1.5 and later that freezes the prompt and drops the `<mcp_servers>` section.

It uses the hook scripts in `plugins/cortexdb/bin` (`cortexdb-session-start`, `cortexdb-recall`, `cortexdb-file-context`, `cortexdb-session-end`). Auto-recall follows the same on/off switch as the other hosts (`cortexdb-recall --enable`). Capture still needs `CORTEXDB_LLM_*`.

Install from a clone, so the extension can see those scripts:

```bash
mkdir -p ~/.pi/agent/extensions
ln -s /path/to/CortexDB/plugins/pi-cortexdb ~/.pi/agent/extensions/cortexdb
```

If the extension is copied away from the repository, set `CORTEXDB_PLUGIN_BIN` to the directory that contains `cortexdb-mcp` and the hook scripts.

The extension also registers the CortexDB MCP server. Do not add a second `cortexdb` entry in `~/.pi/agent/mcp.json`. OpenClaw's memory plugin and Hermes's memory provider are separate adapters; use one of them on those hosts instead of this extension.
