import { useId, useState, type FormEvent, type KeyboardEvent } from "react";
import { api, MAX_COMMENT, type BacklogItem } from "../api";
import { invalidate } from "../lib";

/** Unsent comments by item: closing the panel (Esc, backdrop) must not lose what was typed. */
const drafts = new Map<string, string>();

/** The owner's comments on an item and the box to write one; agents read them on their next run. */
export function ItemComments({ it }: { it: BacklogItem }) {
  const key = `${it.project_id}/${it.id}`;
  const [text, setText] = useState(() => drafts.get(key) ?? "");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [status, setStatus] = useState("");
  const inputId = useId();
  const comments = it.comments ?? [];

  const edit = (v: string) => {
    setText(v);
    if (v) drafts.set(key, v);
    else drafts.delete(key);
  };
  const send = async (e?: FormEvent) => {
    e?.preventDefault();
    const t = text.trim();
    if (!t || busy) return;
    setBusy(true);
    setError(null);
    setStatus("");
    try {
      const res = await api.commentItem(it.project_id, it.id, t);
      edit("");
      setStatus(res.queued ? (res.message ?? "Queued") : "Comment added");
      invalidate(true);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };
  const onKey = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey) && !e.nativeEvent.isComposing) {
      e.preventDefault();
      void send();
    }
  };

  return (
    <section className="drawer__section" aria-label="Comments">
      <div className="drawer__label">Comments</div>
      {comments.length > 0 && (
        <ul className="itemdetail__notes">
          {comments.map((c, i) => (
            <li key={`${c.at}-${i}`} className="itemdetail__note" data-kind="comment" data-testid="item-comment">
              <span className="itemdetail__key">
                {c.by} · {c.at}
              </span>
              <span className="itemdetail__text">{c.text}</span>
            </li>
          ))}
        </ul>
      )}
      <form className="commentform" onSubmit={(e) => void send(e)}>
        <label className="sr-only" htmlFor={inputId}>
          Comment on {it.id}
        </label>
        <textarea
          id={inputId}
          className="field commentform__input"
          rows={3}
          value={text}
          maxLength={MAX_COMMENT}
          placeholder="Write a comment"
          onChange={(e) => edit(e.target.value)}
          onKeyDown={onKey}
          disabled={busy}
          data-testid="comment-input"
        />
        <div className="commentform__row">
          <span className="muted">
            {it.where
              ? `Saved in the project on ${it.where}; its comments are not shown here.`
              : "Agents read comments when they next start on this item."}
          </span>
          <button type="submit" className="btn btn--sm btn--primary" disabled={busy || !text.trim()} data-testid="comment-send">
            {busy ? "Adding…" : "Add comment"}
          </button>
        </div>
        <span role="status" className="muted commentform__status">
          {status}
        </span>
        {error && (
          <p className="error-note" role="alert">
            {error}
          </p>
        )}
      </form>
    </section>
  );
}
