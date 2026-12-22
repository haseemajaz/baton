// Typed client for the engines and routing API (Models view). The Go server owns the
// contract; keep the shapes here in step with it.
//
// Contract
// - GET    /api/engines                -> EnginesView
// - PUT    /api/engines/routing        body RoutingTable -> EnginesView (400 {"error"} when invalid)
// - DELETE /api/engines/routing        body {} -> EnginesView (reset to defaults)
// - POST   /api/engines/{id}/enabled   body {"enabled": boolean} -> EnginesView
// - POST   /api/engines/{id}/test      body {} -> TestResult (free: version probe + free key check);
//   the UI refetches the view afterwards.
// - Writes send Content-Type: application/json, same-origin. Errors are {"error": string};
//   401 means the login screen (reportUnauthorized, as in api.ts).
// - role: "local" | "server" | "satellite". When editable is false every control is
//   read-only and readonly_reason says why.
// - Engine.ready = installed + credentials ok; ready_detail says what is missing.
// - Credential.status is "ok" | "failing" | "unset"; secrets are never entered in the UI,
//   set_command is the CLI line that sets one.
// - Engine.limits is usually empty: no engine reports plan limits yet. resets_at is a Unix
//   time (seconds); the UI also tolerates milliseconds.
// - Route.profile "" means no profile. Route.fallbacks is ordered, at most max_fallbacks.
// - Only the implementer role is used by the dispatcher; the other roles are stored and shown.

import { ApiError, reportUnauthorized } from "./api";
import { mockEnabled, mockFetch } from "./mock";

export type EngineId = "claude" | "codex" | "gemini" | "antigravity" | "opencode";
export type SizeId = "s" | "m" | "l";
export type RoleId = "implementer" | "reviewer" | "reviewer-deep" | "explorer";
export type CredStatus = "ok" | "failing" | "unset";
export type EngineRole = "local" | "server" | "satellite";

export interface Probe {
  installed: boolean;
  path: string;
  version: string;
  error?: string;
}

export interface Credential {
  connector: string;
  /** the engine's own login is present */
  login: boolean;
  /** a secret is stored for the connector */
  set: boolean;
  status: CredStatus;
  checked_at: string | null;
  detail: string;
  set_command: string;
}

export interface LastTest {
  at: string;
  ok: boolean;
  detail: string;
}

export interface PlanLimit {
  name: string;
  used_pct: number;
  resets_at: number;
}

/**
 * How a run's spend is bounded. legacy: Claude/Codex on their own logins (as before).
 * metered: the engine streams usage and Baton's cost watchdog stops a run at its cap.
 * key_limit_usd: the limit the owner recorded as set on the key at the provider (0 = none).
 * spend_ok false: the dispatcher skips the engine for automatic runs (spend_detail says why).
 */
export interface Spend {
  legacy: boolean;
  metered: boolean;
  key_limit_usd: number;
  spend_ok: boolean;
  spend_detail: string;
}

export interface Engine extends Spend {
  id: EngineId;
  name: string;
  bin: string;
  experimental: boolean;
  connectors: string[];
  own_login: boolean;
  profiles: string[];
  /** model suggestions, not a closed list */
  models: string[];
  model_format: string;
  note: string;
  /** exit code -> meaning */
  exits: Record<string, string>;
  enabled: boolean;
  probe: Probe;
  ready: boolean;
  ready_detail: string;
  credentials: Credential[];
  last_test: LastTest | null;
  limits: PlanLimit[];
}

/** A provider run through an engine (Claude Code with another endpoint). */
export interface EngineProfile extends Spend {
  id: "deepseek" | "openrouter";
  name: string;
  engine: EngineId;
  connector: string;
  base_url: string;
  models: string[];
  small_model: string;
  ready: boolean;
  ready_detail: string;
}

export interface Target {
  engine: string;
  profile: string;
  model: string;
}

export interface Route extends Target {
  fallbacks: Target[];
}

export type Routes = Record<string, Record<string, Route>>;

export interface RoutingTable {
  enabled: Record<string, boolean>;
  routes: Routes;
  /** engine or profile id -> USD limit set on its key at the provider */
  key_limits?: Record<string, number> | null;
}

export interface EnginesView {
  role: EngineRole;
  editable: boolean;
  readonly_reason: string;
  engines: Engine[];
  profiles: EngineProfile[];
  routing: RoutingTable;
  routing_source: "default" | "stored";
  defaults: RoutingTable;
  sizes: SizeId[];
  roles: RoleId[];
  max_fallbacks: number;
  notes: string[];
}

export interface ConnectorCheck extends Credential {
  name: string;
}

export interface TestResult {
  id: string;
  ok: boolean;
  detail: string;
  at: string;
  probe: Probe;
  connectors: ConnectorCheck[];
}

type Method = "GET" | "POST" | "PUT" | "DELETE";

async function request<T>(method: Method, path: string, body?: unknown): Promise<T> {
  if (mockEnabled) {
    try {
      return await mockFetch<T>(method, path, body);
    } catch (e) {
      const status = (e as { status?: unknown }).status;
      if (e instanceof Error && typeof status === "number") {
        if (status === 401) reportUnauthorized();
        throw new ApiError(status, e.message);
      }
      throw e;
    }
  }
  const init: RequestInit = { method, headers: { Accept: "application/json" } };
  if (method !== "GET") {
    // The server refuses writes that are not application/json (CSRF guard).
    init.body = JSON.stringify(body ?? {});
    init.headers = {
      Accept: "application/json",
      "Content-Type": "application/json",
    };
  }
  const res = await fetch(path, init);
  const text = await res.text();
  let data: unknown = null;
  if (text !== "") {
    try {
      data = JSON.parse(text);
    } catch {
      data = null;
    }
  }
  if (!res.ok) {
    const msg =
      data !== null && typeof data === "object" && "error" in data && typeof data.error === "string"
        ? data.error
        : `${res.status} ${res.statusText}`;
    if (res.status === 401) reportUnauthorized();
    throw new ApiError(res.status, msg);
  }
  return data as T;
}

const enc = encodeURIComponent;

export const enginesApi = {
  view: () => request<EnginesView>("GET", "/api/engines"),
  saveRouting: (t: RoutingTable) => request<EnginesView>("PUT", "/api/engines/routing", t),
  resetRouting: () => request<EnginesView>("DELETE", "/api/engines/routing", {}),
  setEnabled: (id: string, enabled: boolean) =>
    request<EnginesView>("POST", `/api/engines/${enc(id)}/enabled`, {
      enabled,
    }),
  test: (id: string) => request<TestResult>("POST", `/api/engines/${enc(id)}/test`, {}),
  /** usd 0 removes the recorded limit */
  setKeyLimit: (id: string, usd: number) =>
    request<EnginesView>("POST", `/api/engines/${enc(id)}/key-limit`, { usd }),
};
