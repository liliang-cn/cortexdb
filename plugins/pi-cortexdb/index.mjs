// CortexDB extension for the Pi coding agent.
//
// Pi can add context on every turn. The block goes into a named system-prompt
// section. Returning systemPrompt would freeze the prompt and drop Pi's own
// <mcp_servers> section, so this extension never does that.
//
// The hook scripts next to the Claude Code plugin do the recall, the file
// lookup and the capture. This file only decides where the text goes.

import { spawn } from "node:child_process";
import { accessSync, constants } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));

export function pluginBin(env = process.env, from = here) {
  if (env.CORTEXDB_PLUGIN_BIN) return env.CORTEXDB_PLUGIN_BIN;
  return join(from, "..", "cortexdb", "bin");
}

export function parseExports(text) {
  const env = {};
  for (const line of String(text || "").split("\n")) {
    const match = /^export ([A-Za-z_][A-Za-z0-9_]*)=(.*)$/.exec(line.trim());
    if (!match) continue;
    let value = match[2];
    if (value.startsWith("'") && value.endsWith("'")) {
      value = value.slice(1, -1).replace(/'\\''/g, "'");
    } else if (value.startsWith('"') && value.endsWith('"')) {
      value = value.slice(1, -1);
    }
    env[match[1]] = value;
  }
  return env;
}

export function hookContext(stdout) {
  const line = String(stdout || "").trim();
  if (!line) return "";
  try {
    const parsed = JSON.parse(line);
    return parsed.additional_context || parsed.hookSpecificOutput?.additionalContext || "";
  } catch {
    return "";
  }
}

export function isFileTool(name) {
  return /^(read|write|edit|multiedit|notebookedit)$/i.test(name || "");
}

export function filePathFromInput(input) {
  if (!input || typeof input !== "object") return "";
  return input.path || input.file_path || input.filePath || input.notebook_path || input.notebookPath || "";
}

// prepareTurn writes the memory block into Pi's section map and returns an
// empty patch. An empty patch leaves the rest of the prompt, including
// <mcp_servers>, for Pi to assemble.
export function prepareTurn(sections, parts) {
  const text = (parts || []).filter(Boolean).join("\n\n");
  if (sections && text) sections.cortexdb = text;
  return {};
}

export function appendFileNote(content, note) {
  if (!note) return content;
  const extra = { type: "text", text: `\n\n${note}` };
  if (Array.isArray(content)) return [...content, extra];
  if (typeof content === "string") return `${content}\n\n${note}`;
  return [extra];
}

function executable(path) {
  try {
    accessSync(path, constants.X_OK);
    return true;
  } catch {
    return false;
  }
}

export function runCommand(binDir, script, payload, env, spawnImpl = spawn, timeoutMs = 8000) {
  return new Promise((resolve) => {
    const command = join(binDir, script);
    if (!executable(command)) {
      resolve("");
      return;
    }
    let child;
    try {
      child = spawnImpl(command, [], { env, stdio: ["pipe", "pipe", "ignore"] });
    } catch {
      resolve("");
      return;
    }
    if (!child || !child.stdout) {
      resolve("");
      return;
    }
    let out = "";
    let settled = false;
    let timer;
    const finish = (value) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      resolve(value);
    };
    timer = setTimeout(() => {
      child.kill?.();
      finish(out);
    }, timeoutMs);
    child.stdout.on("data", (chunk) => {
      out += chunk;
    });
    child.on("error", () => finish(""));
    child.on("close", () => finish(out));
    child.stdin?.end(payload == null ? "" : JSON.stringify(payload));
  });
}

export function runHook(binDir, script, payload, env, spawnImpl = spawn, timeoutMs = 8000) {
  return runCommand(binDir, script, payload, env, spawnImpl, timeoutMs).then(hookContext);
}

export default function cortexdbExtension(pi) {
  let sessionText = "";
  let sessionLoaded = false;
  let hookEnv = process.env;

  pi.on("session_start", async (_event, ctx) => {
    sessionText = "";
    sessionLoaded = false;
    const bin = pluginBin();
    const mcp = join(bin, "cortexdb-mcp");
    if (executable(mcp)) {
      pi.registerMcpServer("cortexdb", { command: mcp });
    }
    const exportsText = await runCommand(bin, "cortexdb-cursor-env", null, process.env);
    hookEnv = { ...process.env, ...parseExports(exportsText) };
    const cwd = ctx.getCwd?.() || "";
    const sessionId = ctx.sessionManager?.getSessionId?.() || "";
    sessionText = await runHook(bin, "cortexdb-session-start", {
      cwd,
      session_id: sessionId,
      workspace_roots: cwd ? [cwd] : [],
    }, hookEnv);
    sessionLoaded = true;
  });

  pi.on("before_agent_start", async (event, ctx) => {
    const sections = event.systemPromptOptions?.sections;
    if (event.messageType !== "user" || !String(event.prompt || "").trim() || !sections) {
      return {};
    }
    const bin = pluginBin();
    const cwd = ctx.getCwd?.() || event.systemPromptOptions?.cwd || "";
    const sessionId = ctx.sessionManager?.getSessionId?.() || "";
    if (!sessionLoaded) {
      sessionText = await runHook(bin, "cortexdb-session-start", {
        cwd,
        session_id: sessionId,
        workspace_roots: cwd ? [cwd] : [],
      }, hookEnv);
      sessionLoaded = true;
    }
    const recall = await runHook(bin, "cortexdb-recall", {
      prompt: event.prompt,
      cwd,
      session_id: sessionId,
    }, hookEnv);
    return prepareTurn(sections, [sessionText, recall]);
  });

  pi.on("tool_result", async (event, ctx) => {
    if (!isFileTool(event.toolName)) return;
    const path = filePathFromInput(event.input);
    if (!path) return;
    const cwd = ctx.getCwd?.() || "";
    const sessionId = ctx.sessionManager?.getSessionId?.() || "";
    const note = await runHook(pluginBin(), "cortexdb-file-context", {
      cwd,
      session_id: sessionId,
      workspace_roots: cwd ? [cwd] : [],
      tool_name: event.toolName,
      tool_input: { path, file_path: path },
    }, hookEnv, spawn, 4000);
    if (!note) return;
    return { content: appendFileNote(event.content, note) };
  });

  pi.on("session_shutdown", async (_event, ctx) => {
    const transcript = ctx.sessionManager?.getSessionFile?.() || "";
    if (!transcript) return;
    const cwd = ctx.getCwd?.() || "";
    const sessionId = ctx.sessionManager?.getSessionId?.() || "";
    await runHook(pluginBin(), "cortexdb-session-end", {
      session_id: sessionId,
      transcript_path: transcript,
      cwd,
      workspace_roots: cwd ? [cwd] : [],
    }, hookEnv, spawn, 3000);
  });
}
