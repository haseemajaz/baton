import { useState } from "react";
import { api, type Connector, type ConnectorState } from "../api";
import { timeAgo, useNow } from "../lib";
import { ConfirmButton } from "./ConfirmButton";
import { CopyButton } from "./CopyButton";
import { ForgejoSSH, TelegramChatPicker, TelegramTwoWay } from "./ConnectorHelpers";

const LABEL: Record<ConnectorState, string> = { ok: "OK", failing: "Failing", unset: "Not set up" };

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

/**
 * One connector, rendered from what the server says about it (guide, config keys, whether it
 * takes a secret), so a newly registered kind needs no UI change. The secret field is
 * write-only: the value goes to the server once and is never shown or sent back.
 */
export function ConnectorCard({ c, onChanged, open: openInit = false }: { c: Connector; onChanged: () => void; open?: boolean }) {
  const now = useNow(30_000);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [note, setNote] = useState<string | null>(null);
  const [secret, setSecret] = useState("");
  const [open, setOpen] = useState(openInit || c.status !== "ok");
  const [editing, setEditing] = useState(false);
  const g = c.guide ?? null;
  const keys = c.config_keys ?? [];
  const pinned = new Set(c.pinned ?? []);
  const [draft, setDraft] = useState<Record<string, string>>({});
  const title = g?.title ?? c.name;
  const shown = Object.entries(c.config ?? {});

  const act = async (what: string, fn: () => Promise<unknown>) => {
    setBusy(what);
    setError(null);
    try {
      await fn();
      onChanged();
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(null);
    }
  };

  const test = () => act("test", () => api.testConnector(c.name));

  const save = () =>
    act("secret", async () => {
      const value = secret;
      setSecret(""); // the field never keeps the value, whatever the outcome
      const ch = await api.setConnectorSecret(c.name, value);
      setNote(`Saved in ${ch.stored_in}. ${ch.note}`);
      try {
        await api.testConnector(c.name);
      } catch (e) {
        setError(`Saved, but the test could not run: ${errText(e)}`);
      }
    });

  const saveConfig = () =>
    act("config", async () => {
      await api.configureConnector(c.name, draft);
      setEditing(false);
      setDraft({});
      setNote("Settings saved. Press Test to check them.");
    });

  return (
    <article className="ccard" data-testid="connector-card" data-status={c.status} aria-label={`${c.name} connector`} id={`connector-${c.name}`}>
      <div className="ccard__head">
        <h3 className="ccard__name">{title}</h3>
        {title !== c.name && <span className="badge mono">{c.name}</span>}
        <span className="spacer" />
        <span className="pill" data-status={c.status} data-testid="connector-status">
          {LABEL[c.status] ?? c.status}
        </span>
      </div>
      {g?.purpose && <p className="ccard__purpose">{g.purpose}</p>}
      <div className="ccard__meta muted">
        <span>{c.checked_at ? `Checked ${timeAgo(c.checked_at, now)}` : "Never checked"}</span>
        <span aria-hidden="true">·</span>
        <span data-testid="secret-state">
          {c.secret_input ? (c.secret_set ? "Secret set (write-only)" : "Secret not set") : g?.login ? (c.secret_set ? "Logged in" : "Not logged in") : "No secret needed"}
        </span>
      </div>
      {c.detail && (
        <p className="ccard__detail" data-testid="connector-detail">
          Last result: {c.detail}
        </p>
      )}

      {g && (g.steps?.length || g.links?.length || g.scopes?.length) ? (
        <details className="ccard__guide" open={open} onToggle={(e) => setOpen((e.target as HTMLDetailsElement).open)}>
          <summary>{c.secret_input ? "Where to get the key" : "How to set it up"}</summary>
          {g.steps && g.steps.length > 0 && (
            <ol className="ccard__steps">
              {g.steps.map((s) => (
                <li key={s}>{s}</li>
              ))}
            </ol>
          )}
          {g.scopes && g.scopes.length > 0 && (
            <p className="ccard__scopes">
              Scopes:{" "}
              {g.scopes.map((s) => (
                <code key={s} className="chip">
                  {s}
                </code>
              ))}
            </p>
          )}
          {g.links && g.links.length > 0 && (
            <p className="ccard__links">
              {g.links.map((l) => (
                <a key={l.url} href={l.url} target="_blank" rel="noreferrer noopener" className="btn btn--sm">
                  {l.label} ↗
                </a>
              ))}
            </p>
          )}
        </details>
      ) : null}

      {g?.login && (
        <div className="ccard__login" data-testid="connector-login">
          <p className="muted">{g.login.why}</p>
          <div className="cmdblock">
            <pre className="mono">{g.login.command}</pre>
            <CopyButton text={g.login.command} label={`Copy the login commands for ${c.name}`} />
          </div>
        </div>
      )}

      {c.secret_input && (
        <form
          className="secret-form"
          onSubmit={(e) => {
            e.preventDefault();
            if (secret.trim() !== "") void save();
          }}
        >
          <label htmlFor={`secret-${c.name}`}>
            {g?.secret_label ?? "Secret"} {c.secret_set ? "(replace)" : ""}
          </label>
          <div className="secret-form__row">
            <input
              id={`secret-${c.name}`}
              className="field mono"
              type="password"
              autoComplete="new-password"
              spellCheck={false}
              placeholder={g?.secret_hint ?? "paste here"}
              value={secret}
              onChange={(e) => setSecret(e.target.value)}
              data-testid="secret-input"
            />
            <button className="btn btn--primary btn--sm" type="submit" disabled={busy !== null || secret.trim() === ""} data-testid="secret-save">
              {busy === "secret" ? "Saving…" : "Save and test"}
            </button>
          </div>
          <p className="muted ccard__hint">Write-only: stored on the server like `{c.set_command || "baton connector set"}`, never shown again.</p>
        </form>
      )}

      {(g?.helpers ?? []).includes("telegram-chat-id") && <TelegramChatPicker c={c} onChanged={onChanged} />}
      {(g?.helpers ?? []).includes("telegram-twoway") && c.secret_set && c.config.chat_id && <TelegramTwoWay c={c} />}
      {(g?.helpers ?? []).includes("forgejo-ssh") && <ForgejoSSH c={c} onChanged={onChanged} />}

      {(shown.length > 0 || keys.length > 0) &&
        (editing ? (
          <form
            className="ccard__configform"
            onSubmit={(e) => {
              e.preventDefault();
              void saveConfig();
            }}
          >
            {keys.map((k) => (
              <label key={k}>
                <span className="mono">{k}</span>
                <input
                  className="field mono"
                  disabled={pinned.has(k)}
                  title={pinned.has(k) ? "set in the server's config.toml" : undefined}
                  defaultValue={c.config[k] ?? ""}
                  onChange={(e) => setDraft((d) => ({ ...d, [k]: e.target.value }))}
                />
              </label>
            ))}
            <div className="ccard__row">
              <button type="button" className="btn btn--ghost btn--sm" onClick={() => setEditing(false)}>
                Cancel
              </button>
              <button type="submit" className="btn btn--primary btn--sm" disabled={busy !== null || Object.keys(draft).length === 0}>
                Save settings
              </button>
            </div>
          </form>
        ) : (
          <dl className="ccard__config">
            {shown.map(([k, v]) => (
              <div key={k}>
                <dt>{k}</dt>
                <dd className="mono">{v}</dd>
              </div>
            ))}
          </dl>
        ))}

      {note && (
        <p className="ok-note" role="status" data-testid="connector-note">
          {note}
        </p>
      )}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}

      <div className="ccard__foot">
        {c.set_command && !c.secret_input ? (
          <div className="cmd" data-testid="set-command">
            <code>{c.set_command}</code>
            <CopyButton text={c.set_command} label={`Copy set command for ${c.name}`} />
          </div>
        ) : (
          <span className="spacer" />
        )}
        {keys.length > 0 && !editing && (
          <button className="btn btn--ghost btn--sm" onClick={() => setEditing(true)} aria-label={`Edit ${c.name} settings`}>
            Edit settings
          </button>
        )}
        {c.secret_input && c.secret_set && (
          <ConfirmButton
            label="Remove"
            ariaLabel={`Remove the ${c.name} secret`}
            title={`Remove the ${title} secret?`}
            sentence={`Baton deletes the stored ${g?.secret_label ?? "secret"} at once and stops using it. ${title} stops working until you paste a new one.`}
            confirmLabel="Remove secret"
            onConfirm={async () => {
              const ch = await api.removeConnectorSecret(c.name);
              setNote(ch.note);
              onChanged();
            }}
          />
        )}
        <button className="btn btn--sm" disabled={busy !== null} onClick={() => void test()} data-testid="connector-test">
          {busy === "test" ? "Testing…" : "Test"}
        </button>
      </div>
    </article>
  );
}
