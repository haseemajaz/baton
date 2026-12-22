import { createContext, useCallback, useContext, useEffect, useId, useState } from "react";
import { api } from "../api";
import { CopyButton } from "../components/CopyButton";
import {
  enginesApi,
  type Credential,
  type Engine,
  type EngineProfile,
  type EnginesView,
  type Route,
  type Routes,
  type Spend,
  type Target,
} from "../engines";
import { href, timeAgo, useNow, useQuery } from "../lib";
import "./models.css";

const msg = (e: unknown): string => (e instanceof Error ? e.message : String(e));

const STATUS_LABEL: Record<Credential["status"], string> = {
  ok: "OK",
  failing: "Failing",
  unset: "Not set up",
};

/** Plan limits carry a Unix time; accept seconds or milliseconds. */
const limitDate = (t: number): string => new Date(t < 1e12 ? t * 1000 : t).toLocaleString();

/* ---------- engines ---------- */

/**
 * How a run's spend is bounded, and the key limit the owner set at the provider.
 * Baton cannot read that limit from the provider: it records what the owner enters.
 */
function SpendBlock({
  id,
  name,
  s,
  editable,
  reason,
  onView,
}: {
  id: string;
  name: string;
  s: Spend;
  editable: boolean;
  reason: string;
  onView: (v: EnginesView) => void;
}) {
  const inputId = useId();
  const [value, setValue] = useState(s.key_limit_usd > 0 ? String(s.key_limit_usd) : "");
  const [saving, setSaving] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  if (s.legacy) {
    return (
      <div className="mdl-line" data-testid="engine-spend">
        Spend: {s.spend_detail}
      </div>
    );
  }
  const save = async (usd: number) => {
    setSaving(true);
    setErr(null);
    try {
      onView(await enginesApi.setKeyLimit(id, usd));
    } catch (e) {
      setErr(msg(e));
    } finally {
      setSaving(false);
    }
  };
  const parsed = Number(value);
  const valid = value.trim() !== "" && Number.isFinite(parsed) && parsed > 0;
  return (
    <div className="mdl-spend" data-testid="engine-spend" data-spend-ok={s.spend_ok} role="group" aria-label={`${name} spend`}>
      <div className={`mdl-line ${s.spend_ok ? "" : "mdl-line--warn"}`} data-testid="engine-spend-detail">
        Spend: {s.spend_detail}
      </div>
      {!s.metered && (
        <p className="muted" style={{ fontSize: 12.5, margin: 0 }}>
          {name} reports usage only when a run ends, so Baton cannot stop a run at its cap. Automatic runs need a spend
          limit set on its key at the provider; enter that limit here once you have set it.
        </p>
      )}
      <div className="mdl-spend__row">
        <label htmlFor={inputId}>Key limit set at provider (USD)</label>
        <input
          id={inputId}
          className="field"
          type="number"
          min={0}
          step="any"
          inputMode="decimal"
          value={value}
          disabled={!editable || saving}
          title={editable ? undefined : reason}
          onChange={(ev) => setValue(ev.target.value)}
          style={{ width: 110 }}
        />
        <button
          type="button"
          className="btn btn--sm"
          disabled={!editable || saving || !valid || parsed === s.key_limit_usd}
          onClick={() => void save(parsed)}
        >
          Save
        </button>
        {s.key_limit_usd > 0 && (
          <button type="button" className="btn btn--sm" disabled={!editable || saving} onClick={() => void save(0)}>
            Remove
          </button>
        )}
      </div>
      {err && (
        <p className="mdl-fail" role="alert" style={{ margin: 0 }}>
          {err}
        </p>
      )}
    </div>
  );
}

/** Server role: the connectors that have a card in Settings (keys pasted there); empty elsewhere. */
const CardsContext = createContext<ReadonlySet<string>>(new Set());

function CredentialRow({ c, now }: { c: Credential; now: number }) {
  const cards = useContext(CardsContext);
  return (
    <li className="mdl-cred" data-testid="engine-credential" data-status={c.status}>
      <div className="mdl-cred__top">
        <span className="mono">{c.connector}</span>
        <span className="pill" data-status={c.status}>
          {STATUS_LABEL[c.status]}
        </span>
        {c.login && <span className="badge">own login</span>}
        <span className="muted" style={{ fontSize: 12.5 }}>
          {c.checked_at ? `Checked ${timeAgo(c.checked_at, now)}` : "Never checked"}
        </span>
      </div>
      {c.detail && <div className="mdl-cred__detail">{c.detail}</div>}
      {c.set_command && (
        <div className="cmd" data-testid="set-command">
          <code>{c.set_command}</code>
          <CopyButton text={c.set_command} label={`Copy set command for ${c.connector}`} />
        </div>
      )}
      {cards.has(c.connector) && (
        <a
          className={`btn btn--sm${c.status === "ok" ? "" : " btn--primary"}`}
          href={href("settings", { focus: `connector-${c.connector}` })}
          data-testid="credential-setup"
        >
          {c.status === "ok" ? "Open its card" : "Set up"}
        </a>
      )}
    </li>
  );
}

function EngineCard({
  e,
  editable,
  reason,
  busy,
  onToggle,
  onTested,
  onView,
}: {
  e: Engine;
  editable: boolean;
  reason: string;
  busy: boolean;
  onToggle: (enabled: boolean) => void;
  onTested: () => void;
  onView: (v: EnginesView) => void;
}) {
  const now = useNow(30_000);
  const [testing, setTesting] = useState(false);
  const [result, setResult] = useState<{ ok: boolean; text: string } | null>(null);
  const exits = Object.entries(e.exits ?? {});

  const test = async () => {
    setTesting(true);
    setResult(null);
    try {
      const r = await enginesApi.test(e.id);
      setResult({
        ok: r.ok,
        text: `${r.ok ? "Test passed" : "Test failed"}: ${r.detail}`,
      });
      onTested();
    } catch (err) {
      setResult({ ok: false, text: `Test could not run: ${msg(err)}` });
    } finally {
      setTesting(false);
    }
  };

  return (
    <article
      className="mdl-engine"
      data-testid="engine-card"
      data-engine={e.id}
      data-enabled={e.enabled}
      data-ready={e.ready}
      aria-label={`${e.name} engine`}
    >
      <div className="mdl-head">
        <h3 className="mdl-engine__name">{e.name}</h3>
        {e.experimental && <span className="badge badge--amber">Experimental</span>}
        <span className="spacer" />
        <span className="pill" data-status={e.ready ? "ok" : "failing"} data-testid="engine-ready">
          {e.ready ? "Ready" : "Not ready"}
        </span>
      </div>

      <div className="mdl-line" data-testid="engine-install">
        {e.probe.installed ? (
          <>
            Installed
            {e.probe.version ? (
              <>
                {" "}
                · <span className="mono">{e.probe.version}</span>
              </>
            ) : null}
            {e.probe.path ? (
              <>
                {" "}
                · <span className="mono">{e.probe.path}</span>
              </>
            ) : null}
          </>
        ) : (
          <span className="mdl-line--warn">
            Not installed{e.probe.error ? ` (${e.probe.error})` : ""}. Binary: <span className="mono">{e.bin}</span>
          </span>
        )}
      </div>
      <div className={`mdl-line ${e.ready ? "" : "mdl-line--warn"}`} data-testid="engine-ready-detail">
        {e.ready_detail}
      </div>
      {e.note && (
        <div className="muted" style={{ fontSize: 12.5 }}>
          {e.note}
        </div>
      )}
      {/* keyed by the stored limit: the field starts again from it after a save */}
      <SpendBlock
        key={e.key_limit_usd}
        id={e.id}
        name={e.name}
        s={e}
        editable={editable}
        reason={reason}
        onView={onView}
      />

      {(e.credentials ?? []).length > 0 && (
        <ul className="mdl-creds" aria-label={`${e.name} credentials`}>
          {(e.credentials ?? []).map((c) => (
            <CredentialRow key={c.connector} c={c} now={now} />
          ))}
        </ul>
      )}

      {(e.limits ?? []).length > 0 && (
        <div aria-label={`${e.name} plan limits`} role="group">
          {(e.limits ?? []).map((l) => (
            <div className="mdl-limit" key={l.name}>
              <span>{l.name}</span>
              <progress value={Math.min(100, Math.max(0, l.used_pct))} max={100} aria-label={`${l.name} used`} />
              <span className="muted">
                {Math.round(l.used_pct)}% · resets {limitDate(l.resets_at)}
              </span>
            </div>
          ))}
        </div>
      )}

      <div className="mdl-line" data-testid="engine-last-test">
        {e.last_test ? (
          <>
            Last test: <b className={e.last_test.ok ? "mdl-ok" : "mdl-fail"}>{e.last_test.ok ? "passed" : "failed"}</b>{" "}
            <span className="muted">{timeAgo(e.last_test.at, now)}</span> · {e.last_test.detail}
          </>
        ) : (
          <span className="muted">Not tested yet</span>
        )}
      </div>

      {(exits.length > 0 || e.model_format) && (
        <details>
          <summary>Models and exit codes</summary>
          {e.model_format && <p style={{ marginTop: 6 }}>Model format: {e.model_format}</p>}
          {(e.models ?? []).length > 0 && (
            <p>
              Suggestions: <span className="mono">{(e.models ?? []).join(", ")}</span>
            </p>
          )}
          {exits.length > 0 && (
            <dl>
              {exits.map(([code, meaning]) => (
                <div key={code} style={{ display: "contents" }}>
                  <dt className="mono">{code}</dt>
                  <dd>{meaning}</dd>
                </div>
              ))}
            </dl>
          )}
        </details>
      )}

      <div className="mdl-foot">
        <span className="mdl-switch" title={editable ? undefined : reason}>
          <button
            type="button"
            className="toggle"
            role="switch"
            aria-checked={e.enabled}
            aria-label={`${e.name} enabled`}
            disabled={!editable || busy}
            onClick={() => onToggle(!e.enabled)}
          />
          <span aria-hidden="true">{e.enabled ? "Enabled" : "Disabled"}</span>
        </span>
        <span className="spacer" />
        <button
          type="button"
          className="btn btn--sm"
          disabled={testing}
          aria-label={`Test ${e.name}`}
          onClick={() => void test()}
          data-testid="engine-test"
        >
          {testing ? "Testing…" : "Test"}
        </button>
      </div>
      <p
        role="status"
        aria-live="polite"
        className={result ? (result.ok ? "mdl-ok" : "mdl-fail") : "sr-only"}
        data-testid="engine-test-result"
      >
        {result?.text ?? ""}
      </p>
    </article>
  );
}

function ProfileCard({
  p,
  engineName,
  editable,
  reason,
  onView,
}: {
  p: EngineProfile;
  engineName: string;
  editable: boolean;
  reason: string;
  onView: (v: EnginesView) => void;
}) {
  return (
    <article className="mdl-engine" data-testid="profile-card" data-ready={p.ready} aria-label={`${p.name} profile`}>
      <div className="mdl-head">
        <h3 className="mdl-engine__name">{p.name}</h3>
        <span className="spacer" />
        <span className="pill" data-status={p.ready ? "ok" : "unset"}>
          {p.ready ? "Ready" : "Not ready"}
        </span>
      </div>
      <div className="mdl-line">Runs through {engineName}</div>
      <div className="mdl-line">
        Endpoint: <span className="mono">{p.base_url}</span>
      </div>
      <div className="mdl-line">
        Models: <span className="mono">{(p.models ?? []).join(", ")}</span>
      </div>
      {p.small_model && (
        <div className="mdl-line">
          Small model: <span className="mono">{p.small_model}</span>
        </div>
      )}
      <div className={`mdl-line ${p.ready ? "" : "mdl-line--warn"}`}>{p.ready_detail}</div>
      <SpendBlock
        key={p.key_limit_usd}
        id={p.id}
        name={p.name}
        s={p}
        editable={editable}
        reason={reason}
        onView={onView}
      />
    </article>
  );
}

/* ---------- routing ---------- */

function suggestions(view: EnginesView, t: Target): string[] {
  const prof = t.profile ? (view.profiles ?? []).find((p) => p.id === t.profile) : undefined;
  if (prof) return prof.models ?? [];
  return (view.engines ?? []).find((e) => e.id === t.engine)?.models ?? [];
}

const keepOrFirst = (list: string[], current: string): string => (list.includes(current) ? current : (list[0] ?? ""));

function TargetEditor({
  view,
  tag,
  label,
  target,
  disabled,
  onChange,
  actions,
}: {
  view: EnginesView;
  tag: string;
  label: string;
  target: Target;
  disabled: boolean;
  onChange: (t: Target) => void;
  actions?: React.ReactNode;
}) {
  const dl = useId();
  const engine = (view.engines ?? []).find((e) => e.id === target.engine);
  const profiles = (view.profiles ?? []).filter((p) => p.engine === target.engine);
  const models = suggestions(view, target);
  const flags: string[] = [];
  if (engine && !engine.enabled) flags.push("This engine is disabled, so this choice is skipped until you enable it.");
  const prof = (view.profiles ?? []).find((p) => p.id === target.profile);
  if (prof && !prof.ready) flags.push(`Profile ${prof.name} is not set up: ${prof.ready_detail}.`);

  return (
    <div className="mdl-target" data-testid="route-target">
      <span className="mdl-target__tag">{tag}</span>
      <select
        className="field"
        aria-label={`${label} engine`}
        value={target.engine}
        disabled={disabled}
        onChange={(ev) => {
          const next = { engine: ev.target.value, profile: "", model: "" };
          onChange({
            ...next,
            model: keepOrFirst(suggestions(view, next), ""),
          });
        }}
      >
        {(view.engines ?? []).map((e) => (
          <option key={e.id} value={e.id}>
            {e.name}
            {e.enabled ? "" : " (disabled)"}
          </option>
        ))}
      </select>
      <select
        className="field"
        aria-label={`${label} profile`}
        value={target.profile}
        disabled={disabled}
        onChange={(ev) => {
          const next = { ...target, profile: ev.target.value };
          onChange({
            ...next,
            model: keepOrFirst(suggestions(view, next), target.model),
          });
        }}
      >
        <option value="">none</option>
        {profiles.map((p) => (
          <option key={p.id} value={p.id}>
            {p.name}
          </option>
        ))}
      </select>
      <input
        className="field mono"
        aria-label={`${label} model`}
        list={dl}
        value={target.model}
        placeholder={engine?.model_format ?? "model"}
        disabled={disabled}
        spellCheck={false}
        onChange={(ev) => onChange({ ...target, model: ev.target.value })}
      />
      <datalist id={dl}>
        {models.map((m) => (
          <option key={m} value={m} />
        ))}
      </datalist>
      <div className="mdl-target__actions">{actions}</div>
      {flags.length > 0 && (
        <div className="mdl-flags" data-testid="route-flags">
          {flags.join(" ")}
        </div>
      )}
    </div>
  );
}

function RoleEditor({
  view,
  size,
  role,
  route,
  disabled,
  onChange,
}: {
  view: EnginesView;
  size: string;
  role: string;
  route: Route;
  disabled: boolean;
  onChange: (r: Route) => void;
}) {
  const base = `${size} ${role}`;
  const fallbacks = route.fallbacks ?? [];
  const used = role === "implementer";
  const setFallback = (i: number, t: Target) =>
    onChange({
      ...route,
      fallbacks: fallbacks.map((f, j) => (j === i ? t : f)),
    });
  const move = (i: number, d: -1 | 1) => {
    const f = [...fallbacks];
    const [x] = f.splice(i, 1);
    if (x) f.splice(i + d, 0, x);
    onChange({ ...route, fallbacks: f });
  };
  const add = () => {
    const other =
      (view.engines ?? []).find((e) => e.id !== route.engine && e.enabled) ??
      (view.engines ?? []).find((e) => e.id !== route.engine) ??
      (view.engines ?? [])[0];
    if (!other) return;
    const t: Target = {
      engine: other.id,
      profile: "",
      model: other.models?.[0] ?? "",
    };
    onChange({ ...route, fallbacks: [...fallbacks, t] });
  };
  const full = fallbacks.length >= view.max_fallbacks;

  return (
    <div
      className="mdl-role"
      role="group"
      aria-label={`Size ${size}, ${role}`}
      data-testid="route-role"
      data-role={role}
    >
      <div className="mdl-role__head">
        <h4>{role}</h4>
        {used ? (
          <span className="badge badge--accent">Used by the dispatcher</span>
        ) : (
          <span className="badge">Not used by the dispatcher yet</span>
        )}
      </div>
      <TargetEditor
        view={view}
        tag="Primary"
        label={base}
        target={route}
        disabled={disabled}
        onChange={(t) => onChange({ ...route, ...t })}
      />
      <ol className="mdl-fallbacks" aria-label={`Fallbacks for size ${size} ${role}`}>
        {fallbacks.map((f, i) => (
          <li key={i} data-testid="route-fallback">
            <TargetEditor
              view={view}
              tag={`Fallback ${i + 1}`}
              label={`${base} fallback ${i + 1}`}
              target={f}
              disabled={disabled}
              onChange={(t) => setFallback(i, t)}
              actions={
                <>
                  <button
                    type="button"
                    className="btn btn--ghost btn--sm"
                    disabled={disabled || i === 0}
                    aria-label={`Move ${base} fallback ${i + 1} up`}
                    onClick={() => move(i, -1)}
                  >
                    Up
                  </button>
                  <button
                    type="button"
                    className="btn btn--ghost btn--sm"
                    disabled={disabled || i === fallbacks.length - 1}
                    aria-label={`Move ${base} fallback ${i + 1} down`}
                    onClick={() => move(i, 1)}
                  >
                    Down
                  </button>
                  <button
                    type="button"
                    className="btn btn--ghost btn--sm"
                    disabled={disabled}
                    aria-label={`Remove ${base} fallback ${i + 1}`}
                    onClick={() =>
                      onChange({
                        ...route,
                        fallbacks: fallbacks.filter((_, j) => j !== i),
                      })
                    }
                  >
                    Remove
                  </button>
                </>
              }
            />
          </li>
        ))}
      </ol>
      <div style={{ marginTop: 8 }}>
        <button
          type="button"
          className="btn btn--sm"
          disabled={disabled || full}
          aria-label={`Add fallback for ${base}`}
          onClick={add}
          title={full ? `At most ${view.max_fallbacks} fallbacks` : undefined}
        >
          Add fallback
        </button>
        {full && (
          <span className="muted" style={{ fontSize: 12, marginLeft: 8 }}>
            At most {view.max_fallbacks} fallbacks.
          </span>
        )}
      </div>
    </div>
  );
}

function RoutingCard({ view, onView }: { view: EnginesView; onView: (v: EnginesView) => void }) {
  const [draft, setDraft] = useState<Routes | null>(null);
  const [busy, setBusy] = useState<"save" | "reset" | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [saved, setSaved] = useState("");
  const [confirm, setConfirm] = useState(false);

  const routes = draft ?? view.routing.routes;
  const dirty = draft !== null && JSON.stringify(draft) !== JSON.stringify(view.routing.routes);
  const disabled = !view.editable || busy !== null;

  const edit = (size: string, role: string, r: Route) => {
    const next = JSON.parse(JSON.stringify(routes)) as Routes;
    (next[size] ??= {})[role] = r;
    setDraft(next);
    setSaved("");
    setError(null);
  };

  const save = async () => {
    setBusy("save");
    setError(null);
    setSaved("");
    try {
      const v = await enginesApi.saveRouting({
        enabled: view.routing.enabled,
        routes,
      });
      onView(v);
      setDraft(null);
      setSaved("Saved. Routing now uses your table.");
    } catch (e) {
      setError(msg(e));
    } finally {
      setBusy(null);
    }
  };

  const reset = async () => {
    setBusy("reset");
    setError(null);
    setSaved("");
    try {
      const v = await enginesApi.resetRouting();
      onView(v);
      setDraft(null);
      setConfirm(false);
      setSaved("Reset. Routing now uses the defaults.");
    } catch (e) {
      setError(msg(e));
    } finally {
      setBusy(null);
    }
  };

  return (
    <div className="card" data-testid="routing">
      <div className="card__head">
        <h2>Routing</h2>
        <p data-testid="routing-source">Showing {view.routing_source === "stored" ? "your table" : "defaults"}</p>
      </div>
      <p className="mdl-section-note">
        For each size of work, pick the engine, profile and model for each role. The implementer role is what the
        dispatcher uses; the other roles are stored and shown, but the dispatcher does not use them yet.
      </p>
      <p className="mdl-section-note">
        A fallback runs only when the choices above it are disabled, not set up, at their plan limit or over budget;
        another provider is used only if it is listed here.
      </p>
      {(view.sizes ?? []).map((s) => (
        <section className="mdl-size" key={s} aria-labelledby={`mdl-size-${s}`} data-testid="route-size" data-size={s}>
          <h3 id={`mdl-size-${s}`}>Size {s}</h3>
          {(view.roles ?? []).map((r) => {
            const route = routes[s]?.[r];
            return route ? (
              <RoleEditor
                key={r}
                view={view}
                size={s}
                role={r}
                route={route}
                disabled={disabled}
                onChange={(x) => edit(s, r, x)}
              />
            ) : null;
          })}
        </section>
      ))}

      <div className="mdl-bar">
        <button
          type="button"
          className="btn btn--primary"
          disabled={disabled || !dirty}
          onClick={() => void save()}
          data-testid="routing-save"
          title={view.editable ? undefined : view.readonly_reason}
        >
          {busy === "save" ? "Saving…" : "Save routing"}
        </button>
        <button
          type="button"
          className="btn btn--danger"
          disabled={disabled}
          onClick={() => setConfirm(true)}
          data-testid="routing-reset"
          title={view.editable ? undefined : view.readonly_reason}
        >
          Reset to defaults
        </button>
        {dirty && (
          <span className="muted" style={{ fontSize: 12.5 }}>
            Unsaved changes
          </span>
        )}
      </div>
      {confirm && (
        <div className="mdl-confirm" role="group" aria-label="Confirm reset" data-testid="routing-confirm">
          <span>Reset the routing table to the defaults? Your table and any unsaved changes are replaced.</span>
          <button
            type="button"
            className="btn btn--danger btn--sm"
            disabled={busy !== null}
            onClick={() => void reset()}
          >
            {busy === "reset" ? "Resetting…" : "Yes, reset"}
          </button>
          <button
            type="button"
            className="btn btn--ghost btn--sm"
            disabled={busy !== null}
            onClick={() => setConfirm(false)}
          >
            Cancel
          </button>
        </div>
      )}
      <p
        role="status"
        aria-live="polite"
        className={saved ? "mdl-ok" : "sr-only"}
        style={{ marginTop: 8 }}
        data-testid="routing-status"
      >
        {saved}
      </p>
      {error && (
        <p className="error-note" role="alert" style={{ marginTop: 8 }} data-testid="routing-error">
          {error}
        </p>
      )}
    </div>
  );
}

/* ---------- page ---------- */

export function Models() {
  const [view, setView] = useState<EnginesView | undefined>(undefined);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  const reload = useCallback(() => {
    enginesApi
      .view()
      .then((v) => {
        setView(v);
        setLoadError(null);
      })
      .catch((e: unknown) => setLoadError(msg(e)));
  }, []);
  useEffect(() => {
    reload();
  }, [reload]);

  const toggle = async (id: string, enabled: boolean) => {
    setBusy(id);
    setError(null);
    try {
      setView(await enginesApi.setEnabled(id, enabled));
    } catch (e) {
      setError(msg(e));
    } finally {
      setBusy(null);
    }
  };

  const engineName = (id: string) => view?.engines.find((e) => e.id === id)?.name ?? id;
  const conns = useQuery(() => api.connectors(), []);
  const cards = new Set((conns.data?.connectors ?? []).map((c) => c.name));

  return (
    <CardsContext.Provider value={cards}>
      <div className="view">
      <div className="view-head">
        <div>
          <h1>Models</h1>
          <p>
            Which coding engines baton can use, whether each one is ready, and which engine and model does each kind of
            work.
          </p>
        </div>
        {view && (
          <span className="badge" data-testid="models-role">
            Role: {view.role}
          </span>
        )}
      </div>

      {loadError && (
        <div className="error-note" role="alert">
          {loadError}{" "}
          <button type="button" className="btn btn--sm" onClick={reload}>
            Retry
          </button>
        </div>
      )}
      {!view && !loadError && <div className="skeleton" style={{ height: 320 }} />}

      {view && (
        <>
          {!view.editable && (
            <p className="mdl-banner" data-testid="models-readonly">
              Read-only. {view.readonly_reason}
            </p>
          )}
          {(view.notes ?? []).length > 0 && (
            <ul className="mdl-notes" aria-label="Notes">
              {(view.notes ?? []).map((n) => (
                <li key={n}>{n}</li>
              ))}
            </ul>
          )}

          <div className="card">
            <div className="card__head">
              <h2>Engines</h2>
              <p>Disabled engines are skipped by routing. Test is free: a version check and a free key check.</p>
            </div>
            <div className="mdl-engines">
              {(view.engines ?? []).map((e) => (
                <EngineCard
                  key={e.id}
                  e={e}
                  editable={view.editable}
                  reason={view.readonly_reason}
                  busy={busy === e.id}
                  onToggle={(on) => void toggle(e.id, on)}
                  onTested={reload}
                  onView={setView}
                />
              ))}
            </div>
            {error && (
              <p className="error-note" role="alert" style={{ marginTop: 10 }}>
                {error}
              </p>
            )}
          </div>

          {(view.profiles ?? []).length > 0 && (
            <div className="card">
              <div className="card__head">
                <h2>Profiles</h2>
                <p>Other providers run through an engine. Pick one in the routing table.</p>
              </div>
              <div className="mdl-profiles">
                {(view.profiles ?? []).map((p) => (
                  <ProfileCard
                    key={p.id}
                    p={p}
                    engineName={engineName(p.engine)}
                    editable={view.editable}
                    reason={view.readonly_reason}
                    onView={setView}
                  />
                ))}
              </div>
            </div>
          )}

          <RoutingCard view={view} onView={setView} />
        </>
      )}
      </div>
    </CardsContext.Provider>
  );
}
