import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { api, type PairCode } from "../api";
import { useNow } from "../lib";
import { CopyButton } from "./CopyButton";

const errText = (e: unknown) => (e instanceof Error ? e.message : String(e));

function Cmd({ text, label }: { text: string; label: string }) {
  return (
    <div className="cmd" data-testid="pair-command">
      <code>{text}</code>
      <CopyButton text={text} label={label} />
    </div>
  );
}

/**
 * Add device: a name, then a one-time pairing code (10 minutes, single use; the server keeps only
 * its hash) and the commands to run on the new computer. Polls the device list until it shows up.
 */
export function AddDevice({ onDone, onPaired }: { onDone: () => void; onPaired: () => void }) {
  const [name, setName] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [pair, setPair] = useState<PairCode | null>(null);
  const [joined, setJoined] = useState(false);
  const now = useNow(1000);
  // Read through a ref: a new callback on every render of the page must not restart the poll below.
  const pairedRef = useRef(onPaired);
  useLayoutEffect(() => {
    pairedRef.current = onPaired;
  });

  useEffect(() => {
    if (!pair || joined) return;
    const t = window.setInterval(() => {
      void api
        .devices()
        .then((r) => {
          const d = r?.devices.find((x) => x.name === pair.name && !x.revoked && x.last_seen);
          if (d) {
            setJoined(true);
            pairedRef.current();
          }
        })
        .catch(() => undefined);
    }, 3000);
    return () => window.clearInterval(t);
  }, [pair, joined]);

  const create = async () => {
    setBusy(true);
    setError(null);
    try {
      setPair(await api.pairDevice(name.trim()));
    } catch (e) {
      setError(errText(e));
    } finally {
      setBusy(false);
    }
  };

  if (!pair) {
    return (
      <form
        className="adddev"
        data-testid="add-device"
        onSubmit={(e) => {
          e.preventDefault();
          if (name.trim()) void create();
        }}
      >
        <label htmlFor="adddev-name">Name of the new computer</label>
        <div className="secret-form__row">
          <input id="adddev-name" className="field" placeholder="e.g. macbook-air" value={name} onChange={(e) => setName(e.target.value)} maxLength={64} autoFocus />
          <button className="btn btn--primary btn--sm" type="submit" disabled={busy || !name.trim()}>
            {busy ? "Creating…" : "Create pairing code"}
          </button>
          <button className="btn btn--ghost btn--sm" type="button" onClick={onDone}>
            Cancel
          </button>
        </div>
        {error && (
          <p className="error-note" role="alert">
            {error}
          </p>
        )}
      </form>
    );
  }

  const left = Math.max(0, Math.round((Date.parse(pair.expires) - now) / 1000));
  const expired = left === 0 && !joined;
  return (
    <div className="adddev" data-testid="pair-code-panel">
      <div className="adddev__code">
        <span className="muted">Pairing code for {pair.name}</span>
        <b className="mono" data-testid="pair-code">
          {pair.code}
        </b>
        <span className={expired ? "error-note" : "muted"} data-testid="pair-expiry">
          {joined ? "used" : expired ? "expired: create a new one" : `valid for ${Math.floor(left / 60)}:${String(left % 60).padStart(2, "0")}, once`}
        </span>
      </div>
      <ol className="adddev__steps">
        <li>
          <b>Install baton</b> on the new computer (the release binary or <span className="mono">make build</span> from the repo) and put it on PATH.
        </li>
        {pair.access_needed && (
          <li data-testid="access-step">
            <b>Store the Cloudflare Access service token</b> there. Cloudflare lets a device reach this server only with it: Zero Trust dashboard,
            Access, Service Auth, Service Tokens (create one if needed; the secret is shown once). Copy the Client ID and the Client Secret as two lines,
            ID first, then run:
            <Cmd text={`pbpaste | ${pair.access_command}`} label="Copy the access command" />
            {!pair.access_configured && (
              <p className="warn-note" role="alert" data-testid="access-missing">
                This server accepts no service token yet. Add the token to the Access application in a Service Auth policy, put its Client ID in the
                server's config.toml as access_service_client_id, and restart baton. Until then the join below fails.
              </p>
            )}
          </li>
        )}
        <li>
          <b>Join</b> with the code (it sets the computer up as a satellite of {pair.server_url}):
          <Cmd text={pair.join_command} label="Copy the join command" />
        </li>
      </ol>
      <div className="adddev__foot">
        <span role="status" data-testid="pair-status" className={joined ? "ok-note" : "muted"}>
          {joined ? `${pair.name} is connected.` : expired ? "" : "Waiting for the new computer…"}
        </span>
        <span className="spacer" />
        {expired && (
          <button className="btn btn--sm" onClick={() => setPair(null)}>
            New code
          </button>
        )}
        <button className="btn btn--sm btn--primary" onClick={onDone}>
          Done
        </button>
      </div>
    </div>
  );
}
