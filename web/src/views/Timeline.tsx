import { useState } from "react";
import { api } from "../api";
import { DayBars } from "../components/Bars";
import { toolLabel } from "../components/AgentCard";
import { WhereBadge } from "../components/Links";
import { MonoTile } from "../components/MonoTile";
import { usd, useQuery } from "../lib";

const C_DONE = "#8b70ff";
const C_DEC = "#d28e05";
const C_COST = "#338ced";

function dayLabel(date: string): { main: string; sub: string; short: string } {
  const d = new Date(`${date}T12:00:00Z`);
  return {
    main: d.toLocaleDateString("en-GB", { day: "numeric", month: "short" }),
    sub: d.toLocaleDateString("en-GB", { weekday: "long" }),
    short: d.toLocaleDateString("en-GB", { day: "numeric", month: "short" }),
  };
}

export function Timeline() {
  const [days, setDays] = useState(30);
  const q = useQuery(() => api.timeline(days), [days]);
  const data = q.data?.days ?? [];
  const totalDone = data.reduce((s, d) => s + d.done, 0);
  const totalDec = data.reduce((s, d) => s + d.decisions, 0);
  const totalUsd = data.reduce((s, d) => s + d.usd, 0);

  return (
    <div className="view">
      <div className="view-head">
        <div>
          <h1>Timeline</h1>
          <p>
            {q.data
              ? `${totalDone} items done, ${totalDec} decisions, ${usd(totalUsd, 0)} in the last ${days} days.`
              : "Per-day history of done items, decisions and cost."}
          </p>
        </div>
        <div className="seg" role="group" aria-label="Range">
          {[14, 30, 90].map((n) => (
            <button key={n} aria-pressed={days === n} onClick={() => setDays(n)}>
              {n} days
            </button>
          ))}
        </div>
      </div>

      {q.error && !q.data && (
        <p className="error-note" role="alert">
          Could not load the timeline: {q.error}
        </p>
      )}

      <div className="card">
        <div className="card__head">
          <h2>Throughput</h2>
          <div className="chart-legend">
            <span>
              <i style={{ background: C_DONE }} />
              Items done
            </span>
            <span>
              <i style={{ background: C_DEC }} />
              Decisions
            </span>
          </div>
        </div>
        {q.data ? (
          <DayBars
            label={`Items done and decisions per day, last ${days} days`}
            format={(n) => String(Math.round(n))}
            height={190}
            days={data.map((d) => {
              const l = dayLabel(d.date);
              return {
                key: d.date,
                label: `${l.sub}, ${l.main}`,
                short: l.short,
                segments: [
                  { key: "done", label: "Items done", value: d.done, color: C_DONE },
                  { key: "dec", label: "Decisions", value: d.decisions, color: C_DEC },
                ],
              };
            })}
          />
        ) : (
          <div className="skeleton" style={{ height: 190 }} />
        )}
      </div>

      <div className="card">
        <div className="card__head">
          <h2>Cost per day</h2>
          <p>API-equivalent, all tools</p>
        </div>
        {q.data ? (
          <DayBars
            label={`API-equivalent cost per day, last ${days} days`}
            format={(n) => `$${Math.round(n)}`}
            height={130}
            days={data.map((d) => {
              const l = dayLabel(d.date);
              return {
                key: d.date,
                label: `${l.sub}, ${l.main}`,
                short: l.short,
                segments: [{ key: "usd", label: "Cost", value: d.usd, color: C_COST }],
              };
            })}
          />
        ) : (
          <div className="skeleton" style={{ height: 130 }} />
        )}
      </div>

      <div className="card">
        <div className="card__head">
          <h2>By day</h2>
          <p>Newest first</p>
        </div>
        <div className="tl-days">
          {[...data]
            .reverse()
            .filter((d) => d.items.length > 0 || d.usd > 0 || (d.runs ?? []).length > 0)
            .map((d) => {
              const l = dayLabel(d.date);
              return (
                <div className="tl-day" key={d.date}>
                  <div className="tl-day__date">
                    {l.main}
                    <span>{l.sub}</span>
                  </div>
                  <div className="tl-day__items">
                    {d.items.length === 0 && <span className="muted">Nothing closed</span>}
                    {d.items.map((it, i) => (
                      <div key={`${it.project_id}/${it.id}/${i}`} style={{ display: "flex", alignItems: "center", gap: 6 }}>
                        <MonoTile name={it.project} size={20} />
                        <span className="mono">{it.id}</span>
                        <span>{it.title}</span>
                      </div>
                    ))}
                    {(d.runs ?? []).map((r, i) => (
                      <div
                        key={`run/${r.project_id}/${r.item_id}/${i}`}
                        style={{ display: "flex", alignItems: "center", gap: 6 }}
                        data-testid="timeline-run"
                      >
                        <MonoTile name={r.project} size={20} />
                        <span className="mono">{r.item_id}</span>
                        <span className="muted">
                          {toolLabel(r.tool)} run, {r.state}
                          {r.usd > 0 ? `, ${usd(r.usd)}` : ""}
                        </span>
                        <WhereBadge where={r.where} />
                      </div>
                    ))}
                    {d.done + d.decisions > d.items.length && (
                      <span className="muted" style={{ fontSize: 12 }}>
                        and {d.done + d.decisions - d.items.length} more
                      </span>
                    )}
                  </div>
                  <div className="tl-day__cost">{usd(d.usd)}</div>
                </div>
              );
            })}
        </div>
      </div>
    </div>
  );
}
