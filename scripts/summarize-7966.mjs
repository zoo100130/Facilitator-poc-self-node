// Median (min–max) over the repeats of scripts/bench-7966.sh, as Markdown.
import { readdirSync, readFileSync } from "node:fs";
const dir = process.argv[2] ?? "results/eip7966";
const groups = new Map();
for (const f of readdirSync(dir).filter((f) => f.endsWith(".json")).sort()) {
  const key = f.replace(/-r\d+\.json$/, "");
  if (!groups.has(key)) groups.set(key, []);
  groups.get(key).push(JSON.parse(readFileSync(`${dir}/${f}`, "utf8")));
}
const cell = (rs, k, d, m = 1) => {
  const v = rs.map((r) => r[k] * m).sort((a, b) => a - b);
  return `${v[v.length >> 1].toFixed(d)} (${v[0].toFixed(d)}–${v.at(-1).toFixed(d)})`;
};
console.log("| Block | RTT | Mode | Send | n | Success % | P50 s | P95 s | P99 s | RPC/payment | Wallet hold ms | Peak open HTTP | Sync timeouts |");
console.log("|---|---|---|---|---|---|---|---|---|---|---|---|---|");
const num = (k) => k.match(/^b([\d.]+)-rtt(\d+)-(\w+)-(\w+)$/).slice(1);
for (const [k, rs] of [...groups].sort(([a], [b]) => {
  const x = num(a), y = num(b);
  return y[0] - x[0] || x[2].localeCompare(y[2]) || x[1] - y[1] || x[3].localeCompare(y[3]);
})) {
  const [b, rtt, mode, send] = num(k);
  console.log(`| ${b} s | ${rtt} ms | ${mode} | ${send} | ${rs.length} | ${cell(rs, "success_rate", 2, 100)} | ${cell(rs, "latency_p50_s", 3)} | ${cell(rs, "latency_p95_s", 3)} | ${cell(rs, "latency_p99_s", 3)} | ${cell(rs, "rpc_per_payment", 2)} | ${cell(rs, "avg_wallet_hold_s", 1, 1000)} | ${cell(rs, "peak_open_http", 0)} | ${rs.reduce((s, r) => s + (r.sync_timeouts ?? 0), 0)} |`);
}
