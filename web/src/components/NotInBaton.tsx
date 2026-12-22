import { useId, useState } from "react";
import { api, type NotInBatonProject } from "../api";
import { invalidate } from "../lib";
import { ConfirmButton } from "./ConfirmButton";
import { Icon } from "./Icon";
import { MonoTile } from "./MonoTile";

/**
 * T-38: projects of this machine that a scan found but Baton does not track (untracked or ignored),
 * collapsed until asked for; `searching` (a search is on) keeps it open so no match hides.
 */
export function NotInBaton({ list, searching, macUnknown }: { list: NotInBatonProject[]; searching: boolean; macUnknown: boolean }) {
  const id = useId();
  const [opened, setOpened] = useState(false);
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const open = searching || opened;
  const act = async (p: NotInBatonProject, track: boolean) => {
    setBusy(p.id);
    setError(null);
    try {
      if (track) await api.trackProject(p.id);
      else await api.ignoreProject(p.id);
      invalidate(true);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(null);
    }
  };
  return (
    <section className="pgroup pgroup--2" data-testid="not-in-baton">
      <h2 className="pgroup__head">
        <button type="button" className="pgroup__toggle" aria-expanded={open} aria-controls={id} disabled={searching} onClick={() => setOpened(!open)}>
          <Icon name="chevron" size={16} className={open ? "pgroup__chev pgroup__chev--open" : "pgroup__chev"} />
          <span className="pgroup__label">Not in Baton</span>
          <span className="count" aria-label={`${list.length} ${list.length === 1 ? "project" : "projects"}`}>
            {list.length}
          </span>
        </button>
      </h2>
      <div id={id} hidden={!open}>
        {macUnknown && (
          <p className="muted" data-testid="not-in-baton-mac">
            Your Macs report only tracked projects. On a Mac, <code>baton projects --new</code> lists the rest and <code>baton track &lt;name&gt;</code> adds one.
          </p>
        )}
        <div className="rows">
          {list.map((p) => (
            <div className="row" key={p.id} data-testid="not-in-baton-row">
              <div className="row__name">
                <MonoTile name={p.name} size={26} />
                <span title={p.name}>{p.name}</span>
              </div>
              <div className="row__body muted">
                {p.workspace === "work" ? "Work" : "Private"} · {p.state === "ignored" ? "ignored" : "not tracked yet"}
              </div>
              <div className="row__actions">
                <button type="button" className="btn btn--primary btn--sm" aria-label={`Track ${p.name}`} disabled={busy === p.id} onClick={() => void act(p, true)}>
                  Track
                </button>
                {p.state === "untracked" && (
                  <ConfirmButton
                    label="Ignore"
                    ariaLabel={`Ignore ${p.name}`}
                    title={`Ignore ${p.name}?`}
                    sentence={`Baton stops showing ${p.name} as new and never audits, dispatches or writes to it; nothing in the folder changes, and you can track it here later.`}
                    confirmLabel="Ignore project"
                    disabled={busy === p.id}
                    onConfirm={() => act(p, false)}
                  />
                )}
              </div>
            </div>
          ))}
        </div>
        {error && (
          <p className="error-note" role="alert">
            {error}
          </p>
        )}
      </div>
    </section>
  );
}
