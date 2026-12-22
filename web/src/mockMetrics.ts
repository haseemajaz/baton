import type { MetricsGroup, MetricsReport } from "./api";

type Counts = [open: number, inReview: number, merged: number, sentBack: number, discarded: number, failed: number, stopped?: number];

function group(name: string, c: Counts, medianSec: number, usd: number): MetricsGroup {
  const [open, in_review, merged, sent_back, discarded, failed, stopped = 0] = c;
  const decided = merged + sent_back + discarded + failed;
  const runs = decided + open + in_review + stopped;
  return {
    key: name,
    name,
    runs,
    open,
    in_review,
    merged,
    sent_back,
    discarded,
    failed,
    stopped,
    already_done: 0,
    decided,
    success_rate: decided >= 5 ? merged / decided : null,
    median_sec: runs > open ? medianSec : null,
    avg_usd: runs > open ? usd / (runs - open) : null,
    usd,
    usd_per_merged: merged ? usd / merged : null,
  };
}

/** GET /api/metrics; `empty` = nothing ran yet, `oneWeek` = the window lies in a single calendar week. */
export function metricsReport(days: number, empty: boolean, server: boolean, oneWeek: boolean): MetricsReport {
  const now = new Date();
  const from = new Date(now.getTime() - (days - 1) * 86_400_000);
  const monday = new Date(from.getTime() - ((from.getUTCDay() + 6) % 7) * 86_400_000);
  const starts: string[] = [];
  for (let t = monday.getTime(); t <= now.getTime(); t += 7 * 86_400_000) starts.push(new Date(t).toISOString().slice(0, 10));
  if (oneWeek) starts.splice(0, starts.length - 1);
  const base = { days, from: from.toISOString().slice(0, 10), min_decided: 5, truncated: false, egress_on: server, denied_days: Math.min(days, 60) };
  if (empty) {
    return {
      ...base,
      totals: group("", [0, 0, 0, 0, 0, 0], 0, 0),
      projects: [],
      engines: [],
      weeks: starts.map((start) => ({ start, runs: 0, merged: 0, usd: 0 })),
      other: { runs: 0, usd: 0 },
      denied_hosts: [],
    };
  }
  const k = days === 7 ? 1 : days === 30 ? 3 : 7;
  return {
    ...base,
    totals: group("", [1, 2, 9 * k, k, k, 2 * k, 1], 1080, 21.5 * k),
    projects: [
      group("website", [1, 1, 7 * k, k, 0, k, 1], 1140, 14 * k),
      group("order-tracker (Mac)", [0, 1, 2 * k, 0, k, k], 840, 7.5 * k),
    ],
    engines: [
      group("claude · claude-sonnet-5-5", [1, 1, 8 * k, k, 0, k, 1], 1020, 13 * k),
      group("codex · gpt-5.6-luna", [0, 1, k, 0, k, k], 1500, 8.5 * k),
    ],
    weeks: starts.map((start, i) => ({ start, runs: 5 + (i % 4) * 2, merged: 3 + (i % 4), usd: 9 + (i % 5) * 2.5 })),
    other: { runs: 6 * k, usd: 2.4 * k },
    denied_hosts: server
      ? [
          { host: "telemetry.example.com", times: 4 * k, last: new Date(now.getTime() - 3 * 3_600_000).toISOString() },
          { host: "cdn.example.com", times: k, last: new Date(now.getTime() - 26 * 3_600_000).toISOString() },
        ]
      : [],
  };
}
