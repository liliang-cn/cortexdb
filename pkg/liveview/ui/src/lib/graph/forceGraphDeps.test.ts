import { afterEach, describe, expect, it, vi } from "vitest";

describe("3d-force-graph dependency alignment", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("evaluates 3d-force-graph bindings against three-forcegraph and three-render-objects", async () => {
    vi.stubGlobal("window", {});
    const mod = await import("3d-force-graph");
    expect(typeof mod.default).toBe("function");
  });
});
