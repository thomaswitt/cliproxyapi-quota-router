const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const path = require("node:path");
const { test } = require("node:test");
const vm = require("node:vm");

const pricing = readFileSync(path.join(__dirname, "../web/pricing.js"), "utf8");
const { estimateUSD, tokenBreakdown } = vm.runInNewContext(pricing + "\n({ estimateUSD, tokenBreakdown })");
const claude = { provider: "claude", model: "claude-opus-5-5" };
const codex = { provider: "codex", model: "gpt-6.2-astra" };

test("the chart and price estimate share disjoint token counts even with partial data", () => {
  assert.deepEqual({ ...tokenBreakdown({}) }, { input: 0, output: 0, read: 0, write: 0 });
  const partial = { ...codex, cache_read_tokens: 200, cache_creation_1h_tokens: 50, input_tokens: 100 };
  const tokens = tokenBreakdown(partial);
  assert.deepEqual({ ...tokens }, { input: 0, output: 0, read: 200, write: 50 });
  assert.equal(estimateUSD(partial, tokens), 1080 / 1e6);
});

test("Claude prices reads, 5m and 1h writes separately without double-counting reasoning", () => {
  const row = {
    ...claude, input_tokens: 100, output_tokens: 50, reasoning_tokens: 40,
    cache_read_tokens: 200, cached_tokens: 200, cache_creation_tokens: 60,
    cache_creation_5m_tokens: 40, cache_creation_1h_tokens: 20,
  };
  assert.equal(estimateUSD(row), (400 + 1000 + 40 + 200 + 160) / 1e6);
  assert.equal(estimateUSD({ ...row, model: "claude-sonnet-5-5" }), (200 + 500 + 20 + 100 + 80) / 1e6);
  assert.equal(estimateUSD({ ...row, cache_creation_tokens: 0 }), estimateUSD(row));
});

test("unclassified writes use the short rate and Claude's cached write alias adds no reads", () => {
  const row = { ...claude, cache_creation_tokens: 30, cached_tokens: 30 };
  assert.equal(estimateUSD(row), 150 / 1e6);
  assert.equal(estimateUSD({ ...row, cache_creation_1h_tokens: 99 }), 240 / 1e6);
});

test("Claude 5.6 exact IDs use the verified base rates for all five token categories", () => {
  for (const [model, rates] of [
    ["claude-opus-5-6", [4, 20, 0.2, 5, 8]],
    ["claude-sonnet-5-6", [2, 10, 0.1, 2.5, 4]],
  ]) {
    const categories = ["input_tokens", "output_tokens", "cache_read_tokens",
      "cache_creation_5m_tokens", "cache_creation_1h_tokens"];
    assert.deepEqual(categories.map(field => estimateUSD({ provider: "claude", model, [field]: 1e6 })), rates);
    assert.equal(estimateUSD({ provider: "claude", model: model + "-preview", input_tokens: 1e6 }), null);
  }
});

test("Codex cache reads and writes are subsets of input, including dated model IDs", () => {
  const row = {
    ...codex, input_tokens: 1e6, output_tokens: 1e6, reasoning_tokens: 100,
    cached_tokens: 500000, cache_creation_tokens: 300000, cache_creation_1h_tokens: 100000,
  };
  assert.equal(estimateUSD(row), 45.8);
  assert.equal(estimateUSD({ ...row, model: "gpt-5.4-2026-03-05" }), 16.375);
  assert.equal(estimateUSD({ ...codex, model: "gpt-5.5-pro", input_tokens: 1e6 }), 30);
});

test("unrecognized or unitemized usage has no estimated price", () => {
  assert.equal(estimateUSD({ ...claude, total_tokens: 123 }), null);
  assert.equal(estimateUSD({ ...claude, model: "claude-opus-5-55", input_tokens: 1 }), null);
  assert.equal(estimateUSD({ ...claude, provider: "codex", input_tokens: 1 }), null);
  assert.equal(estimateUSD({ ...codex, model: "gpt-5.5-pro", cached_tokens: 100 }), null);
});

test("summing mixed cache fields before pricing produces the same cost as separate periods", () => {
  const explicit = { ...codex, input_tokens: 200, cache_read_tokens: 100, cache_creation_tokens: 50 };
  const fallback = { ...codex, input_tokens: 140, cached_tokens: 80, cache_creation_5m_tokens: 20 };
  const merged = { ...explicit, input_tokens: 340, cached_tokens: 80, cache_creation_5m_tokens: 20,
    extra_read_tokens: 80, extra_write_tokens: 20 };
  assert.deepEqual({ ...tokenBreakdown(merged) }, { read: 180, write: 70, input: 90, output: 0 });
  assert.ok(Math.abs(estimateUSD(merged) - estimateUSD(explicit) - estimateUSD(fallback)) < 1e-12);
});
