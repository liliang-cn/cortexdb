import assert from "node:assert/strict";
import test from "node:test";
import { validateJsonSchemaValue, valueSchemaSpecToJsonSchema } from "@deepseek-ai/dsh-tools";
import { recallHits, searchOutputSchema } from "../lib/recall.js";

// The host converts the declared output to JSON Schema and checks every answer
// against it before the model sees it (#289): the same two calls here.
const schema = valueSchemaSpecToJsonSchema(searchOutputSchema);
const violations = (value) => validateJsonSchemaValue(schema, value, "value");

test("cortexdb_memory_search answers what it declares, graded hits included", () => {
  const hits = recallHits({
    memories: [
      { memory: { id: "m1", content: "Primary is node-b", grade: "verified", grade_why: "checked with drbdadm status" }, score: 0.8 },
      { memory: { id: "m2", content: "untagged" }, score: 0.4 },
    ],
    knowledge: [{ knowledge_id: "k1", title: "Deploy", snippet: "node-b", score: 0.5, metadata: { _grade: "ASSERTED", _why: "" } }],
    results: [{ knowledge_id: "k2", title: "Old server", snippet: "results field", score: 0.3 }],
  });
  assert.equal(hits.length, 4);
  assert.deepEqual(violations({ context: "pack", hits }), []);
  assert.equal(hits[0].grade, "verified");
  assert.equal(hits[2].grade, "asserted");
});

test("a grade the server sends as something other than text still validates", () => {
  const hits = recallHits({ knowledge: [{ knowledge_id: "k", title: "t", snippet: "s", metadata: { _grade: "held", _why: 3 } }] });
  assert.deepEqual(violations({ context: "", hits }), []);
  assert.equal(hits[0].gradeWhy, "3");
});

test("an undeclared field is still refused, so the schema keeps up with recallHits", () => {
  const [hit] = recallHits({ memories: [{ memory: { id: "m", content: "x" } }] });
  const found = violations({ context: "", hits: [{ ...hit, extra: "x" }] });
  assert.equal(found.length, 1);
  assert.match(found[0], /hits\[0\]\.extra" is not a declared property/);
});
