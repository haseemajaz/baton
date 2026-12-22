import { useId, useState } from "react";
import { api, type AdoptReport } from "../api";
import { invalidate, timeAgo, useQuery } from "../lib";
import { ConfirmButton } from "./ConfirmButton";

const BACKLOG_LINE: Record<string, string> = {
  present: "BACKLOG.md is already on the base branch.",
  create:
    "BACKLOG.md is missing: Baton creates it as its first commit on the base branch and pushes it.",
  local:
    "BACKLOG.md is missing and the bot may not push to the base branch: nothing is pushed; the backlog starts local.",
};

/**
 * The confirm sentence says what this adoption does to Forgejo, built from the preview's BACKLOG.md plan:
 * the one thing that may be pushed, or that nothing is.
 */
export function confirmSentence(report: AdoptReport | null): string {
  const tail =
    " Agents stay held until you allow them. This needs your passkey sign-in.";
  switch (report?.backlog) {
    case "create":
      return `Baton pushes one commit adding BACKLOG.md to ${report.base_branch}; no branch or repo is created, renamed or deleted.${tail}`;
    case "local":
      return (
        `Nothing is pushed: BACKLOG.md and Baton's bookkeeping commits stay on the VM, because the bot cannot push to ${report.base_branch}. ` +
        `The sync will say "the bot cannot push to ${report.base_branch}" until you add the bot to the branch rule or merge a BACKLOG.md yourself, ` +
        `and agent branches carry the local BACKLOG.md commit. No branch or repo is created, renamed or deleted.${tail}`
      );
    case "present":
      return `Nothing is pushed: BACKLOG.md is already on ${report.base_branch}; no branch or repo is created, renamed or deleted.${tail}`;
    default:
      return `Baton clones the repo's default branch onto the server and keeps its backlog there. Check the repo first to see exactly what is pushed, if anything.${tail}`;
  }
}

function Preview({ report }: { report: AdoptReport }) {
  return (
    <div className="adopt__preview" data-testid="adopt-preview">
      {report.key && (
        <p>
          <b className="mono">{report.key}</b>
          {report.base_branch && (
            <>
              {" "}
              works on its default branch{" "}
              <b className="mono" data-testid="adopt-base">
                {report.base_branch}
              </b>
            </>
          )}
        </p>
      )}
      {report.steps.length > 0 && (
        <ol className="adopt__steps">
          {report.steps.map((s) => (
            <li key={s}>{s}</li>
          ))}
        </ol>
      )}
      {report.backlog && (
        <p className="muted" data-testid="adopt-backlog">
          {BACKLOG_LINE[report.backlog]}
        </p>
      )}
      {report.refusals.map((r) => (
        <p
          key={r}
          className="error-note"
          role="alert"
          data-testid="adopt-refusal"
        >
          Refused: {r}
        </p>
      ))}
      {report.warnings.map((w) => (
        <p key={w} className="muted" data-testid="adopt-warning">
          {w}
        </p>
      ))}
    </div>
  );
}

/**
 * Adopt an existing Forgejo repo that has no Mac copy (T-49, server role): type owner/name, read what
 * would happen (nothing changes yet), then confirm. Applying needs a session signed in with a passkey;
 * the server refuses otherwise and the dialog shows why.
 */
export function AdoptRepo() {
  const id = useId();
  const [repo, setRepo] = useState("");
  const [report, setReport] = useState<AdoptReport | null>(null);
  const [checked, setChecked] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [done, setDone] = useState<AdoptReport | null>(null);
  const typed = repo.trim();
  const current = report !== null && checked === typed;

  const check = async () => {
    setBusy(true);
    setError(null);
    setReport(null);
    try {
      setReport(await api.adoptPreview(typed));
      setChecked(typed);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };

  const adopt = async () => {
    if (!report || !current) return;
    const r = await api.adoptRepo(typed, report.digest);
    setDone(r);
    setReport(null);
    setRepo("");
    invalidate(true);
  };

  return (
    <div className="adopt" data-testid="adopt">
      <ConfirmButton
        label="Adopt from Forgejo"
        title="Adopt an existing Forgejo repo?"
        sentence={confirmSentence(current ? report : null)}
        confirmLabel="Adopt"
        danger={false}
        small={false}
        confirmDisabled={!current || report.refusals.length > 0}
        onConfirm={adopt}
      >
        <div className="adopt__form">
          <label htmlFor={id}>Forgejo repo (owner/name)</label>
          <div className="adopt__row">
            <input
              id={id}
              className="field"
              value={repo}
              placeholder="owner/name"
              autoComplete="off"
              spellCheck={false}
              onChange={(e) => setRepo(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  if (typed !== "" && !busy) void check();
                }
              }}
              data-testid="adopt-repo"
            />
            <button
              type="button"
              className="btn btn--sm"
              disabled={typed === "" || busy}
              onClick={() => void check()}
              data-testid="adopt-check"
            >
              {busy ? "Checking…" : "Check"}
            </button>
          </div>
          {error && (
            <p className="error-note" role="alert">
              {error}
            </p>
          )}
          {report &&
            (current ? (
              <Preview report={report} />
            ) : (
              <p className="muted">
                The repo changed since the check: check again.
              </p>
            ))}
        </div>
      </ConfirmButton>
      {done && (
        <p className="adopt__done" role="status" data-testid="adopt-done">
          Adopted <b className="mono">{done.key}</b> on branch{" "}
          <b className="mono">{done.base_branch}</b>; its agents are held until
          you allow them.
          {done.warnings.map((w) => (
            <span key={w} className="muted adopt__warn">
              {" "}
              {w}
            </span>
          ))}
        </p>
      )}
    </div>
  );
}

/**
 * The home moves a Mac announced and never finished (server role). One blocks adopting or moving the same repo for
 * an hour; Cancel forgets it (audited). Only shown when there is one.
 */
export function PendingMoves() {
  const q = useQuery(() => api.pendingMoves(), []);
  const moves = q.data?.moves ?? [];
  if (moves.length === 0) return null;
  return (
    <div className="adopt__pending" data-testid="pending-moves">
      <p className="muted">
        Home moves a Mac started and did not finish (they block adopting the
        same repo for {q.data?.ttl_minutes} minutes):
      </p>
      <ul>
        {moves.map((m) => (
          <li key={m.key} data-testid="pending-move">
            <span className="mono">{m.key}</span> from {m.device}, started{" "}
            {timeAgo(m.created)}
            {m.stale &&
              !m.cloning &&
              " (stale: an adoption or a new move replaces it)"}{" "}
            {m.cloning ? (
              <span className="muted" data-testid="pending-cloning">
                The server is cloning it now; try again in a few minutes.
              </span>
            ) : (
              <ConfirmButton
                label="Cancel move"
                title={`Cancel the pending move of ${m.key}?`}
                sentence="The move is forgotten here; nothing in Forgejo changes. The Mac's project stays where it is and the move can be started again."
                confirmLabel="Cancel move"
                ariaLabel={`Cancel the pending move of ${m.key}`}
                onConfirm={async () => {
                  await api.cancelPendingMove(m.key);
                  invalidate(true);
                }}
              />
            )}
          </li>
        ))}
      </ul>
    </div>
  );
}
