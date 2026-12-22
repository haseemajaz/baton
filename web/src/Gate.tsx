import { useEffect } from "react";
import { App } from "./App";
import { refreshAuth, useAuth } from "./auth";
import { Logo } from "./components/Icon";
import { Login } from "./views/Login";

/**
 * Decides between the login screen and the app. A local-role server has no /auth/me, so the
 * phase is `open` and nothing about login shows.
 */
export function Gate() {
  const { phase } = useAuth();
  useEffect(() => {
    void refreshAuth();
  }, []);
  if (phase === "loading") {
    return (
      <div className="login" aria-busy="true">
        <Logo size={44} />
      </div>
    );
  }
  if (phase === "login") return <Login />;
  return <App />;
}
