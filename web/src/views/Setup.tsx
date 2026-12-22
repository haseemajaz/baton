import { useState } from "react";
import { api, type SetupStatus, type SetupStep } from "../api";
import { AddDevice } from "../components/AddDevice";
import { ConnectorCard } from "../components/ConnectorCard";
import { CopyButton } from "../components/CopyButton";
import { Icon } from "../components/Icon";
import { href, invalidate, useQuery } from "../lib";

const STATUS_LABEL: Record<SetupStatus, string> = { done: "Done", todo: "To do", attention: "Needs attention", optional: "Optional" };

function Cmd({ text, label }: { text: string; label: string }) {
  return (
    <div className="cmd">
      <code>{text}</code>
      <CopyButton text={text} label={label} />
    </div>
  );
}

function Step({ s, n, expanded, onToggle }: { s: SetupStep; n: number; expanded: boolean; onToggle: () => void }) {
  const [checking, setChecking] = useState(false);
  const [checkError, setCheckError] = useState<string | null>(null);
  const conns = useQuery(() => (s.connectors?.length ? api.connectors() : Promise.resolve(null)), [s.connectors?.join(",")]);
  const a = s.action;
  const list = (conns.data?.connectors ?? []).filter((c) => s.connectors?.includes(c.name));
  const primary = s.status !== "done";
  const btn = `btn btn--sm ${primary ? "btn--primary" : ""}`;
  return (
    <li className="step" data-status={s.status} data-testid="setup-step" data-step={s.id} aria-label={`${s.title}: ${STATUS_LABEL[s.status]}`}>
      <span className="step__mark" aria-hidden="true">
        {s.status === "done" ? <Icon name="check" size={16} /> : s.status === "attention" ? <Icon name="warn" size={16} /> : n}
      </span>
      <div className="step__body">
        <div className="step__head">
          <h3>{s.title}</h3>
          <span className="pill" data-status={s.status === "done" ? "ok" : s.status === "attention" ? "failing" : "unset"} data-testid="step-status">
            {STATUS_LABEL[s.status]}
          </span>
          {!s.required && s.status !== "done" && <span className="badge">not needed to run agents</span>}
          <span className="spacer" />
          {a.kind === "go" && a.route && (
            <a className={btn} href={href(a.route, a.anchor ? { focus: a.anchor } : undefined)} data-testid="step-action">
              {a.label}
            </a>
          )}
          {a.kind === "link" && a.href && (
            <a className={btn} href={a.href} target="_blank" rel="noreferrer noopener" data-testid="step-action">
              {a.label} ↗
            </a>
          )}
          {a.kind === "check-protection" && (
            <button
              className={btn}
              disabled={checking}
              data-testid="step-action"
              onClick={() => {
                setChecking(true);
                setCheckError(null);
                api
                  .checkProtection()
                  .then(() => invalidate(true))
                  .catch((e: unknown) => setCheckError(e instanceof Error ? e.message : String(e)))
                  .finally(() => setChecking(false));
              }}
            >
              {checking ? "Checking…" : a.label}
            </button>
          )}
          {(a.kind === "connectors" || a.kind === "add-device") && (
            <button className={btn} onClick={onToggle} aria-expanded={expanded} data-testid="step-action">
              {expanded ? "Close" : a.label}
            </button>
          )}
        </div>
        <p className="step__detail">{s.detail}</p>
        {checkError && (
          <p className="error-note" role="alert">
            {checkError}
          </p>
        )}
        {s.secondary?.kind === "go" && s.secondary.route && (
          <a className="btn btn--ghost btn--sm step__secondary" href={href(s.secondary.route, s.secondary.anchor ? { focus: s.secondary.anchor } : undefined)} data-testid="step-secondary">
            {s.secondary.label}
          </a>
        )}
        {a.kind === "command" && a.command && <Cmd text={a.command} label={`${a.label}: ${s.title}`} />}
        {s.command && <Cmd text={s.command} label={`Copy the extra command for ${s.title}`} />}
        {expanded && (s.connectors?.length ?? 0) > 0 && (
          <div className="cgrid step__cards">
            {conns.loading && list.length === 0 ? <p className="muted">Loading…</p> : null}
            {list.map((c) => (
              <ConnectorCard
                key={c.name}
                c={c}
                open
                onChanged={() => {
                  conns.reload();
                  invalidate(true);
                }}
              />
            ))}
          </div>
        )}
        {expanded && a.kind === "add-device" && <AddDevice onDone={onToggle} onPaired={() => invalidate(true)} />}
      </div>
    </li>
  );
}

/** From a fresh install to the first agent run: every step with its live state and one button. */
export function Setup() {
  const q = useQuery(() => api.setup(), []);
  const [open, setOpen] = useState<string | null>(null);
  if (q.error) {
    return (
      <div className="view">
        <p className="error-note" role="alert">
          Could not load the setup checklist: {q.error}
        </p>
      </div>
    );
  }
  const d = q.data;
  const pct = d && d.total > 0 ? Math.round((d.done / d.total) * 100) : 0;
  const next = d?.steps.find((s) => s.required && s.status !== "done");
  return (
    <div className="view" data-testid="setup">
      <div className="view-head">
        <div>
          <h1>Setup</h1>
          <p>
            Everything Baton needs, from a fresh install to the first agent run. Steps check themselves; press the button on the first open
            one.
          </p>
        </div>
      </div>
      {d && (
        <section className="card setup-progress" aria-label="Setup progress">
          <div className="setup-progress__row">
            <b data-testid="setup-progress">
              {d.complete ? "Setup complete" : `${d.done} of ${d.total} required steps done`}
            </b>
            <span className="muted">role: {d.role}</span>
          </div>
          <div className="gauge__track" aria-hidden="true">
            <div className="gauge__fill" style={{ width: `${pct}%` }} />
          </div>
          {next && (
            <p className="muted">
              Next: <b>{next.title}</b>
            </p>
          )}
        </section>
      )}
      {!d ? (
        <p className="muted">Loading…</p>
      ) : (
        <ol className="steps">
          {d.steps.map((s, i) => (
            <Step
              key={s.id}
              s={s}
              n={i + 1}
              expanded={open === s.id}
              onToggle={() => {
                setOpen(open === s.id ? null : s.id);
                q.reload();
              }}
            />
          ))}
        </ol>
      )}
    </div>
  );
}
