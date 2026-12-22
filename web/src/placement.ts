import { ApiError, api, isStopped, type HomePreview, type MacCommand, type Placement, type ProjectRow, type WaitOptions } from "./api";
import { withStepUp } from "./stepup";

/** The four places a project's data can be, in plain words (T-36). */
export const PLACEMENT_LABEL: Record<Placement, string> = {
  mac: "On the Mac only",
  server: "On the server",
  details: "On the Mac \u2014 details copied to the server",
  totals: "On the Mac \u2014 only totals reach the server",
};

/**
 * The row's placement in words. Without a server (local role: no `home` on any row) nothing is copied
 * anywhere, so every project is simply on the Mac.
 */
export function placementLabel(p: ProjectRow): string {
  return p.home === undefined ? "On the Mac (no server connected)" : PLACEMENT_LABEL[p.placement];
}

/** The placement filter next to the search. */
export const PLACEMENT_FILTERS: { value: Placement | "all"; label: string }[] = [
  { value: "all", label: "All" },
  { value: "mac", label: "On the Mac only" },
  { value: "server", label: "On the server" },
  { value: "details", label: "Details copied" },
  { value: "totals", label: "Totals only" },
];

/** Why a Work project has no move control. */
export const NO_MOVE_WORK = "Work projects never move to the server: the code stays on this Mac. Only details or totals can be copied.";

/** copy, stop and move change where a project lives; allow and hold change whether its agents run on their own (T-43). */
export type BulkKind = "copy" | "stop" | "move" | "allow" | "hold";

/** What the Projects view can do with a server project's agents: allow them while held, hold them while allowed. */
export function agentsKindOf(p: ProjectRow): "allow" | "hold" | null {
  return p.dispatch_hold === undefined ? null : p.dispatch_hold ? "allow" : "hold";
}

/** A row the bulk bar can act on: a placement change or an agents change is on offer. */
export const isSelectable = (p: ProjectRow): boolean => bulkKindOf(p) !== null || agentsKindOf(p) !== null;

/** A Mac project seen from the server whose Mac was not seen lately: a change cannot reach it now. */
export const isMacOffline = (p: ProjectRow): boolean => p.home === "mac" && p.where !== undefined && p.online === false;

/** Whether this row's changes go through the server to the Mac (server role) instead of acting on this machine. */
export const viaMac = (p: ProjectRow): boolean => p.home === "mac" && p.where !== undefined;

/** The one change the Projects view can make to this row, from what the server offers for it. */
export function bulkKindOf(p: ProjectRow): "copy" | "stop" | "move" | null {
  const a = p.home_actions;
  if (!a || isMacOffline(p)) return null;
  if (a.can_set_upload) return a.upload ? "stop" : "copy";
  if (a.can_move) return "move";
  return null;
}

export type ResultStatus = "ok" | "refused" | "failed";

export interface BulkResult {
  id: string;
  name: string;
  status: ResultStatus;
  /** the server's answer or reason, plain text */
  message: string;
  warnings: string[];
}

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

/** A 4xx is the server refusing; anything else is a failure to reach or finish. */
export function refusalOf(e: unknown): ResultStatus {
  return e instanceof ApiError && !isStopped(e) && e.status >= 400 && e.status < 500 ? "refused" : "failed";
}

/** The outcome of checking one move: what it would push, or why it is refused. */
export type MoveCheck =
  | { state: "checking" }
  | { state: "ready"; preview: HomePreview }
  /** the check ran and said no (or the server answered 4xx) */
  | { state: "refused"; reasons: string[] }
  /** the check could not be done (server unreachable, 5xx): not a verdict on the project */
  | { state: "failed"; reasons: string[] };

export async function checkMove(id: string, w?: WaitOptions): Promise<MoveCheck> {
  try {
    const pv = await api.homePreview(id, false, w);
    return pv.can_move ? { state: "ready", preview: pv } : { state: "refused", reasons: pv.refusals.length ? pv.refusals : ["the check refused the move"] };
  } catch (e) {
    return { state: refusalOf(e), reasons: [errText(e)] } as MoveCheck;
  }
}

/** Allow or hold agents for all rows in one request; every project ends with a result. */
async function runAgents(kind: "allow" | "hold", rows: ProjectRow[], onResult: (r: BulkResult) => void): Promise<BulkResult[]> {
  const base = (p: ProjectRow) => ({ id: p.id, name: p.name, warnings: [] as string[] });
  let out: BulkResult[];
  try {
    const { results } = await withStepUp(() =>
      api.setDispatchHoldBulk(
        rows.map((p) => p.id),
        kind === "hold",
      ),
    );
    const byId = new Map(results.map((r) => [r.id, r]));
    out = rows.map((p) => {
      const r = byId.get(p.id);
      if (r?.ok) return { ...base(p), status: "ok" as const, message: kind === "allow" ? "agents allowed" : "agents held" };
      return { ...base(p), status: "refused" as const, message: r?.error ?? "no answer for this project" };
    });
  } catch (e) {
    out = rows.map((p) => ({ ...base(p), status: refusalOf(e), message: errText(e) }));
  }
  out.forEach(onResult);
  return out;
}

/**
 * Runs one bulk kind over rows, one project after another (allow and hold: one request). Every project ends with a result; an error
 * of one never stops the next and is never swallowed. `checks` (moves) carry the previews the owner confirmed.
 */
export async function runBulk(
  kind: BulkKind,
  rows: ProjectRow[],
  checks: Record<string, MoveCheck>,
  onResult: (r: BulkResult) => void,
  /** a project's command is queued on its Mac and not answered yet */
  onWait?: (p: ProjectRow, c: MacCommand) => void,
  /** aborts the wait for the Mac: the project being waited on ends "failed", the rest are not started */
  signal?: AbortSignal,
): Promise<BulkResult[]> {
  if (kind === "allow" || kind === "hold") return runAgents(kind, rows, onResult);
  const out: BulkResult[] = [];
  for (const p of rows) {
    const base = { id: p.id, name: p.name, warnings: [] as string[] };
    let r: BulkResult;
    if (signal?.aborted) {
      r = { ...base, status: "refused", message: "not started: you stopped waiting" };
      out.push(r);
      onResult(r);
      continue;
    }
    try {
      if (kind === "move") {
        const c = checks[p.id];
        if (!c || c.state !== "ready") {
          r = {
            ...base,
            status: c?.state === "failed" ? "failed" : "refused",
            message: c?.state === "refused" || c?.state === "failed" ? c.reasons.join("; ") : "not checked, so not moved",
          };
        } else {
          const m = await api.homeMove(p.id, c.preview.digest, false, { onWait: (cmd) => onWait?.(p, cmd), signal });
          r = { ...base, status: "ok", message: m.message, warnings: m.warnings ?? [] };
        }
      } else {
        const u = await api.homeUpload(p.id, kind === "copy", { onWait: (cmd) => onWait?.(p, cmd), signal });
        r = { ...base, status: "ok", message: u.message };
      }
    } catch (e) {
      r = { ...base, status: refusalOf(e), message: errText(e) };
    }
    out.push(r);
    onResult(r);
  }
  return out;
}
