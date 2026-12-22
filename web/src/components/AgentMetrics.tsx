import { useState } from "react";
import { api, type MetricsGroup, type MetricsReport } from "../api";
import { href, pct, timeAgo, usd, useQuery } from "../lib";
import { DayBars } from "./Bars";
import { Sparkline } from "./Sparkline";

const RANGES = [7, 30, 90];
const C_MERGED = "#00a888";
const C_REST = "#6f6888";
const C_COST = "#338ced";

function minutes(sec: number | null): string {
  if (sec === null) return "–";
  if (sec < 60) return `${sec} s`;
  const m = Math.round(sec / 60);
  return m < 60 ? `${m} min` : `${Math.floor(m / 60)} h ${m % 60} min`;
}

function success(g: MetricsGroup): string {
  return g.success_rate === null ? "too few" : pct(g.success_rate);
}

function weekLabel(start: string): string {
  return new Date(`${start}T12:00:00Z`).toLocaleDateString("en-GB", { day: "numeric", month: "short" });
}

function GroupTable({ title, first, rows }: { title: string; first: string; rows: MetricsGroup[] }) {
  return (
    <div className="ametrics__table" role="region" aria-label={title} tabIndex={0}>
      <table className="table">
        <thead>
          <tr>
            <th>{first}</th>
            <th className="r">Task runs</th>
            <th className="r">Success</th>
            <th className="r">Merged</th>
            <th className="r">In review</th>
            <th className="r">Sent back</th>
            <th className="r">Discarded</th>
            <th className="r">Failed</th>
            <th className="r">Stopped</th>
            <th className="r">Already done</th>
            <th className="r">Unfinished</th>
            <th className="r">Median time</th>
            <th className="r">Avg cost</th>
            <th className="r">Total cost</th>
            <th className="r">Per merged</th>
          </tr>
        </thead>
        <tbody>
          {rows.map((g) => (
            <tr key={g.key}>
              <td className="nowrap" style={{ fontWeight: 550 }}>{g.name}</td>
              <td className="r">{g.runs}</td>
              <td className={g.success_rate === null ? "r muted" : "r"}>{success(g)}</td>
              <td className="r">{g.merged}</td>
              <td className="r">{g.in_review}</td>
              <td className="r">{g.sent_back}</td>
              <td className="r">{g.discarded}</td>
              <td className="r">{g.failed}</td>
              <td className="r">{g.stopped}</td>
              <td className="r">{g.already_done}</td>
              <td className="r">{g.open}</td>
              <td className="r">{minutes(g.median_sec)}</td>
              <td className="r">{usd(g.avg_usd)}</td>
              <td className="r" style={{ fontWeight: 600 }}>{usd(g.usd)}</td>
              <td className="r">{usd(g.usd_per_merged)}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function Results({ d }: { d: MetricsReport }) {
  const t = d.totals;
  return (
    <>
      <p className="ametrics__sum" data-testid="metrics-summary">
        <b>{t.runs}</b> task runs, <b>{t.merged}</b> merged, success{" "}
        <b>{t.success_rate === null ? "too few to say" : pct(t.success_rate)}</b> ({t.decided} decided), <b>{usd(t.usd)}</b> in total
        {t.usd_per_merged !== null && <>, {usd(t.usd_per_merged)} per merged run</>}.
      </p>
      <div className="ametrics__trend">
        <div>
          <div className="chart-legend">
            <span>
              <i style={{ background: C_MERGED }} />
              Merged
            </span>
            <span>
              <i style={{ background: C_REST }} />
              Not merged
            </span>
          </div>
          <DayBars
            label={`Task runs per week, last ${d.days} days`}
            format={(n) => String(Math.round(n))}
            height={130}
            days={d.weeks.map((w, i) => ({
              key: w.start,
              label: `Week from ${weekLabel(w.start)}, ${usd(w.usd)}`,
              // with many weeks the label before the last would run into it
              short: d.weeks.length > 10 && i === d.weeks.length - 2 ? "" : weekLabel(w.start),
              segments: [
                { key: "merged", label: "Merged", value: w.merged, color: C_MERGED },
                { key: "rest", label: "Not merged", value: w.runs - w.merged, color: C_REST },
              ],
            }))}
          />
        </div>
        <div className="spark">
          {d.weeks.length > 1 ? (
            <>
              <Sparkline label={`Weekly cost, last ${d.days} days`} values={d.weeks.map((w) => w.usd)} width={150} height={44} color={C_COST} />
              <span>Cost per week</span>
            </>
          ) : (
            <>
              <b className="num" data-testid="metrics-one-week">{usd(d.weeks[0]?.usd)}</b>
              <span>Cost this week</span>
            </>
          )}
        </div>
      </div>
      <h3>By project</h3>
      <GroupTable title="Results by project" first="Project" rows={d.projects} />
      <h3>By engine and model</h3>
      <GroupTable title="Results by engine" first="Engine" rows={d.engines} />
    </>
  );
}

/** How well agents do: outcomes, time and cost of task runs, and the connections the network proxy refused. */
export function AgentMetrics() {
  const [days, setDays] = useState(30);
  const q = useQuery(() => api.metrics(days), [days]);
  const d = q.data;
  return (
    <section className="card ametrics" aria-labelledby="ametrics-title" data-testid="agent-metrics">
      <div className="card__head ametrics__head">
        <h2 id="ametrics-title">How well agents do</h2>
        <div className="seg" role="group" aria-label="Range for agent results">
          {RANGES.map((n) => (
            <button key={n} aria-pressed={days === n} onClick={() => setDays(n)}>
              {n} days
            </button>
          ))}
        </div>
      </div>
      {q.error ? (
        <p className="error-note" role="alert">Could not load agent results: {q.error}</p>
      ) : !d ? (
        <div className="skeleton" style={{ height: 200 }} />
      ) : (
        <>
          {d.totals.runs === 0 ? (
            <p className="empty">
              No task runs in the last {d.days} days. Runs start from Ready @agent items on the board.{" "}
              <a className="btn btn--sm" href={href("board")}>
                Open the board
              </a>
            </p>
          ) : (
            <Results d={d} />
          )}
          {d.other.runs > 0 && (
            <p className="ametrics__note" data-testid="metrics-other">
              Routine, review and investigation runs are not in these numbers: {d.other.runs} runs, {usd(d.other.usd)}.
            </p>
          )}
          {d.totals.runs > 0 && (
            <p className="ametrics__note">
              Success is merged out of decided runs: merged, sent back, discarded or failed. Not decided: runs in review or unfinished, runs
              you stopped, and work that was already on the base branch. Under {d.min_decided} decided runs no percentage is shown. A run
              counts once together with Baton's own retries, its fix run and a run that only brought the branch up to date: by how it ended,
              with the time and cost of all of them under the engine that ran last. A merge counts as discarded when you reverted it in Baton
              before the item ran again; other reverts still count as merged. Work projects that send only day totals are not included.
              {d.truncated && " There were too many runs to read; the oldest are missing."}
            </p>
          )}
          {(d.egress_on || d.denied_hosts.length > 0) && (
            <>
              <h3>Connections the network proxy refused</h3>
              {d.denied_hosts.length === 0 ? (
                <p className="empty">The proxy refused no connection in the last {d.denied_days} days.</p>
              ) : (
                <>
                  <ul className="ametrics__hosts" aria-label="Refused hosts">
                    {d.denied_hosts.map((h) => (
                      <li key={h.host}>
                        <span>{h.host}</span>
                        <b className="num">{h.times}×</b>
                        <span className="muted">last {timeAgo(h.last)}</span>
                      </li>
                    ))}
                  </ul>
                  <p className="ametrics__note">
                    The hosts it refused most often in the last {d.denied_days} days, at most 20. A host is noted at most once an hour, so there
                    may have been more attempts.
                  </p>
                </>
              )}
            </>
          )}
        </>
      )}
    </section>
  );
}
