import { useState } from "react";
import { api } from "../api";
import { href, useQuery } from "../lib";

/** The built-in daily digest (a Routine, T-45): its on/off switch lives on the Telegram card. */
export function DigestSwitch() {
  const q = useQuery(() => api.routines().catch(() => null), []);
  const [on, setOn] = useState<boolean | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const digest = q.data?.routines.find((r) => r.builtin === "digest");
  if (!digest) return null;
  const checked = on ?? !digest.paused;
  const flip = async (next: boolean) => {
    setBusy(true);
    setError(null);
    setOn(next);
    try {
      const r = await api.pauseRoutine(digest.id, !next);
      setOn(!r.paused);
    } catch (e) {
      setOn(null);
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="helper__row" data-testid="telegram-digest">
      <label className="helper__switch">
        <input type="checkbox" checked={checked} disabled={busy} onChange={(e) => void flip(e.target.checked)} data-testid="telegram-digest-switch" />
        <span>Send the daily digest at {digest.schedule.time}</span>
      </label>
      <a className="muted" href={href("routines")}>
        Routines
      </a>
      {error && (
        <p className="error-note" role="alert">
          {error}
        </p>
      )}
    </div>
  );
}
