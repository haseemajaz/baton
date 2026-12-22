import { useState, type ReactNode } from "react";
import { api, type DispatchStatus, type Run } from "../api";
import { href, invalidate, since, usd, useNow, type Query } from "../lib";
import { runEngine, shortModel, toolLabel } from "./AgentCard";
import { Icon } from "./Icon";
import { WhereBadge } from "./Links";
import { MonoTile } from "./MonoTile";
import type { LogTarget } from "./RunLog";

const TIMEOUT_MIN = { s: 20, m: 45, l: 90 } as const;

function level(frac: number): "ok" | "high" | "full" {
  return frac >= 1 ? "full" : frac >= 0.8 ? "high" : "ok";
}

export function Gauge({
  value,
  max,
  label,
  small,
  children,
}: {
  value: number;
  max: number;
  label: string;
  small?: boolean;
  children?: ReactNode;
}) {
  const frac = max > 0 ? value / max : 0;
  return (
    <div className={`gauge${small ? " gauge--sm" : ""}`} data-level={level(frac)}>
      {children}
      <div
        className="gauge__track"
        role="meter"
        aria-label={label}
        aria-valuemin={0}
        aria-valuemax={max}
        aria-valuenow={Math.round(value * 100) / 100}
        aria-valuetext={`${usd(value)} of ${usd(max, 0)}`}
      >
        <div className="gauge__fill" style={{ width: `${Math.min(100, Math.max(frac > 0 ? 2 : 0, frac * 100))}%` }} />
      </div>
    </div>
  );
}

function RunRow({ r, now, onLog }: { r: Run; now: number; onLog: (t: LogTarget) => void }) {
  return (
    <li className="runrow" data-testid="dispatch-run" data-run={r.id}>
      <div className="runrow__head">
        <MonoTile name={r.project} size={24} />
        <span className="runrow__title">
          <b>{r.project}</b> <span className="mono muted">{r.item_id}</span>
        </span>
        <span className="badge" title={r.model}>
          {runEngine(r)} · {shortModel(r.model)}
        </span>
        <WhereBadge where={r.where} />
      </div>
      <div className="runrow__branch">
        <Icon name="branch" size={13} />
        <span className="mono">{r.branch}</span>
        <button
          className="btn btn--sm runrow__log"
          aria-haspopup="dialog"
          aria-label={`Log of the run ${r.item_id} in ${r.project}`}
          onClick={() => onLog({ id: r.id, project: r.project, item_id: r.item_id })}
        >
          Log
        </button>
      </div>
      <Gauge value={r.usd} max={r.cap_usd} label={`${r.item_id} cost against its cap`} small>
        <div className="runrow__meta">
          <span>
            {since(r.started, now)} of {TIMEOUT_MIN[r.size] ?? 45}m
          </span>
          <span>
            {r.tool === "codex" ? "not priced" : usd(r.usd)} / {usd(r.cap_usd, 0)} cap
          </span>
        </div>
      </Gauge>
    </li>
  );
}

export function DispatchPanel({ q, onLog }: { q: Query<DispatchStatus>; onLog: (t: LogTarget) => void }) {
  const now = useNow(10_000);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const d = q.data;

  const toggle = async () => {
    if (!d) return;
    setBusy(true);
    setError(null);
    try {
      if (d.paused) await api.resumeDispatch();
      else await api.pauseDispatch();
      q.reload();
      invalidate();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const resetBreaker = async () => {
    setBusy(true);
    setError(null);
    try {
      await api.resetBreaker();
      q.reload();
      invalidate();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const br = d?.breaker;
  const stateText = !d
    ? ""
    : !d.enabled
      ? "Disabled"
      : d.draining
        ? "Draining for a deploy"
        : br?.tripped
          ? "Circuit breaker tripped"
          : d.paused
            ? "Paused"
            : d.reason
              ? d.reason[0]!.toUpperCase() + d.reason.slice(1)
              : d.running.length
                ? "Running"
                : "Idle";
  const stateKind = !d
    ? "idle"
    : !d.enabled
      ? "ended"
      : d.draining || br?.tripped || d.paused || d.reason
        ? "waiting"
        : d.running.length
          ? "working"
          : "idle";

  return (
    <section className="card dpanel" aria-labelledby="dispatch-h">
      <div className="card__head">
        <div className="dpanel__state">
          <h2 id="dispatch-h">Dispatcher</h2>
          {d && (
            <span className="spill dpanel__reason" data-state={stateKind} role="status" data-testid="dispatch-state" title={stateText}>
              {stateText}
            </span>
          )}
        </div>
        {d && d.enabled && (
          <button className="btn btn--sm" onClick={() => void toggle()} disabled={busy} aria-pressed={d.paused}>
            <Icon name={d.paused ? "play" : "pause"} size={15} />
            {d.paused ? "Resume" : "Pause"}
          </button>
        )}
      </div>

      {q.error && !d && <p className="error-note">Could not load the dispatcher: {q.error}</p>}
      {!d && !q.error && <div className="skeleton" style={{ height: 260 }} />}

      {d && (d.draining || br?.tripped || (br?.skipped.length ?? 0) > 0 || d.budget_error || (d.breaker?.waiting ?? 0) > 0) && (
        <div className="dpanel__alerts" role="status" aria-label="Why runs are not starting" data-testid="dispatch-hold-reasons">
          {d.draining && (
            <p data-testid="dispatch-draining">
              A deploy is draining the runs: nothing new starts until it is over (<span className="mono">baton drain off</span> if it is stuck).
            </p>
          )}
          {br?.tripped && (
            <p data-testid="breaker-tripped">
              <b>Circuit breaker tripped</b>: {br.reason}. No run, routine or autopilot step starts
              {br.next_probe ? ` until a health probe succeeds (next try ${new Date(br.next_probe).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })})` : ""}.{" "}
              <button className="btn btn--sm" onClick={() => void resetBreaker()} disabled={busy} data-testid="breaker-reset">
                Reset breaker
              </button>
            </p>
          )}
          {(br?.skipped ?? []).map((sk) => (
            <p key={sk.project_id} data-testid="breaker-skipped">
              <b>{sk.project}</b> is skipped: {sk.text}.{" "}
              {!br?.tripped && (
                <button className="btn btn--sm" onClick={() => void resetBreaker()} disabled={busy} data-testid="breaker-reset-project">
                  Reset
                </button>
              )}
            </p>
          ))}
          {(br?.waiting ?? 0) > 0 && (
            <p className="muted" data-testid="breaker-waiting">
              {br?.waiting} item{br?.waiting === 1 ? "" : "s"} back in Ready after an infrastructure failure, retried after a delay.
            </p>
          )}
          {d.budget_error && (
            <p data-testid="budget-error">
              <b>Spend could not be read</b> ({d.budget_error}): nothing starts until it can.
            </p>
          )}
        </div>
      )}

      {d?.egress?.enabled && (d.egress.denied ?? 0) > 0 && (
        <p className="muted" style={{ fontSize: 12, margin: "6px 0 0" }} data-testid="egress-denied">
          Agent network: {d.egress.denied} request{d.egress.denied === 1 ? "" : "s"} to hosts off the allowlist refused since the start
          {d.egress.top_denied && d.egress.top_denied.length > 0 ? ` (${d.egress.top_denied.join(", ")})` : ""}.
        </p>
      )}

      {d && (
        <>
          <Gauge value={d.spent_usd} max={d.budget_usd} label="Agent budget used today">
            <div className="gauge__row">
              <span className="gauge__value">
                {usd(d.spent_usd)} <small>/ {usd(d.budget_usd, 0)} today</small>
              </span>
              <span className="muted" style={{ fontSize: 12 }}>
                API-equivalent
              </span>
            </div>
          </Gauge>

          {d.reserved_usd !== undefined && d.reserved_usd > 0 && (
            <p className="muted" style={{ fontSize: 12, margin: "6px 0 0" }}>
              {usd(d.reserved_usd)} reserved by running runs (VM and Mac share one pool)
            </p>
          )}

          {d.month_budget_usd !== undefined && d.month_budget_usd > 0 && (
            <Gauge value={d.month_spent_usd ?? 0} max={d.month_budget_usd} label="Agent budget used this month" small>
              <div className="runrow__meta" data-testid="month-budget">
                <span>This month</span>
                <span>
                  {usd(d.month_spent_usd ?? 0)} / {usd(d.month_budget_usd, 0)}
                  {(d.month_spent_usd ?? 0) >= d.month_budget_usd * 0.8 && (d.month_spent_usd ?? 0) < d.month_budget_usd ? " · over 80 %" : ""}
                </span>
              </div>
            </Gauge>
          )}

          {(d.plan_waits ?? []).length > 0 && (
            <ul className="planwaits" aria-label="Plan limit waits" data-testid="plan-waits">
              {(d.plan_waits ?? []).map((w) => (
                <li key={`${w.tool}-${w.window}`}>
                  <span>
                    {w.text}
                    {w.where && <span className="muted"> (reading from {w.where})</span>}
                  </span>
                </li>
              ))}
            </ul>
          )}

          <div className="dpanel__sub" style={{ alignItems: "center" }}>
            <span>
              Codex runs{" "}
              <span className="num" style={{ color: "var(--text)" }}>
                {d.codex_runs} / {d.codex_limit}
              </span>
            </span>
            <span className="pips" aria-hidden="true">
              {Array.from({ length: d.codex_limit }, (_, i) => (
                <i key={i} data-on={i < d.codex_runs} />
              ))}
            </span>
          </div>

          <h3 className="dpanel__sub">
            <span>Running</span>
            <span className="num">{d.running.length}</span>
          </h3>
          {d.running.length === 0 ? (
            <p className="empty">No agent run right now.</p>
          ) : (
            <ul className="runlist" aria-label="Running agent runs">
              {d.running.map((r) => (
                <RunRow key={r.id} r={r} now={now} onLog={onLog} />
              ))}
            </ul>
          )}

          <h3 className="dpanel__sub">
            <span>Queue</span>
            <span className="num">{d.queue.length}</span>
          </h3>
          {d.queue.length === 0 ? (
            <p className="empty">
              No eligible @agent item in Ready. Give an item owner @agent and a size, then move it to Ready.{" "}
              <a className="btn btn--sm" href={href("board")}>
                Open the board
              </a>
            </p>
          ) : (
            <ol className="queue" aria-label="Next eligible items">
              {d.queue.map((it, i) => (
                <li key={`${it.project_id}/${it.item_id}`}>
                  <span className="queue__n">{i + 1}</span>
                  <div>
                    <div className="queue__title">
                      <span className="mono muted">{it.item_id}</span> {it.title}
                    </div>
                    <div className="queue__meta">
                      <span className="badge">{it.project}</span>
                      <span className="badge">size {it.size}</span>
                      <span className="badge" title={it.model}>
                        {toolLabel(it.tool)} · {shortModel(it.model)}
                      </span>
                    </div>
                  </div>
                </li>
              ))}
            </ol>
          )}
          {error && (
            <p className="error-note" role="alert" style={{ marginTop: 10 }}>
              {error}
            </p>
          )}
        </>
      )}
    </section>
  );
}
