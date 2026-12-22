import { useEffect, useState } from "react";
import { api, type AuthMe, type GatePolicy } from "../api";
import { forceLogin } from "../auth";
import { AddDevice } from "../components/AddDevice";
import { ConfirmButton } from "../components/ConfirmButton";
import { ConnectorCard } from "../components/ConnectorCard";
import { CopyButton } from "../components/CopyButton";
import { MonoTile } from "../components/MonoTile";
import { SpendingSettings } from "../components/SpendingSettings";
import { href, invalidate, timeAgo, usd, useNow, useQuery } from "../lib";
import { withStepUp } from "../stepup";
import { createPasskey, passkeysSupported } from "../webauthn";

const CHECK_HINT: Record<string, string> = {
  gitleaks: "Secrets scan. Always blocking.",
  "tls-disable": "Refuses code that turns off TLS checks. Always blocking.",
  lint: "Linters for the detected stack.",
  "unit-tests": "Fast unit tests, under ~30 s.",
  typecheck: "tsc, mypy or go vet.",
  "deps-audit": "Known-vulnerable dependencies.",
};

function NewProjects() {
  const q = useQuery(() => api.needsYou(), []);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const act = async (id: string, track: boolean) => {
    setBusy(id);
    setError(null);
    try {
      if (track) await api.trackProject(id);
      else await api.ignoreProject(id);
      invalidate(true);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };
  const list = q.data?.new_projects ?? [];
  return (
    <div className="card" aria-labelledby="set-new">
      <div className="card__head">
        <h2 id="set-new">New projects</h2>
        <p>Nothing is audited or written until you track a project.</p>
      </div>
      {!q.data ? (
        <div className="skeleton" style={{ height: 100 }} />
      ) : list.length === 0 ? (
        <p className="empty">
          No new projects found in the last scan. Put a git project under one of your roots, or set one up with{" "}
          <span className="mono">baton init &lt;path&gt;</span> <CopyButton text="baton init ." label="Copy baton init" />
        </p>
      ) : (
        <div className="rows">
          {list.map((p) => (
            <div className="row" key={p.id}>
              <div className="row__name">
                <MonoTile name={p.name} />
                <span>{p.name}</span>
              </div>
              <div className="row__body">
                <div className="mono" style={{ overflowWrap: "anywhere" }}>
                  {p.path}
                </div>
                <div className="muted" style={{ fontSize: 12, marginTop: 3 }}>
                  {p.stack.join(" · ")} · {p.profile} · {p.has_git ? "git repo" : "no git yet"} · found{" "}
                  {timeAgo(p.discovered)}
                </div>
              </div>
              <div className="row__actions">
                <button className="btn btn--primary btn--sm" disabled={busy === p.id} onClick={() => void act(p.id, true)}>
                  Track
                </button>
                <ConfirmButton
                  label="Ignore"
                  ariaLabel={`Ignore ${p.name}`}
                  title={`Ignore ${p.name}?`}
                  sentence={`Baton stops showing ${p.name} as new and never audits, dispatches or writes to it. Nothing in the folder changes; track it later with baton track ${p.name}.`}
                  confirmLabel="Ignore project"
                  disabled={busy === p.id}
                  onConfirm={() => act(p.id, false)}
                />
              </div>
            </div>
          ))}
        </div>
      )}
      {error && (
        <p className="error-note" role="alert" style={{ marginTop: 8 }}>
          {error}
        </p>
      )}
    </div>
  );
}

function Policy() {
  const projects = useQuery(() => api.knowledge(), []);
  const [picked, setId] = useState("");
  // Until the user picks one, the first project is selected.
  const id = picked || projects.data?.projects[0]?.id || "";
  const detail = useQuery(() => (id ? api.project(id) : Promise.resolve(null)), [id]);
  const [error, setError] = useState<string | null>(null);
  const [pending, setPending] = useState<string | null>(null);

  const toggle = async (p: GatePolicy) => {
    if (p.locked || !id) return;
    setPending(p.check);
    setError(null);
    try {
      await api.setPolicy(id, p.check, !p.blocking);
      detail.reload();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setPending(null);
    }
  };

  const d = detail.data;
  return (
    <div className="card">
      <div className="card__head">
        <h2>Gate policy</h2>
        <label style={{ display: "inline-flex", alignItems: "center", gap: 8, fontSize: 12.5, color: "var(--muted)" }}>
          Project
          <select className="field" value={id} onChange={(e) => setId(e.target.value)}>
            {(projects.data?.projects ?? []).map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}
              </option>
            ))}
          </select>
        </label>
      </div>
      <p className="muted" style={{ fontSize: 13, marginBottom: 10 }}>
        Checks run in the pre-commit hook. Off means the check warns; on means it blocks the commit.
      </p>
      {!d ? (
        <div className="skeleton" style={{ height: 220 }} />
      ) : (
        <div className="grid-2" style={{ gridTemplateColumns: "minmax(0,1.3fr) minmax(0,1fr)", gap: 28 }}>
          <div>
            {d.policy.map((p) => (
              <div className="switch" key={p.check}>
                <div>
                  <div className="switch__label" id={`pol-${p.check}`}>
                    {p.check}
                  </div>
                  <div className="switch__hint">{CHECK_HINT[p.check] ?? (p.blocking ? "Blocking" : "Warn only")}</div>
                </div>
                <button
                  className="toggle"
                  role="switch"
                  aria-checked={p.blocking}
                  aria-labelledby={`pol-${p.check}`}
                  disabled={p.locked || pending === p.check}
                  onClick={() => void toggle(p)}
                />
              </div>
            ))}
          </div>
          <div>
            <h3 style={{ fontSize: 13.5, marginBottom: 8 }}>Recent gate runs</h3>
            <div className="rows">
              {d.gate_runs.map((r) => (
                <div
                  key={r.ts}
                  className="kv__row"
                  style={{ gridTemplateColumns: "auto minmax(0,1fr) auto", alignItems: "center" }}
                >
                  <span
                    className={`badge ${r.result === "pass" ? "" : r.result === "fail" ? "badge--red" : "badge--amber"}`}
                    style={r.result === "pass" ? { color: "var(--green)" } : undefined}
                  >
                    {r.result}
                  </span>
                  <span className="muted" style={{ fontSize: 12.5 }}>
                    {r.failed.length ? r.failed.join(", ") : "all checks"} · {(r.duration_ms / 1000).toFixed(1)} s
                  </span>
                  <span className="muted" style={{ fontSize: 12 }}>
                    {timeAgo(r.ts)}
                  </span>
                </div>
              ))}
            </div>
          </div>
        </div>
      )}
      {error && (
        <p className="error-note" role="alert" style={{ marginTop: 8 }}>
          {error}
        </p>
      )}
    </div>
  );
}

/** Dispatcher: enabled and notifications come from config.toml (read-only here); pause is live. */
function Dispatch() {
  const sys = useQuery(() => api.system(), []);
  const disp = useQuery(() => api.dispatch(), []);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const d = sys.data?.dispatch;
  const paused = disp.data?.paused ?? d?.paused ?? false;

  const toggle = async () => {
    setBusy(true);
    setError(null);
    try {
      if (paused) await api.resumeDispatch();
      else await api.pauseDispatch();
      disp.reload();
      sys.reload();
      invalidate();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="card" aria-labelledby="set-dispatch">
      <div className="card__head">
        <h2 id="set-dispatch">Agent dispatch</h2>
        <p>
          {disp.data
            ? `${usd(disp.data.spent_usd)} of ${usd(disp.data.budget_usd, 0)} today · Codex ${disp.data.codex_runs} / ${disp.data.codex_limit}`
            : ""}
        </p>
      </div>
      {!d ? (
        <div className="skeleton" style={{ height: 150 }} />
      ) : (
        <div>
          <div className="switch">
            <div>
              <div className="switch__label" id="disp-enabled">
                Dispatcher enabled
              </div>
              <div className="switch__hint">Runs @agent items in Ready by themselves. Set dispatch.enabled in config.toml.</div>
            </div>
            <button className="toggle" role="switch" aria-checked={d.enabled} aria-labelledby="disp-enabled" disabled />
          </div>
          <div className="switch">
            <div>
              <div className="switch__label" id="disp-notify">
                Notifications
              </div>
              <div className="switch__hint">
                macOS notification when a session needs approval or a review is ready. Set dispatch.notify in config.toml.
              </div>
            </div>
            {d.notify === undefined ? (
              <span className="muted" style={{ fontSize: 12.5 }}>
                set in config
              </span>
            ) : (
              <button className="toggle" role="switch" aria-checked={d.notify} aria-labelledby="disp-notify" disabled />
            )}
          </div>
          <div className="switch">
            <div>
              <div className="switch__label" id="disp-paused">
                Paused
              </div>
              <div className="switch__hint">No new run starts while paused; running ones finish.</div>
            </div>
            <button
              className="toggle"
              role="switch"
              aria-checked={paused}
              aria-labelledby="disp-paused"
              disabled={busy || !d.enabled}
              onClick={() => void toggle()}
            />
          </div>
        </div>
      )}
      {error && (
        <p className="error-note" role="alert" style={{ marginTop: 8 }}>
          {error}
        </p>
      )}
    </div>
  );
}

/* ---------- stage 3: server role (each section hides itself when its endpoint is absent) ---------- */

function Connectors() {
  const q = useQuery(() => api.connectors(), []);
  // null = local-role server (404): no section. Undefined = still loading.
  if (!q.data) {
    return q.error ? (
      <p className="error-note" role="alert">
        Could not load connectors: {q.error}
      </p>
    ) : null;
  }
  const list = q.data.connectors;
  return (
    <section className="card" aria-labelledby="set-connectors" data-testid="connectors">
      <div className="card__head">
        <h2 id="set-connectors">Connectors</h2>
        <p>
          Paste a key into its write-only field: it is stored on the server (credentials directory, mode 0600) and never shown again. New to this?{" "}
          <a href={href("setup")}>Follow Setup</a>.
        </p>
      </div>
      {list.length === 0 ? (
        <p className="empty">No connectors registered on this server.</p>
      ) : (
        <div className="cgrid">
          {list.map((c) => (
            <ConnectorCard key={c.name} c={c} onChanged={q.reload} />
          ))}
        </div>
      )}
    </section>
  );
}

function Devices() {
  const q = useQuery(() => api.devices(), []);
  const [adding, setAdding] = useState(false);
  const now = useNow(30_000);
  if (q.data === null || !q.data) return null;
  const list = q.data.devices;
  const active = list.filter((d) => !d.revoked);
  return (
    <section className="card" aria-labelledby="set-devices" data-testid="devices">
      <div className="card__head">
        <h2 id="set-devices">Devices</h2>
        <p>Your computers paired with this server. Each runs agents for its own projects and reports here.</p>
      </div>
      {adding ? (
        <AddDevice onDone={() => setAdding(false)} onPaired={() => q.reload()} />
      ) : (
        <div className="row__actions" style={{ marginBottom: 10 }}>
          <button className="btn btn--primary btn--sm" onClick={() => setAdding(true)} data-testid="add-device-open">
            Add device
          </button>
        </div>
      )}
      {active.length === 0 && !adding ? (
        <p className="empty">No computer is paired yet. Press Add device: you get a one-time code and two commands to run on it.</p>
      ) : null}
      {list.length > 0 && (
        <div className="rows">
          {list.map((d) => {
            const id = String(d.id);
            const online = d.online ?? (d.last_seen !== null && now - Date.parse(d.last_seen) < 120_000);
            return (
              <div className="row" key={id} data-testid="device-row" style={{ gridTemplateColumns: "220px minmax(0,1fr) auto" }}>
                <div className="row__name">
                  <MonoTile name={d.name} />
                  <span>{d.name}</span>
                </div>
                <div className="row__body muted" style={{ fontSize: 12.5 }}>
                  {!d.revoked && (
                    <span className="pill" data-status={online ? "ok" : "unset"} data-testid="device-online" style={{ marginRight: 8 }}>
                      {online ? "Online" : "Offline"}
                    </span>
                  )}
                  paired {timeAgo(d.created)} · last seen {d.last_seen ? timeAgo(d.last_seen) : "never"}
                </div>
                <div className="row__actions">
                  {d.revoked ? (
                    <span className="badge badge--red">Revoked</span>
                  ) : (
                    <ConfirmButton
                      label="Revoke"
                      ariaLabel={`Revoke ${d.name}`}
                      title={`Revoke ${d.name}?`}
                      sentence={`${d.name}'s device token stops working at once: it can no longer push, receive commands or reach this server. Its own projects and data stay on it. To use it again, add it as a new device.`}
                      confirmLabel={`Revoke ${d.name}`}
                      onConfirm={async () => {
                        await api.revokeDevice(d.id);
                        q.reload();
                      }}
                    />
                  )}
                </div>
              </div>
            );
          })}
        </div>
      )}
    </section>
  );
}

function Security() {
  const q = useQuery(() => api.authMe(), []);
  const [name, setName] = useState("");
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [confirm, setConfirm] = useState<"regen" | "all" | null>(null);
  const [codes, setCodes] = useState<string[] | null>(null);
  const me: AuthMe | null | undefined = q.data;
  if (!me) return null;

  const run = async (what: string, fn: () => Promise<void>) => {
    setBusy(what);
    setError(null);
    try {
      await fn();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };
  const addPasskey = () =>
    run("add", async () => {
      // who can sign in changes: a passkey check from the last five minutes first (T-54)
      const options = await withStepUp(() => api.registerBegin(name.trim() || "This device"));
      const attestation = await createPasskey(options);
      if (!attestation) {
        setError("Adding the passkey was cancelled.");
        return;
      }
      // finish checks freshness again: a prompt answered near the end of the five minutes asks once more, then retries
      await withStepUp(() => api.registerFinish(attestation));
      setName("");
      q.reload();
    });
  const regenerate = () =>
    run("regen", async () => {
      const r = await withStepUp(() => api.regenerateRecovery());
      setCodes(r.codes);
      setConfirm(null);
      q.reload();
    });
  const signOut = (all: boolean) =>
    run(all ? "all" : "out", async () => {
      if (all) await api.logoutAll();
      else await api.logout();
      forceLogin();
    });

  return (
    <section className="card" aria-labelledby="set-security" data-testid="security">
      <div className="card__head">
        <h2 id="set-security">Security</h2>
        <p>{me.user ? `Signed in as ${me.user.email}` : ""}</p>
      </div>

      <h3 className="sub">Passkeys</h3>
      {me.passkeys.length === 0 ? (
        <p className="empty">
          No passkey enrolled. On the server run <span className="mono">baton auth enroll</span> <CopyButton text="sudo -u baton -H baton auth enroll" label="Copy the enroll command" /> and open the link it prints.
        </p>
      ) : (
        <div className="rows">
          {me.passkeys.map((p) => (
            <div className="row" key={p.id} data-testid="passkey-row" style={{ gridTemplateColumns: "220px minmax(0,1fr) auto" }}>
              <div className="row__name">
                <span>{p.name}</span>
              </div>
              <div className="row__body muted" style={{ fontSize: 12.5 }}>
                added {timeAgo(p.created)} · last used {p.last_used ? timeAgo(p.last_used) : "never"}
              </div>
              <div className="row__actions">
                {me.passkeys.length > 1 ? (
                  <ConfirmButton
                    label="Remove"
                    ariaLabel={`Remove passkey ${p.name}`}
                    title={`Remove the passkey ${p.name}?`}
                    sentence={`${p.name} can no longer sign in to Baton. ${me.totp_login ? "Your other passkeys, the TOTP code and the recovery codes keep working." : "Your other passkeys and the recovery codes keep working."}`}
                    confirmLabel="Remove passkey"
                    onConfirm={async () => {
                      await withStepUp(() => api.removePasskey(p.id));
                      q.reload();
                    }}
                  />
                ) : (
                  <span className="muted" style={{ fontSize: 12 }} title="Add another passkey before removing this one">
                    last passkey
                  </span>
                )}
              </div>
            </div>
          ))}
        </div>
      )}
      <form
        className="inline-form"
        onSubmit={(e) => {
          e.preventDefault();
          void addPasskey();
        }}
      >
        <label className="sr-only" htmlFor="passkey-name">
          Passkey name
        </label>
        <input
          id="passkey-name"
          className="field"
          placeholder="Name, e.g. iPhone"
          value={name}
          onChange={(e) => setName(e.target.value)}
          maxLength={60}
          autoComplete="off"
        />
        <button className="btn btn--sm" type="submit" disabled={busy === "add" || !passkeysSupported()}>
          {busy === "add" ? "Adding…" : "Add passkey"}
        </button>
      </form>

      <h3 className="sub">Codes</h3>
      {me.totp_login && (
        // without Cloudflare Access an authenticator code does not sign in (T-54), so it is not offered at all
        <div className="kv__row" style={{ gridTemplateColumns: "minmax(0,1fr) auto", alignItems: "center" }} data-testid="totp-row">
          <span>Authenticator app (TOTP)</span>
          <span className={`badge ${me.totp ? "" : "badge--amber"}`}>{me.totp ? "Enrolled" : "Not enrolled"}</span>
        </div>
      )}
      <div className="kv__row" style={{ gridTemplateColumns: "minmax(0,1fr) auto", alignItems: "center" }}>
        <span>
          Recovery codes left <b className="num" data-testid="recovery-left">{me.recovery_left}</b>
        </span>
        {confirm === "regen" ? (
          <span className="row__actions">
            <button className="btn btn--sm btn--danger" disabled={busy === "regen"} onClick={() => void regenerate()}>
              Confirm: replace all codes
            </button>
            <button className="btn btn--ghost btn--sm" onClick={() => setConfirm(null)}>
              Cancel
            </button>
          </span>
        ) : (
          <button className="btn btn--sm" onClick={() => setConfirm("regen")}>
            Regenerate recovery codes
          </button>
        )}
      </div>
      {codes && (
        <div className="codes" role="region" aria-label="New recovery codes" data-testid="recovery-codes">
          <p>
            <b>Save these now.</b> They are shown once; each works one time.
          </p>
          <ol>
            {codes.map((c) => (
              <li key={c} className="mono">
                {c}
              </li>
            ))}
          </ol>
          <div className="row__actions" style={{ justifyContent: "flex-start" }}>
            <CopyButton text={codes.join("\n")} label="Copy recovery codes" />
            <button className="btn btn--sm" onClick={() => setCodes(null)}>
              I saved them
            </button>
          </div>
        </div>
      )}

      <h3 className="sub">Sessions</h3>
      <div className="row__actions" style={{ justifyContent: "flex-start" }}>
        <button className="btn btn--sm" disabled={busy === "out"} onClick={() => void signOut(false)}>
          Sign out
        </button>
        {confirm === "all" ? (
          <>
            <button className="btn btn--sm btn--danger" disabled={busy === "all"} onClick={() => void signOut(true)}>
              Confirm: sign out everywhere
            </button>
            <button className="btn btn--ghost btn--sm" onClick={() => setConfirm(null)}>
              Cancel
            </button>
          </>
        ) : (
          <button className="btn btn--sm" onClick={() => setConfirm("all")}>
            Sign out everywhere
          </button>
        )}
      </div>
      {error && (
        <p className="error-note" role="alert" style={{ marginTop: 8 }}>
          {error}
        </p>
      )}
    </section>
  );
}

export function Settings({ params }: { params?: URLSearchParams }) {
  const focus = params?.get("focus") ?? "";
  useEffect(() => {
    if (!focus) return;
    // Sections render after their data loads: retry briefly.
    let n = 0;
    const t = window.setInterval(() => {
      const el = document.getElementById(focus);
      if (el || ++n > 20) {
        window.clearInterval(t);
        el?.scrollIntoView({ block: "start" });
      }
    }, 100);
    return () => window.clearInterval(t);
  }, [focus]);
  return (
    <div className="view">
      <div className="view-head">
        <div>
          <h1>Settings</h1>
          <p>Which projects baton watches, how strict each quality gate is, whether agents run by themselves and what they may spend.</p>
        </div>
      </div>
      <NewProjects />
      <Dispatch />
      <SpendingSettings />
      <Connectors />
      <Devices />
      <Security />
      <Policy />
    </div>
  );
}
