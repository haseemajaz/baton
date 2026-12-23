import { useState, type FormEvent } from "react";
import { api } from "../api";
import { useQuery } from "../lib";
import { ConfirmButton } from "./ConfirmButton";

/** One-off reminders: the pending ones and a form for a new one. */
export function Reminders() {
  const q = useQuery(() => api.reminders(), []);
  const [text, setText] = useState("");
  const [when, setWhen] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [status, setStatus] = useState("");

  const add = async (e: FormEvent) => {
    e.preventDefault();
    if (busy) return;
    setBusy(true);
    setError(null);
    setStatus("");
    try {
      const res = await api.addReminder({ text, when });
      setStatus(`Reminder set for ${res.due}`);
      setText("");
      setWhen("");
      q.reload();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <section aria-label="Reminders">
      <h2>Reminders</h2>
      <p className="muted">One message at a time you choose{q.data ? ` (${q.data.time_zone})` : ""}.</p>
      {q.error && !q.data && (
        <p className="error-note" role="alert">
          Could not load reminders: {q.error}
        </p>
      )}
      {q.data && q.data.reminders.length === 0 && <p className="empty">No reminders waiting.</p>}
      <ul className="itemdetail__notes">
        {q.data?.reminders.map((r) => (
          <li key={r.id} className="itemdetail__note">
            <span className="itemdetail__key">
              {r.due}
              {r.item && ` · ${r.item}`}
            </span>
            <span className="itemdetail__text">{r.text}</span>
            {r.failed && <span className="error-note">Overdue: {r.failed}</span>}
            <ConfirmButton
              label="Cancel"
              title="Cancel reminder"
              sentence="The reminder is dropped and never sent."
              confirmLabel="Cancel reminder"
              small
              onConfirm={async () => {
                await api.cancelReminder(r.id);
                q.reload();
              }}
            />
          </li>
        ))}
      </ul>
      {q.data && q.data.sent.length > 0 && (
        <>
          <h3>Sent in the last week</h3>
          <ul className="itemdetail__notes">
            {q.data.sent.map((r) => (
              <li key={r.id} className="itemdetail__note">
                <span className="itemdetail__key">
                  {r.due}
                  {r.item && ` · ${r.item}`}
                </span>
                <span className="itemdetail__text">{r.text}</span>
              </li>
            ))}
          </ul>
        </>
      )}
      <form className="commentform" onSubmit={(e) => void add(e)}>
        <input className="field" aria-label="Remind me about" placeholder="Remind me about…" value={text} maxLength={400} onChange={(e) => setText(e.target.value)} />
        <input className="field" aria-label="When" placeholder="Friday, tomorrow 14:00" value={when} onChange={(e) => setWhen(e.target.value)} />
        <div className="commentform__row">
          <button type="submit" className="btn btn--sm btn--primary" disabled={busy || !text.trim() || !when.trim()}>
            Add reminder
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
