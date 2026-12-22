import { useEffect, useMemo, useState } from "react";
import { api, brainEventIsWrite, type ActivityEvent, type ProjectSummary } from "../api";
import { CenterCard } from "../components/CenterCard";
import { Icon } from "../components/Icon";
import { ProjectCard } from "../components/ProjectCard";
import { href, timeAgo, useElementSize, useLiveEvents, useNow, useQuery } from "../lib";

interface Rect {
  x: number;
  y: number;
  w: number;
  h: number;
}

interface Placed {
  p: ProjectSummary;
  r: Rect;
}

const ORDER: Record<ProjectSummary["status"], number> = { working: 0, review: 1, idle: 2 };

function overlap(a: Rect, b: Rect, m: number): boolean {
  return a.x < b.x + b.w + m && b.x < a.x + a.w + m && a.y < b.y + b.h + m && b.y < a.y + a.h + m;
}

function gapBetween(a: Rect, b: Rect): number {
  const dx = Math.max(b.x - (a.x + a.w), a.x - (b.x + b.w), 0);
  const dy = Math.max(b.y - (a.y + a.h), a.y - (b.y + b.h), 0);
  return Math.max(dx, dy);
}

/**
 * Place cards on an ellipse around the centre card. Tries every count from the
 * most to one, several rotations and a squarer superellipse, and keeps the layout
 * with the widest clearance. Projects that do not fit go to an overflow chip.
 */
export function layout(
  w: number,
  h: number,
  cw: number,
  ch: number,
  centre: Rect,
  count: number,
  /** other fixed nodes (the Brain node) that cards keep clear of */
  obstacles: Rect[] = [],
): { rects: Rect[] } {
  const pad = 6;
  const rx = w / 2 - cw / 2 - pad;
  const ry = h / 2 - ch / 2 - pad;
  if (rx <= 0 || ry <= 0) return { rects: [] };
  for (let n = Math.min(count, 8); n >= 1; n--) {
    let best: { rects: Rect[]; score: number } | null = null;
    for (const p of [2, 3, 4.5, 6]) {
      for (let k = 0; k < 16; k++) {
        const offset = -Math.PI / 2 + (k / 16) * ((2 * Math.PI) / n);
        const rects: Rect[] = [];
        let ok = true;
        let minGap = Infinity;
        for (let i = 0; i < n && ok; i++) {
          const a = offset + (i * 2 * Math.PI) / n;
          const c = Math.cos(a);
          const s = Math.sin(a);
          const x = w / 2 + rx * Math.sign(c) * Math.abs(c) ** (2 / p);
          const y = h / 2 + ry * Math.sign(s) * Math.abs(s) ** (2 / p);
          const r = { x: x - cw / 2, y: y - ch / 2, w: cw, h: ch };
          if (overlap(r, centre, 22)) ok = false;
          for (const o of obstacles) {
            if (overlap(r, o, 14)) ok = false;
            minGap = Math.min(minGap, gapBetween(r, o));
          }
          for (const o of rects) {
            if (overlap(r, o, 12)) ok = false;
            minGap = Math.min(minGap, gapBetween(r, o));
          }
          minGap = Math.min(minGap, gapBetween(r, centre));
          rects.push(r);
        }
        if (!ok) continue;
        const score = Math.min(minGap, 60) - (p - 2) * 6;
        if (!best || score > best.score) best = { rects, score };
      }
    }
    if (best) return { rects: best.rects };
  }
  return { rects: [] };
}

function wirePath(c: Rect, r: Rect): { d: string; a: [number, number]; b: [number, number] } {
  const rcx = r.x + r.w / 2;
  const rcy = r.y + r.h / 2;
  const clampY = (v: number) => Math.max(c.y + 30, Math.min(c.y + c.h - 30, v));
  if (r.x + r.w <= c.x) {
    const a: [number, number] = [c.x, clampY(rcy)];
    const b: [number, number] = [r.x + r.w, rcy];
    const dx = (a[0] - b[0]) / 2;
    return { d: `M${a[0]},${a[1]} C${a[0] - dx},${a[1]} ${b[0] + dx},${b[1]} ${b[0]},${b[1]}`, a, b };
  }
  if (r.x >= c.x + c.w) {
    const a: [number, number] = [c.x + c.w, clampY(rcy)];
    const b: [number, number] = [r.x, rcy];
    const dx = (b[0] - a[0]) / 2;
    return { d: `M${a[0]},${a[1]} C${a[0] + dx},${a[1]} ${b[0] - dx},${b[1]} ${b[0]},${b[1]}`, a, b };
  }
  const above = rcy < c.y;
  const ax = Math.max(c.x + 40, Math.min(c.x + c.w - 40, rcx));
  const a: [number, number] = [ax, above ? c.y : c.y + c.h];
  const b: [number, number] = [rcx, above ? r.y + r.h : r.y];
  const dy = (b[1] - a[1]) / 2;
  return { d: `M${a[0]},${a[1]} C${a[0]},${a[1] + dy} ${b[0]},${b[1] - dy} ${b[0]},${b[1]}`, a, b };
}

/** canvas width below which the cards stack instead of sitting on the ellipse */
const STACK_BELOW = 640;
const BRAIN_W = 212;
const BRAIN_H = 58;
const BRAIN_GAP = 20;
const PULSE_MS = 2000;

type Op = "read" | "write";
interface Pulse {
  op: Op;
  /** distinct per event so a repeat restarts the CSS animation */
  key: number;
}

/** Brain SSE events -> short-lived pulses on the brain wire and that project's wire. */
function useBrainPulses(): { brain: Pulse | null; byProject: Map<string, Pulse> } {
  const [brain, setBrain] = useState<Pulse | null>(null);
  const [byProject, setByProject] = useState<Map<string, Pulse>>(new Map());
  const [timers] = useState(() => new Set<number>());
  useEffect(
    () => () => {
      for (const t of timers) window.clearTimeout(t);
    },
    [timers],
  );
  useLiveEvents((e: ActivityEvent) => {
    if (e.kind !== "brain") return;
    const pulse: Pulse = { op: brainEventIsWrite(e.text) ? "write" : "read", key: e.id };
    setBrain(pulse);
    if (e.project_id) setByProject((m) => new Map(m).set(e.project_id, pulse));
    const t = window.setTimeout(() => {
      timers.delete(t);
      setBrain((b) => (b?.key === pulse.key ? null : b));
      setByProject((m) => {
        if (m.get(e.project_id)?.key !== pulse.key) return m;
        const n = new Map(m);
        n.delete(e.project_id);
        return n;
      });
    }, PULSE_MS);
    timers.add(t);
  });
  return { brain, byProject };
}

/** "read 02_Projects/Baton/Baton.md" -> "read Baton.md"; other texts pass through. */
function brainLine(text: string): string {
  const m = /^(\w+) (.+)$/.exec(text.trim());
  if (!m?.[1] || !m[2] || !m[2].includes("/")) return text;
  return `${m[1]} ${m[2].split("/").pop() ?? m[2]}`;
}

const WIRE: Record<ProjectSummary["status"], string> = {
  working: "rgb(140 115 255 / 0.85)",
  review: "rgb(255 181 71 / 0.55)",
  idle: "rgb(110 100 140 / 0.55)",
};

export function Network() {
  const q = useQuery(() => api.overview(), []);
  const act = useQuery(() => api.activity(50), []);
  const pulses = useBrainPulses();
  const [ref, size] = useElementSize<HTMLDivElement>();
  const now = useNow(30_000);
  const data = q.data;

  const sorted = useMemo(
    () =>
      [...(data?.projects ?? [])].sort(
        (a, b) =>
          ORDER[a.status] - ORDER[b.status] || (b.last_activity ?? "").localeCompare(a.last_activity ?? ""),
      ),
    [data],
  );

  const { w, h } = size;
  // On a phone the ellipse has no room: the cards stack in a column instead (CSS .canvas--stacked).
  const stacked = w > 0 && w < STACK_BELOW;
  const narrow = w < 900;
  const cw = narrow ? 224 : 252;
  const ch = 164;
  const centreW = narrow ? 300 : 340;
  const centreH = 196;
  const centre: Rect = { x: w / 2 - centreW / 2, y: h / 2 - centreH / 2, w: centreW, h: centreH };
  // The Brain node sits right under the Baton card, wired to it.
  const brainNode: Rect = { x: w / 2 - BRAIN_W / 2, y: centre.y + centreH + BRAIN_GAP, w: BRAIN_W, h: BRAIN_H };

  const placed: Placed[] = useMemo(() => {
    if (!w || !h) return [];
    const { rects } = layout(w, h, cw, ch, centre, sorted.length, [brainNode]);
    return rects.map((r, i) => ({ p: sorted[i]!, r }));
    // centre derives from w, h
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [w, h, cw, sorted]);

  const overflow = stacked ? 0 : sorted.length - placed.length;
  const flow = { position: "static", width: "auto", height: "auto" } as const;
  const nowProject =
    sorted.find((p) => p.status === "working" && p.current) ??
    sorted.find((p) => (p.agents ?? []).some((a) => a.state === "working" || a.state === "approval")) ??
    null;
  const agents = sorted.flatMap((p) => p.agents ?? []);
  const working = agents.filter((a) => a.state === "working").length;
  const lastBrain = (act.data?.events ?? []).find((e) => e.kind === "brain") ?? null;

  return (
    <div className="view view--flush">
      <div className="network-head">
        <div>
          <h1>Your projects</h1>
          <p>
            {data
              ? `${sorted.length} active this week. Agents work, you decide.`
              : "Loading projects"}
          </p>
        </div>
        <div style={{ display: "flex", alignItems: "center", gap: 16 }}>
          <div className="legend" aria-label="Status legend">
            <span>
              <i style={{ background: "var(--green)" }} />
              Working
            </span>
            <span>
              <i style={{ background: "var(--amber)" }} />
              Needs review
            </span>
            <span>
              <i style={{ background: "var(--idle)" }} />
              Idle
            </span>
          </div>
          {overflow > 0 && (
            <a className="quiet-chip" style={{ position: "static" }} href={href("board")}>
              +{overflow} more on Board
            </a>
          )}
          {data && data.quiet > 0 && (
            <a
              className="quiet-chip"
              style={{ position: "static" }}
              href={href("projects")}
              title="Projects with no activity in 7 days: open the Projects view"
            >
              +{data.quiet} quiet
            </a>
          )}
        </div>
      </div>

      <div className={stacked ? "canvas canvas--stacked" : "canvas"} ref={ref}>
        {q.error && !data && (
          <p className="error-note" style={{ position: "absolute", left: 24, top: 24 }} role="alert">
            Could not load the overview: {q.error}
          </p>
        )}
        {data && w > 0 && (
          <>
            {!stacked && (
              <svg className="canvas__wires" width={w} height={h} aria-hidden="true">
                {placed.map(({ p, r }) => {
                  const { d, a, b } = wirePath(centre, r);
                  const live = p.status === "working" || (p.agents ?? []).some((x) => x.state === "working");
                  const pulse = pulses.byProject.get(p.id);
                  return (
                    <g key={p.id}>
                      <path className="wire" d={d} stroke={WIRE[live ? "working" : p.status]} data-status={live ? "working" : p.status} />
                      {pulse && <path key={pulse.key} className="bwire" data-op={pulse.op} d={d} />}
                      <circle className="port" cx={a[0]} cy={a[1]} r="3.5" />
                      <circle className="port" cx={b[0]} cy={b[1]} r="3.5" />
                    </g>
                  );
                })}
                <g>
                  <path
                    className="wire wire--brain"
                    d={`M${w / 2},${centre.y + centreH} L${w / 2},${brainNode.y}`}
                  />
                  {pulses.brain && (
                    <path
                      key={pulses.brain.key}
                      className="bwire"
                      data-op={pulses.brain.op}
                      d={`M${w / 2},${brainNode.y} L${w / 2},${centre.y + centreH}`}
                    />
                  )}
                  <circle className="port" cx={w / 2} cy={brainNode.y} r="3.5" />
                </g>
              </svg>
            )}
            <CenterCard
              c={data.center}
              now={nowProject}
              projects={sorted.length}
              working={working}
              style={stacked ? flow : { left: centre.x, top: centre.y, width: centreW }}
            />
            <a
              className="bnode"
              href={href("brain")}
              data-testid="brain-node"
              data-pulse={pulses.brain?.op}
              style={stacked ? { position: "static", height: BRAIN_H } : { left: brainNode.x, top: brainNode.y, width: BRAIN_W, height: BRAIN_H }}
              aria-label={`Brain, the shared Obsidian vault${lastBrain ? `. Last: ${lastBrain.text}, ${timeAgo(lastBrain.ts, now)}` : ""}. Open Brain view`}
            >
              <span className="bnode__mark">
                <Icon name="brain" size={20} />
              </span>
              <span style={{ minWidth: 0 }}>
                <span className="bnode__name" style={{ display: "block" }}>
                  Brain
                </span>
                <span className="bnode__sub" style={{ display: "block" }}>
                  {lastBrain ? `${brainLine(lastBrain.text)} · ${timeAgo(lastBrain.ts, now)}` : "Obsidian vault"}
                </span>
              </span>
            </a>
            {stacked
              ? sorted.map((p) => <ProjectCard key={p.id} p={p} now={now} style={flow} />)
              : placed.map(({ p, r }) => (
                  <ProjectCard key={p.id} p={p} now={now} style={{ left: r.x, top: r.y, width: cw }} />
                ))}
            {sorted.length === 0 && (
              <p className="empty" style={{ position: "absolute", left: 24, bottom: 24, maxWidth: 360 }}>
                No project was active in the last 7 days. Track projects in Settings, then start a session.{" "}
                <a className="btn btn--sm" href={href("settings", { focus: "set-new" })}>
                  Choose projects
                </a>
              </p>
            )}
          </>
        )}
        {!data && !q.error && (
          <div
            className="skeleton"
            style={{ position: "absolute", left: centre.x, top: centre.y, width: centreW, height: centreH, borderRadius: 22 }}
          />
        )}
      </div>
    </div>
  );
}
