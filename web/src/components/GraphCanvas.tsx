import { useEffect, useImperativeHandle, useRef, type Ref } from "react";
import { centerOn, clampZoom, fitView, Layout, zoomAt, type Point, type View } from "../graphLayout";
import { useElementSize } from "../lib";

/** What the canvas draws: a node is a note, an edge is [from, to] into `nodes`. */
export interface CanvasNode {
  path: string;
  label: string;
  folder: string;
  /** links in plus links out */
  degree: number;
  /** a project's brain note: drawn larger and always labelled */
  project: boolean;
}

export interface GraphHandle {
  zoomBy: (factor: number) => void;
  fit: () => void;
  /** centre the node at index (zooming in when the map is zoomed far out) */
  focusNode: (index: number) => void;
  panBy: (dx: number, dy: number) => void;
}

interface Props {
  nodes: CanvasNode[];
  edges: [number, number][];
  colorOf: (folder: string) => string;
  /** index or -1 */
  selected: number;
  /** nodes the search found; `current` is the one the search centred */
  matches: ReadonlySet<number>;
  current: number;
  onSelect: (index: number) => void;
  label: string;
  ref?: Ref<GraphHandle>;
}

const DPR_MAX = 2;
const CLICK_SLOP = 5;
const TWEEN_MS = 380;
const REDUCED = "(prefers-reduced-motion: reduce)";

export const nodeRadius = (n: CanvasNode): number => (n.project ? 10 : 3.2 + Math.min(6, Math.sqrt(n.degree) * 1.1));

interface Tween {
  from: View;
  to: View;
  start: number;
  /** a node the view is easing to: the target follows it (and the canvas size) until the end */
  follow?: { node: number; k: number };
}

/** Everything the draw loop reads. It lives in a ref: React never re-renders for a frame. */
interface MapState {
  layout: Layout | null;
  view: View;
  hover: number;
  selected: number;
  matches: ReadonlySet<number>;
  current: number;
  nodes: CanvasNode[];
  adj: number[][];
  edges: [number, number][];
  colorOf: (folder: string) => string;
  w: number;
  h: number;
  dpr: number;
  raf: number;
  dirty: boolean;
  tween: Tween | null;
  /** the user moved the view: stop fitting it to the layout */
  userMoved: boolean;
  /** last known place of every note, to continue from when the node set changes */
  positions: Map<string, Point>;
  onSelect: (index: number) => void;
  /** the node last centred, whose canvas position is published for tests */
  focus: number;
}

/**
 * The map: a force layout drawn on a canvas, with drag, wheel zoom, pinch and pan. It animates
 * only while something moves (the layout is warming up, a node is dragged, the view is easing to
 * a node) and then stops; with prefers-reduced-motion the layout is settled at once and the view
 * jumps. Facts for tests and assistive tech are on the canvas element as data attributes.
 */
export function GraphCanvas({ nodes, edges, colorOf, selected, matches, current, onSelect, label, ref }: Props) {
  const [boxRef, size] = useElementSize<HTMLDivElement>();
  const canvasRef = useRef<HTMLCanvasElement>(null);

  const s = useRef<MapState>({
    layout: null,
    view: { k: 1, tx: 0, ty: 0 },
    hover: -1,
    selected: -1,
    matches: new Set<number>(),
    current: -1,
    nodes: [],
    adj: [],
    edges: [],
    colorOf,
    w: 0,
    h: 0,
    dpr: 1,
    raf: 0,
    dirty: true,
    tween: null,
    userMoved: false,
    positions: new Map(),
    onSelect,
    focus: -1,
  });
  useEffect(() => {
    Object.assign(s.current, { colorOf, onSelect });
  });

  const reduced = () => typeof window.matchMedia === "function" && window.matchMedia(REDUCED).matches;

  /** Schedule a frame; the loop runs while the layout is hot or a tween is running. */
  const wake = () => {
    const st = s.current;
    st.dirty = true;
    if (st.raf === 0) st.raf = requestAnimationFrame(frame);
  };

  function frame(now: number) {
    const st = s.current;
    st.raf = 0;
    const canvas = canvasRef.current;
    if (!canvas) return;
    const layout = st.layout;
    let moving = false;
    if (layout && !layout.settled) {
      layout.run(2);
      moving = !layout.settled;
      st.dirty = true;
      // while the layout warms up the view follows it, until the user takes over
      if (!st.userMoved && st.w > 0) st.view = fitView(layout.bounds(), st.w, st.h);
    }
    if (st.tween) {
      const f = st.tween.follow;
      if (f && layout && f.node < layout.n) st.tween.to = centerOn(layout.x[f.node]!, layout.y[f.node]!, f.k, st.w, st.h);
      const t = Math.min(1, (now - st.tween.start) / TWEEN_MS);
      const e = 1 - Math.pow(1 - t, 3);
      const { from, to } = st.tween;
      st.view = { k: from.k + (to.k - from.k) * e, tx: from.tx + (to.tx - from.tx) * e, ty: from.ty + (to.ty - from.ty) * e };
      st.dirty = true;
      if (t >= 1) st.tween = null;
      else moving = true;
    }
    if (st.dirty) {
      draw(canvas, st);
      st.dirty = false;
    }
    canvas.dataset.settled = String(!moving && !(layout && !layout.settled));
    if (moving) st.raf = requestAnimationFrame(frame);
  }

  // New nodes or edges: a new layout, continuing from where the same notes were.
  useEffect(() => {
    const st = s.current;
    if (st.layout) for (let i = 0; i < st.nodes.length; i++) st.positions.set(st.nodes[i]!.path, { x: st.layout.x[i]!, y: st.layout.y[i]! });
    const adj: number[][] = nodes.map(() => []);
    for (const [a, b] of edges) {
      adj[a]?.push(b);
      adj[b]?.push(a);
    }
    const layout = new Layout(nodes.length, edges, {
      folders: nodes.map((n) => n.folder),
      radii: nodes.map(nodeRadius),
      seed: nodes.map((n) => st.positions.get(n.path)),
    });
    Object.assign(st, { layout, nodes, edges, adj, hover: -1, tween: null });
    layout.run(reduced() ? 600 : 40);
    if (st.w > 0 && !st.userMoved) st.view = fitView(layout.bounds(), st.w, st.h);
    wake();
    // wake and frame only touch the ref
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nodes, edges]);

  useEffect(() => {
    const st = s.current;
    st.selected = selected;
    st.matches = matches;
    st.current = current;
    wake();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selected, matches, current]);

  // Canvas size follows its box.
  useEffect(() => {
    const st = s.current;
    const canvas = canvasRef.current;
    if (!canvas || size.w === 0 || size.h === 0) return;
    const dpr = Math.min(DPR_MAX, window.devicePixelRatio || 1);
    canvas.width = Math.round(size.w * dpr);
    canvas.height = Math.round(size.h * dpr);
    // keep the middle of the view where it was
    if (st.w > 0) {
      const dx = (size.w - st.w) / 2;
      const dy = (size.h - st.h) / 2;
      const shift = (v: View): View => ({ ...v, tx: v.tx + dx, ty: v.ty + dy });
      st.view = shift(st.view);
      if (st.tween) st.tween = { ...st.tween, from: shift(st.tween.from), to: shift(st.tween.to) };
    }
    st.w = size.w;
    st.h = size.h;
    st.dpr = dpr;
    if (st.layout && !st.userMoved) st.view = fitView(st.layout.bounds(), size.w, size.h);
    wake();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [size.w, size.h]);

  useEffect(
    () => () => {
      cancelAnimationFrame(s.current.raf);
      s.current.raf = 0;
    },
    [],
  );

  /** Where the view is heading: successive zoom or pan steps add up while one is still easing. */
  const base = (st: MapState): View => st.tween?.to ?? st.view;

  const moveTo = (to: View, follow?: Tween["follow"]) => {
    const st = s.current;
    st.userMoved = true;
    if (reduced()) {
      st.view = to;
      st.tween = null;
    } else {
      st.tween = { from: st.view, to, start: performance.now(), follow };
    }
    wake();
  };

  useImperativeHandle(ref, () => ({
    zoomBy: (factor) => {
      const st = s.current;
      moveTo(zoomAt(base(st), factor, st.w / 2, st.h / 2));
    },
    fit: () => {
      const st = s.current;
      if (!st.layout) return;
      moveTo(fitView(st.layout.bounds(), st.w, st.h));
      st.userMoved = false; // the view follows the layout again
    },
    focusNode: (i) => {
      const st = s.current;
      if (!st.layout || i < 0 || i >= st.layout.n) return;
      st.focus = i;
      const k = clampZoom(Math.max(base(st).k, 1.4));
      moveTo(centerOn(st.layout.x[i]!, st.layout.y[i]!, k, st.w, st.h), { node: i, k });
    },
    panBy: (dx, dy) => {
      const st = s.current;
      st.userMoved = true;
      st.view = { ...st.view, tx: st.view.tx + dx, ty: st.view.ty + dy };
      wake();
    },
  }));

  // Pointer, wheel and keyboard. Native listeners: React's wheel handler is passive.
  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    const st = s.current;
    const pointers = new Map<number, Point>();
    let drag: { node: number; startX: number; startY: number; moved: boolean; pan: Point } | null = null;
    let pinch: { dist: number; mid: Point } | null = null;

    const local = (e: PointerEvent | WheelEvent): Point => {
      const r = canvas.getBoundingClientRect();
      return { x: e.clientX - r.left, y: e.clientY - r.top };
    };
    const hit = (p: Point): number => {
      const { layout, view } = st;
      if (!layout) return -1;
      let best = -1;
      let bestD = Infinity;
      for (let i = 0; i < layout.n; i++) {
        const dx = layout.x[i]! * view.k + view.tx - p.x;
        const dy = layout.y[i]! * view.k + view.ty - p.y;
        const d = Math.hypot(dx, dy);
        const reach = Math.max(nodeRadius(st.nodes[i]!) * view.k + 3, 11);
        if (d <= reach && d < bestD) {
          best = i;
          bestD = d;
        }
      }
      return best;
    };
    const world = (p: Point): Point => ({ x: (p.x - st.view.tx) / st.view.k, y: (p.y - st.view.ty) / st.view.k });
    const pair = (): [Point, Point] => {
      const [a, b] = [...pointers.values()];
      return [a!, b!];
    };

    const down = (e: PointerEvent) => {
      canvas.setPointerCapture(e.pointerId);
      const p = local(e);
      pointers.set(e.pointerId, p);
      st.tween = null;
      if (pointers.size === 2) {
        const [a, b] = pair();
        pinch = { dist: Math.hypot(a.x - b.x, a.y - b.y) || 1, mid: { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 } };
        if (drag && st.layout) st.layout.pinned = -1;
        drag = null;
        return;
      }
      drag = { node: hit(p), startX: p.x, startY: p.y, moved: false, pan: p };
      if (drag.node >= 0 && st.layout) st.layout.pinned = drag.node;
    };
    const move = (e: PointerEvent) => {
      const p = local(e);
      if (!pointers.has(e.pointerId)) {
        if (e.pointerType === "mouse") {
          const h = hit(p);
          if (h !== st.hover) {
            st.hover = h;
            canvas.style.cursor = h >= 0 ? "pointer" : "grab";
            wake();
          }
        }
        return;
      }
      pointers.set(e.pointerId, p);
      if (pinch && pointers.size === 2) {
        const [a, b] = pair();
        const dist = Math.hypot(a.x - b.x, a.y - b.y) || 1;
        const mid = { x: (a.x + b.x) / 2, y: (a.y + b.y) / 2 };
        let v = zoomAt(st.view, dist / pinch.dist, mid.x, mid.y);
        v = { ...v, tx: v.tx + (mid.x - pinch.mid.x), ty: v.ty + (mid.y - pinch.mid.y) };
        st.view = v;
        st.userMoved = true;
        pinch = { dist, mid };
        wake();
        return;
      }
      if (!drag) return;
      if (!drag.moved && Math.hypot(p.x - drag.startX, p.y - drag.startY) < CLICK_SLOP) return;
      drag.moved = true;
      if (drag.node >= 0 && st.layout) {
        const w = world(p);
        st.layout.x[drag.node] = w.x;
        st.layout.y[drag.node] = w.y;
        st.layout.reheat(0.3);
      } else {
        st.view = { ...st.view, tx: st.view.tx + (p.x - drag.pan.x), ty: st.view.ty + (p.y - drag.pan.y) };
        st.userMoved = true;
      }
      drag.pan = p;
      wake();
    };
    const up = (e: PointerEvent) => {
      const p = local(e);
      pointers.delete(e.pointerId);
      if (pointers.size < 2) pinch = null;
      if (st.layout) st.layout.pinned = -1;
      const d = drag;
      if (pointers.size === 0) drag = null;
      if (d && !d.moved && e.type === "pointerup") st.onSelect(hit(p) >= 0 ? hit(p) : -1);
      if (d?.moved) wake();
    };
    const cancel = (e: PointerEvent) => {
      pointers.delete(e.pointerId);
      pinch = null;
      drag = null;
      if (st.layout) st.layout.pinned = -1;
    };
    const leave = () => {
      if (st.hover !== -1) {
        st.hover = -1;
        wake();
      }
    };
    const wheel = (e: WheelEvent) => {
      e.preventDefault();
      const p = local(e);
      const unit = e.deltaMode === 1 ? 16 : e.deltaMode === 2 ? 400 : 1;
      st.tween = null;
      st.view = zoomAt(st.view, Math.exp((-e.deltaY * unit) / 500), p.x, p.y);
      st.userMoved = true;
      wake();
    };
    const key = (e: KeyboardEvent) => {
      const step = 60;
      const act: Record<string, () => void> = {
        "+": () => moveTo(zoomAt(base(st), 1.3, st.w / 2, st.h / 2)),
        "=": () => moveTo(zoomAt(base(st), 1.3, st.w / 2, st.h / 2)),
        "-": () => moveTo(zoomAt(base(st), 1 / 1.3, st.w / 2, st.h / 2)),
        ArrowLeft: () => moveTo({ ...base(st), tx: base(st).tx + step }),
        ArrowRight: () => moveTo({ ...base(st), tx: base(st).tx - step }),
        ArrowUp: () => moveTo({ ...base(st), ty: base(st).ty + step }),
        ArrowDown: () => moveTo({ ...base(st), ty: base(st).ty - step }),
      };
      const fn = act[e.key];
      if (fn) {
        e.preventDefault();
        fn();
      }
    };
    canvas.addEventListener("pointerdown", down);
    canvas.addEventListener("pointermove", move);
    canvas.addEventListener("pointerup", up);
    canvas.addEventListener("pointercancel", cancel);
    canvas.addEventListener("pointerleave", leave);
    canvas.addEventListener("wheel", wheel, { passive: false });
    canvas.addEventListener("keydown", key);
    return () => {
      canvas.removeEventListener("pointerdown", down);
      canvas.removeEventListener("pointermove", move);
      canvas.removeEventListener("pointerup", up);
      canvas.removeEventListener("pointercancel", cancel);
      canvas.removeEventListener("pointerleave", leave);
      canvas.removeEventListener("wheel", wheel);
      canvas.removeEventListener("keydown", key);
    };
    // handlers read the ref and call moveTo/wake, which only read the ref
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  return (
    <div className="kmap__canvas" ref={boxRef}>
      <canvas
        ref={canvasRef}
        tabIndex={0}
        role="application"
        aria-label={label}
        data-testid="map-canvas"
        data-nodes={nodes.length}
        data-edges={edges.length}
        style={{ cursor: "grab" }}
      />
    </div>
  );
}

function draw(canvas: HTMLCanvasElement, st: MapState) {
  const ctx = canvas.getContext("2d");
  const { layout, view, nodes, adj, edges, w, h, dpr } = st;
  if (!ctx || !layout) return;
  ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
  ctx.clearRect(0, 0, w, h);

  const active = st.hover >= 0 ? st.hover : st.selected;
  const near = new Set<number>(active >= 0 ? [active, ...(adj[active] ?? [])] : []);
  const dim = active >= 0;
  const sx = (i: number) => layout.x[i]! * view.k + view.tx;
  const sy = (i: number) => layout.y[i]! * view.k + view.ty;

  // edges
  ctx.lineWidth = 1;
  ctx.strokeStyle = dim ? "rgba(170,160,210,0.08)" : "rgba(170,160,210,0.2)";
  ctx.beginPath();
  for (const [a, b] of edges) {
    if (dim && (a === active || b === active)) continue;
    ctx.moveTo(sx(a), sy(a));
    ctx.lineTo(sx(b), sy(b));
  }
  ctx.stroke();
  if (dim) {
    ctx.lineWidth = 1.6;
    ctx.strokeStyle = "rgba(183,166,255,0.85)";
    ctx.beginPath();
    for (const [a, b] of edges) {
      if (a === active || b === active) {
        ctx.moveTo(sx(a), sy(a));
        ctx.lineTo(sx(b), sy(b));
      }
    }
    ctx.stroke();
  }

  // nodes
  const zoomR = Math.pow(view.k, 0.5);
  for (let i = 0; i < layout.n; i++) {
    const n = nodes[i]!;
    const x = sx(i);
    const y = sy(i);
    if (x < -20 || y < -20 || x > w + 20 || y > h + 20) continue;
    const r = nodeRadius(n) * zoomR;
    ctx.globalAlpha = dim && !near.has(i) ? 0.22 : 1;
    ctx.fillStyle = st.colorOf(n.folder);
    ctx.beginPath();
    ctx.arc(x, y, r, 0, Math.PI * 2);
    ctx.fill();
    if (n.project) {
      ctx.lineWidth = 2;
      ctx.strokeStyle = "#b7a6ff";
      ctx.stroke();
    }
    ctx.globalAlpha = 1;
    if (st.matches.has(i)) {
      ctx.lineWidth = i === st.current ? 3 : 2;
      ctx.strokeStyle = i === st.current ? "#ffb547" : "rgba(255,181,71,0.7)";
      ctx.beginPath();
      ctx.arc(x, y, r + 4, 0, Math.PI * 2);
      ctx.stroke();
    }
    if (i === st.selected) {
      ctx.lineWidth = 2;
      ctx.strokeStyle = "#ffffff";
      ctx.beginPath();
      ctx.arc(x, y, r + 3, 0, Math.PI * 2);
      ctx.stroke();
    }
  }

  // labels: projects, the active node and its neighbours, search matches, and everything when zoomed in
  ctx.font = '600 11.5px Inter Variable, Inter, system-ui, sans-serif';
  ctx.textBaseline = "middle";
  ctx.lineJoin = "round";
  let drawn = 0;
  const label = (i: number, strong: boolean) => {
    const n = nodes[i]!;
    const x = sx(i);
    const y = sy(i);
    if (x < -40 || y < -20 || x > w + 40 || y > h + 20 || drawn > 220) return;
    drawn++;
    const dx = nodeRadius(n) * zoomR + 6;
    ctx.lineWidth = 3;
    ctx.strokeStyle = "rgba(13,11,20,0.9)";
    ctx.strokeText(n.label, x + dx, y);
    ctx.fillStyle = strong ? "#ffffff" : "#c4bfd6";
    ctx.fillText(n.label, x + dx, y);
  };
  for (let i = 0; i < layout.n; i++) {
    const n = nodes[i]!;
    if (n.project || st.matches.has(i) || i === active || (dim && near.has(i)) || (view.k > 2 && n.degree >= 3) || view.k > 3.2) {
      label(i, n.project || i === active || i === st.current);
    }
  }

  // facts for tests and tools: where the focused node is on the canvas
  const f = st.focus >= 0 && st.focus < layout.n ? st.focus : -1;
  if (f >= 0) {
    canvas.dataset.focusPath = nodes[f]!.path;
    canvas.dataset.focusX = String(Math.round(sx(f)));
    canvas.dataset.focusY = String(Math.round(sy(f)));
  }
  canvas.dataset.zoom = view.k.toFixed(2);
}
