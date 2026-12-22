import { useState } from "react";
import { api, type CostReport } from "../api";
import { AgentMetrics } from "../components/AgentMetrics";
import { StackedBars } from "../components/Bars";
import { WhereBadge } from "../components/Links";
import { PlanLimits } from "../components/PlanLimits";
import { Sparkline } from "../components/Sparkline";
import { compact, href, timeAgo, usd, useQuery } from "../lib";

const FAMILY: Record<string, { label: string; color: string }> = {
  opus: { label: "Opus", color: "#338ced" },
  sonnet: { label: "Sonnet", color: "#e76624" },
  haiku: { label: "Haiku", color: "#00a888" },
  gpt: { label: "GPT (Codex)", color: "#d28e05" },
  other: { label: "Other", color: "#6f6888" },
};
const FAMILY_ORDER = ["opus", "sonnet", "haiku", "gpt", "other"];

function familyOf(key: string): string {
  const k = key.toLowerCase();
  if (k.includes("opus")) return "opus";
  if (k.includes("sonnet")) return "sonnet";
  if (k.includes("haiku")) return "haiku";
  if (k.includes("gpt") || k === "codex") return "gpt";
  return "other";
}

function famColor(f: string): string {
  return (FAMILY[f] ?? FAMILY.other!).color;
}

function famLabel(f: string): string {
  return (FAMILY[f] ?? { label: f }).label;
}

function KvBars({ r, colorFor }: { r: CostReport | undefined; colorFor: (k: string) => string }) {
  if (!r) return <div className="skeleton" style={{ height: 120 }} />;
  if (r.rows.length === 0) return <p className="empty">No usage in this range.</p>;
  const max = Math.max(...r.rows.map((x) => x.usd), 0.0001);
  return (
    <div className="kv">
      {r.rows.map((row) => (
        <div className="kv__row" key={row.key}>
          <span>
            {row.key}
            <span className="muted" style={{ fontSize: 12 }}>
              {" "}
              · {row.sessions} sessions
              {row.unpriced > 0 ? ` · ${row.unpriced} unpriced` : ""}
            </span>
          </span>
          <b className="num" style={{ fontWeight: 600 }}>
            {usd(row.usd)}
          </b>
          <div className="kv__bar" aria-hidden="true">
            <i style={{ width: `${(row.usd / max) * 100}%`, background: colorFor(row.key) }} />
          </div>
        </div>
      ))}
    </div>
  );
}

const RANGES = [
  { v: "7d", label: "7 days", days: 7 },
  { v: "14d", label: "14 days", days: 14 },
  { v: "30d", label: "30 days", days: 30 },
];

export function Costs() {
  const [since, setSince] = useState("7d");
  const days = RANGES.find((r) => r.v === since)?.days ?? 7;
  const byProject = useQuery(() => api.cost(since, "project"), [since]);
  const byModel = useQuery(() => api.cost(since, "model"), [since]);
  const byTool = useQuery(() => api.cost(since, "tool"), [since]);
  const top = useQuery(() => api.topSessions(since, 10), [since]);
  const tl = useQuery(() => api.timeline(days), [days]);
  const runs = useQuery(() => api.runHistory(since), [since]);

  const families = FAMILY_ORDER.filter((f) =>
    (byProject.data?.rows ?? []).some((r) => r.families?.some((x) => familyOf(x.family) === f)),
  );
  const sessions = (byProject.data?.rows ?? []).reduce((s, r) => s + r.sessions, 0);
  const unpriced = (byProject.data?.rows ?? []).reduce((s, r) => s + r.unpriced, 0);
  const anyWhere = (top.data?.sessions ?? []).some((s) => s.where);
  const error = byProject.error ?? byModel.error ?? byTool.error ?? top.error;

  return (
    <div className="view">
      <div className="view-head">
        <div>
          <h1>Costs</h1>
          <p>API-equivalent cost from Claude Code and Codex logs. Subscriptions cost the same either way; this shows where tokens go.</p>
        </div>
        <div className="seg" role="group" aria-label="Range">
          {RANGES.map((r) => (
            <button key={r.v} aria-pressed={since === r.v} onClick={() => setSince(r.v)}>
              {r.label}
            </button>
          ))}
        </div>
      </div>

      {error && (
        <p className="error-note" role="alert" style={{ marginBottom: 14 }}>
          Could not load costs: {error}
        </p>
      )}

      <PlanLimits />

      <div className="grid-2">
        <div className="card">
          <div className="card__head" style={{ alignItems: "flex-start" }}>
            <div>
              <h2>By project</h2>
              <p style={{ marginTop: 4 }}>
                <span className="num" style={{ fontSize: 26, fontWeight: 600, color: "var(--text)", letterSpacing: "-0.03em" }}>
                  {byProject.data ? usd(byProject.data.total_usd, 0) : "–"}
                </span>{" "}
                over {sessions} sessions{unpriced > 0 ? `, ${unpriced} messages unpriced` : ""}
              </p>
            </div>
            {tl.data && (
              <div className="spark">
              <Sparkline
                label={`Daily cost over the last ${days} days`}
                values={tl.data.days.map((d) => d.usd)}
                width={150}
                height={44}
                color="#338ced"
              />
              <span>Daily cost, {days} days</span>
              </div>
            )}
          </div>
          <div className="chart-legend" aria-label="Model families">
            {families.map((f) => (
              <span key={f}>
                <i style={{ background: famColor(f) }} />
                {famLabel(f)}
              </span>
            ))}
          </div>
          {byProject.data ? (
            byProject.data.rows.length ? (
              <StackedBars
                label="Cost by project, split by model family"
                format={(n) => usd(n)}
                rows={byProject.data.rows.map((r) => ({
                  key: r.key,
                  label: r.key,
                  total: r.usd,
                  segments: FAMILY_ORDER.flatMap((f) => {
                    const v = (r.families ?? []).filter((x) => familyOf(x.family) === f).reduce((s, x) => s + x.usd, 0);
                    return v > 0 ? [{ key: f, label: famLabel(f), value: v, color: famColor(f) }] : [];
                  }),
                }))}
              />
            ) : (
              <p className="empty">No usage in this range.</p>
            )
          ) : (
            <div className="skeleton" style={{ height: 260, marginTop: 12 }} />
          )}
        </div>
        <div>
          <div className="card">
            <div className="card__head">
              <h2>By model</h2>
            </div>
            <KvBars r={byModel.data} colorFor={(k) => famColor(familyOf(k))} />
          </div>
          <div className="card">
            <div className="card__head">
              <h2>By tool</h2>
            </div>
            <KvBars r={byTool.data} colorFor={(k) => (k === "codex" ? famColor("gpt") : "#8b70ff")} />
          </div>
        </div>
      </div>

      <div className="card">
        <div className="card__head">
          <h2>Most expensive sessions</h2>
          <p>Causes are parsed from the session log</p>
        </div>
        {!top.data ? (
          <div className="skeleton" style={{ height: 200 }} />
        ) : top.data.sessions.length === 0 ? (
          <p className="empty">No sessions in this range.</p>
        ) : (
          <div style={{ overflowX: "auto" }}>
            <table className="table">
              <thead>
                <tr>
                  <th>Project</th>
                  {anyWhere && <th>Where</th>}
                  <th>Model</th>
                  <th>Started</th>
                  <th className="r">Length</th>
                  <th className="r">Avg context</th>
                  <th className="r">Max context</th>
                  <th className="r">Cost (API-eq.)</th>
                  <th>Causes</th>
                </tr>
              </thead>
              <tbody>
                {top.data.sessions.map((s) => (
                  <tr key={s.id}>
                    <td className="nowrap" style={{ fontWeight: 550 }}>{s.project}</td>
                    {anyWhere && (
                      <td className="nowrap">
                        <WhereBadge where={s.where} />
                      </td>
                    )}
                    <td className="nowrap">
                      <span style={{ display: "inline-flex", alignItems: "center", gap: 7 }}>
                        <i
                          aria-hidden="true"
                          style={{ width: 8, height: 8, borderRadius: 2, background: famColor(familyOf(s.model)) }}
                        />
                        {s.model}
                      </span>
                    </td>
                    <td className="muted">{timeAgo(s.started)}</td>
                    <td className="r">{s.duration_min} min</td>
                    <td className="r">{compact(s.avg_context)}</td>
                    <td className="r">{compact(s.max_context)}</td>
                    <td className="r" style={{ fontWeight: 600 }}>
                      {usd(s.usd)}
                    </td>
                    <td>
                      {s.causes.map((c) => (
                        <span className="badge cause" key={c}>
                          {c}
                        </span>
                      ))}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>

      <AgentMetrics />

      <div className="card">
        <div className="card__head">
          <h2>Agent runs</h2>
          <p>Dispatched runs here and on the Mac; work projects with uploads off as day totals</p>
        </div>
        {runs.error ? (
          <p className="error-note" role="alert">Could not load runs: {runs.error}</p>
        ) : !runs.data ? (
          <div className="skeleton" style={{ height: 120 }} />
        ) : runs.data.runs.length === 0 && runs.data.totals.length === 0 ? (
          <p className="empty">
            No agent runs in this range. Runs start from Ready @agent items on the board.{" "}
            <a className="btn btn--sm" href={href("board")}>
              Open the board
            </a>
          </p>
        ) : (
          <div style={{ overflowX: "auto" }}>
            <table className="table">
              <thead>
                <tr>
                  <th>Project</th>
                  <th>Item</th>
                  <th>Where</th>
                  <th>Model</th>
                  <th>Size</th>
                  <th>State</th>
                  <th>Gates</th>
                  <th>Started</th>
                  <th className="r">Cost</th>
                </tr>
              </thead>
              <tbody>
                {runs.data.runs.map((r) => (
                  <tr key={(r.device || "here") + r.id} title={r.reason || r.summary || r.branch}>
                    <td className="nowrap" style={{ fontWeight: 550 }}>{r.project || r.project_id}</td>
                    <td className="nowrap">{r.item_id}</td>
                    <td className="muted">{r.device || "here"}</td>
                    <td className="nowrap">{r.model}</td>
                    <td>{r.size}</td>
                    <td>
                      <span className={r.state === "failed" ? "badge badge--red" : r.state === "merged" ? "badge badge--accent" : "badge"}>
                        {r.state}
                      </span>
                    </td>
                    <td className="muted">{r.gates || "–"}</td>
                    <td className="muted">{timeAgo(r.started)}</td>
                    <td className="r" style={{ fontWeight: 600 }}>{usd(r.usd)}</td>
                  </tr>
                ))}
                {runs.data.totals.map((t) => (
                  <tr key={t.device + t.project + t.day}>
                    <td className="nowrap" style={{ fontWeight: 550 }}>{t.project}</td>
                    <td className="muted">{t.day}</td>
                    <td className="muted">{t.device}</td>
                    <td className="muted" colSpan={4}>
                      totals only: {t.runs} runs, sessions {usd(t.usd)}
                    </td>
                    <td />
                    <td className="r" style={{ fontWeight: 600 }}>{usd(t.run_usd)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </div>
    </div>
  );
}
