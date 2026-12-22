import { useEffect, useRef, useState } from "react";
import { api, isStopped, type HomeActions as Actions, type HomePreview, type MacCommand } from "../api";
import { invalidate } from "../lib";
import { CommandState } from "./CommandState";
import { ConfirmButton } from "./ConfirmButton";
import { CopyButton } from "./CopyButton";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

export interface MoveDone {
  message: string;
  /** things to do by hand after a move, e.g. protect main in Forgejo (the bot cannot) */
  warnings: string[];
}

/**
 * The wait for a Mac's answer to a queued command. `begin()` gives the signal for one wait; `stop()` is the
 * Cancel button (stops waiting only: the command stays queued and the Mac may still do it); leaving the view
 * stops it too, and `alive` tells a finished wait that nobody is looking any more.
 */
export function useWaiter() {
  const ctl = useRef<AbortController | null>(null);
  const alive = useRef(true);
  useEffect(() => {
    alive.current = true;
    return () => {
      alive.current = false;
      ctl.current?.abort();
    };
  }, []);
  return {
    alive,
    begin: () => {
      ctl.current?.abort();
      ctl.current = new AbortController();
      return ctl.current.signal;
    },
    stop: () => ctl.current?.abort(),
  };
}

/** The state of one project's home move: preview, then confirm. Shared by the Board strip and the Projects rows. */
export function useMoveFlow(
  id: string,
  cb: {
    onDone: (r: MoveDone) => void;
    onError: (msg: string | null) => void;
    /** a Mac project seen from the server: its name, so the waiting state says whom the server waits for */
    device?: string;
  },
) {
  const [preview, setPreview] = useState<HomePreview | null>(null);
  /** the command the server queued for the Mac and is waiting on (server role, Mac projects) */
  const [wait, setWait] = useState<MacCommand | null>(null);
  /** the move creates a new repo even though the project's remote names one to adopt */
  const [create, setCreate] = useState(false);
  const [busy, setBusy] = useState(false);
  const { onDone, onError } = cb;
  const waiter = useWaiter();

  const loadPreview = async (forceCreate = false) => {
    setBusy(true);
    onError(null);
    try {
      setCreate(forceCreate);
      const pv = await api.homePreview(id, forceCreate, { onWait: setWait, signal: waiter.begin() });
      if (waiter.alive.current) setPreview(pv);
    } catch (e) {
      if (waiter.alive.current || !isStopped(e)) onError(errText(e));
    } finally {
      if (waiter.alive.current) {
        setBusy(false);
        setWait(null);
      }
    }
  };
  const cancel = () => {
    setPreview(null);
    setCreate(false);
  };
  const confirm = async (pv: HomePreview) => {
    try {
      const r = await api.homeMove(id, pv.digest, create, { onWait: setWait, signal: waiter.begin() });
      onDone({ message: r.message, warnings: r.warnings ?? [] });
      cancel();
      invalidate(true);
    } finally {
      if (waiter.alive.current) setWait(null);
    }
  };
  return { preview, create, busy, wait, device: cb.device, loadPreview, cancel, confirm, stopWaiting: waiter.stop };
}
export type MoveFlow = ReturnType<typeof useMoveFlow>;

/** The button that opens the preview of a move. */
export function MoveButton({ flow, label = "Move to the server…" }: { flow: MoveFlow; label?: string }) {
  if (flow.preview) return null;
  return (
    <>
      <button className="btn btn--sm" onClick={() => void flow.loadPreview(false)} disabled={flow.busy} data-testid="home-preview-open">
        {flow.wait ? `Waiting for ${flow.device ?? "the Mac"}…` : flow.busy ? "Checking…" : label}
      </button>
      {flow.wait && (
        <button type="button" className="btn btn--ghost btn--sm" onClick={flow.stopWaiting} data-testid="wait-cancel" title={`Stops waiting only: ${flow.device ?? "the Mac"} may still do it`}>
          Stop waiting
        </button>
      )}
    </>
  );
}

/** What a move would push and why it would be refused, with the confirmation. */
export function MovePreview({ flow, name }: { flow: MoveFlow; name: string }) {
  const { preview, create, busy } = flow;
  if (!preview) return null;
  return (
    <div className="homeactions__preview" data-testid="home-preview">
      <div>
        <b>Move {name} to the server</b> <span className="muted mono">{preview.remote}</span>
      </div>
      {preview.adopt ? (
        <div data-testid="home-adopt">
          Adopts the existing repo <b className="mono">{preview.target}</b> (your remote <span className="mono">{preview.adopt_from}</span>); nothing is
          created and nothing is overwritten.{" "}
          {preview.can_create && (
            <button className="btn btn--ghost btn--sm" onClick={() => void flow.loadPreview(true)} disabled={busy} data-testid="home-create-instead">
              Create a new repo instead
            </button>
          )}
        </div>
      ) : (
        <div className="muted" data-testid="home-create">
          {preview.target ? (
            <>
              Creates a new repo <span className="mono">{preview.target}</span>.
            </>
          ) : (
            <>Creates a new repo named after the project on the server.</>
          )}{" "}
          {create && (
            <button className="btn btn--ghost btn--sm" onClick={() => void flow.loadPreview(false)} disabled={busy}>
              Use the existing repo
            </button>
          )}
        </div>
      )}
      <div className="muted">Branches pushed: {preview.branches.length ? preview.branches.join(", ") : "none"}</div>
      {preview.skipped.length > 0 && <div className="muted">Left on the Mac: {preview.skipped.join(", ")}</div>}
      {preview.refusals.length > 0 && (
        <ul className="error-note" role="alert">
          {preview.refusals.map((r) => (
            <li key={r}>{r}</li>
          ))}
        </ul>
      )}
      <div className="row__actions" style={{ justifyContent: "flex-start" }}>
        <ConfirmButton
          label="Move to the server"
          danger={false}
          disabled={!preview.can_move}
          title={`Move ${name} to the server?`}
          sentence={`Baton pushes ${preview.branches.length || "the"} branch(es) once to ${preview.adopt ? `the existing repo ${preview.target}` : preview.remote || "Forgejo"} and never forces; from then on the server holds the backlog and runs the agents for ${name}. This Mac keeps its copy and syncs. Agents stay held until you allow them.`}
          confirmLabel="Move now"
          onConfirm={() => flow.confirm(preview)}
        >
          {flow.wait && <CommandState c={flow.wait} device={flow.device} onCancel={flow.stopWaiting} />}
        </ConfirmButton>
        <button className="btn btn--ghost btn--sm" onClick={flow.cancel}>
          Cancel
        </button>
      </div>
    </div>
  );
}

/** What turning the upload switch on sends, in one plain sentence (shared by the Board and the Projects view). */
export const UPLOAD_ON_SENTENCE =
  "Items without paths or code, runs and gate results of this work project go to your server so you can see them there. Code, diffs and file paths never leave this Mac. You can turn it off again at any time.";

/** The Work upload switch: on asks first, off is one click. */
export function UploadSwitch({
  id,
  name,
  upload,
  onLabel = "Turn uploads on",
  offLabel = "Turn uploads off",
  onTitle = `Upload ${name}'s metadata to the server?`,
  onDone,
  onError,
  device,
}: {
  id: string;
  name: string;
  upload: boolean;
  /** a Mac project seen from the server: the switch goes through the Mac, which can take a moment */
  device?: string;
  onLabel?: string;
  offLabel?: string;
  onTitle?: string;
  onDone: (message: string) => void;
  onError: (msg: string | null) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [wait, setWait] = useState<MacCommand | null>(null);
  const waiter = useWaiter();
  if (upload) {
    return (
      <>
        <button
          className="btn btn--sm"
          disabled={busy}
          onClick={() => {
            setBusy(true);
            onError(null);
            void api
              .homeUpload(id, false, { onWait: setWait, signal: waiter.begin() })
              .then((r) => {
                onDone(r.message);
                invalidate(true);
              })
              .catch((e: unknown) => {
                if (waiter.alive.current || !isStopped(e)) onError(errText(e));
              })
              .finally(() => {
                if (!waiter.alive.current) return;
                setBusy(false);
                setWait(null);
              });
          }}
          data-testid="upload-toggle"
        >
          {wait ? `Waiting for ${device ?? "the Mac"}…` : offLabel}
        </button>
        {wait && (
          <button type="button" className="btn btn--ghost btn--sm" onClick={waiter.stop} data-testid="wait-cancel" title={`Stops waiting only: ${device ?? "the Mac"} may still do it`}>
            Stop waiting
          </button>
        )}
      </>
    );
  }
  return (
    <ConfirmButton
      label={onLabel}
      danger={false}
      title={onTitle}
      sentence={UPLOAD_ON_SENTENCE}
      confirmLabel={onLabel}
      onConfirm={async () => {
        const r = await api.homeUpload(id, true);
        onDone(r.message);
        invalidate(true);
      }}
    />
  );
}

/**
 * Home move (preview, then confirm) and the upload switch of a work project, as the server
 * offers them in home_actions. Where a move is not offered, the reason and the CLI command show.
 */
export function HomeActions({ id, name, a, onChanged }: { id: string; name: string; a: Actions; onChanged: () => void }) {
  const [msg, setMsg] = useState<string | null>(null);
  const [warnings, setWarnings] = useState<string[]>([]);
  const [error, setError] = useState<string | null>(null);
  const flow = useMoveFlow(id, {
    onDone: (r) => {
      setMsg(r.message);
      setWarnings(r.warnings);
      onChanged();
    },
    onError: setError,
  });

  return (
    <div className="homeactions" data-testid="home-actions">
      {a.can_move ? (
        flow.preview ? (
          <MovePreview flow={flow} name={name} />
        ) : (
          <MoveButton flow={flow} />
        )
      ) : (
        a.move_note &&
        !a.work_profile && (
          <span className="muted" data-testid="home-move-note">
            Home move: {a.move_note}.
            {a.move_command && a.move_note !== "already homed on the server" && (
              <>
                {" "}
                <span className="mono">{a.move_command}</span> <CopyButton text={a.move_command} label="Copy the home move command" />
              </>
            )}
          </span>
        )
      )}
      {a.can_set_upload && (
        <UploadSwitch
          id={id}
          name={name}
          upload={a.upload}
          onDone={(m) => {
            setMsg(m);
            onChanged();
          }}
          onError={setError}
        />
      )}
      {msg && (
        <span className="ok-note" role="status">
          {msg}
        </span>
      )}
      {warnings.length > 0 && (
        <ul className="error-note" role="alert" data-testid="home-warnings">
          {warnings.map((w) => (
            <li key={w}>{w}</li>
          ))}
        </ul>
      )}
      {error && (
        <span className="error-note" role="alert">
          {error}
        </span>
      )}
    </div>
  );
}
