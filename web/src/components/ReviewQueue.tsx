import { useState } from "react";
import { api, type ReviewQueueItem } from "../api";
import { invalidate, useQuery } from "../lib";
import { ConfirmButton } from "./ConfirmButton";
import { MonoTile } from "./MonoTile";
import "./reviewqueue.css";

/*
 * Review queue (T-73): the runs in review with the AI review's verdict. "Reviewed OK" runs merge at
 * exactly the commit the reviewer approved, one by one or all at once; a run that needs the owner's
 * deliberate look (a production line, a risky tag, protected paths or size) is never in Merge all
 * approved and its own Merge names the branch and the reasons. A stale run (its merge conflicts, or it
 * has waited too long) goes back to its agent to bring the branch up to date, or is discarded.
 * Telegram never reaches any of this.
 */

const AI_LABEL: Record<ReviewQueueItem["ai"], string> = {
  approved: "AI: approved",
  changes: "AI: changes asked",
  pending: "AI: not reviewed yet",
  outdated: "AI: approved an older commit",
  not_reviewed: "no AI review here",
  gate: "gate failed",
  too_big: "too big for the autopilot",
  denied: "touches what needs you",
  risky: "tagged for you",
  review_failed: "AI review failed",
  other: "AI review: see the note",
};

const FAILING = new Set<ReviewQueueItem["ai"]>(["changes", "gate", "too_big", "denied", "risky", "review_failed"]);

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));
const k = (i: ReviewQueueItem) => `${i.project_id}/${i.item_id}`;
const mergeable = (i: ReviewQueueItem) => i.ai === "approved" && !!i.tip && !i.conflict;

async function mergeOne(it: ReviewQueueItem, confirmedBase?: string) {
  const r = await api.mergeApproved([
    { project_id: it.project_id, item_id: it.item_id, tip: it.tip ?? "", confirmed_base: confirmedBase, look_key: it.look_key },
  ]);
  const res = r.results[0];
  if (!res?.ok) throw new Error(res?.error ?? "not merged");
}

function Row({
  it,
  onDone,
  onError,
  onNote,
}: {
  it: ReviewQueueItem;
  onDone: () => void;
  onError: (s: string | null) => void;
  onNote: (s: string | null) => void;
}) {
  const [busy, setBusy] = useState(false);
  const act = async (fn: () => Promise<unknown>) => {
    setBusy(true);
    onError(null);
    try {
      await fn();
      onDone();
    } catch (e) {
      onError(errText(e));
    } finally {
      setBusy(false);
    }
  };
  const look = it.needs_look.length > 0;
  return (
    <li className="rq-row" data-testid="review-queue-item" data-ai={it.ai} data-stale={it.stale ? "1" : undefined}>
      <MonoTile name={it.project} size={20} />
      <div className="rq-main">
        <div className="rq-title">
          {it.title}{" "}
          <span className="muted">
            · {it.project} · <span className="mono">{it.item_id}</span> → <span className="mono">{it.base_branch}</span>
          </span>
        </div>
        <div className="rq-meta">
          <span className="pill" data-status={it.ai === "approved" ? "ok" : FAILING.has(it.ai) ? "failing" : "unset"}>
            {AI_LABEL[it.ai]}
          </span>
          {it.stale && (
            <span className="pill" data-status="warn" data-testid="review-queue-stale">
              stale: {it.stale_why}
            </span>
          )}
          {look && (
            <span className="pill" data-status="warn" data-testid="review-queue-look" title={it.needs_look.join("; ")}>
              needs your look
            </span>
          )}
          {it.ai_detail && <span className="muted">{it.ai_detail}</span>}
        </div>
        {it.findings.length > 0 && (
          <ul className="rq-findings">
            {it.findings.map((f, i) => (
              <li key={i}>{f}</li>
            ))}
          </ul>
        )}
      </div>
      <div className="rq-actions">
        {mergeable(it) && !look && (
          <button
            type="button"
            className="btn btn--sm btn--primary"
            disabled={busy}
            aria-label={`Merge ${it.project} ${it.item_id}`}
            onClick={() => void act(() => mergeOne(it))}
          >
            Merge
          </button>
        )}
        {mergeable(it) && look && (
          <ConfirmButton
            label="Merge"
            ariaLabel={`Merge ${it.project} ${it.item_id}`}
            title={`Merge ${it.item_id} into ${it.base_branch}?`}
            danger={false}
            sentence={`${it.item_id} lands on ${it.base_branch} of ${it.project} at the commit the AI review approved. It needs your look: ${it.needs_look.join("; ")}.`}
            confirmLabel={`Merge into ${it.base_branch}`}
            disabled={busy}
            onConfirm={async () => {
              onError(null);
              await mergeOne(it, it.base_branch);
              onDone();
            }}
          />
        )}
        {it.stale && (
          <>
            <ConfirmButton
              label="Rebase via agent"
              ariaLabel={`Rebase ${it.project} ${it.item_id} via agent`}
              title={`Send ${it.item_id} back to its agent?`}
              danger={false}
              sentence={`${it.item_id} goes back to its agent, which merges ${it.base_branch} into the branch and resolves the conflicts; the run is paid from the budget, and the gate and the AI review follow.`}
              confirmLabel="Send back"
              disabled={busy}
              onConfirm={async () => {
                onError(null);
                const r = await api.rebaseViaAgent(it.project_id, it.item_id);
                onNote(r.warning ?? null);
                onDone();
              }}
            />
            <ConfirmButton
              label="Discard"
              ariaLabel={`Discard ${it.project} ${it.item_id}`}
              title={`Discard ${it.item_id}?`}
              sentence={`The branch and worktree of ${it.item_id} in ${it.project} are deleted and the item moves to Blocked.`}
              confirmLabel="Discard"
              disabled={busy}
              onConfirm={async () => {
                onError(null);
                await api.discard(it.project_id, it.item_id, "stale branch, discarded from the review queue");
                onDone();
              }}
            />
          </>
        )}
      </div>
    </li>
  );
}

export function ReviewQueue() {
  const q = useQuery(() => api.reviewQueue(), []);
  const [error, setError] = useState<string | null>(null);
  const [note, setNote] = useState<string | null>(null);
  // folded by default: the Board's columns keep their height; the head line has the counts and Merge all
  const [open, setOpen] = useState(false);
  const items = q.data?.items ?? [];
  if (items.length === 0) return null;
  const approved = items.filter(mergeable);
  // a run that needs the owner's look is merged on its own, never in bulk
  const bulk = approved.filter((i) => i.needs_look.length === 0);
  const left = approved.length - bulk.length;
  const stale = items.filter((i) => i.stale);
  const rest = items.filter((i) => !approved.includes(i) && !i.stale);
  const done = () => {
    q.reload();
    invalidate(true);
  };
  const row = (i: ReviewQueueItem) => <Row key={k(i)} it={i} onDone={done} onError={setError} onNote={setNote} />;
  return (
    <section className="card rq" aria-label="Review queue" data-testid="review-queue">
      <div className="rq-head">
        <h2>Review queue</h2>
        <span className="muted">
          {items.length} in review · {approved.length} reviewed OK · {stale.length} stale
        </span>
        <button
          type="button"
          className="btn btn--sm btn--ghost"
          aria-expanded={open}
          aria-controls="rq-body"
          onClick={() => setOpen(!open)}
        >
          {open ? "Hide" : "Show"}
        </button>
        {bulk.length > 0 && (
          <ConfirmButton
            label={`Merge all approved (${bulk.length})`}
            ariaLabel="Merge all approved"
            title="Merge every approved run?"
            danger={false}
            small={false}
            sentence={`${bulk.length} run(s) are merged into the base branches shown, each at exactly the commit the AI review approved; a run whose branch moved since is skipped.${left > 0 ? ` ${left} approved run(s) that need your look are left out: merge them on their own.` : ""}`}
            confirmLabel={`Merge ${bulk.length}`}
            onConfirm={async () => {
              setError(null);
              const r = await api.mergeApproved(
                bulk.map((i) => ({ project_id: i.project_id, item_id: i.item_id, tip: i.tip ?? "" })),
              );
              const failed = r.results.filter((x) => !x.ok);
              setNote(`Merged ${r.merged} of ${bulk.length}.`);
              if (failed.length > 0) setError(failed.map((x) => `${x.item_id}: ${x.error}`).join("; "));
              done();
            }}
          >
            <ul className="rq-preview">
              {bulk.map((i) => (
                <li key={k(i)}>
                  {i.project} {i.item_id} → {i.base_branch}: {i.title}
                </li>
              ))}
            </ul>
          </ConfirmButton>
        )}
      </div>
      {note && (
        <p className="muted" role="status">
          {note}
        </p>
      )}
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
      {open && (
        <div className="rq-body" id="rq-body">
          {approved.length > 0 && (
            <>
              <h3 className="rq-sub">Reviewed OK</h3>
              <ul className="rq-list" aria-label="Reviewed OK">
                {approved.map(row)}
              </ul>
            </>
          )}
          {stale.length > 0 && (
            <>
              <h3 className="rq-sub">Stale</h3>
              <ul className="rq-list" aria-label="Stale">
                {stale.map(row)}
              </ul>
            </>
          )}
          {rest.length > 0 && (
            <>
              <h3 className="rq-sub">Waiting for your look</h3>
              <ul className="rq-list" aria-label="Waiting for your look">
                {rest.map(row)}
              </ul>
            </>
          )}
        </div>
      )}
    </section>
  );
}
