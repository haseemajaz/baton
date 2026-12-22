import { useEffect, useState, type FormEvent } from "react";
import { api, ApiError } from "../api";
import { refreshAuth, useAuth } from "../auth";
import { Logo } from "../components/Icon";
import { getAssertion, passkeysSupported } from "../webauthn";

const DEFAULT_LOCK_S = 15 * 60;

/** Server-role sign-in: passkey first, then an authenticator or recovery code. */
export function Login() {
  const { me } = useAuth();
  // T-54: without Cloudflare Access only a passkey or a recovery code signs in.
  const accessMode = me?.identity !== "passkey";
  const totpLogin = me?.totp_login !== false;
  const [codeMode, setCodeMode] = useState(false);
  const [code, setCode] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [lockedUntil, setLockedUntil] = useState(0);
  const [now, setNow] = useState(() => Date.now());

  const locked = lockedUntil > now;
  useEffect(() => {
    if (!locked) return;
    const t = window.setTimeout(() => setNow(Date.now()), Math.max(250, lockedUntil - Date.now()));
    return () => window.clearTimeout(t);
  }, [locked, lockedUntil]);

  const fail = (e: unknown, fallback: string) => {
    if (e instanceof ApiError && e.status === 429) {
      setLockedUntil(Date.now() + (e.retryAfter ?? DEFAULT_LOCK_S) * 1000);
      setNow(Date.now());
      setError(null);
      return;
    }
    setError(e instanceof ApiError && e.status !== 401 ? e.message : fallback);
  };

  /** The session cookie is set; /auth/me decides whether the app opens. */
  const finish = async () => {
    if (window.location.pathname === "/login") window.history.replaceState(null, "", `/${window.location.search}${window.location.hash}`);
    const phase = await refreshAuth();
    if (phase === "login") setError("Signed in, but the server did not start a session. Try again.");
  };

  const passkey = async () => {
    setBusy(true);
    setError(null);
    try {
      const options = await api.passkeyBegin();
      const assertion = await getAssertion(options);
      if (!assertion) {
        setError("Passkey sign-in was cancelled.");
        return;
      }
      await api.passkeyFinish(assertion);
      await finish();
    } catch (e) {
      fail(e, "That passkey was not accepted.");
    } finally {
      setBusy(false);
    }
  };

  const submitCode = async (ev: FormEvent) => {
    ev.preventDefault();
    const value = code.trim();
    if (!value) return;
    setBusy(true);
    setError(null);
    try {
      // Six digits are an authenticator code; anything else is a recovery code.
      if (totpLogin && /^\d{6}$/.test(value.replace(/\s+/g, ""))) await api.totp(value.replace(/\s+/g, ""));
      else await api.recovery(value);
      await finish();
    } catch (e) {
      setCode("");
      fail(e, "That code did not work.");
    } finally {
      setBusy(false);
    }
  };

  const supported = passkeysSupported();
  return (
    <div className="login" data-testid="login">
      <main className="login__card" aria-labelledby="login-title">
        <Logo size={44} />
        <h1 id="login-title">Sign in to Baton</h1>
        <p className="muted" data-testid="login-intro">
          {accessMode ? "Cloudflare Access let you in. Baton asks for a second factor." : "Sign in with your passkey."}
        </p>

        {locked && (
          <p className="error-note" role="alert" data-testid="login-locked">
            {accessMode
              ? `Too many failed attempts. Sign-in is locked for ${Math.max(1, Math.ceil((lockedUntil - now) / 60_000))} min. Try again then.`
              : `Too many wrong codes. Codes are refused for ${Math.max(1, Math.ceil((lockedUntil - now) / 60_000))} min; your passkey still works.`}
          </p>
        )}

        {/* without Cloudflare Access the lockout covers codes only: a passkey cannot be guessed (T-54) */}
        <button className="btn btn--primary login__passkey" disabled={busy || (locked && accessMode) || !supported} onClick={() => void passkey()}>
          Sign in with passkey
        </button>
        {!supported && <p className="muted login__hint">This browser has no passkey support. Use a code instead.</p>}

        {!codeMode ? (
          <button className="btn btn--ghost" onClick={() => setCodeMode(true)} aria-expanded="false">
            Use a code
          </button>
        ) : (
          <form className="login__code" onSubmit={(e) => void submitCode(e)}>
            <label htmlFor="login-code">{totpLogin ? "Authenticator code or recovery code" : "Recovery code"}</label>
            <input
              id="login-code"
              className="field"
              value={code}
              onChange={(e) => setCode(e.target.value)}
              autoComplete="one-time-code"
              autoCapitalize="off"
              spellCheck={false}
              autoFocus
              disabled={busy || locked}
              placeholder={totpLogin ? "123456 or abcd-efgh-ijkl" : "abcd-efgh-ijkl"}
            />
            <button className="btn btn--primary" type="submit" disabled={busy || locked || code.trim() === ""}>
              Sign in
            </button>
          </form>
        )}

        {error && (
          <p className="error-note" role="alert">
            {error}
          </p>
        )}
      </main>
    </div>
  );
}
