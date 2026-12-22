import { useState } from "react";
import { api, type AgentSession, type AgentState } from "../api";
import { AgentCard } from "../components/AgentCard";
import { DispatchPanel } from "../components/DispatchPanel";
import { HealthStrip } from "../components/HealthStrip";
import { Icon } from "../components/Icon";
import { RunHistory } from "../components/RunHistory";
import { RunLog, type LogTarget } from "../components/RunLog";
import { href, useNow, useQuery } from "../lib";
import { CopyButton } from "../components/CopyButton";

const DAY = 24 * 60 * 60 * 1000;

function Group({
  title,
  hint,
  list,
  now,
  id,
  onLog,
}: {
  title: string;
  hint?: string;
  list: AgentSession[];
  now: number;
  id: string;
  onLog: (t: LogTarget) => void;
}) {
  if (list.length === 0) return null;
  return (
    <section className="agents-section" aria-labelledby={id}>
      <div className="agents-section__head">
        <h2 id={id}>{title}</h2>
        <span className="count">{list.length}</span>
        {hint && <span className="muted" style={{ fontSize: 12.5 }}>{hint}</span>}
      </div>
      <ul className="agrid" aria-labelledby={id}>
        {list.map((s) => (
          <li key={`${s.tool}/${s.session}`}>
            <AgentCard s={s} now={now} onLog={onLog} />
          </li>
        ))}
      </ul>
    </section>
  );
}

export function Agents() {
  const agents = useQuery(() => api.agents(), []);
  const system = useQuery(() => api.system(), []);
  const dispatch = useQuery(() => api.dispatch(), []);
  const now = useNow(5_000);
  // Held here, not in a row: a row goes away when its run ends, the open log must not.
  const [log, setLog] = useState<LogTarget | null>(null);

  const all = agents.data?.sessions ?? [];
  const by = (st: AgentState) => all.filter((s) => s.state === st);
  const needYou = all.filter((s) => s.state === "approval" || s.state === "waiting");
  const ended = by("ended").filter((s) => now - new Date(s.last_seen).getTime() < DAY);
  const counts = { working: by("working").length, waiting: by("waiting").length, approval: by("approval").length };

  return (
    <div className="view">
      <div className="view-head">
        <div>
          <h1>Agents</h1>
          <p>
            {agents.data
              ? `${counts.working} working · ${counts.waiting} waiting for you · ${counts.approval} need approval`
              : "Live Claude Code and Codex sessions, and the dispatcher that runs @agent items."}
          </p>
        </div>
      </div>

      <HealthStrip s={system.data} />

      <div className="agents-layout">
        <div>
          {agents.error && !agents.data && (
            <p className="error-note" role="alert">
              Could not load sessions: {agents.error}
            </p>
          )}
          {!agents.data && !agents.error && (
            <div className="agrid" aria-hidden="true">
              <div className="skeleton" style={{ height: 172 }} />
              <div className="skeleton" style={{ height: 172 }} />
            </div>
          )}
          {agents.data && all.length === 0 && (
            <p className="empty">
              No session yet. Start Claude Code or Codex in a tracked project; hooks report it here within a second. No hooks yet?{" "}
              <span className="mono">baton hooks install</span> <CopyButton text="baton hooks install" label="Copy baton hooks install" />{" "}
              <a className="btn btn--sm" href={href("setup")}>
                Open Setup
              </a>
            </p>
          )}
          <Group id="ag-you" title="Need you" hint="approve in the terminal, or give the next prompt" list={needYou} now={now} onLog={setLog} />
          <Group id="ag-working" title="Working" list={by("working")} now={now} onLog={setLog} />
          <Group id="ag-idle" title="Idle" hint="waiting for more than 30 min" list={by("idle")} now={now} onLog={setLog} />
          {ended.length > 0 && (
            <details className="agents-section ended-list">
              <summary>
                <Icon name="chevron" size={16} />
                Ended in the last 24 h <span className="count">{ended.length}</span>
              </summary>
              <ul className="agrid" style={{ marginTop: 6 }} aria-label="Ended sessions">
                {ended.map((s) => (
                  <li key={`${s.tool}/${s.session}`}>
                    <AgentCard s={s} now={now} onLog={setLog} />
                  </li>
                ))}
              </ul>
            </details>
          )}
        </div>
        <DispatchPanel q={dispatch} onLog={setLog} />
      </div>
      <RunHistory onLog={setLog} />
      {log && <RunLog key={log.id} target={log} onClose={() => setLog(null)} />}
    </div>
  );
}
