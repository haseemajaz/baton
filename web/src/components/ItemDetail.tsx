import { useEffect, useId, useLayoutEffect, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { api, STATUS_LABEL, STATUSES, type BacklogItem, type ItemStatus, type Run } from "../api";
import { invalidate, useQuery } from "../lib";
import { CommandState } from "./CommandState";
import { Icon } from "./Icon";
import { WhereBadge } from "./Links";
import { ItemComments } from "./ItemComments";
import { ItemSchedule } from "./ItemSchedule";
import { MonoTile } from "./MonoTile";
import type { ReviewTarget } from "./ReviewPanel";
import { RunLog, type LogTarget } from "./RunLog";
import "./itemdetail.css";

const FOCUSABLE = 'a[href], button:not([disabled]), textarea:not([disabled]), input:not([disabled]), select:not([disabled]), [tabindex]:not([tabindex="-1"])';

/** Branch of an agent run on this item: the live run's, else the "Branch" note. */
export function itemBranch(it: BacklogItem, run: Run | undefined): string | undefined {
  return run?.branch ?? it.notes.find((n) => n.key === "Branch")?.text;
}

/**
 * Whether the item has a reviewable agent run. A satellite's item: its branch stays on the device,
 * the review shows metadata only.
 */
export function canReview(it: BacklogItem, run: Run | undefined): boolean {
  return it.status === "in_review" && (Boolean(itemBranch(it, run)?.startsWith("baton/")) || Boolean(it.where));
}

/** The key that finds an item's card title again after the board re-renders. */
export const itemKey = (it: Pick<BacklogItem, "project_id" | "id">) => `${it.project_id}/${it.id}`;

/**
 * "Waiting for T-1, T-2" when the item names tasks that are not Done; baton refuses to run it
 * meanwhile. "(possible cycle)" when it waits, through other unfinished tasks, for itself.
 */
export function waitingText(it: Pick<BacklogItem, "waiting_for" | "waiting_cycle">): string | null {
  if (it.waiting_for.length === 0) return null;
  return `Waiting for ${it.waiting_for.join(", ")}${it.waiting_cycle ? " (possible cycle)" : ""}`;
}

/**
 * Puts focus back on the control that opened a panel. After a Move or Merge the card is re-created
 * in another column and the old control is gone: find the card's title button by its item key.
 */
export function restoreFocus(opener: Element | null, key: string): void {
  const back =
    opener instanceof HTMLElement && opener.isConnected
      ? opener
      : [...document.querySelectorAll<HTMLElement>("[data-item-key]")].find((b) => b.dataset.itemKey === key);
  back?.focus();
}

/** Run now, Retry and Move for one item, with their queued/error state; shared by the card and the detail panel. */
export function ItemActions({ it }: { it: BacklogItem }) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [queued, setQueued] = useState<string | null>(null);
  const moveId = useId();
  const waiting = waitingText(it);
  const act = async (call: () => Promise<{ queued?: boolean; message?: string }>) => {
    setBusy(true);
    setError(null);
    try {
      const res = await call();
      setQueued(res.queued ? (res.message ?? "queued") : null);
      invalidate(true);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <>
      {it.status !== "needs_decision" && (
        <div className="bcard__actions">
          {it.status === "ready" && (
            <button
              className="btn btn--sm"
              onClick={() => void act(() => api.runNow(it.project_id, it.id))}
              disabled={busy || waiting !== null}
              aria-label={`Run ${it.id} now with an agent`}
              title={
                waiting
                  ? `${waiting}: it names a task that is not Done yet`
                  : "Start an agent run now (manual: ignores the @agent and #prod/#security rules, still needs budget)"
              }
            >
              <Icon name="play" size={14} /> Run
            </button>
          )}
          {it.status === "blocked" && (it.owner === "agent" || it.notes.some((n) => n.key === "Branch")) && (
            <button
              className="btn btn--sm"
              onClick={() => void act(() => api.retryRun(it.project_id, it.id))}
              disabled={busy}
              aria-label={`Retry ${it.id} with an agent`}
              title="Move back to Ready and start a new agent run now; the agent sees why the last attempt stopped"
            >
              <Icon name="play" size={14} /> Retry
            </button>
          )}
          <label className="sr-only" htmlFor={moveId}>
            Move {it.id}
          </label>
          <select
            id={moveId}
            className="field bcard__move"
            value=""
            disabled={busy}
            onChange={(e) => {
              const status = e.target.value as ItemStatus;
              void act(() => api.moveItem(it.project_id, it.id, { status, note: "" }));
            }}
          >
            <option value="" disabled>
              {it.status === "ready" ? "Move" : "Move to"}
            </option>
            {STATUSES.filter((s) => s !== it.status && s !== "needs_decision").map((s) => (
              <option key={s} value={s}>
                {STATUS_LABEL[s]}
              </option>
            ))}
          </select>
        </div>
      )}
      {it.command ? (
        <CommandState c={it.command} device={it.where} compact />
      ) : (
        queued && (
          <span className="cmdstate" data-state="queued" role="status">
            <span className="cmdstate__dot" aria-hidden="true" />
            {queued}
          </span>
        )
      )}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </>
  );
}

/** How a note is set apart: what stopped the item, what proves it, what was decided or offered. */
function noteKind(key: string): "blocked" | "evidence" | "decision" | "plain" {
  if (key === "Blocked") return "blocked";
  if (key === "Evidence") return "evidence";
  if (key === "Decision" || key === "Options" || key === "Recommendation") return "decision";
  return "plain";
}

/**
 * Everything the backlog holds about one item, from the board list itself: a right-side drawer on
 * desktop, a full-screen sheet on a phone. Esc, the close button and the backdrop close it; focus
 * goes into the panel and returns to the card's title button.
 */
export function ItemDetail({
  it,
  run,
  onClose,
  onReview,
}: {
  it: BacklogItem;
  run: Run | undefined;
  onClose: () => void;
  onReview: (t: ReviewTarget) => void;
}) {
  const ref = useRef<HTMLDivElement>(null);
  const titleId = useId();
  const opener = useRef<Element | null>(null);
  const key = itemKey(it);

  useEffect(() => {
    opener.current = document.activeElement;
    ref.current?.focus();
    return () => {
      restoreFocus(opener.current, key);
    };
  }, [key]);

  // Document-level: a clicked control turns disabled while busy and drops focus to <body>,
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
        e.stopImmediatePropagation();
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

  const review = canReview(it, run);
  // A satellite neither sets start times nor sends reminders: it shows no controls for them.
  const system = useQuery(() => api.system(), []).data;
  const schedules = system !== undefined && system !== null && !system.links?.server;
  // the running run, else the last one the backlog names
  const runId = run?.id ?? it.notes.findLast((n) => n.key === "Run")?.text.trim();
  const [log, setLog] = useState<LogTarget | null>(null);
  const hasFoot = it.status !== "needs_decision" || Boolean(it.command) || review || Boolean(runId);
  const none = <span className="muted">none</span>;

  return createPortal(
    <>
      <div className="drawer-backdrop" onClick={onClose} aria-hidden="true" />
      <div ref={ref} className="drawer itemdetail" role="dialog" aria-modal="true" aria-labelledby={titleId} tabIndex={-1} data-testid="item-detail">
        <div className="drawer__head">
          <MonoTile name={it.project} size={36} />
          <div style={{ flex: 1, minWidth: 0 }}>
            <h2 id={titleId}>
              <span className="mono muted" style={{ marginRight: 8 }}>
                {it.id}
              </span>
              {it.title}
            </h2>
            <div className="drawer__sub">
              <span>{it.project}</span>
              <WhereBadge where={it.where} />
              <span className="itemdetail__status" data-status={it.status} data-testid="item-status">
                {STATUS_LABEL[it.status]}
              </span>
            </div>
          </div>
          <button className="btn btn--ghost" onClick={onClose} aria-label="Close item">
            <Icon name="x" size={18} />
          </button>
        </div>

        <div className="drawer__body">
          <dl className="itemdetail__facts" aria-label="Facts">
            <div>
              <dt>Owner</dt>
              <dd>{it.owner ? `@${it.owner}` : none}</dd>
            </div>
            <div>
              <dt>Size</dt>
              <dd>{it.size ?? none}</dd>
            </div>
            <div>
              <dt>Priority</dt>
              <dd>{it.priority ?? none}</dd>
            </div>
            <div>
              <dt>Kind</dt>
              <dd>{it.kind}</dd>
            </div>
            {it.depends_on.length > 0 && (
              <div className="itemdetail__wide" data-testid="item-depends">
                <dt>Depends on</dt>
                <dd>
                  {it.depends_on.map((d) => (
                    <span className={it.waiting_for.includes(d) ? "badge badge--amber" : "badge"} key={d} title={it.waiting_for.includes(d) ? "not Done yet" : "Done"}>
                      {d}
                    </span>
                  ))}
                  {waitingText(it) && <span data-testid="item-waiting"> {waitingText(it)}: Run stays off until then.</span>}
                </dd>
              </div>
            )}
            <div className="itemdetail__wide">
              <dt>Tags</dt>
              <dd>
                {it.tags.length === 0
                  ? none
                  : it.tags.map((t) => (
                      <span className="badge" key={t}>
                        #{t}
                      </span>
                    ))}
              </dd>
            </div>
          </dl>

          {it.body.length > 0 && (
            <section className="drawer__section" aria-label="Description">
              <div className="drawer__label">Description</div>
              <pre className="itemdetail__text">{it.body.join("\n")}</pre>
            </section>
          )}

          <section className="drawer__section" aria-label="Notes">
            <div className="drawer__label">Notes</div>
            {it.notes.length === 0 ? (
              <p className="muted">No notes yet.</p>
            ) : (
              <ul className="itemdetail__notes">
                {it.notes.map((n, i) => (
                  <li key={`${n.key}-${i}`} className="itemdetail__note" data-kind={noteKind(n.key)} data-testid="item-note">
                    <span className="itemdetail__key">{n.key}</span>
                    <span className="itemdetail__text">{n.text}</span>
                  </li>
                ))}
              </ul>
            )}
          </section>

          {it.kind === "task" && it.status !== "done" && !it.where && schedules && <ItemSchedule key={`schedule-${key}`} it={it} />}
          <ItemComments key={key} it={it} />
        </div>

        {hasFoot && (
          <div className="drawer__foot">
            {(review || runId) && (
              <div className="drawer__actions">
                {review && (
                  <button
                    className="btn btn--sm"
                    aria-haspopup="dialog"
                    onClick={() => onReview({ project_id: it.project_id, project: it.project, item_id: it.id, title: it.title })}
                  >
                    <Icon name="gate" size={15} /> Review ready
                  </button>
                )}
                {runId && (
                  <button className="btn btn--sm" aria-haspopup="dialog" onClick={() => setLog({ id: runId, project: it.project, item_id: it.id })}>
                    Run log
                  </button>
                )}
              </div>
            )}
            <ItemActions it={it} />
          </div>
        )}
      </div>
      {log && <RunLog key={log.id} target={log} onClose={() => setLog(null)} />}
    </>,
    document.body,
  );
}
