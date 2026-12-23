import { useId, useState, type FormEvent } from "react";
import { api, type BacklogItem } from "../api";
import { invalidate, startAt } from "../lib";

/** One-off scheduling of an item: the earliest time the dispatcher may start it, and a reminder about it. */
export function ItemSchedule({ it }: { it: BacklogItem }) {
  const [when, setWhen] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [status, setStatus] = useState("");
  const inputId = useId();
  const start = startAt(it);
  const schedulable = it.status === "ready" && it.owner === "agent";

  const run = async (action: () => Promise<string>) => {
    if (busy) return;
    setBusy(true);
    setError(null);
    setStatus("");
    try {
      setStatus(await action());
      setWhen("");
      invalidate(true);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };
  const startThen = async () => {
    await api.setStartAt(it.project_id, it.id, when);
    return "Start time set";
  };
  const remind = async () => {
    const res = await api.addReminder({ text: it.title, when, project: it.project_id, item: it.id });
    return `Reminder set for ${res.due}`;
  };
  // Enter does what the first button does.
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (when.trim()) void run(schedulable ? startThen : remind);
  };

  return (
    <section className="drawer__section" aria-label="Schedule">
      <div className="drawer__label">Schedule</div>
      {start && (
        <p data-testid="item-start-at">
          {start.readable
            ? `Starts ${start.text} at the earliest.`
            : `The start time "${start.text}" cannot be read: the task is held until it is fixed or removed.`}
        </p>
      )}
      <form className="commentform" onSubmit={submit}>
        <label className="sr-only" htmlFor={inputId}>
          Time for {it.id}
        </label>
        <input
          id={inputId}
          className="field"
          value={when}
          placeholder="02:00, Friday 14:00, in 2 hours"
          onChange={(e) => setWhen(e.target.value)}
          disabled={busy}
          data-testid="schedule-when"
        />
        <div className="commentform__row">
          {schedulable && (
            <button type="submit" className="btn btn--sm" disabled={busy || !when.trim()}>
              Start then
            </button>
          )}
          {start && (
            <button
              type="button"
              className="btn btn--sm"
              disabled={busy}
              onClick={() =>
                void run(async () => {
                  await api.setStartAt(it.project_id, it.id, "");
                  return "Start time removed";
                })
              }
            >
              Remove start time
            </button>
          )}
          <button
            type={schedulable ? "button" : "submit"}
            className="btn btn--sm"
            disabled={busy || !when.trim()}
            onClick={schedulable ? () => void run(remind) : undefined}
          >
            Remind me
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
