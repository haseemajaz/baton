import { useEffect, useId, useLayoutEffect, useRef, useState, type FormEvent } from "react";
import { createPortal } from "react-dom";
import { api } from "../api";
import { invalidate, since, usd, useQuery } from "../lib";
import { retryNote, runEngine, shortModel } from "./AgentCard";
import { DiffView } from "./DecisionCard";
import { Icon } from "./Icon";
import { itemKey, restoreFocus } from "./ItemDetail";
import { CommandState } from "./CommandState";
import { ConfirmButton } from "./ConfirmButton";
import { WhereBadge } from "./Links";
import { MonoTile } from "./MonoTile";
import { OUTCOME_LABEL } from "../views/autopilotText";

export interface ReviewTarget {
  project_id: string;
  project: string;
  item_id: string;
  title: string;
}

type Mode = "idle" | "send-back" | "discard";

const FOCUSABLE = 'a[href], button:not([disabled]), textarea:not([disabled]), input:not([disabled]), select:not([disabled]), [tabindex]:not([tabindex="-1"])';

/**
 * Review of a finished agent run: summary, gates, cost, files and diff, with Merge,
 * Send back and Discard. Refusals (409 dirty tree, wrong branch, conflict) stay visible
 * here and the panel stays open; nothing changed on the server in that case.
 */
export function ReviewPanel({
  target,
  onClose,
  onDone,
}: {
  target: ReviewTarget;
  onClose: () => void;
  /** called after a successful merge / send back / discard */
  onDone: () => void;
}) {
  const q = useQuery(() => api.review(target.project_id, target.item_id), [target.project_id, target.item_id]);
  const [mode, setMode] = useState<Mode>("idle");
  const [text, setText] = useState("");
  const [busy, setBusy] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [warning, setWarning] = useState<string | null>(null);
  const [queued, setQueued] = useState<string | null>(null);
  const ref = useRef<HTMLDivElement>(null);
  const titleId = useId();
  const textId = useId();
  const opener = useRef<Element | null>(null);

  useEffect(() => {
    opener.current = document.activeElement;
    ref.current?.focus();
    return () => {
      restoreFocus(opener.current, itemKey({ project_id: target.project_id, id: target.item_id }));
    };
  }, [target.project_id, target.item_id]);

  // Document-level: a clicked button turns disabled while busy and drops focus to <body>,
  // so a handler on the dialog would miss Escape and Tab.
  const closeRef = useRef(onClose);
  useLayoutEffect(() => {
    closeRef.current = onClose;
  });
  useEffect(() => {
    const onKey = (e: globalThis.KeyboardEvent) => {
      const root = ref.current;
      if (!root) return;
      if (e.key === "Escape") {
        e.stopPropagation();
        closeRef.current();
        return;
      }
      if (e.key !== "Tab") return;
      const els = [...root.querySelectorAll<HTMLElement>(FOCUSABLE)];
      const first = els[0];
      const last = els[els.length - 1];
      if (!first || !last) return;
      const active = document.activeElement;
      if (!root.contains(active)) {
        e.preventDefault();
        (e.shiftKey ? last : first).focus();
      } else if (e.shiftKey && (active === first || active === root)) {
        e.preventDefault();
        last.focus();
      } else if (!e.shiftKey && active === last) {
        e.preventDefault();
        first.focus();
      }
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, []);

  const act = async (what: "merge" | "send-back" | "discard", ungated?: string) => {
    setBusy(what);
    setError(null);
    try {
      const res =
        what === "merge"
          ? await api.merge(target.project_id, target.item_id, ungated)
          : what === "send-back"
            ? await api.sendBack(target.project_id, target.item_id, text.trim())
            : await api.discard(target.project_id, target.item_id, text.trim());
      invalidate(true);
      if (res.queued) {
        // A satellite's run: the action waits for the Mac; nothing changed here yet.
        setQueued(res.message ?? "queued");
        setBusy(null);
        return;
      }
      if (res.warning) {
        setWarning(res.warning);
        setBusy(null);
        return;
      }
      onDone();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      setBusy(null);
      // the clicked button was disabled while busy; bring focus back into the dialog
      if (!ref.current?.contains(document.activeElement)) ref.current?.focus();
    }
  };

  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!text.trim() || mode === "idle") return;
    void act(mode);
  };

  const d = q.data;
  const r = d?.run;
  const done = warning !== null || queued !== null;
  const onMac = d?.diff_on_mac === true;
  const device = d?.where ?? "the Mac";
  const disabled = busy !== null || done || !d;
  const gatesFailed = d ? /\b(fail|failed)\b/i.test(d.gates) : false;

  return createPortal(
    <>
      <div className="drawer-backdrop" onClick={onClose} aria-hidden="true" />
      <div
        ref={ref}
        className="drawer"
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        tabIndex={-1}
        data-testid="review-panel"
      >
        <div className="drawer__head">
          <MonoTile name={target.project} size={36} />
          <div style={{ flex: 1, minWidth: 0 }}>
            <h2 id={titleId}>
              <span className="mono muted" style={{ marginRight: 8 }}>
                {target.item_id}
              </span>
              {target.title}
            </h2>
            <div className="drawer__sub">
              <span>{target.project}</span>
              {d?.where && <WhereBadge where={d.where} />}
              {r && r.branch && (
                <>
                  <span aria-hidden="true">·</span>
                  <Icon name="branch" size={13} />
                  <span className="mono">{r.branch}</span>
                  <span aria-hidden="true">→</span>
                  <span className="mono">{r.base_branch}</span>
                </>
              )}
            </div>
          </div>
          <button className="btn btn--ghost" onClick={onClose} aria-label="Close review">
            <Icon name="x" size={18} />
          </button>
        </div>

        <div className="drawer__body">
          {q.error && !d && (
            <p className="error-note" role="alert">
              Could not load the review: {q.error}
            </p>
          )}
          {!d && !q.error && (
            <div style={{ display: "grid", gap: 10 }} aria-hidden="true">
              <div className="skeleton" style={{ height: 70 }} />
              <div className="skeleton" style={{ height: 56 }} />
              <div className="skeleton" style={{ height: 220 }} />
            </div>
          )}
          {d && r && (
            <>
              <section className="drawer__section" aria-label="Summary">
                <div className="drawer__label">Summary</div>
                <p className="summary">{r.summary || "The agent left no summary."}</p>
                {r.retry_of && (
                  <p className="muted" data-testid="review-retry-note">
                    {retryNote(r)} (first run {r.retry_of})
                  </p>
                )}
              </section>

              <section className="drawer__section" aria-label="Run facts">
                <dl className="facts">
                  <div>
                    <dt>Cost</dt>
                    <dd>
                      {r.tool === "codex" && r.usd === 0 ? "not priced" : usd(r.usd)}{" "}
                      {r.cap_usd > 0 && <span className="muted">/ {usd(r.cap_usd, 0)} cap</span>}
                    </dd>
                  </div>
                  <div>
                    <dt>Agent</dt>
                    <dd title={r.model}>
                      {runEngine(r)} · {shortModel(r.model)}
                    </dd>
                  </div>
                  <div>
                    <dt>Took</dt>
                    <dd>{r.ended ? since(r.started, new Date(r.ended).getTime()) : "running"}</dd>
                  </div>
                  <div>
                    <dt>Gates</dt>
                    <dd style={{ color: gatesFailed ? "var(--red)" : "var(--green)" }}>
                      {d.gates ? (gatesFailed ? "failed" : "passed") : "no report"}
                    </dd>
                  </div>
                </dl>
              </section>

              {d.gates && (
                <section className="drawer__section" aria-label="Gate results">
                  <div className="drawer__label">Gate results</div>
                  <pre className="gates">{d.gates}</pre>
                </section>
              )}

              {d.autopilot && (
                <section className="drawer__section" aria-label="Autopilot" data-testid="review-autopilot" data-outcome={d.autopilot.outcome}>
                  <div className="drawer__label">Autopilot</div>
                  <p className="summary">
                    {OUTCOME_LABEL[d.autopilot.outcome]}
                    {d.autopilot.detail ? `: ${d.autopilot.detail}` : ""}
                  </p>
                  {d.autopilot.findings.length > 0 && (
                    <ul aria-label="Reviewer findings" data-testid="review-autopilot-findings">
                      {d.autopilot.findings.map((f, i) => (
                        <li key={i}>{f}</li>
                      ))}
                    </ul>
                  )}
                  <p className="muted">A separate review agent read this diff; its words are shown here as text and never acted on.</p>
                </section>
              )}

              <section className="drawer__section" aria-label="Changed files">
                <div className="drawer__label">
                  {d.files.length} {d.files.length === 1 ? "file" : "files"} changed
                </div>
                <ul className="files">
                  {d.files.map((f) => (
                    <li key={f.path}>
                      <span className="mono" style={{ overflowWrap: "anywhere" }}>
                        {f.path}
                      </span>
                      <span className="add">+{f.added}</span>
                      <span className="del">−{f.deleted}</span>
                    </li>
                  ))}
                </ul>
              </section>

              <section className="drawer__section" aria-label="Diff">
                <div className="drawer__label">Diff</div>
                {onMac ? (
                  <p className="empty" data-testid="diff-on-mac">
                    The diff is on {device}. Only file names, line counts and check results come to the server; open the review on {device} to read the code.
                  </p>
                ) : d.diff ? (
                  <DiffView diff={d.diff} />
                ) : (
                  <p className="empty">Empty diff.</p>
                )}
                {d.truncated && (
                  <p className="muted" style={{ fontSize: 12.5, marginTop: 6 }}>
                    Diff cut at the size cap. Full diff: <span className="mono">baton review {target.project_id} {target.item_id} --diff</span>
                  </p>
                )}
              </section>
            </>
          )}
        </div>

        <div className="drawer__foot">
          {d?.command && !queued && <CommandState c={d.command} device={device} />}
          {queued && (
            <div role="status" style={{ display: "flex", gap: 10, alignItems: "center" }} data-testid="review-queued">
              <p className="warn-note" style={{ flex: 1 }}>
                <Icon name="check" size={16} />
                <span>{queued[0]!.toUpperCase() + queued.slice(1)}. {device} applies it with its own merge, send back or discard.</span>
              </p>
              <button className="btn btn--sm" onClick={onDone}>
                Close
              </button>
            </div>
          )}
          {error && (
            <p className="error-note" role="alert">
              Not done: {error}
            </p>
          )}
          {warning !== null && (
            <div role="alert" style={{ display: "flex", gap: 10, alignItems: "center" }}>
              <p className="warn-note" style={{ flex: 1 }}>
                <Icon name="warn" size={16} />
                <span>Done, but: {warning}</span>
              </p>
              <button className="btn btn--sm" onClick={onDone}>
                Close
              </button>
            </div>
          )}
          {mode !== "idle" && !done ? (
            <form onSubmit={submit} style={{ display: "grid", gap: 8 }}>
              <label htmlFor={textId} className="drawer__label" style={{ marginBottom: 0 }}>
                {mode === "send-back"
                  ? "Feedback for the agent. The item goes back to Ready and the next run continues on this branch."
                  : "Why discard? The branch and worktree are deleted and the item moves to Blocked."}
              </label>
              {mode === "send-back" ? (
                <textarea
                  id={textId}
                  className="field"
                  value={text}
                  onChange={(e) => setText(e.target.value)}
                  placeholder="What should change?"
                  disabled={busy !== null}
                  autoFocus
                />
              ) : (
                <input
                  id={textId}
                  className="field"
                  value={text}
                  onChange={(e) => setText(e.target.value)}
                  placeholder="Reason"
                  disabled={busy !== null}
                  autoFocus
                />
              )}
              <div className="drawer__actions">
                <button
                  type="submit"
                  className={mode === "discard" ? "btn btn--danger" : "btn btn--primary"}
                  disabled={busy !== null || !text.trim()}
                >
                  {mode === "send-back" ? "Send back" : "Discard branch"}
                </button>
                <button
                  type="button"
                  className="btn btn--ghost"
                  onClick={() => {
                    setMode("idle");
                    setText("");
                    setError(null);
                  }}
                  disabled={busy !== null}
                >
                  Cancel
                </button>
              </div>
            </form>
          ) : (
            !done && (
              <div className="drawer__actions">
                {d?.ungated_tip ? (
                  <ConfirmButton
                    label={busy === "merge" ? "Merging" : `Merge ungated ${d.ungated_tip.slice(0, 10)}`}
                    title="Merge an ungated commit"
                    sentence={`Commit ${d.ungated_tip.slice(0, 10)} was gated before Baton recorded the gated commit, so no secret or TLS scan of Baton's is tied to it; it is merged into ${r?.base_branch ?? "the base branch"} as it is.`}
                    confirmLabel={`Merge ${d.ungated_tip.slice(0, 10)}`}
                    onConfirm={() => act("merge", d.ungated_tip)}
                    disabled={disabled}
                    small={false}
                  />
                ) : (
                  <button className="btn btn--primary" onClick={() => void act("merge")} disabled={disabled}>
                    <Icon name="branch" size={16} />
                    {busy === "merge" ? "Merging" : "Merge"}
                  </button>
                )}
                <button className="btn" onClick={() => setMode("send-back")} disabled={disabled}>
                  Send back
                </button>
                <span className="spacer" />
                <button className="btn btn--danger" onClick={() => setMode("discard")} disabled={disabled}>
                  Discard
                </button>
              </div>
            )
          )}
          <p className="muted" style={{ fontSize: 12 }}>
            {onMac
              ? `Merge, Send back and Discard are queued for ${device} and run there; the server never receives the code.`
              : `Merge makes a local merge commit into ${r?.base_branch ?? "the base branch"} with the BACKLOG.md move to Done. Nothing is pushed.`}
          </p>
        </div>
      </div>
    </>,
    document.body,
  );
}
