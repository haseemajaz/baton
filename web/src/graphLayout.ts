// Force layout for the knowledge map, written in-house (no dependency).
//
// Forces per tick, all scaled by alpha (the "heat", which decays to 0 so the simulation settles
// and the page can stop animating): repulsion between nearby nodes (uniform grid, so a tick is
// linear in the node count), springs along links, a weak pull of each folder's notes to its own
// anchor on a ring (so unlinked notes gather by folder instead of forming a cloud), and a weak
// pull to the centre. Initial positions are a deterministic spiral: the same graph always lays
// out the same way.

export interface LayoutOptions {
  /** top-level folder of each node (anchors) */
  folders: string[];
  /** radius of each node in world units (spacing) */
  radii: number[];
  /** previous positions to continue from, by node index; missing ones start on the spiral */
  seed?: (Point | undefined)[];
}

export interface Point {
  x: number;
  y: number;
}

const REPEL_RADIUS = 240;
const LINK_DISTANCE = 64;
const LINK_STRENGTH = 0.09;
const REPEL_STRENGTH = 16000;
const CENTER_STRENGTH = 0.006;
const FOLDER_STRENGTH = 0.02;
const DAMPING = 0.62;
const ALPHA_DECAY = 0.0228;
/** below this heat the layout counts as settled */
export const ALPHA_MIN = 0.004;
const MAX_STEP = 40;
const GOLDEN = Math.PI * (3 - Math.sqrt(5));

export class Layout {
  readonly n: number;
  readonly x: Float64Array;
  readonly y: Float64Array;
  private readonly vx: Float64Array;
  private readonly vy: Float64Array;
  private readonly radii: number[];
  private readonly edges: [number, number][];
  private readonly anchorX: Float64Array;
  private readonly anchorY: Float64Array;
  /** node index held in place by the pointer, or -1 */
  pinned = -1;
  alpha = 1;

  constructor(n: number, edges: [number, number][], opts: LayoutOptions) {
    this.n = n;
    this.edges = edges.filter(([a, b]) => a !== b && a >= 0 && b >= 0 && a < n && b < n);
    this.radii = opts.radii;
    this.x = new Float64Array(n);
    this.y = new Float64Array(n);
    this.vx = new Float64Array(n);
    this.vy = new Float64Array(n);
    this.anchorX = new Float64Array(n);
    this.anchorY = new Float64Array(n);

    // Folder anchors on a ring whose size follows the node count.
    const names = [...new Set(opts.folders)].sort();
    const ring = Math.max(60, Math.sqrt(n) * 34);
    const anchors = new Map(
      names.map((f, i) => {
        const a = (i / Math.max(1, names.length)) * Math.PI * 2;
        return [f, { x: names.length > 1 ? Math.cos(a) * ring : 0, y: names.length > 1 ? Math.sin(a) * ring : 0 }] as const;
      }),
    );
    let fresh = 0;
    for (let i = 0; i < n; i++) {
      const anchor = anchors.get(opts.folders[i] ?? "") ?? { x: 0, y: 0 };
      this.anchorX[i] = anchor.x;
      this.anchorY[i] = anchor.y;
      const s = opts.seed?.[i];
      if (s) {
        this.x[i] = s.x;
        this.y[i] = s.y;
      } else {
        const r = 14 * Math.sqrt(++fresh + 0.5);
        const t = fresh * GOLDEN;
        this.x[i] = anchor.x + Math.cos(t) * r;
        this.y[i] = anchor.y + Math.sin(t) * r;
      }
    }
    // A continued layout starts cool: it only has to make room for the new nodes.
    this.alpha = fresh === n ? 1 : fresh === 0 ? 0.25 : 0.6;
  }

  get settled(): boolean {
    return this.alpha < ALPHA_MIN;
  }

  /** Heat the layout up again (after a drag or a changed filter). */
  reheat(alpha = 0.35): void {
    this.alpha = Math.max(this.alpha, alpha);
  }

  /** One simulation step. */
  tick(): void {
    const { n, x, y, vx, vy, alpha } = this;
    if (n === 0) return;

    // repulsion between nodes within REPEL_RADIUS, through a grid of REPEL_RADIUS cells
    const cells = new Map<number, number[]>();
    const key = (cx: number, cy: number) => cx * 73856093 + cy * 19349663;
    for (let i = 0; i < n; i++) {
      const k = key(Math.floor(x[i]! / REPEL_RADIUS), Math.floor(y[i]! / REPEL_RADIUS));
      const c = cells.get(k);
      if (c) c.push(i);
      else cells.set(k, [i]);
    }
    for (let i = 0; i < n; i++) {
      const cx = Math.floor(x[i]! / REPEL_RADIUS);
      const cy = Math.floor(y[i]! / REPEL_RADIUS);
      for (let gx = cx - 1; gx <= cx + 1; gx++) {
        for (let gy = cy - 1; gy <= cy + 1; gy++) {
          const c = cells.get(key(gx, gy));
          if (!c) continue;
          for (const j of c) {
            if (j <= i) continue;
            let dx = x[j]! - x[i]!;
            let dy = y[j]! - y[i]!;
            let d2 = dx * dx + dy * dy;
            if (d2 >= REPEL_RADIUS * REPEL_RADIUS) continue;
            if (d2 < 0.01) {
              // exactly on top of each other: split deterministically
              dx = (i % 2 === 0 ? 1 : -1) * 0.1;
              dy = (j % 2 === 0 ? 1 : -1) * 0.1;
              d2 = dx * dx + dy * dy;
            }
            const d = Math.sqrt(d2);
            const min = (this.radii[i] ?? 4) + (this.radii[j] ?? 4) + 4;
            const f = ((REPEL_STRENGTH * alpha) / Math.max(d2, min * min)) * (d < min ? 2 : 1);
            const fx = (dx / d) * f;
            const fy = (dy / d) * f;
            vx[i]! -= fx;
            vy[i]! -= fy;
            vx[j]! += fx;
            vy[j]! += fy;
          }
        }
      }
    }

    // springs along links
    for (const [a, b] of this.edges) {
      const dx = x[b]! - x[a]!;
      const dy = y[b]! - y[a]!;
      const d = Math.hypot(dx, dy) || 0.01;
      const f = (d - LINK_DISTANCE) * LINK_STRENGTH * alpha * 6;
      const fx = (dx / d) * f;
      const fy = (dy / d) * f;
      vx[a]! += fx;
      vy[a]! += fy;
      vx[b]! -= fx;
      vy[b]! -= fy;
    }

    // folder anchors and the centre
    for (let i = 0; i < n; i++) {
      vx[i]! += (this.anchorX[i]! - x[i]!) * FOLDER_STRENGTH * alpha - x[i]! * CENTER_STRENGTH * alpha;
      vy[i]! += (this.anchorY[i]! - y[i]!) * FOLDER_STRENGTH * alpha - y[i]! * CENTER_STRENGTH * alpha;
    }

    for (let i = 0; i < n; i++) {
      if (i === this.pinned) {
        vx[i] = 0;
        vy[i] = 0;
        continue;
      }
      vx[i]! *= DAMPING;
      vy[i]! *= DAMPING;
      x[i]! += Math.max(-MAX_STEP, Math.min(MAX_STEP, vx[i]!));
      y[i]! += Math.max(-MAX_STEP, Math.min(MAX_STEP, vy[i]!));
    }
    this.alpha *= 1 - ALPHA_DECAY;
  }

  /** Run ticks until settled or max ticks; returns the ticks run. */
  run(max: number): number {
    let t = 0;
    while (t < max && !this.settled) {
      this.tick();
      t++;
    }
    return t;
  }

  /** Bounding box of the nodes. */
  bounds(): { minX: number; minY: number; maxX: number; maxY: number } {
    let minX = Infinity;
    let minY = Infinity;
    let maxX = -Infinity;
    let maxY = -Infinity;
    for (let i = 0; i < this.n; i++) {
      minX = Math.min(minX, this.x[i]!);
      maxX = Math.max(maxX, this.x[i]!);
      minY = Math.min(minY, this.y[i]!);
      maxY = Math.max(maxY, this.y[i]!);
    }
    return this.n === 0 ? { minX: 0, minY: 0, maxX: 0, maxY: 0 } : { minX, minY, maxX, maxY };
  }
}

export interface View {
  /** screen = world * k + (tx, ty) */
  k: number;
  tx: number;
  ty: number;
}

export const MIN_ZOOM = 0.15;
export const MAX_ZOOM = 6;

export const clampZoom = (k: number): number => Math.max(MIN_ZOOM, Math.min(MAX_ZOOM, k));

/** The view that fits the box into w x h with a margin. */
export function fitView(b: { minX: number; minY: number; maxX: number; maxY: number }, w: number, h: number, margin = 48): View {
  const bw = Math.max(1, b.maxX - b.minX);
  const bh = Math.max(1, b.maxY - b.minY);
  const k = clampZoom(Math.min((w - 2 * margin) / bw, (h - 2 * margin) / bh, 2));
  return { k, tx: w / 2 - ((b.minX + b.maxX) / 2) * k, ty: h / 2 - ((b.minY + b.maxY) / 2) * k };
}

/** Zoom by factor around the screen point (sx, sy): the world point under it stays under it. */
export function zoomAt(v: View, factor: number, sx: number, sy: number): View {
  const k = clampZoom(v.k * factor);
  const f = k / v.k;
  return { k, tx: sx - (sx - v.tx) * f, ty: sy - (sy - v.ty) * f };
}

/** The view with the world point (wx, wy) at the middle of w x h, at zoom k. */
export function centerOn(wx: number, wy: number, k: number, w: number, h: number): View {
  return { k, tx: w / 2 - wx * k, ty: h / 2 - wy * k };
}
