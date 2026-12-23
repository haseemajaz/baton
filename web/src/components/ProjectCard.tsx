import type { CSSProperties } from "react";
import type { ProjectSummary } from "../api";
import { href, timeAgo, usd } from "../lib";
import { STATE_LABEL, AgentAvatar, toolLabel } from "./AgentCard";
import { HomeBadge } from "./HomeBadge";
import { Icon } from "./Icon";
import { MonoTile } from "./MonoTile";
import { SegBar } from "./SegBar";
import { StatusPill } from "./StatusPill";

const BAR: Record<ProjectSummary["status"], string> = {
  working: "#7b5cff",
  review: "#ffb547",
  idle: "#6f6888",
};

export const PCARD_W = 252;
export const PCARD_H = 164;

const MAX_AVATARS = 4;

export function ProjectCard({ p, now, style }: { p: ProjectSummary; now: number; style?: CSSProperties }) {
  const tool = p.tool === "claude" ? "Claude" : p.tool === "codex" ? "Codex" : null;
  const agents = p.agents ?? [];
  return (
    <a
      className="pcard"
      href={href("board", { project: p.id })}
      style={{ width: PCARD_W, height: PCARD_H, ...style }}
      data-testid="project-card"
      aria-label={`${p.name}, ${p.status === "review" ? "needs review" : p.status}${p.home && p.home !== "local" ? `, home ${p.home}` : ""}${p.current ? `, ${p.current.id} ${p.current.title}` : ""}${
        agents.length ? `, agents: ${agents.map((a) => `${toolLabel(a.tool)} ${STATE_LABEL[a.state].toLowerCase()}`).join(", ")}` : ""
      }. Open its tasks`}
    >
      <div className="pcard__head">
        <MonoTile name={p.name} />
        <div style={{ minWidth: 0, flex: 1 }}>
          <div className="pcard__name" title={p.name}>
            {p.name}
          </div>
          <div className="pcard__sub">
            <time dateTime={p.last_activity ?? undefined}>{timeAgo(p.last_activity, now)}</time> ·{" "}
            {p.stack.length > 0 && `${p.stack.join(" · ")} · `}
            {p.profile}
            {p.where && p.online === false && <span style={{ color: "var(--amber)" }}> · {p.where} offline</span>}
          </div>
        </div>
        {p.decisions > 0 && (
          <span className="pcard__dec" title={`${p.decisions} open ${p.decisions === 1 ? "decision" : "decisions"}`}>
            <Icon name="decision" size={13} />
            {p.decisions}
            <span className="sr-only"> open {p.decisions === 1 ? "decision" : "decisions"}</span>
          </span>
        )}
      </div>
      <div className="pcard__task">
        {p.totals_only ? (
          <div className="pcard__tasktitle muted" data-testid="totals-only-card">
            Totals only:{" "}
            {p.totals
              ? `${Object.values(p.totals.counts).reduce((a, n) => a + (n ?? 0), 0)} items · ${usd(p.totals.usd)} today`
              : "nothing reported yet"}
          </div>
        ) : p.current ? (
          <>
            <div className="pcard__tasktitle">
              <span className="mono">{p.current.id}</span>
              {p.current.title}
            </div>
            <SegBar value={p.current.progress} color={BAR[p.status]} label={`${p.current.id} progress`} />
          </>
        ) : (
          <div className="pcard__tasktitle muted">Nothing in progress</div>
        )}
      </div>
      <div className="pcard__foot">
        <StatusPill status={p.status} />
        <HomeBadge home={p.home} />
        {tool && agents.length === 0 && <span className="badge">{tool}</span>}
        <span className="spacer" />
        {agents.length > 0 && (
          <span className="avatars" aria-label={`${agents.length} ${agents.length === 1 ? "agent" : "agents"}`}>
            {agents.slice(0, MAX_AVATARS).map((a, i) => (
              <AgentAvatar
                key={i}
                tool={a.tool}
                state={a.state}
                size={22}
                label={`${toolLabel(a.tool)} ${a.model}: ${STATE_LABEL[a.state]}`}
              />
            ))}
            {agents.length > MAX_AVATARS && <span className="avatars__more">+{agents.length - MAX_AVATARS}</span>}
          </span>
        )}
      </div>
    </a>
  );
}
