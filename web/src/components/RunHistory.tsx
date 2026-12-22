import { useEffect, useState } from "react";
import { api, type HistoryRun } from "../api";
import { href, timeAgo, usd, useNow, useQuery } from "../lib";
import { WhereBadge } from "./Links";
import type { LogTarget } from "./RunLog";
import "./runlog.css";

const LIMIT = 50;
const SINCE = "365d";

function Row({ r, now, onLog }: { r: HistoryRun; now: number; onLog: (t: LogTarget) => void }) {
  const project = r.project || r.project_id;
  const text = r.summary || r.reason;
  const title = (
    <>
      <span className="mono">{r.item_id}</span> {r.title ?? r.branch}
    </>
  );
  return (
    <li data-testid="run-history-row" data-run={r.id}>
      <div className="runhist__main">
        <div className="runhist__title">{r.board_project ? <a href={href("board", { project: r.board_project, item: r.item_id })}>{title}</a> : title}</div>
        {text && <p className="runhist__summary">{text}</p>}
      </div>
      <div className="runhist__meta">
        <span>{project}</span>
        <WhereBadge where={r.device || undefined} />
        <span className={r.state === "failed" ? "badge badge--red" : r.state === "merged" ? "badge badge--accent" : "badge"}>{r.state}</span>
        <span title={new Date(r.started).toLocaleString()}>{timeAgo(r.started, now)}</span>
        <span className="num">{usd(r.usd)}</span>
        {r.device ? (
          <span>Log on {r.device}</span>
        ) : (
          <button className="btn btn--sm" aria-haspopup="dialog" aria-label={`Log of the run ${r.item_id} in ${project}`} onClick={() => onLog({ id: r.id, project, item_id: r.item_id })}>
            Log
          </button>
        )}
      </div>
    </li>
  );
}

/** Past agent runs, newest first, with a search over what they were about. */
export function RunHistory({ onLog }: { onLog: (t: LogTarget) => void }) {
  const [text, setText] = useState("");
  const [query, setQuery] = useState("");
  useEffect(() => {
    const t = window.setTimeout(() => setQuery(text.trim()), 250);
    return () => window.clearTimeout(t);
  }, [text]);
  const q = useQuery(() => api.runHistory(SINCE, query, LIMIT), [query]);
  const now = useNow();
  const runs = q.data?.runs;
  return (
    <section className="card runhist" aria-labelledby="runhist-h">
      <div className="card__head">
        <h2 id="runhist-h">Run history</h2>
        <p>Agent runs of the last year, newest first</p>
      </div>
      <label className="runhist__search">
        Search
        <input
          type="search"
          className="field"
          value={text}
          maxLength={200}
          placeholder="Item, title, project, branch or summary"
          onChange={(e) => setText(e.target.value)}
          data-testid="run-search"
        />
      </label>
      {q.error ? (
        <p className="error-note" role="alert">
          Could not load runs: {q.error}
        </p>
      ) : !runs ? (
        <div className="skeleton" style={{ height: 120 }} />
      ) : runs.length === 0 ? (
        <p className="empty">{query ? "No run matches. Every word must appear in the item, its title, the project, the branch or the summary." : "No agent run yet."}</p>
      ) : (
        <>
          <ul className="runhist__list" aria-label="Agent runs">
            {runs.map((r) => (
              <Row key={(r.device || "here") + r.id} r={r} now={now} onLog={onLog} />
            ))}
          </ul>
          {runs.length >= LIMIT && <p className="muted runlog__note">Only the newest {LIMIT} are shown. Search to find older ones.</p>}
        </>
      )}
    </section>
  );
}
