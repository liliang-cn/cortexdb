import assert from "node:assert/strict";
import test from "node:test";
import { EventEmitter } from "node:events";
import {
  appendFileNote,
  filePathFromInput,
  hookContext,
  isFileTool,
  parseExports,
  pluginBin,
  prepareTurn,
  runCommand,
} from "../index.mjs";

test("a turn writes a named section and does not replace the system prompt", () => {
  const sections = {};
  const patch = prepareTurn(sections, ["standing rules", "recall hits"]);
  assert.deepEqual(patch, {});
  assert.equal(sections.cortexdb, "standing rules\n\nrecall hits");
  assert.equal("systemPrompt" in patch, false);
});

test("an empty turn leaves the section map alone", () => {
  const sections = { mcp_servers: "keep" };
  assert.deepEqual(prepareTurn(sections, ["", ""]), {});
  assert.deepEqual(sections, { mcp_servers: "keep" });
});

test("hook output is read from either host field", () => {
  assert.equal(hookContext('{"additional_context":"from cursor"}\n'), "from cursor");
  assert.equal(
    hookContext('{"hookSpecificOutput":{"additionalContext":"from claude"}}'),
    "from claude",
  );
  assert.equal(hookContext(""), "");
  assert.equal(hookContext("not json"), "");
});

test("quoted exports keep the value and drop the quotes", () => {
  const env = parseExports("export CORTEXDB_REMOTE='127.0.0.1:47821'\nexport CORTEXDB_PATH=\"/tmp/brain.db\"\n");
  assert.equal(env.CORTEXDB_REMOTE, "127.0.0.1:47821");
  assert.equal(env.CORTEXDB_PATH, "/tmp/brain.db");
});

test("file tools accept Pi's lowercase names", () => {
  assert.equal(isFileTool("read"), true);
  assert.equal(isFileTool("Edit"), true);
  assert.equal(isFileTool("bash"), false);
  assert.equal(filePathFromInput({ path: "router.go" }), "router.go");
  assert.equal(filePathFromInput({ file_path: "a.go" }), "a.go");
});

test("a file note is appended to the tool result", () => {
  assert.deepEqual(appendFileNote([{ type: "text", text: "package main" }], "remembered"), [
    { type: "text", text: "package main" },
    { type: "text", text: "\n\nremembered" },
  ]);
});

test("a hook command returns the script's own stdout", async () => {
  const bin = pluginBin({});
  const script = "cortexdb-cursor-env";
  const child = new EventEmitter();
  child.stdout = new EventEmitter();
  child.stdin = { end() {} };
  child.kill = () => {};
  const pending = runCommand(bin, script, null, {}, () => child, 1000);
  child.stdout.emit("data", "export CORTEXDB_REMOTE='127.0.0.1:47821'\n");
  child.emit("close", 0);
  assert.equal(await pending, "export CORTEXDB_REMOTE='127.0.0.1:47821'\n");
});

test("the plugin bin defaults to the sibling cortexdb plugin", () => {
  assert.equal(pluginBin({ CORTEXDB_PLUGIN_BIN: "/opt/cortexdb/bin" }).endsWith("/opt/cortexdb/bin"), true);
  assert.match(pluginBin({}), /plugins\/cortexdb\/bin$/);
});
