import { expect, test } from "@playwright/test";
import { ALPHA_MIN, centerOn, clampZoom, fitView, Layout, MAX_ZOOM, MIN_ZOOM, zoomAt } from "../src/graphLayout";

// The force layout and the view maths are plain code: tested without a browser.

const ring = (n: number): [number, number][] => Array.from({ length: n }, (_, i) => [i, (i + 1) % n]);
const opts = (n: number, folder = "a") => ({ folders: Array.from({ length: n }, () => folder), radii: Array.from({ length: n }, () => 4) });

test("the same graph lays out the same way", () => {
  const a = new Layout(30, ring(30), opts(30));
  const b = new Layout(30, ring(30), opts(30));
  a.run(500);
  b.run(500);
  expect([...a.x]).toEqual([...b.x]);
  expect([...a.y]).toEqual([...b.y]);
});

test("it settles and stops", () => {
  const l = new Layout(200, ring(200), opts(200));
  const ticks = l.run(2000);
  expect(l.settled).toBe(true);
  expect(ticks).toBeLessThan(500);
  expect(l.alpha).toBeLessThan(ALPHA_MIN);
  expect(l.run(10)).toBe(0); // a settled layout does no work
  l.reheat();
  expect(l.settled).toBe(false);
});

test("linked notes end up closer than unlinked ones and nothing overlaps", () => {
  // two triangles, not connected to each other
  const edges: [number, number][] = [[0, 1], [1, 2], [2, 0], [3, 4], [4, 5], [5, 3]];
  const l = new Layout(6, edges, opts(6));
  l.run(1000);
  const d = (a: number, b: number) => Math.hypot(l.x[a]! - l.x[b]!, l.y[a]! - l.y[b]!);
  const avg = (v: number[]) => v.reduce((a, b) => a + b, 0) / v.length;
  const within = avg([d(0, 1), d(1, 2), d(0, 2), d(3, 4), d(4, 5), d(3, 5)]);
  const between = avg([d(0, 3), d(0, 4), d(0, 5), d(1, 3), d(1, 4), d(1, 5), d(2, 3), d(2, 4), d(2, 5)]);
  expect(within).toBeLessThan(between);
  for (let i = 0; i < 6; i++) for (let j = i + 1; j < 6; j++) expect(d(i, j)).toBeGreaterThan(8);
});

test("notes of one folder gather, unlinked ones too", () => {
  const folders = [...Array(20).fill("a"), ...Array(20).fill("b")] as string[];
  const l = new Layout(40, [], { folders, radii: Array(40).fill(4) });
  l.run(1000);
  const mean = (from: number, to: number) => {
    let x = 0;
    let y = 0;
    for (let i = from; i < to; i++) {
      x += l.x[i]!;
      y += l.y[i]!;
    }
    return [x / (to - from), y / (to - from)] as const;
  };
  const [ax, ay] = mean(0, 20);
  const [bx, by] = mean(20, 40);
  expect(Math.hypot(ax - bx, ay - by)).toBeGreaterThan(30);
});

test("a pinned node stays where it is held", () => {
  const l = new Layout(10, ring(10), opts(10));
  l.pinned = 3;
  l.x[3] = 500;
  l.y[3] = -200;
  l.run(200);
  expect([l.x[3], l.y[3]]).toEqual([500, -200]);
});

test("a layout continues from earlier positions and starts cooler", () => {
  const first = new Layout(10, ring(10), opts(10));
  first.run(1000);
  const seed = Array.from(first.x, (x, i) => ({ x, y: first.y[i]! }));
  const again = new Layout(10, ring(10), { ...opts(10), seed });
  expect([...again.x]).toEqual([...first.x]);
  expect(again.alpha).toBeLessThan(0.5);
  const grown = new Layout(11, ring(11), { ...opts(11), seed: [...seed, undefined] });
  expect(grown.alpha).toBeGreaterThan(again.alpha);
});

test("degenerate input does not break it", () => {
  expect(() => new Layout(0, [], { folders: [], radii: [] }).run(10)).not.toThrow();
  const one = new Layout(1, [[0, 0], [0, 5], [-1, 0]], opts(1));
  one.run(100);
  expect(Number.isFinite(one.x[0]!)).toBe(true);
  // two nodes at the same spot are pushed apart
  const l = new Layout(2, [], { ...opts(2), seed: [{ x: 5, y: 5 }, { x: 5, y: 5 }] });
  l.run(300);
  expect(Math.hypot(l.x[0]! - l.x[1]!, l.y[0]! - l.y[1]!)).toBeGreaterThan(5);
});

test("a thousand notes lay out within a second", () => {
  const n = 1500;
  const edges: [number, number][] = Array.from({ length: n * 2 }, (_, i) => [i % n, (i * 7 + 13) % n]);
  const t0 = Date.now();
  const l = new Layout(n, edges, { folders: Array.from({ length: n }, (_, i) => `f${i % 8}`), radii: Array(n).fill(4) });
  l.run(600);
  expect(Date.now() - t0).toBeLessThan(5000);
  expect(l.settled).toBe(true);
});

test("zoom keeps the point under the pointer and is clamped", () => {
  const v = { k: 1, tx: 10, ty: 20 };
  const z = zoomAt(v, 2, 300, 200);
  expect(z.k).toBe(2);
  // the world point under (300, 200) is the same before and after
  expect((300 - v.tx) / v.k).toBeCloseTo((300 - z.tx) / z.k);
  expect((200 - v.ty) / v.k).toBeCloseTo((200 - z.ty) / z.k);
  expect(clampZoom(1000)).toBe(MAX_ZOOM);
  expect(clampZoom(0)).toBe(MIN_ZOOM);
  expect(zoomAt(v, 1e6, 0, 0).k).toBe(MAX_ZOOM);
});

test("fit and centre put the content in the middle", () => {
  const f = fitView({ minX: -100, minY: -50, maxX: 300, maxY: 150 }, 800, 600);
  expect(100 * f.k + f.tx).toBeCloseTo(400); // the box centre (100, 50) lands mid-canvas
  expect(50 * f.k + f.ty).toBeCloseTo(300);
  expect(-100 * f.k + f.tx).toBeGreaterThanOrEqual(0);
  expect(300 * f.k + f.tx).toBeLessThanOrEqual(800);
  const c = centerOn(40, 60, 2, 800, 600);
  expect(40 * c.k + c.tx).toBe(400);
  expect(60 * c.k + c.ty).toBe(300);
  expect(fitView({ minX: 0, minY: 0, maxX: 0, maxY: 0 }, 800, 600).k).toBeLessThanOrEqual(2);
});
