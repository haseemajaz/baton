// Session phase of the UI. `open` = no login needed (local role, or the server has no auth);
// `login` = a server-role instance without a session; `in` = signed in.

import { useSyncExternalStore } from "react";
import { api, onUnauthorized, type AuthMe } from "./api";

export type AuthPhase = "loading" | "open" | "login" | "in";

interface Snapshot {
  phase: AuthPhase;
  me: AuthMe | null;
}

let snap: Snapshot = { phase: "loading", me: null };
const subs = new Set<() => void>();

function set(phase: AuthPhase, me: AuthMe | null): void {
  snap = { phase, me };
  for (const s of subs) s();
}

/** Look at /auth/me and pick the phase. A failing lookup falls back to `open`: the views show their own errors. */
export async function refreshAuth(): Promise<AuthPhase> {
  try {
    const m = await api.authMe();
    if (m === null) set("open", null);
    else if (m.user === null) set("login", m);
    else set("in", m);
  } catch {
    set("open", null);
  }
  return snap.phase;
}

/** Any 401 from /api/* and sign-out both end up here. */
export function forceLogin(): void {
  set("login", snap.me);
}

onUnauthorized(() => {
  if (snap.phase !== "login") forceLogin();
});

export function useAuth(): Snapshot {
  return useSyncExternalStore(
    (cb) => {
      subs.add(cb);
      return () => subs.delete(cb);
    },
    () => snap,
  );
}
