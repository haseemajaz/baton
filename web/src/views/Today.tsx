import { useMemo } from "react";
import { api, type ActivityEvent, type ConnectionState, type NeedsYou as NeedsYouData, type ProjectSummary } from "../api";
import { Activity } from "../components/Activity";
import { NeedsYou } from "../components/NeedsYou";
import { ProjectCard } from "../components/ProjectCard";
import { Pulse } from "../components/Pulse";
import { href, useNow, useQuery, type Query } from "../lib";

const ORDER: Record<ProjectSummary["status"], number> = { working: 0, review: 1, idle: 2 };
const live = (p: ProjectSummary) => p.status === "working" || (p.agents ?? []).some((a) => a.state === "working" || a.state === "approval");

/** The start page: what needs the owner first, then what runs, then the week and what just happened. */
export function Today({
  needs,
  events,
  fresh,
  state,
  loading,
}: {
  needs: Query<NeedsYouData>;
  events: ActivityEvent[];
  fresh: Set<number>;
  state: ConnectionState;
  loading: boolean;
}) {
  const q = useQuery(() => api.overview(), []);
  const now = useNow(30_000);
  const data = q.data;
  const running = useMemo(
    () =>
      (data?.projects ?? [])
        .filter((p) => live(p) || p.status === "review")
        .sort((a, b) => ORDER[a.status] - ORDER[b.status] || (b.last_activity ?? "").localeCompare(a.last_activity ?? "")),
    [data],
  );
  const others = data ? data.projects.length - running.length + data.quiet : 0;

  return (
    <div className="view today">
      <div className="view-head">
        <div>
          <h1>Today</h1>
          <p>What needs you, and what your agents are doing.</p>
        </div>
      </div>
      {q.error && !data && (
        <p className="error-note" role="alert">
          Could not load the overview: {q.error}
        </p>
      )}
      <div className="today__grid">
        <div className="today__main">
          <NeedsYou q={needs} />
          <section className="today__running" aria-labelledby="running-h">
            <div className="today__sub">
              <h2 id="running-h">Working now or to check</h2>
              {data && (
                <a href={href("projects")}>
                  {others} other {others === 1 ? "project" : "projects"}
                </a>
              )}
            </div>
            {!data && !q.error && <div className="skeleton" style={{ height: 164 }} aria-hidden="true" />}
            {data && running.length === 0 && (
              <p className="empty">
                {data.projects.length + data.quiet === 0 ? (
                  <>
                    Baton follows no project yet. <a href={href("settings", { focus: "set-new" })}>Choose projects</a>
                  </>
                ) : (
                  "No agent is working. Add a task, or press Run on one that is Ready in Tasks."
                )}
              </p>
            )}
            <div className="today__cards">
              {running.map((p) => (
                <ProjectCard key={p.id} p={p} now={now} style={{ position: "static", width: "auto" }} />
              ))}
            </div>
          </section>
        </div>
        <div className="today__side">
          <Pulse p={data?.pulse} />
          <Activity events={events} fresh={fresh} state={state} loading={loading} />
        </div>
      </div>
    </div>
  );
}
