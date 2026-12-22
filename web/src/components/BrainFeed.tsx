import type { BrainEvent } from "../api";
import { href, timeAgo, useNow } from "../lib";
import { toolLabel } from "./AgentCard";
import { Icon } from "./Icon";

const OP_LABEL: Record<BrainEvent["op"], string> = {
  context: "context",
  search: "search",
  read: "read",
  write: "write",
  log: "log",
  review: "review",
};

function who(e: BrainEvent): string {
  if (e.origin === "baton") return "Baton";
  const s = e.session ? ` ${e.session.slice(0, 8)}` : "";
  return `${toolLabel(e.tool)}${s}`;
}

/** Live feed of brain reads, writes and searches; note targets open in Obsidian. */
export function BrainFeed({ events, fresh }: { events: BrainEvent[]; fresh: Set<string> }) {
  const now = useNow(20_000);
  if (events.length === 0) {
    return (
      <p className="empty">
        No brain use recorded yet. Sessions that call the brain tools show up here.{" "}
        <a className="btn btn--sm" href={href("setup")}>
          Check the brain setup
        </a>
      </p>
    );
  }
  return (
    <ul className="bfeed" aria-label="Brain activity" aria-live="polite" aria-relevant="additions">
      {events.map((e, i) => {
        const k = `${e.ts}|${e.session}|${e.op}|${e.target}`;
        return (
          <li key={`${k}|${i}`} data-new={fresh.has(k)} data-testid="brain-feed-item">
            <span className="op" data-op={e.op}>
              {OP_LABEL[e.op] ?? e.op}
            </span>
            <span style={{ minWidth: 0 }}>
              <span className="bfeed__target">
                {e.obsidian_url ? (
                  <a href={e.obsidian_url} title={`Open ${e.target} in Obsidian`}>
                    {e.target}
                    <Icon name="external" size={12} />
                    <span className="sr-only"> (opens Obsidian)</span>
                  </a>
                ) : (
                  <span className="muted">{e.op === "search" ? `scope ${e.target || "notes"}` : e.target || "all"}</span>
                )}
              </span>
              <span className="bfeed__meta" style={{ display: "block" }}>
                {e.project || "no project"} · {who(e)}
              </span>
            </span>
            <time className="activity__time" dateTime={e.ts}>
              {timeAgo(e.ts, now)}
            </time>
          </li>
        );
      })}
    </ul>
  );
}

export const feedKey = (e: BrainEvent) => `${e.ts}|${e.session}|${e.op}|${e.target}`;
