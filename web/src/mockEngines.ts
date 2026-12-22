// In-memory mock of /api/engines for UI work without the Go server (see engines.ts for the
// contract). Writes mutate the state, so flows work end to end within one page load.
// `?engines=readonly` mimics a satellite (editable false) for the read-only states.

import type {
  Credential,
  Engine,
  EngineId,
  EnginesView,
  EngineProfile,
  LastTest,
  Probe,
  Route,
  RoutingTable,
  Spend,
  TestResult,
  Target,
} from "./engines";

class EnginesMockError extends Error {
  readonly status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

const MIN = 60_000;
const iso = (msAgo: number) => new Date(Date.now() - msAgo).toISOString();
const readonly_ =
  typeof window !== "undefined" && new URLSearchParams(window.location.search).get("engines") === "readonly";

/** `?engines=nulls`: the Go server's old answer, nil lists as null (T-24); `?engines=malformed`: a view that breaks rendering. */
const quirk = typeof window !== "undefined" ? new URLSearchParams(window.location.search).get("engines") : null;

const cred = (
  connector: string,
  status: Credential["status"],
  detail: string,
  o: Partial<Credential> = {},
): Credential => ({
  connector,
  login: false,
  set: status === "ok",
  status,
  checked_at: status === "unset" ? null : iso(12 * MIN),
  detail,
  set_command: "",
  ...o,
});

const found = (bin: string, version: string): Probe => ({
  installed: true,
  path: `/opt/homebrew/bin/${bin}`,
  version,
});

type SpendKeys = "legacy" | "metered" | "key_limit_usd" | "spend_ok" | "spend_detail";

interface MockEngine extends Omit<Engine, "ready" | "ready_detail" | SpendKeys> {
  /** fixed explanation used when the engine is ready */
  readyText: string;
}

const engines: MockEngine[] = [
  {
    id: "claude",
    name: "Claude Code",
    bin: "claude",
    experimental: false,
    connectors: [],
    own_login: true,
    profiles: ["deepseek", "openrouter"],
    models: ["claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"],
    model_format: "Claude model id or alias, for example claude-sonnet-5-5",
    note: "Runs headless with claude -p. Uses your Claude login and plan.",
    exits: { "0": "finished", "1": "failed", "2": "usage error" },
    enabled: true,
    probe: found("claude", "2.4.1"),
    readyText: "installed, signed in",
    credentials: [cred("claude-login", "ok", "Signed in (plan login)", { login: true })],
    last_test: {
      at: iso(40 * MIN),
      ok: true,
      detail: "claude 2.4.1, login ok",
    },
    limits: [],
  },
  {
    id: "codex",
    name: "Codex",
    bin: "codex",
    experimental: false,
    connectors: [],
    own_login: true,
    profiles: [],
    models: ["gpt-5-codex", "gpt-5"],
    model_format: "OpenAI model id, for example gpt-5-codex",
    note: "Runs with codex exec. Uses your ChatGPT login.",
    exits: { "0": "finished", "1": "failed" },
    enabled: true,
    probe: found("codex", "0.58.0"),
    readyText: "installed, signed in",
    credentials: [cred("codex-login", "ok", "Signed in with ChatGPT", { login: true })],
    last_test: null,
    limits: [],
  },
  {
    id: "gemini",
    name: "Gemini CLI",
    bin: "gemini",
    experimental: true,
    connectors: ["gemini"],
    own_login: true,
    profiles: [],
    models: ["gemini-2.5-pro", "gemini-2.5-flash"],
    model_format: "Gemini model id, for example gemini-2.5-pro",
    note: "Works with a Google login or a Gemini API key.",
    exits: {
      "0": "finished",
      "1": "failed",
      "42": "bad input",
      "53": "turn limit reached",
    },
    enabled: false,
    probe: found("gemini", "0.14.0"),
    readyText: "installed, signed in with Google (no API key needed)",
    credentials: [
      cred("gemini", "unset", "No API key stored", {
        set_command: "baton connector set gemini",
      }),
      cred("google-login", "ok", "Google login found", { login: true }),
    ],
    last_test: null,
    limits: [],
  },
  {
    id: "antigravity",
    name: "Antigravity",
    bin: "agy",
    experimental: true,
    connectors: [],
    own_login: true,
    profiles: [],
    models: [],
    model_format: "Model name as the agy CLI reports it",
    note: "Experimental. Not tested against a real run yet.",
    exits: { "0": "finished", "1": "failed" },
    enabled: false,
    probe: {
      installed: false,
      path: "",
      version: "",
      error: "agy not found on PATH",
    },
    readyText: "installed",
    credentials: [cred("google-login", "unset", "Google login not found")],
    last_test: null,
    limits: [],
  },
  {
    id: "opencode",
    name: "OpenCode",
    bin: "opencode",
    experimental: true,
    connectors: ["openrouter", "deepseek"],
    own_login: false,
    profiles: [],
    models: ["openrouter/anthropic/claude-sonnet-5-5", "deepseek/deepseek-chat"],
    model_format: "provider/model, for example deepseek/deepseek-chat",
    note: "Needs at least one provider key.",
    exits: { "0": "finished", "1": "failed" },
    enabled: false,
    probe: found("opencode", "1.2.3"),
    readyText: "installed, openrouter key ok",
    credentials: [
      cred("openrouter", "ok", "Key accepted", {
        set_command: "baton connector set openrouter",
      }),
      cred("deepseek", "unset", "No API key stored", {
        set_command: "baton connector set deepseek",
      }),
    ],
    last_test: null,
    limits: [],
  },
];

const profiles: (Omit<EngineProfile, SpendKeys> & { connectorReady: boolean })[] = [
  {
    id: "deepseek",
    name: "DeepSeek",
    engine: "claude",
    connector: "deepseek",
    base_url: "https://api.deepseek.com/anthropic",
    models: ["deepseek-chat", "deepseek-reasoner"],
    small_model: "deepseek-chat",
    ready: false,
    ready_detail: "deepseek key not set",
    connectorReady: false,
  },
  {
    id: "openrouter",
    name: "OpenRouter",
    engine: "claude",
    connector: "openrouter",
    base_url: "https://openrouter.ai/api",
    models: ["anthropic/claude-sonnet-5-5", "deepseek/deepseek-chat-v3.1"],
    small_model: "anthropic/claude-haiku-5-5",
    ready: true,
    ready_detail: "openrouter key ok",
    connectorReady: true,
  },
];

const SIZES = ["s", "m", "l"] as const;
const ROLES = ["implementer", "reviewer", "reviewer-deep", "explorer"] as const;

const route = (model: string): Route => ({
  engine: "claude",
  profile: "",
  model,
  fallbacks: [],
});

function defaults(): RoutingTable {
  const routes: RoutingTable["routes"] = {};
  for (const s of SIZES) {
    routes[s] = {
      implementer: route(s === "l" ? "claude-opus-5-5" : "claude-sonnet-5-5"),
      reviewer: route("claude-sonnet-5-5"),
      "reviewer-deep": route("claude-opus-5-5"),
      explorer: route("claude-haiku-5-5"),
    };
  }
  return {
    enabled: {
      claude: true,
      codex: true,
      gemini: false,
      antigravity: false,
      opencode: false,
    },
    routes,
  };
}

let routing: RoutingTable = defaults();
let source: "default" | "stored" = "default";

/** As the server: Claude/Codex bounded as before; streamed usage is metered; the rest need a key limit. */
function spend(id: string, profile: boolean): Spend {
  const legacy = !profile && (id === "claude" || id === "codex");
  const metered = profile || id === "opencode";
  const limit = routing.key_limits?.[id] ?? 0;
  if (legacy)
    return {
      legacy,
      metered,
      key_limit_usd: 0,
      spend_ok: true,
      spend_detail: "bounded as before engines (Claude's --max-budget-usd, Codex's plan)",
    };
  if (limit > 0)
    return {
      legacy,
      metered,
      key_limit_usd: limit,
      spend_ok: true,
      spend_detail: `key limit set at provider: $${limit}${metered ? "; Baton's cost watchdog also stops a run at its cap" : ""}`,
    };
  if (metered)
    return {
      legacy,
      metered,
      key_limit_usd: 0,
      spend_ok: true,
      spend_detail: "Baton's cost watchdog stops a run at its cap",
    };
  return {
    legacy,
    metered,
    key_limit_usd: 0,
    spend_ok: false,
    spend_detail: `${id} reports no usage while it runs: set a spend limit on its key at the provider and record it in Models`,
  };
}

function view(): EnginesView {
  const v = buildView();
  if (quirk === "nulls") {
    for (const e of v.engines) {
      if (e.id === "codex" || e.id === "antigravity") {
        (e as { models: string[] | null }).models = null;
        (e as { profiles: string[] | null }).profiles = null;
      }
    }
  }
  if (quirk === "malformed") (v as { routing: unknown }).routing = null;
  return v;
}

function buildView(): EnginesView {
  const out: Engine[] = engines.map(({ readyText, ...e }) => {
    const ready = e.probe.installed && e.credentials.some((c) => c.status === "ok");
    const missing = e.credentials.filter((c) => c.status !== "ok").map((c) => c.connector);
    return {
      ...e,
      ...spend(e.id, false),
      enabled: routing.enabled[e.id] ?? false,
      ready,
      ready_detail: !e.probe.installed
        ? `${e.bin} is not installed`
        : ready
          ? missing.length > 0 && e.id === "opencode"
            ? `${readyText}; ${missing.join(", ")} key not set`
            : readyText
          : `credentials missing: ${missing.join(", ")}`,
    };
  });
  return {
    role: readonly_ ? "satellite" : "local",
    editable: !readonly_,
    readonly_reason: readonly_ ? "This is a satellite. Change engines and routing on the server." : "",
    engines: out,
    profiles: profiles.map(({ connectorReady, ...p }) => {
      void connectorReady;
      return { ...p, ...spend(p.id, true) };
    }),
    routing,
    routing_source: source,
    defaults: defaults(),
    sizes: [...SIZES],
    roles: [...ROLES],
    max_fallbacks: 4,
    notes: [
      "Plan limits are not reported by any engine yet, so limit-based fallbacks never trigger.",
      "Secrets are never entered here. Use the copied command in a terminal.",
    ],
  };
}

function checkTarget(where: string, t: Target): void {
  const e = engines.find((x) => x.id === t.engine);
  if (!e) throw new EnginesMockError(400, `${where}: unknown engine "${t.engine}"`);
  if (t.model.trim() === "") throw new EnginesMockError(400, `${where}: model is required`);
  if (t.profile !== "") {
    const p = profiles.find((x) => x.id === t.profile);
    if (!p || p.engine !== t.engine)
      throw new EnginesMockError(400, `${where}: profile "${t.profile}" does not run through ${e.name}`);
  }
}

function validate(t: RoutingTable): void {
  for (const s of SIZES) {
    for (const r of ROLES) {
      const rt = t.routes?.[s]?.[r];
      if (!rt) throw new EnginesMockError(400, `route ${s}/${r} is missing`);
      checkTarget(`route ${s}/${r}`, rt);
      if ((rt.fallbacks ?? []).length > 4) throw new EnginesMockError(400, `route ${s}/${r}: at most 4 fallbacks`);
      (rt.fallbacks ?? []).forEach((f, i) => checkTarget(`route ${s}/${r} fallback ${i + 1}`, f));
    }
  }
}

function runTest(id: string): TestResult {
  const e = engines.find((x) => x.id === id);
  if (!e) throw new EnginesMockError(404, "engine not found");
  const at = new Date().toISOString();
  const checks = e.credentials.map((c) => ({
    ...c,
    name: c.connector,
    checked_at: c.status === "unset" ? null : at,
  }));
  e.credentials.forEach((c) => {
    if (c.status !== "unset") c.checked_at = at;
  });
  const ok = e.probe.installed && e.credentials.some((c) => c.status === "ok");
  const detail = !e.probe.installed
    ? `${e.bin} not found on PATH`
    : ok
      ? `${e.bin} ${e.probe.version}, credentials ok`
      : `${e.bin} ${e.probe.version}, no working credentials`;
  const last: LastTest = { at, ok, detail };
  e.last_test = last;
  return { id, ok, detail, at, probe: e.probe, connectors: checks };
}

/** Router for /api/engines*: p is the split path, ["api", "engines", ...]. */
export function enginesRoute(method: string, p: string[], b: Record<string, unknown>): unknown {
  const [, , x, y] = p;
  if (method === "GET" && x === undefined) return view();
  if (x === "routing") {
    if (!view().editable) throw new EnginesMockError(403, view().readonly_reason);
    if (method === "PUT") {
      const t = b as unknown as RoutingTable;
      validate(t);
      routing = {
        enabled: { ...routing.enabled },
        routes: JSON.parse(JSON.stringify(t.routes)) as RoutingTable["routes"],
        key_limits: t.key_limits ?? routing.key_limits,
      };
      source = "stored";
      return view();
    }
    if (method === "DELETE") {
      routing = defaults();
      source = "default";
      return view();
    }
  }
  if (method === "POST" && x && y === "enabled") {
    if (!view().editable) throw new EnginesMockError(403, view().readonly_reason);
    if (!engines.some((e) => e.id === (x as EngineId))) throw new EnginesMockError(404, "engine not found");
    routing = {
      ...routing,
      enabled: { ...routing.enabled, [x]: b.enabled === true },
    };
    return view();
  }
  if (method === "POST" && x && y === "test") return runTest(x);
  if (method === "POST" && x && y === "key-limit") {
    if (!view().editable) throw new EnginesMockError(403, view().readonly_reason);
    const known = engines.some((e) => e.id === x && e.id !== "claude" && e.id !== "codex") || profiles.some((q) => q.id === x);
    if (!known) throw new EnginesMockError(404, "unknown engine or profile (Claude and Codex logins have none)");
    const usd = b.usd;
    if (typeof usd !== "number" || !Number.isFinite(usd) || usd < 0 || usd > 1e6)
      throw new EnginesMockError(400, 'body must be {"usd": number} (0 = none)');
    const limits = { ...(routing.key_limits ?? {}) };
    if (usd === 0) delete limits[x];
    else limits[x] = usd;
    routing = { ...routing, key_limits: limits };
    return view();
  }
  throw new EnginesMockError(404, "not found");
}
