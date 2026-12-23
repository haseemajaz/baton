import { expect, test, type Page } from "@playwright/test";

// T-33: the knowledge map (#/map), in mock mode over a small fixed vault (src/mockGraph.ts).

const MAP = "/?mock=1#/map";

const canvas = (page: Page) => page.getByTestId("map-canvas");

/** The layout has stopped (the canvas only animates while something moves). */
async function settled(page: Page) {
  await expect(canvas(page)).toHaveAttribute("data-settled", "true", { timeout: 10_000 });
}

/** The focused node's position on the canvas, relative to the canvas box. */
async function focusPoint(page: Page) {
  const c = canvas(page);
  const [x, y] = await Promise.all([c.getAttribute("data-focus-x"), c.getAttribute("data-focus-y")]);
  return { x: Number(x), y: Number(y), path: await c.getAttribute("data-focus-path") };
}

test("the rail links to the map", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Knowledge" }).click();
  await page.getByRole("navigation", { name: "Knowledge" }).getByRole("link", { name: "Map" }).click();
  await expect(page).toHaveURL(/#\/map/);
  await expect(page.getByRole("heading", { name: "Knowledge map", level: 1 })).toBeVisible();
  await expect(page).toHaveTitle(/Map/);
});

test("renders the vault's notes and links on a canvas, with the folders as filters", async ({ page }) => {
  await page.goto(MAP);
  await expect(canvas(page)).toBeVisible();
  // 41 notes without the archive conversations
  await expect(canvas(page)).toHaveAttribute("data-nodes", "41");
  const links = Number(await canvas(page).getAttribute("data-edges"));
  expect(links).toBeGreaterThan(60);
  await expect(page.getByText(/41 notes and \d+ links/)).toBeVisible();
  await settled(page);
  // the canvas is really painted: a sample of pixels is not all one colour
  const painted = await canvas(page).evaluate((c: HTMLCanvasElement) => {
    const d = c.getContext("2d")!.getImageData(0, 0, c.width, c.height).data;
    const seen = new Set<number>();
    for (let i = 0; i < d.length; i += 4 * 97) seen.add((d[i]! << 16) | (d[i + 1]! << 8) | d[i + 2]!);
    return seen.size;
  });
  expect(painted).toBeGreaterThan(5);
  const folders = page.getByTestId("map-folder");
  await expect(folders).toHaveCount(8); // root + 01,02,04,05,06,07,08
  await expect(page.getByTestId("map-folder").filter({ hasText: "02_Projects" })).toContainText("12");
  // the archive is only there on request
  await expect(page.getByTestId("map-folder").filter({ hasText: "09_Archive" })).toHaveCount(0);
  await page.getByLabel("Archive conversations").check();
  await expect(canvas(page)).toHaveAttribute("data-nodes", "45");
  await expect(page.getByTestId("map-folder").filter({ hasText: "09_Archive" })).toHaveCount(1);
});

test("the layout settles and the page stops animating", async ({ page }) => {
  await page.goto(MAP);
  await settled(page);
  const a = await canvas(page).evaluate((c: HTMLCanvasElement) => c.toDataURL().length);
  await page.waitForTimeout(400);
  const b = await canvas(page).evaluate((c: HTMLCanvasElement) => c.toDataURL().length);
  expect(b).toBe(a);
});

test("search centres the best match and highlights it", async ({ page }) => {
  await page.goto(MAP);
  await settled(page);
  await page.getByLabel("Search notes").fill("firmware");
  await expect(page.getByTestId("map-search-status")).toContainText("1 match");
  await expect.poll(async () => (await focusPoint(page)).path).toBe("02_Projects/Website/Firmware baseline.md");
  const box = (await canvas(page).boundingBox())!;
  await expect
    .poll(async () => {
      const p = await focusPoint(page);
      return Math.hypot(p.x - box.width / 2, p.y - box.height / 2);
    }, { timeout: 5000 })
    .toBeLessThan(3);
  // the best of several: an exact title beats a longer one
  await page.getByLabel("Search notes").fill("go testing");
  await expect(page.getByTestId("map-search-status")).toContainText("2 matches");
  await expect.poll(async () => (await focusPoint(page)).path).toBe("06_Knowledge/Go testing.md");
  await page.getByLabel("Search notes").fill("zzzz");
  await expect(page.getByTestId("map-search-status")).toContainText("No visible note matches");
});

test("Enter in the search opens the note, again steps to the next match", async ({ page }) => {
  await page.goto(MAP);
  await page.getByLabel("Search notes").fill("go testing");
  await page.getByLabel("Search notes").press("Enter");
  await expect(page.getByTestId("map-panel-title")).toHaveText("Go testing");
  await expect(page.getByTestId("map-panel")).toContainText("06_Knowledge/Go testing.md");
  // the canvas narrowed for the panel and the note is still in the middle of what is left
  await expect
    .poll(async () => {
      const box = (await canvas(page).boundingBox())!;
      const p = await focusPoint(page);
      return Math.hypot(p.x - box.width / 2, p.y - box.height / 2);
    }, { timeout: 5000 })
    .toBeLessThan(3);
  await page.getByLabel("Search notes").press("Enter");
  await expect(page.getByTestId("map-panel-title")).toHaveText("Go testing"); // another note of the same title
  await expect(page.getByTestId("map-panel")).not.toContainText("06_Knowledge/Go testing.md");
});

test("a click on a node opens the panel with its Status, links, Board and Obsidian", async ({ page }) => {
  await page.goto(MAP);
  await settled(page);
  await page.getByLabel("Search notes").fill("baton");
  await expect.poll(async () => (await focusPoint(page)).path).toBe("02_Projects/Baton/Baton.md");
  await settled(page);
  const box = (await canvas(page).boundingBox())!;
  await expect
    .poll(async () => {
      const p = await focusPoint(page);
      return Math.hypot(p.x - box.width / 2, p.y - box.height / 2);
    })
    .toBeLessThan(3);
  const p = await focusPoint(page);
  await page.mouse.click(box.x + p.x, box.y + p.y);
  const panel = page.getByTestId("map-panel");
  await expect(panel).toBeVisible();
  await expect(page.getByTestId("map-panel-title")).toHaveText("Baton");
  await expect(panel).toContainText("02_Projects");
  await expect(panel).toContainText("Project note of baton");
  await expect(page.getByTestId("map-excerpt")).toContainText("Stage 3 running on the VM");
  await expect(panel.getByRole("heading", { name: "Status" })).toBeVisible();
  await expect(panel.getByRole("region", { name: "Links to" }).getByTestId("map-link-item").first()).toBeVisible();
  await expect(panel.getByRole("region", { name: "Linked from" })).toContainText("Baton VM");
  await expect(page.getByTestId("map-obsidian")).toHaveAttribute("href", "obsidian://open?vault=Brain&file=02_Projects%2FBaton%2FBaton");
  await expect(page.getByTestId("map-board-link")).toHaveAttribute("href", "#/board?project=baton");
  // a link in the panel moves on to that note
  await panel.getByRole("region", { name: "Links to" }).getByRole("button", { name: "Go standards" }).click();
  await expect(page.getByTestId("map-panel-title")).toHaveText("Go standards");
  await expect(page.getByTestId("map-board-link")).toHaveCount(0);
  await expect(page.getByTestId("map-excerpt")).toContainText("Notes about Go standards");
  // Escape and the close button
  await page.keyboard.press("Escape");
  await expect(panel).toHaveCount(0);
});

test("a click on empty canvas closes the panel", async ({ page }) => {
  await page.goto(MAP);
  await settled(page);
  await page.getByLabel("Search notes").fill("owner");
  await page.getByLabel("Search notes").press("Enter");
  await expect(page.getByTestId("map-panel")).toBeVisible();
  await settled(page);
  const box = (await canvas(page).boundingBox())!;
  await page.mouse.click(box.x + 4, box.y + 4);
  await expect(page.getByTestId("map-panel")).toHaveCount(0);
});

test("the wheel zooms and a drag pans", async ({ page }) => {
  await page.goto(MAP);
  await settled(page);
  const zoom = async () => Number(await canvas(page).getAttribute("data-zoom"));
  const before = await zoom();
  const box = (await canvas(page).boundingBox())!;
  await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
  await page.mouse.wheel(0, -400);
  await expect.poll(zoom).toBeGreaterThan(before * 1.4);
  await page.getByRole("button", { name: "Zoom out" }).click();
  await page.getByRole("button", { name: "Zoom out" }).click();
  await expect.poll(zoom).toBeLessThan(before * 1.4);
  await page.getByRole("button", { name: "Fit" }).click();
  await expect.poll(zoom).toBeCloseTo(before, 1);
});

test("the folder filter hides a folder's notes", async ({ page }) => {
  await page.goto(MAP);
  await page.getByTestId("map-folder").filter({ hasText: "02_Projects" }).click();
  await expect(page.getByTestId("map-folder").filter({ hasText: "02_Projects" })).toHaveAttribute("aria-pressed", "false");
  await expect(canvas(page)).toHaveAttribute("data-nodes", "29");
  await page.getByLabel("Search notes").fill("baton vm");
  await expect(page.getByTestId("map-search-status")).toContainText("No visible note matches");
  await page.getByTestId("map-folder").filter({ hasText: "02_Projects" }).click();
  await expect(canvas(page)).toHaveAttribute("data-nodes", "41");
  await expect(page.getByTestId("map-search-status")).toContainText("1 match");
  // unlinked notes can be left out: three in 07_Inbox
  await page.getByLabel("Unlinked notes").uncheck();
  await expect(canvas(page)).toHaveAttribute("data-nodes", "38");
});

test("the list view is a keyboard-reachable alternative", async ({ page }) => {
  await page.goto(MAP);
  await expect(canvas(page)).toHaveAttribute("aria-label", /list view is the keyboard alternative/);
  const toggle = page.getByTestId("map-list-toggle");
  await toggle.focus();
  await page.keyboard.press("Enter");
  await expect(toggle).toHaveAttribute("aria-pressed", "true");
  await expect(canvas(page)).toHaveCount(0);
  const items = page.getByTestId("map-list-item");
  await expect(items).toHaveCount(41);
  // the most linked first, projects named as such
  await expect(items.first()).toContainText("Baton");
  await expect(page.getByRole("list", { name: "Notes" })).toContainText("project knowledge-base");
  // search puts matches first
  await page.getByLabel("Search notes").fill("syncthing");
  await expect(items.first()).toContainText("Syncthing");
  // Tab reaches a row and Enter opens it; focus moves to the panel
  await items.first().focus();
  await page.keyboard.press("Enter");
  await expect(page.getByTestId("map-panel-title")).toHaveText("Syncthing");
  await expect(page.getByTestId("map-panel-title")).toBeFocused();
  await expect(items.first()).toHaveAttribute("aria-current", "true");
  await toggle.click();
  await expect(canvas(page)).toBeVisible();
});

test("the controls are labelled", async ({ page }) => {
  await page.goto(MAP);
  await expect(page.getByRole("group", { name: "Map controls" })).toBeVisible();
  await expect(page.getByRole("list", { name: "Folders" })).toBeVisible();
  await expect(page.getByRole("application")).toHaveAccessibleName(/Map of 41 notes/);
  await expect(page.getByRole("button", { name: "Zoom in" })).toBeVisible();
});

test("reduced motion: settled at once and the view jumps", async ({ browser }) => {
  const ctx = await browser.newContext({ reducedMotion: "reduce", viewport: { width: 1440, height: 900 } });
  const page = await ctx.newPage();
  await page.goto(MAP);
  await expect(canvas(page)).toHaveAttribute("data-settled", "true");
  await page.getByLabel("Search notes").fill("firmware");
  const box = (await canvas(page).boundingBox())!;
  await expect
    .poll(async () => {
      const p = await focusPoint(page);
      return Math.hypot(p.x - box.width / 2, p.y - box.height / 2);
    })
    .toBeLessThan(3);
  await ctx.close();
});

test("a vault that cannot be read is an error message, not a blank page", async ({ page }) => {
  await page.goto("/?mock=1&graph=503#/map");
  await expect(page.getByRole("alert")).toContainText("Could not load the map: the vault could not be read");
  await expect(canvas(page)).toHaveCount(0);
});

test("Escape in the search box clears the search and keeps the panel; Escape elsewhere closes it", async ({ page }) => {
  await page.goto(MAP);
  const search = page.getByLabel("Search notes");
  await search.fill("owner");
  await search.press("Enter");
  await expect(page.getByTestId("map-panel")).toBeVisible();
  await search.focus();
  await search.press("Escape");
  await expect(search).toHaveValue("");
  await expect(page.getByTestId("map-panel")).toBeVisible();
  await page.getByTestId("map-panel-title").focus();
  await page.keyboard.press("Escape");
  await expect(page.getByTestId("map-panel")).toHaveCount(0);
});

test("notes that iCloud has not downloaded are counted, not drawn", async ({ page }) => {
  await page.goto("/?mock=1&graph=evicted#/map");
  await expect(page.getByTestId("map-not-downloaded")).toContainText("3 notes are not downloaded from iCloud");
  await expect(canvas(page)).toBeVisible();
  await page.goto(MAP);
  await expect(canvas(page)).toBeVisible();
  await expect(page.getByTestId("map-not-downloaded")).toHaveCount(0);
});
