"use strict";

// Base USD per million tokens, 2026-12-15, plus Claude 5.6 on 2026-12-23.
// The columns are input, output, cache read, 5-minute write and 1-hour write.
// Only exact model IDs qualify. We use ccusage's pinned LiteLLM data and
// its rules for missing write rates.
// https://github.com/ccusage/ccusage/blob/61271ec678b31137d112d03581962e820a2017fb/flake.lock
// https://github.com/ccusage/ccusage/blob/61271ec678b31137d112d03581962e820a2017fb/docs/guide/cost-modes.md
// Opus and Sonnet 5.6 use the LiteLLM snapshot ed11688350f75e7f41d202258d98fcd80349946b
// pinned by https://github.com/ccusage/ccusage/blob/604665151c24143c16f0905899d3428fd97ddd6a/flake.lock
// Keep this table valid JSON. The offline 5h calibration reads the same
// embedded rows as Statistics, without a second copy of the price list.
const claudePrices = [
  ["claude-haiku-4-5 claude-haiku-4-5-20251001", 1, 5, 0.1, 1.25, 2],
  ["claude-haiku-5-5", 0.1, 0.5, 0.01, 0.125, 0.2],
  ["claude-sonnet-4-5 claude-sonnet-4-5-20250929 claude-sonnet-4-6", 3, 15, 0.3, 3.75, 6],
  ["claude-sonnet-5", 2, 10, 0.2, 2.5, 4],
  ["claude-sonnet-5-5 claude-sonnet-5-6", 2, 10, 0.1, 2.5, 4],
  ["claude-opus-4-5 claude-opus-4-5-20251101 claude-opus-4-6 claude-opus-4-6-20260205", 5, 25, 0.5, 6.25, 10],
  ["claude-opus-4-7 claude-opus-4-7-20260416 claude-opus-4-8 claude-opus-5", 5, 25, 0.5, 6.25, 10],
  ["claude-opus-5-5 claude-opus-5-6", 4, 20, 0.2, 5, 8],
  ["claude-fable-5", 10, 50, 1, 12.5, 20],
  ["claude-fable-5-1", 10, 50, 0.25, 12.5, 20],
  ["claude-fable-5-2", 8, 40, 0.2, 10, 16]
];
const modelRates = new Map([
  ...claudePrices,
  ["gpt-5 gpt-5-2025-08-07 gpt-5-codex", 1.25, 10, 0.125, 1.25, 1.25],
  ["gpt-5-mini gpt-5-mini-2025-08-07 gpt-5.1-codex-mini", 0.25, 2, 0.025, 0.25, 0.25],
  ["gpt-5-nano gpt-5-nano-2025-08-07", 0.05, 0.4, 0.005, 0.05, 0.05],
  ["gpt-5-pro gpt-5-pro-2025-10-06", 15, 120, null, 15, 15],
  ["gpt-5.1 gpt-5.1-2025-11-13 gpt-5.1-codex gpt-5.1-codex-max", 1.25, 10, 0.125, 1.25, 1.25],
  ["gpt-5.2 gpt-5.2-2025-12-11 gpt-5.2-codex gpt-5.3-codex", 1.75, 14, 0.175, 1.75, 1.75],
  ["gpt-5.2-pro gpt-5.2-pro-2025-12-11", 21, 168, null, 21, 21],
  ["gpt-5.4 gpt-5.4-2026-03-05", 2.5, 15, 0.25, 2.5, 2.5],
  ["gpt-5.4-mini gpt-5.4-mini-2026-03-17", 0.75, 4.5, 0.075, 0.75, 0.75],
  ["gpt-5.4-nano gpt-5.4-nano-2026-03-17", 0.2, 1.25, 0.02, 0.2, 0.2],
  ["gpt-5.4-pro gpt-5.4-pro-2026-03-05 gpt-5.5-pro gpt-5.5-pro-2026-04-23", 30, 180, null, 30, 30],
  ["gpt-5.5 gpt-5.5-2026-04-23", 5, 30, 0.5, 5, 5],
  ["gpt-5.6 gpt-5.6-sol", 5, 30, 0.5, 6.25, 12.5],
  ["gpt-5.6-terra", 2, 12, 0.2, 2.5, 5],
  ["gpt-5.6-luna", 0.2, 1.2, 0.02, 0.25, 0.5],
  ["gpt-6-astra", 10, 50, 1, 12.5, 25],
  ["gpt-6-sol", 2, 10, 0.2, 2.5, 5],
  ["gpt-6-luna", 0.1, 0.5, 0.01, 0.125, 0.25],
  ["gpt-6.1-sol gpt-6.2-sol", 2, 10, 0.1, 2.5, 5],
  ["gpt-6.1-terra", 1, 5, 0.05, 1.25, 2.5],
  ["gpt-6.2-astra gpt-6.3-astra", 8, 40, 0.4, 10, 20],
].flatMap(([ids, ...rates]) => ids.split(" ").map(id => [id, rates])));

const tokenCount = n => Number.isFinite(n) && n > 0 ? n : 0;

function tokenBreakdown(row) {
  const codex = row.provider === "codex";
  // Claude's generic cached_tokens can contain writes when no cache was read.
  const read = (tokenCount(row.cache_read_tokens) + tokenCount(row.extra_read_tokens)) ||
    (codex ? tokenCount(row.cached_tokens) : 0);
  const write = (tokenCount(row.cache_creation_tokens) + tokenCount(row.extra_write_tokens)) ||
    tokenCount(row.cache_creation_5m_tokens) + tokenCount(row.cache_creation_1h_tokens);
  // Codex prompt tokens include both cache categories. Both providers count
  // reasoning in output.
  const input = Math.max(0, tokenCount(row.input_tokens) - (codex ? read + write : 0));
  return { input, output: tokenCount(row.output_tokens), read, write };
}

function estimateUSD(row, tokens = tokenBreakdown(row)) {
  const rates = modelRates.get(row.model);
  if (!rates || row.provider !== (row.model.startsWith("claude-") ? "claude" : "codex")) return null;
  const [inputRate, outputRate, readRate, shortRate, hourRate] = rates;
  const { input, output, read, write } = tokens;
  if (read && readRate == null) return null;
  if (!input && !output && !read && !write) return null;
  const longWrites = Math.min(write, tokenCount(row.cache_creation_1h_tokens));
  return (input * inputRate + output * outputRate + read * readRate +
    (write - longWrites) * shortRate + longWrites * hourRate) / 1e6;
}
