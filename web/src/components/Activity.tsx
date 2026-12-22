import type { ActivityEvent, ActivityKind, ConnectionState } from "../api";
import { timeAgo, useNow } from "../lib";
import { Icon, type IconName } from "./Icon";

const LOOK: Record<ActivityKind, { icon: IconName; tone: "good" | "bad" | "accent" | "plain" }> = {
  session_start: { icon: "play", tone: "accent" },
  session_end: { icon: "stop", tone: "plain" },
  item_moved: { icon: "move", tone: "plain" },
  item_added: { icon: "plus", tone: "accent" },
  item_comment: { icon: "ask", tone: "plain" },
  gate_pass: { icon: "gate", tone: "good" },
  gate_fail: { icon: "gate", tone: "bad" },
  decision_answered: { icon: "check", tone: "good" },
  decision_proposed: { icon: "decision", tone: "accent" },
  backlog: { icon: "board", tone: "plain" },
  brain: { icon: "brain", tone: "plain" },
  retro: { icon: "spark", tone: "accent" },
  agent_state: { icon: "agents", tone: "plain" },
  run_started: { icon: "play", tone: "accent" },
  run_review: { icon: "gate", tone: "accent" },
  run_failed: { icon: "x", tone: "bad" },
  merged: { icon: "branch", tone: "good" },
};

/** Brain frames carry "<op> <path>"; show "Brain read · Baton.md" with the path as title. */
function eventText(e: ActivityEvent): { text: string; title?: string } {
  if (e.kind !== "brain") return { text: e.text };
  const m = /^(context|search|read|write|log|review) ?(.*)$/.exec(e.text.trim());
  if (!m?.[1]) return { text: e.text };
  const target = m[2] ?? "";
  const name = target.includes("/") ? (target.split("/").pop() ?? target) : target;
  return { text: `Brain ${m[1]}${name && m[1] !== "context" ? ` · ${name.replace(/\.md$/, "")}` : ""}`, title: target || undefined };
}

export function Activity({
  events,
  fresh,
  state,
  loading,
}: {
  events: ActivityEvent[];
  fresh: Set<number>;
  state: ConnectionState;
  loading: boolean;
}) {
  const now = useNow(20_000);
  return (
    <section className="panel panel--activity" aria-labelledby="activity-h">
      <div className="panel__head">
        <h2 id="activity-h">Live activity</h2>
        <span className="conn" data-state={state} style={{ minWidth: 0 }}>
          <span className="conn__dot" aria-hidden="true" />
          {state === "live" ? "Live" : state === "connecting" ? "Connecting" : "Offline, retrying"}
        </span>
      </div>
      {loading && events.length === 0 ? (
        <div aria-hidden="true" style={{ display: "grid", gap: 8 }}>
          <div className="skeleton" style={{ height: 40 }} />
          <div className="skeleton" style={{ height: 40 }} />
          <div className="skeleton" style={{ height: 40 }} />
        </div>
      ) : events.length === 0 ? (
        <p className="empty">Quiet so far. Sessions, gate runs and backlog moves show up here.</p>
      ) : (
        <div className="panel__scroll panel__fade">
        <ul className="activity" aria-live="polite" aria-relevant="additions">
          {events.slice(0, 12).map((e) => {
            const look = LOOK[e.kind] ?? { icon: "spark", tone: "plain" };
            const t = eventText(e);
            return (
              <li key={e.id} data-new={fresh.has(e.id)}>
                <span className="activity__icon" data-tone={look.tone} aria-hidden="true">
                  <Icon name={look.icon} size={16} />
                </span>
                <span>
                  <span className="activity__text" title={t.title}>
                    {t.text}
                  </span>
                  <br />
                  <span className="activity__project">{e.project}</span>
                </span>
                <time className="activity__time" dateTime={e.ts}>
                  {timeAgo(e.ts, now)}
                </time>
              </li>
            );
          })}
        </ul>
        </div>
      )}
    </section>
  );
}
