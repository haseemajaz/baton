import type { AgentSession, AgentSource, AgentState, Tool } from "../api";
import { since, usd } from "../lib";
import { WhereBadge } from "./Links";
import type { LogTarget } from "./RunLog";

export const STATE_LABEL: Record<AgentState, string> = {
  working: "Working",
  waiting: "Waiting for you",
  approval: "Needs approval",
  idle: "Idle",
  ended: "Ended",
};

const TOOL_LABEL: Record<string, string> = {
  claude: "Claude",
  codex: "Codex",
  gemini: "Gemini",
  antigravity: "Antigravity",
  opencode: "OpenCode",
};
const PROFILE_LABEL: Record<string, string> = { deepseek: "DeepSeek", openrouter: "OpenRouter" };

const SOURCE_LABEL: Record<AgentSource, string> = { vm: "VM", mac: "Mac", dispatch: "Dispatch" };
const SOURCE_HINT: Record<AgentSource, string> = {
  vm: "Session on the server VM",
  mac: "Session on your Mac",
  dispatch: "Run started by the dispatcher",
};

export function toolLabel(t: string): string {
  return TOOL_LABEL[t] ?? t;
}

/** A run's engine and provider profile: "Claude", "Claude via DeepSeek", "OpenCode". */
export function runEngine(r: { tool: string; profile?: string }): string {
  return r.profile ? `${toolLabel(r.tool)} via ${PROFILE_LABEL[r.profile] ?? r.profile}` : toolLabel(r.tool);
}

/**
 * The note on an automatic retry's run card: which engine ran the second attempt, and whether it moved
 * to a fallback after a rate limit (the run's route then starts with "retry after").
 */
export function retryNote(r: { tool: string; profile?: string; route?: string }): string {
  const moved = r.route?.startsWith("retry after a rate limit");
  return moved
    ? `Second attempt on ${runEngine(r)}: the first engine hit a rate limit, so the retry used the next fallback.`
    : `Second attempt on ${runEngine(r)}: the first run failed for a passing reason (timeout, rate limit, network) and was retried once.`;
}

/** "claude-opus-5-5" -> "Opus 5.5", "gpt-5.6-luna" stays as is. */
export function shortModel(m: string): string {
  const c = /^claude-([a-z]+)-(\d+)-(\d+)/.exec(m);
  if (c?.[1]) return `${c[1][0]!.toUpperCase()}${c[1].slice(1)} ${c[2]}.${c[3]}`;
  return m;
}

/** Tool glyph with a ring in the state colour (working spins, approval pulses). */
export function AgentAvatar({
  tool,
  state,
  size = 28,
  label,
}: {
  tool: Tool;
  state: AgentState;
  size?: number;
  /** accessible name; omit when the surrounding text already says it */
  label?: string;
}) {
  return (
    <span
      className="avatar"
      data-tool={tool}
      data-state={state}
      data-testid="agent-avatar"
      style={{ ["--av" as string]: `${size}px` }}
      role={label ? "img" : undefined}
      aria-label={label}
      aria-hidden={label ? undefined : true}
      title={label}
    >
      <span className="avatar__face">{tool === "codex" ? "X" : "C"}</span>
    </span>
  );
}

export function StatePill({ state, since: s }: { state: AgentState; since?: string }) {
  return (
    <span className="spill" data-state={state}>
      {STATE_LABEL[state]}
      {s && <span className="num"> · {s}</span>}
    </span>
  );
}

export function AgentCard({ s, now, onLog }: { s: AgentSession; now: number; onLog?: (t: LogTarget) => void }) {
  const dispatched = s.origin.startsWith("dispatch:");
  const project = s.project || "Unknown project";
  return (
    <article
      className="acard"
      data-state={s.state}
      data-testid="agent-card"
      aria-label={`${toolLabel(s.tool)} in ${project}${s.item_id ? ` ${s.item_id}` : ""}: ${STATE_LABEL[s.state]}`}
    >
      <div className="acard__head">
        <AgentAvatar tool={s.tool} state={s.state} size={34} />
        <div style={{ minWidth: 0, flex: 1 }}>
          <div className="acard__name" title={project}>
            {project}
          </div>
          <div className="acard__sub">
            {s.item_id ? <span className="mono">{s.item_id}</span> : "no backlog item"} ·{" "}
            {dispatched ? `dispatched run ${s.origin.slice("dispatch:".length)}` : "your session"}
          </div>
        </div>
      </div>
      <div style={{ display: "flex", alignItems: "center", gap: 8, flexWrap: "wrap" }}>
        <StatePill state={s.state} since={since(s.state_since, now)} />
        {s.state === "approval" && <span className="acard__hint">Answer the prompt in the terminal</span>}
      </div>
      <div className="acard__action">
        <span>Last</span>
        <span className="mono" title={s.last_action}>
          {s.last_action || "no tool call yet"}
        </span>
      </div>
      <div className="acard__foot">
        <span className="badge">{toolLabel(s.tool)}</span>
        <span className="badge" title={s.model}>
          {shortModel(s.model)}
        </span>
        {(!s.source || s.source === "dispatch") && <WhereBadge where={s.where} />}
        {s.source && (
          <span className="badge badge--accent" data-testid="agent-source" data-source={s.source} title={SOURCE_HINT[s.source] ?? s.source}>
            {s.source !== "dispatch" && s.where ? s.where : (SOURCE_LABEL[s.source] ?? s.source)}
            <span className="sr-only"> source</span>
          </span>
        )}
        <span className="spacer" />
        {dispatched && onLog && (
          <button
            className="btn btn--sm"
            aria-haspopup="dialog"
            aria-label={`Log of ${project} ${s.item_id}`.trim()}
            onClick={() => onLog({ id: s.origin.slice("dispatch:".length), project, item_id: s.item_id })}
          >
            Log
          </button>
        )}
        <span className="num" title={s.tool === "codex" && s.usd === 0 ? "Codex cost is not priced" : "API-equivalent cost so far"}>
          {s.tool === "codex" && s.usd === 0 ? "–" : usd(s.usd)}
        </span>
      </div>
    </article>
  );
}
