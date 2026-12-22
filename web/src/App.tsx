import { useEffect, useRef, useState } from "react";
import { api, subscribeEvents, type ActivityEvent, type ConnectionState } from "./api";
import { Activity } from "./components/Activity";
import { ErrorBoundary } from "./components/ErrorBoundary";
import { Icon, Logo, type IconName } from "./components/Icon";
import { LinkStatus } from "./components/Links";
import { NeedsYou } from "./components/NeedsYou";
import { Pulse } from "./components/Pulse";
import { QuickCapture } from "./components/QuickCapture";
import { href, invalidate, publishLive, useQuery, useRoute, type Route } from "./lib";
import { Agents } from "./views/Agents";
import { Ask } from "./views/Ask";
import { Board } from "./views/Board";
import { Brain } from "./views/Brain";
import { Costs } from "./views/Costs";
import { KnowledgeMap } from "./views/KnowledgeMap";
import { Models } from "./views/Models";
import { Network } from "./views/Network";
import { Projects } from "./views/Projects";
import { Routines } from "./views/Routines";
import { Autopilot } from "./views/Autopilot";
import { Settings } from "./views/Settings";
import { Setup } from "./views/Setup";
import { Timeline } from "./views/Timeline";

const SETUP_NAV: { route: Route; label: string; icon: IconName } = { route: "setup", label: "Setup", icon: "check" };
const ASK_NAV: { route: Route; label: string; icon: IconName } = { route: "ask", label: "Ask", icon: "ask" };
const NAV: { route: Route; label: string; icon: IconName }[] = [
  { route: "network", label: "Network", icon: "network" },
  { route: "projects", label: "Projects", icon: "projects" },
  { route: "agents", label: "Agents", icon: "agents" },
  { route: "board", label: "Board", icon: "board" },
  { route: "timeline", label: "Timeline", icon: "timeline" },
  { route: "costs", label: "Costs", icon: "costs" },
  { route: "brain", label: "Brain", icon: "brain" },
  { route: "map", label: "Map", icon: "map" },
  { route: "models", label: "Models", icon: "models" },
  { route: "routines", label: "Routines", icon: "clock" },
  { route: "autopilot", label: "Autopilot", icon: "spark" },
  { route: "settings", label: "Settings", icon: "settings" },
];
const TABS: Route[] = ["network", "agents", "board", "timeline"];
/** rail separator before this index (views above, analysis and settings below) */
const RAIL_SEP = 5;

const ASIDE_KEY = "baton.aside.collapsed";

/** The right aside can be folded away on desktop and tablet; the choice is kept per browser. */
function useAsideCollapsed() {
  const [collapsed, setCollapsed] = useState(() => {
    try {
      return localStorage.getItem(ASIDE_KEY) === "1";
    } catch {
      return false;
    }
  });
  const toggle = () => {
    const next = !collapsed;
    setCollapsed(next);
    try {
      localStorage.setItem(ASIDE_KEY, next ? "1" : "0");
    } catch {
      // storage blocked: the choice just lasts for this page view
    }
  };
  return { collapsed, toggle };
}

function useLive() {
  const [state, setState] = useState<ConnectionState>("connecting");
  const [live, setLive] = useState<ActivityEvent[]>([]);
  useEffect(
    () =>
      subscribeEvents(
        (e) => {
          setLive((l) => [e, ...l.filter((x) => x.id !== e.id)].slice(0, 50));
          publishLive(e);
          invalidate();
        },
        setState,
      ),
    [],
  );
  return { state, live };
}

export function App() {
  const { route, params } = useRoute();
  const { state, live } = useLive();
  const { collapsed, toggle } = useAsideCollapsed();
  const hideBtn = useRef<HTMLButtonElement>(null);
  const showBtn = useRef<HTMLButtonElement>(null);
  const moveFocus = useRef(false);
  const [waiting, setWaiting] = useState(0);
  const overview = useQuery(() => api.overview(), []);
  const needs = useQuery(() => api.needsYou(), []);
  const activity = useQuery(() => api.activity(50), []);
  const projects = useQuery(() => api.knowledge(), []);
  // An older server has no /api/setup: no entry then.
  const setup = useQuery(() => api.setup().catch(() => null), []);
  // A satellite has no routines (the server runs them): the route answers 404 and the entry goes away.
  const routines = useQuery(() => api.routines().catch(() => null), []);
  const setupLeft = setup.data && !setup.data.complete ? setup.data.total - setup.data.done : 0;
  // Until setup is complete it leads the rail; afterwards it sits at the end.
  // Ask exists on the server role only (the local Baton answers 404): it leads the rail and the phone bar.
  // Asked until it answers, so one failed request does not hide the chat until a reload.
  const [hasAsk, setHasAsk] = useState(false);
  useEffect(() => {
    let alive = true;
    let timer: number | undefined;
    const check = () => {
      api
        .ask()
        .then((t) => alive && setHasAsk(t !== null))
        .catch(() => {
          if (alive) timer = window.setTimeout(check, 5_000);
        });
    };
    check();
    return () => {
      alive = false;
      window.clearTimeout(timer);
    };
  }, []);
  const base = routines.data ? NAV : NAV.filter((n) => n.route !== "routines");
  const main = setup.data ? (setupLeft > 0 ? [SETUP_NAV, ...base] : [...base, SETUP_NAV]) : base;
  const nav = hasAsk ? [ASK_NAV, ...main] : main;
  const sep = (setupLeft > 0 ? RAIL_SEP + 1 : RAIL_SEP) + (hasAsk ? 1 : 0);

  const label = nav.find((n) => n.route === route)?.label ?? (route === "ask" ? "Ask" : "");
  useEffect(() => {
    document.title = `${label} · Baton`;
  }, [label]);

  // On a phone the bar scrolls sideways: keep the current view's entry in sight.
  const rail = useRef<HTMLElement>(null);
  useEffect(() => {
    rail.current?.querySelector('[aria-current="page"]')?.scrollIntoView({ block: "nearest", inline: "center" });
  }, [route, nav.length]);

  // The button that was pressed disappears; keep keyboard focus on its counterpart.
  useEffect(() => {
    if (!moveFocus.current) return;
    moveFocus.current = false;
    (collapsed ? showBtn : hideBtn).current?.focus();
  }, [collapsed]);
  const onToggle = () => {
    moveFocus.current = true;
    toggle();
  };

  const fetched = activity.data?.events ?? [];
  const seen = new Set<number>();
  const events = [...live, ...fetched]
    .filter((e) => (seen.has(e.id) ? false : (seen.add(e.id), true)))
    .sort((a, b) => b.ts.localeCompare(a.ts));
  const fresh = new Set(live.slice(0, 3).map((e) => e.id));

  return (
    <div className="app" data-aside={collapsed ? "collapsed" : "open"}>
      <a
        className="skip"
        href="#main"
        onClick={(e) => {
          e.preventDefault();
          document.getElementById("main")?.focus();
        }}
      >
        Skip to content
      </a>
      <nav ref={rail} className="rail" aria-label="Sections">
        <a className="rail__logo" href={href("network")} aria-label="Baton home">
          <Logo size={32} />
        </a>
        {nav.map((n, i) => (
          <span key={n.route} style={{ display: "contents" }}>
            {i === sep && <span className="rail__sep" aria-hidden="true" />}
            <a
              className="rail__link"
              href={href(n.route)}
              aria-current={route === n.route ? "page" : undefined}
              aria-label={n.route === "setup" && setupLeft > 0 ? `Setup, ${setupLeft} steps left` : n.label}
              data-testid={n.route === "setup" ? "nav-setup" : undefined}
            >
              <Icon name={n.icon} size={20} />
              {n.route === "setup" && setupLeft > 0 && (
                <span className="rail__badge" aria-hidden="true">
                  {setupLeft}
                </span>
              )}
              <span className="rail__label" aria-hidden="true">
                {n.label}
              </span>
            </a>
          </span>
        ))}
      </nav>

      <div className="main">
        <header className="topbar">
          <div className="crumbs">
            <span>Baton</span>
            <span aria-hidden="true">/</span>
            <b>{label}</b>
          </div>
          <nav className="tabs" aria-label="Views">
            {(hasAsk ? [ASK_NAV.route, ...TABS] : TABS).map((t) => (
              <a key={t} href={href(t)} aria-current={route === t ? "page" : undefined}>
                {nav.find((n) => n.route === t)?.label}
              </a>
            ))}
          </nav>
          {setupLeft > 0 && route !== "setup" && (
            <a className="setup-chip" href={href("setup")} data-testid="setup-chip">
              Finish setup · {setupLeft} left
            </a>
          )}
          <LinkStatus />
          <div className="conn" data-state={state} role="status" title={state === "live" ? "Live updates connected" : state === "connecting" ? "Connecting" : "Offline, retrying"}>
            <span className="conn__dot" aria-hidden="true" />
            {state === "live" ? "Connected" : state === "connecting" ? "Connecting" : "Offline, retrying"}
          </div>
        </header>
        <main id="main" tabIndex={-1} className="main__view">
          <ErrorBoundary key={route}>
            {route === "ask" && <Ask />}
            {route === "network" && <Network />}
            {route === "projects" && <Projects />}
            {route === "agents" && <Agents />}
            {route === "board" && <Board params={params} />}
            {route === "timeline" && <Timeline />}
            {route === "costs" && <Costs />}
            {route === "brain" && <Brain />}
            {route === "map" && <KnowledgeMap />}
            {route === "models" && <Models />}
            {route === "routines" && <Routines />}
            {route === "autopilot" && <Autopilot />}
            {route === "settings" && <Settings params={params} />}
            {route === "setup" && <Setup />}
          </ErrorBoundary>
        </main>
        {/* The chat has its own message box: a second box under it that files a task as typed is a trap. */}
        {route !== "ask" && <QuickCapture projects={projects.data?.projects ?? []} recent={overview.data?.projects[0]?.id} />}
      </div>

      <aside id="aside" className="aside" aria-label="Pulse, decisions and activity" data-collapsed={collapsed}>
        <button
          ref={showBtn}
          type="button"
          className="aside__strip"
          aria-expanded={!collapsed}
          aria-controls="aside-body"
          aria-label={waiting > 0 ? `Show side panel, ${waiting} need you` : "Show side panel"}
          title="Show side panel"
          onClick={onToggle}
        >
          <span className="aside__chev" aria-hidden="true">
            <Icon name="chevron" size={16} />
          </span>
          {waiting > 0 && (
            <span className="count" data-testid="aside-badge" aria-hidden="true">
              {waiting}
            </span>
          )}
          <span className="aside__label" aria-hidden="true">
            Needs you
          </span>
        </button>
        <div id="aside-body" className="aside__body">
          <Pulse
            p={overview.data?.pulse}
            action={
              <button
                ref={hideBtn}
                type="button"
                className="aside__toggle"
                aria-expanded={!collapsed}
                aria-controls="aside-body"
                onClick={onToggle}
              >
                <Icon name="chevron" size={16} />
                Hide panel
              </button>
            }
          />
          <NeedsYou q={needs} onTotal={setWaiting} />
          <Activity events={events} fresh={fresh} state={state} loading={activity.loading} />
        </div>
      </aside>
    </div>
  );
}
