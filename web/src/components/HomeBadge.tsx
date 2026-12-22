import type { Home } from "../api";

const LABEL: Record<Home, string> = { local: "Local", server: "Server", mac: "Mac" };
const HINT: Record<Home, string> = {
  local: "Lives on this machine",
  server: "Home is the server; the Mac pulls from Forgejo",
  mac: "Home is the Mac; the server lists it read-only",
};

/**
 * Where a project lives. Renders nothing when the server sends no `home` (stage 2), and on cards
 * nothing for "local" either, so a local-role UI looks exactly as before.
 */
export function HomeBadge({ home, always = false }: { home: Home | undefined; always?: boolean }) {
  if (!home || (home === "local" && !always)) return null;
  return (
    <span className="badge hbadge" data-home={home} data-testid="home-badge" title={HINT[home]}>
      {LABEL[home]}
      <span className="sr-only"> home</span>
    </span>
  );
}
