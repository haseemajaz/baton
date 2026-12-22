// In-memory mock of /api/autopilot (T-51) for UI work and Playwright without the Go server.
// `?stepup=1` starts without a fresh passkey assertion: the guarded switches answer 403 "step-up:"
// until POST /auth/stepup/finish. `?nopasskey=1` mimics a session that did not sign in with a passkey.
// Server role only (`?role=server`); a local Baton answers 404 like the real one.

import type { AutopilotProject, AutopilotResult, AutopilotReviewLine, AutopilotView, AutoMergeInput } from "./api";

class AutopilotMockError extends Error {
  readonly status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

const params = typeof window !== "undefined" ? new URLSearchParams(window.location.search) : new URLSearchParams();
const server = params.get("role") === "server";
const noPasskey = params.get("nopasskey") === "1";
const NEED_PASSKEY = "allowing agents to run on the server needs a session signed in with a passkey: sign out and sign in again with your passkey";
const STEP_UP = "step-up: confirm with your passkey again (a passkey check within the last 5 minutes is needed)";

const MIN = 60_000;
const iso = (msAgo: number) => new Date(Date.now() - msAgo).toISOString();

/** how many times the passkey check was asked for (Playwright reads it from the page) */
let stepUps = 0;
let fresh = params.get("stepup") !== "1";
/** T-54 review: passkeys and recovery codes change only from a passkey session with a fresh check. */
export const passkeyCheck = (): { session: boolean; fresh: boolean } => ({ session: !noPasskey, fresh });
export const stepUpFinished = (): void => {
  fresh = true;
  stepUps++;
  if (typeof window !== "undefined") (window as unknown as { __stepUps?: number }).__stepUps = stepUps;
};

const DEFAULT_GLOBS = [
  "BACKLOG.md",
  "docs/backlog-archive.md",
  "AGENTS.md",
  "CLAUDE.md",
  ".claude/",
  ".forgejo/",
  ".github/",
  "deploy*",
  ".githooks/",
  "Makefile",
  "go.mod",
  "go.sum",
  "package-lock.json",
  "migrations/",
  "*.env*",
  "Dockerfile*",
];

const review = (id: number, item: string, outcome: AutopilotReviewLine["outcome"], o: Partial<AutopilotReviewLine>): AutopilotReviewLine => ({
  review_id: id,
  item_id: item,
  outcome,
  findings: [],
  merged: outcome === "merged",
  at: iso(30 * MIN),
  revertable: false,
  ...o,
});

const proj = (id: string, name: string, base: string, o: Partial<AutopilotProject> = {}): AutopilotProject => ({
  id,
  name,
  agents_held: false,
  covered: false,
  auto_merge: false,
  plan_routine: false,
  deny_globs: [],
  max_diff_lines: 400,
  max_files: 20,
  daily_cap: 5,
  base_branch: base,
  production: base !== "main" && base !== "dev",
  production_set: null,
  production_confirmed: false,
  production_ack_at: null,
  merged_today: 0,
  enabled_at: null,
  recent: [],
  ...o,
});

const view: AutopilotView = {
  autostart: false,
  paused: false,
  paused_by_telegram: false,
  stopped: false,
  dispatch_enabled: true,
  routines: true,
  telegram_create: false,
  telegram_create_cap: 3,
  telegram_created_today: 0,
  review_all: true,
  defaults: { deny_globs: DEFAULT_GLOBS, max_diff_lines: 400, max_files: 20, daily_cap: 5, telegram_create_cap: 3, telegram_create_cap_max: 10 },
  projects: [
    proj("p-baton", "baton", "main", {
      recent: [
        review(12, "T-9", "not_approved", { detail: "the reviewer asked for changes", findings: ["The new handler ignores the context deadline."], at: iso(50 * MIN) }),
        review(11, "T-8", "merged", { detail: "", merge_commit: "9f3c2ab710", revertable: true, at: iso(3 * 60 * MIN) }),
        review(10, "T-7", "denied", { detail: "it touches files that always need you: Makefile", at: iso(26 * 60 * MIN) }),
      ],
      merged_today: 1,
    }),
    proj("p-lead", "lead-engine", "server-production-state", { recent: [] }),
    proj("p-labs", "labs", "dev"),
    proj("p-pipeline", "pipeline-demo", "main", { production: true, deploy_ci: [".forgejo/workflows/deploy.yml"] }),
    proj("p-knowledge", "knowledge-base", "main", { agents_held: true }),
  ],
};

const covers = (p: AutopilotProject) => !p.agents_held && view.autostart;
const refresh = () => {
  for (const p of view.projects) p.covered = covers(p);
};

const need = (which: "passkey" | "fresh") => {
  if (noPasskey) throw new AutopilotMockError(403, NEED_PASSKEY);
  if (which === "fresh" && !fresh) throw new AutopilotMockError(403, STEP_UP);
};

const find = (id: string): AutopilotProject => {
  const p = view.projects.find((x) => x.id === id);
  if (!p) throw new AutopilotMockError(404, "project not found");
  return p;
};

const lines = (xs: string[] | undefined) => (xs ?? []).map((s) => s.trim()).filter(Boolean);

export async function autopilotRoute(method: string, p: string[], b: Record<string, unknown>): Promise<unknown> {
  if (!server) throw new AutopilotMockError(404, "not found");
  const [, , a, id, c] = p; // ["api","autopilot", ...]
  refresh();
  if (method === "GET" && !a) return view;
  if (method === "POST" && a === "on") {
    need("fresh");
    if (view.stopped) throw new AutopilotMockError(409, "autopilot is stopped (Stop all or /stop): resume it first");
    const ids = (b.ids as string[]) ?? [];
    if (ids.length === 0) throw new AutopilotMockError(400, "pick at least one project");
    const results: AutopilotResult[] = ids.map((i) => {
      const pr = view.projects.find((x) => x.id === i);
      if (!pr) return { id: i, name: i, ok: false, error: "not a server project" };
      pr.agents_held = false;
      const r: AutopilotResult = { id: pr.id, name: pr.name, ok: true };
      if (b.plan_routine === true) {
        r.routine = pr.plan_routine ? "exists" : "created";
        pr.plan_routine = true;
      }
      return r;
    });
    view.autostart = true;
    refresh();
    return { results, autostart: true };
  }
  if (method === "POST" && a === "off") {
    const all = b.all === true;
    const ids = all ? view.projects.map((x) => x.id) : ((b.ids as string[]) ?? []);
    const results: AutopilotResult[] = ids.map((i) => {
      const pr = view.projects.find((x) => x.id === i);
      if (!pr) return { id: i, name: i, ok: false, error: "not a server project" };
      pr.agents_held = true;
      pr.auto_merge = false;
      pr.production_confirmed = false;
      return { id: pr.id, name: pr.name, ok: true };
    });
    if (all) {
      view.autostart = false;
      view.telegram_create = false;
    }
    refresh();
    return { results };
  }
  if (method === "PUT" && a === "projects" && id && c === "merge") {
    const pr = find(id);
    const in_ = b as unknown as AutoMergeInput;
    if (!in_.auto_merge) {
      pr.auto_merge = false;
      pr.production_confirmed = false;
      return view;
    }
    need("fresh");
    if (pr.agents_held) throw new AutopilotMockError(409, `allow the agents of ${pr.name} first (Autopilot on)`);
    const production =
      (pr.deploy_ci ?? []).length > 0 ||
      (in_.production === undefined || in_.production === null ? pr.base_branch !== "main" && pr.base_branch !== "dev" : in_.production);
    if (production && in_.confirm_production !== pr.base_branch) {
      throw new AutopilotMockError(
        409,
        `confirm that Baton may merge into ${pr.base_branch} of ${pr.name}, the production line, without asking you`,
      );
    }
    pr.auto_merge = true;
    pr.production = production;
    pr.production_set = in_.production ?? null;
    pr.production_confirmed = production;
    pr.production_ack_by = production ? "owner@example.com" : undefined;
    pr.production_ack_at = production ? iso(0) : null;
    pr.deny_globs = lines(in_.deny_globs);
    pr.max_diff_lines = in_.max_diff_lines || 400;
    pr.max_files = in_.max_files || 20;
    pr.daily_cap = in_.daily_cap || 5;
    pr.enabled_by = "owner@example.com";
    pr.enabled_at = iso(0);
    return view;
  }
  if (method === "PUT" && a === "telegram-create") {
    const on = b.on === true;
    if (on) need("fresh");
    view.telegram_create = on;
    const cap = Number(b.daily_cap ?? 0);
    if (cap > 0) view.telegram_create_cap = cap;
    return view;
  }
  if (method === "PUT" && a === "review-all") {
    const on = b.on === true;
    if (on) need("fresh");
    view.review_all = on;
    return { review_all: on };
  }
  if (method === "POST" && a === "stop") {
    view.stopped = true;
    view.paused = true;
    for (const pr of view.projects) pr.covered = false;
    return { ok: true, cancelled: 2 };
  }
  if (method === "POST" && a === "resume") {
    need("fresh");
    view.stopped = false;
    view.paused = false;
    view.paused_by_telegram = false;
    refresh();
    return view;
  }
  if (method === "POST" && a === "revert") {
    for (const pr of view.projects) {
      const r = pr.recent.find((x) => x.review_id === b.review_id);
      if (r) {
        if (!r.revertable) throw new AutopilotMockError(409, "that merge is already reverted");
        r.revertable = false;
        r.reverted_by = "owner@example.com";
        r.reverted_at = iso(0);
        return { ok: true };
      }
    }
    throw new AutopilotMockError(404, "that is not an auto-merge that can be reverted");
  }
  throw new AutopilotMockError(404, "not found");
}
