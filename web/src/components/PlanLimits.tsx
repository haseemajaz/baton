import { useState } from "react";
import { api, type PlanReading, type PlanWindow, type Tool } from "../api";
import { invalidate, useNow, useQuery } from "../lib";
import { CopyButton } from "./CopyButton";
import { agoShort, clock } from "./Links";

const TOOLS: { tool: Tool; label: string }[] = [
  { tool: "claude", label: "Claude" },
  { tool: "codex", label: "ChatGPT / Codex" },
];

const VIA: Record<string, string> = { status_line: "Claude Code status line", codex_log: "Codex session log" };

function windowLabel(w: PlanWindow): string {
  if (w.name === "five_hour") return "5-hour";
  if (w.name === "weekly" || w.name === "seven_day") return "Weekly";
  return w.name;
}

function level(pct: number, warn: number, block: number): "ok" | "high" | "full" {
  return pct >= block ? "full" : pct >= warn ? "high" : "ok";
}

function WindowMeter({ w, warn, block, now, label }: { w: PlanWindow; warn: number; block: number; now: number; label: string }) {
  const pct = Math.max(0, Math.min(100, w.used_pct));
  return (
    <div className="gauge gauge--sm" data-level={w.reset ? "ok" : level(pct, warn, block)} data-testid="plan-window">
      <div className="runrow__meta">
        <span>{windowLabel(w)}</span>
        <span className="num">
          {w.reset ? (
            <span className="muted" title={w.resets_at ? `reset at ${clock(w.resets_at, now)}` : undefined}>
              {Math.round(pct)} % before the reset, now reset
            </span>
          ) : (
            <>
              {Math.round(pct)} %{w.resets_at ? ` · resets ${clock(w.resets_at, now)}` : ""}
            </>
          )}
        </span>
      </div>
      <div
        className="gauge__track"
        role="meter"
        aria-label={`${label} ${windowLabel(w)} window used`}
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={Math.round(pct)}
        aria-valuetext={`${Math.round(pct)} %`}
      >
        <div className="gauge__fill" style={{ width: `${w.reset ? 0 : Math.max(pct > 0 ? 2 : 0, pct)}%` }} />
      </div>
    </div>
  );
}

function Reading({
  r,
  warn,
  block,
  now,
  label,
  onCleared,
}: {
  r: PlanReading;
  warn: number;
  block: number;
  now: number;
  label: string;
  onCleared: () => void;
}) {
  const high = r.windows.some((w) => !w.reset && w.used_pct >= warn);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const clear = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.clearPlanLimit(r.tool, r.source, r.limit_id);
      onCleared();
      invalidate();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <li className="plimit" data-testid="plan-reading" data-tool={r.tool} data-where={r.where}>
      <div className="plimit__head">
        <span className="badge wbadge" data-where={r.where === "VM" ? "vm" : "device"}>
          {r.where}
        </span>
        <span className="muted" style={{ fontSize: 12 }}>
          {VIA[r.via] ?? r.via}
          {r.limit_id && r.limit_id !== r.tool ? ` · ${r.limit_id}` : ""} · read {agoShort(r.at, now)}
        </span>
        {high && (
          <span className="badge badge--amber" data-testid="plan-warn">
            over {warn} %
          </span>
        )}
        <span className="spacer" />
        <button
          className="btn btn--ghost btn--sm"
          onClick={() => void clear()}
          disabled={busy}
          title="Remove this reading (if it is wrong or stale); the next reading from this source replaces it"
          aria-label={`Clear the ${label} reading from ${r.where}`}
        >
          Clear
        </button>
      </div>
      {error && (
        <p className="error-note" role="alert">
          Not cleared: {error}
        </p>
      )}
      {r.windows.length === 0 ? (
        <p className="empty">No window in this reading.</p>
      ) : (
        r.windows.map((w) => <WindowMeter key={w.name} w={w} warn={warn} block={block} now={now} label={label} />)
      )}
    </li>
  );
}

/**
 * Plan limits per tool and source: the 5-hour and weekly window use, when they reset, when the
 * reading was taken and where it came from. At the block threshold the dispatcher starts no new
 * run of that tool until the window resets.
 */
export function PlanLimits() {
  const q = useQuery(() => api.planLimits(), []);
  const now = useNow(30_000);
  const d = q.data;
  return (
    <section className="card" aria-labelledby="plan-h" data-testid="plan-limits">
      <div className="card__head">
        <h2 id="plan-h">Plan limits</h2>
        <p>
          Subscription windows as the tools report them. Warning at {d?.warn_pct ?? 80} %; at {d?.block_pct ?? 90} % no new agent run of
          that tool starts until the window resets.
        </p>
      </div>
      {q.error && !d && <p className="error-note">Could not load plan limits: {q.error}</p>}
      {!d && !q.error && <div className="skeleton" style={{ height: 140 }} />}
      {d && (
        <>
          {d.waits.length > 0 && (
            <ul className="planwaits" aria-label="Plan limit waits" style={{ marginTop: 0, marginBottom: 12 }}>
              {d.waits.map((w) => (
                <li key={`${w.tool}-${w.window}`}>{w.text}</li>
              ))}
            </ul>
          )}
          <div className="grid-2 plimits">
            {TOOLS.map(({ tool, label }) => {
              const rs = d.readings.filter((r) => r.tool === tool);
              return (
                <div key={tool} aria-label={label} role="group">
                  <h3 className="dpanel__sub" style={{ marginTop: 0 }}>
                    <span>{label}</span>
                  </h3>
                  {rs.length === 0 ? (
                    <p className="empty">
                      No reading yet.{" "}
                      {tool === "claude" ? (
                        <>
                          Claude readings come from the status line: <span className="mono">baton hooks install</span>{" "}
                          <CopyButton text="baton hooks install" label="Copy baton hooks install" />
                        </>
                      ) : (
                        "Codex readings come from its session logs."
                      )}
                    </p>
                  ) : (
                    <ul className="plimit-list">
                      {rs.map((r) => (
                        <Reading
                          key={`${r.source}-${r.limit_id}`}
                          r={r}
                          warn={d.warn_pct}
                          block={d.block_pct}
                          now={now}
                          label={label}
                          onCleared={q.reload}
                        />
                      ))}
                    </ul>
                  )}
                </div>
              );
            })}
          </div>
          {d.notes.map((n) => (
            <p key={n} className="muted" style={{ fontSize: 12, margin: "8px 0 0" }} data-testid="plan-note">
              {n}
            </p>
          ))}
        </>
      )}
    </section>
  );
}
