import type { CSSProperties } from "react";
import type { Center, ProjectSummary } from "../api";
import { Logo } from "./Icon";

export const CENTER_W = 340;
export const CENTER_H = 196;

export function CenterCard({
  c,
  now,
  projects,
  working,
  style,
}: {
  c: Center;
  now: ProjectSummary | null;
  projects: number;
  /** agent sessions in state working (from overview projects[].agents) */
  working: number;
  style?: CSSProperties;
}) {
  // stage-2 counts; absent on a stage-1 server
  const waiting = c.waiting_for_you ?? 0;
  const approvals = c.approvals ?? 0;
  return (
    <section className="center" style={{ width: CENTER_W, height: CENTER_H, ...style }} aria-labelledby="center-h" data-testid="center-card">
      <div className="center__head">
        <span className="center__mark">
          <Logo size={26} variant="white" />
        </span>
        <div>
          <h2 id="center-h">
            Baton
            {(c.live_sessions > 0 || working > 0) && <span className="center__live">Live</span>}
          </h2>
          <div className="center__sub">
            {projects} projects · {c.done_today} done today
          </div>
        </div>
      </div>
      <div className="center__now">
        <span>Now</span>
        {now?.current ? (
          <b>
            {now.name} · {now.current.id} {now.current.title}
          </b>
        ) : now ? (
          <b>
            {now.name} · {agentLine(now)}
          </b>
        ) : (
          <b>No live session</b>
        )}
      </div>
      <div className="center__stats" data-testid="center-counts">
        <div className="center__stat">
          <b>{working}</b>
          <span>working</span>
        </div>
        <div className="center__stat">
          <b>{waiting}</b>
          <span>waiting for you</span>
        </div>
        <div className={`center__stat${approvals > 0 ? " center__stat--approval" : ""}`}>
          <b>{approvals}</b>
          <span>need approval</span>
        </div>
      </div>
    </section>
  );
}

/** "Claude working" / "Codex needs approval" for a project with a live session but no Doing item. */
function agentLine(p: ProjectSummary): string {
  const a = (p.agents ?? []).find((x) => x.state === "approval") ?? (p.agents ?? []).find((x) => x.state === "working");
  if (!a) return "session active";
  const tool = a.tool === "codex" ? "Codex" : "Claude";
  return a.state === "approval" ? `${tool} needs approval` : `${tool} working`;
}
