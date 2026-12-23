import { expect, test, type Page } from "@playwright/test";

// Phone layout (T-16): runs in the "mobile" project (390x844, touch). Mock mode like the rest.

const VIEWS = ["network", "projects", "agents", "board", "timeline", "costs", "brain", "map", "models", "settings", "setup"] as const;

// Compare with the configured width, not window.innerWidth: a mobile browser widens the layout
// viewport to fit overflowing content, so innerWidth would follow the bug.
async function noHorizontalScroll(page: Page) {
  const width = page.viewportSize()!.width;
  const scroll = await page.evaluate(() => document.scrollingElement?.scrollWidth ?? 0);
  expect(scroll, "page scrolls horizontally").toBeLessThanOrEqual(width);
}

for (const view of VIEWS) {
  test(`${view} is usable on a phone`, async ({ page }) => {
    await page.goto(`/?mock=1#/${view}`);
    const main = page.locator(".main__view");
    await expect(main).toBeVisible();
    // real content inside the view, not just an empty box
    await expect(main.getByRole("heading").first()).toBeVisible();
    const box = await main.boundingBox();
    expect(box?.width ?? 0).toBeGreaterThan(300);
    await expect(page.getByRole("navigation", { name: "Sections" })).toBeInViewport();
    await page.waitForTimeout(400);
    await noHorizontalScroll(page);
  });
}

test("setup with open steps does not widen the page (server role)", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/setup");
  await expect(page.getByTestId("setup-step").first()).toBeVisible();
  await page.waitForTimeout(400);
  await noHorizontalScroll(page);
});

test("the bottom bar switches views and sits at the bottom", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const bar = page.getByRole("navigation", { name: "Sections" });
  await expect(bar).toBeInViewport();
  const box = await bar.boundingBox();
  expect(box!.y + box!.height).toBeGreaterThan(page.viewportSize()!.height - 2);
  expect(box!.width).toBeGreaterThan(380);
  const link = bar.getByRole("link", { name: "Tasks" });
  expect((await link.boundingBox())!.height).toBeGreaterThanOrEqual(44);
  await link.click();
  await expect(page).toHaveURL(/#\/board/);
  // the other sections sit behind More, which closes again after a choice
  await expect(bar.getByRole("link", { name: "Activity" })).toBeHidden();
  await bar.getByRole("button", { name: "More" }).click();
  for (const name of ["Activity", "Automation", "Knowledge", "Settings", "Today", "Tasks", "Projects"]) {
    const link = bar.getByRole("link", { name });
    await expect(link).toBeInViewport({ ratio: 1 });
    expect((await link.boundingBox())!.width).toBeGreaterThan(60);
  }
  await bar.getByRole("link", { name: "Activity" }).click();
  await expect(page.getByTestId("agent-card").first()).toBeVisible();
  await expect(bar.getByRole("link", { name: "Activity" })).toBeHidden();
  await page.getByRole("navigation", { name: "Activity" }).getByRole("link", { name: "Costs" }).click();
  await expect(page).toHaveURL(/#\/costs/);
});

test("ask: the chat, a card and the bottom bar work on a phone", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/ask");
  const bar = page.getByRole("navigation", { name: "Sections" });
  await expect(bar.getByRole("link", { name: "Ask", exact: true })).toHaveAttribute("aria-current", "page");
  expect((await bar.getByRole("link", { name: "Ask", exact: true }).boundingBox())!.height).toBeGreaterThanOrEqual(44);
  const input = page.getByTestId("ask-input");
  await expect(input).toBeVisible();
  // 16px stops iOS from zooming on focus
  expect(await input.evaluate((el) => parseFloat(getComputedStyle(el).fontSize))).toBeGreaterThanOrEqual(16);
  await input.fill("baton: add a retry and test it");
  await page.getByTestId("ask-send").click();
  const card = page.getByTestId("proposal-card");
  await expect(card).toBeVisible();
  await page.waitForTimeout(400);
  await noHorizontalScroll(page);
  for (const b of [card.getByTestId("ask-file"), card.getByRole("button", { name: "File and run" }), card.getByTestId("ask-dismiss")]) {
    expect((await b.boundingBox())!.height).toBeGreaterThanOrEqual(44);
  }
  // the message box is on screen above the bottom bar without scrolling to it, however long the chat is
  await expect(input).toBeInViewport();
  const form = await page.getByRole("form", { name: "Send a message" }).boundingBox();
  const barBox = await bar.boundingBox();
  expect(form!.y + form!.height).toBeLessThanOrEqual(barBox!.y + 1);
  await card.getByRole("button", { name: "File and run" }).click();
  const dlg = page.locator("dialog[open]");
  await expect(dlg).toBeVisible();
  const d = await dlg.boundingBox();
  expect(d!.x).toBeGreaterThanOrEqual(0);
  expect(d!.x + d!.width).toBeLessThanOrEqual(page.viewportSize()!.width);
  await dlg.getByRole("button", { name: "Cancel" }).click();
});

test("ask: nothing covers Send after a long chat", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/ask");
  const input = page.getByTestId("ask-input");
  for (let i = 1; i <= 3; i++) {
    await input.fill("baton: add a retry and test it");
    await page.getByTestId("ask-send").click();
    await expect(page.getByTestId("ask-message")).toHaveCount(i * 2);
  }
  await input.fill("one more");
  await input.blur();
  await expect(page.getByRole("navigation", { name: "Sections" })).toBeVisible();
  await expect(page.getByTestId("new-task")).toBeHidden();
  const send = page.getByTestId("ask-send");
  await expect(send).toBeInViewport({ ratio: 1 });
  const hit = await send.evaluate((el) => {
    const r = el.getBoundingClientRect();
    return el.contains(document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2));
  });
  expect(hit).toBe(true);
});

test("ask: a new project card fits a phone", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/ask");
  await page.getByTestId("ask-input").fill("new project garage door opener");
  await page.getByTestId("ask-send").click();
  await expect(page.getByTestId("new-project-name")).toBeVisible();
  await page.waitForTimeout(400);
  await noHorizontalScroll(page);
});

test("the page scrolls and the decisions are reachable", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const decisions = page.getByRole("list", { name: "Open decisions" });
  await decisions.scrollIntoViewIfNeeded();
  await expect(decisions).toBeInViewport();
  // the bar must not cover the last content
  await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight));
  const last = await page.locator(".main__view").boundingBox();
  const bar = await page.getByRole("navigation", { name: "Sections" }).boundingBox();
  expect(last!.y + last!.height).toBeLessThanOrEqual(bar!.y + 1);
});

test("login fits a phone", async ({ page }) => {
  await page.goto("/?mock=1&role=server");
  const login = page.getByTestId("login");
  await expect(login).toBeVisible();
  const box = await login.boundingBox();
  expect(box!.x).toBeGreaterThanOrEqual(0);
  expect(box!.x + box!.width).toBeLessThanOrEqual(page.viewportSize()!.width);
  await noHorizontalScroll(page);
});

test("server role views fit a phone", async ({ page }) => {
  for (const view of ["agents", "settings", "models", "board"]) {
    await page.goto(`/?mock=1&role=server&session=1#/${view}`);
    await expect(page.locator(".main__view")).toBeVisible();
    await page.waitForTimeout(400);
    await noHorizontalScroll(page);
  }
});

test("fields are at least 16px so iOS does not zoom on focus", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  await page.getByTestId("new-task").click();
  const input = page.getByTestId("capture").getByLabel("What should be done?");
  await expect(input).toBeVisible();
  const size = await input.evaluate((el) => parseFloat(getComputedStyle(el).fontSize));
  expect(size).toBeGreaterThanOrEqual(16);
});

test("an open drawer covers the bottom bar and locks the page behind it", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const reviews = page.getByRole("main").getByRole("list", { name: "Review ready" });
  await reviews.getByRole("button", { name: /Search by device and user/ }).click();
  const panel = page.getByRole("dialog", { name: /Search by device and user/ });
  await expect(panel).toBeVisible();
  await page.waitForTimeout(500); // slide-in animation
  const { width: w, height: h } = page.viewportSize()!;
  // bottom centre of the screen is the drawer's foot, not the bar
  const inside = await page.evaluate(
    ([x, y]) => !!document.elementFromPoint(x!, y!)?.closest(".drawer"),
    [w / 2, h - 30],
  );
  expect(inside, "bottom centre belongs to the drawer").toBe(true);
  expect(await page.evaluate(() => getComputedStyle(document.body).overflow)).toBe("hidden");
});

test("the bar hides while a field has focus", async ({ page }) => {
  await page.goto("/?mock=1#/board");
  const bar = page.getByRole("navigation", { name: "Sections" });
  await expect(bar).toBeVisible();
  await page.getByTestId("board-search").focus();
  await expect(bar).toBeHidden();
  await page.getByTestId("board-search").blur();
  await expect(bar).toBeVisible();
});

test("the setup badge is not clipped by the bar", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1&fresh=1#/network");
  await page.getByRole("button", { name: "More" }).click();
  const badge = page.getByTestId("nav-setup");
  await expect(badge).toBeVisible();
  const bar = (await page.getByRole("navigation", { name: "Sections" }).boundingBox())!;
  const b = (await badge.boundingBox())!;
  expect(b.y).toBeGreaterThanOrEqual(bar.y);
  expect(b.x + b.width).toBeLessThanOrEqual(bar.x + bar.width);
  // clipped elements are not hit-testable at their own centre
  const hit = await badge.evaluate((el) => {
    const r = el.getBoundingClientRect();
    return document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2) === el;
  });
  expect(hit, "badge is painted, not clipped").toBe(true);
});

test.describe("landscape", () => {
  test.use({ viewport: { width: 844, height: 390 } });
  for (const view of ["network", "agents", "board", "costs", "settings"]) {
    test(`${view} has no horizontal scroll`, async ({ page }) => {
      await page.goto(`/?mock=1#/${view}`);
      await expect(page.locator(".main__view")).toBeVisible();
      await page.waitForTimeout(400);
      await noHorizontalScroll(page);
      await expect(page.getByRole("navigation", { name: "Sections" })).toBeInViewport();
    });
  }
});

test("projects: the tree, search and a row work on a phone", async ({ page }) => {
  await page.goto("/?mock=1#/projects");
  await expect(page.getByTestId("project-row").first()).toBeVisible();
  await page.waitForTimeout(400);
  await noHorizontalScroll(page);
  // the bottom bar reaches Projects
  const bar = page.getByRole("navigation", { name: "Sections" });
  await expect(bar.getByRole("link", { name: "Projects" })).toHaveAttribute("aria-current", "page");
  // every row shows its facts stacked; the name is a big enough target
  const r = page.getByTestId("project-row").filter({ hasText: "timetable" });
  await expect(r.getByRole("list", { name: "Items by status" })).toBeVisible();
  await expect(r.getByText("9d ago")).toBeVisible();
  expect((await r.getByTestId("project-row-name").boundingBox())!.height).toBeGreaterThan(14);
  await page.getByLabel("Search").fill("mcp-servers");
  await expect(page.getByTestId("project-row")).toHaveCount(2);
  await noHorizontalScroll(page);
  await page.getByTestId("project-row").first().click();
  await expect(page).toHaveURL(/#\/board\?project=/);
  await expect(page.getByTestId("project-detail")).toBeVisible();
});

test("projects: a totals-only project has no link on a phone", async ({ page }) => {
  await page.goto("/?mock=1&role=server&session=1#/projects");
  const totals = page.locator('[data-totals-only="true"]');
  await expect(totals).toContainText("work-3 (totals only)");
  await expect(totals.getByRole("link")).toHaveCount(0);
  await noHorizontalScroll(page);
});

test("map: the canvas fits, search centres a note and the panel is a sheet above the bar", async ({ page }) => {
  await page.goto("/?mock=1#/map");
  const canvas = page.getByTestId("map-canvas");
  await expect(canvas).toBeVisible();
  await expect(canvas).toHaveAttribute("data-settled", "true", { timeout: 10_000 });
  await noHorizontalScroll(page);
  const bar = page.getByRole("navigation", { name: "Sections" });
  await expect(page.getByRole("navigation", { name: "Knowledge" }).getByRole("link", { name: "Map" })).toHaveAttribute("aria-current", "page");
  const box = (await canvas.boundingBox())!;
  expect(box.width).toBeGreaterThan(340);
  expect(box.x + box.width).toBeLessThanOrEqual(page.viewportSize()!.width);

  await page.getByLabel("Search notes").fill("syncthing");
  await page.getByLabel("Search notes").press("Enter");
  const panel = page.getByTestId("map-panel");
  await expect(panel).toBeVisible();
  await expect(page.getByTestId("map-panel-title")).toHaveText("Syncthing");
  await page.waitForTimeout(400); // sheet animation
  // a sheet: full width, pinned above the tab bar, not covering it
  const p = (await panel.boundingBox())!;
  const b = (await bar.boundingBox())!;
  expect(p.x).toBeLessThanOrEqual(1);
  expect(p.width).toBeGreaterThanOrEqual(page.viewportSize()!.width - 2);
  expect(p.y + p.height).toBeLessThanOrEqual(b.y + 1);
  expect(p.height).toBeLessThanOrEqual(page.viewportSize()!.height * 0.55);
  await expect(page.getByTestId("map-obsidian")).toBeVisible();
  await noHorizontalScroll(page);
  await page.getByRole("button", { name: "Close note details" }).click();
  await expect(panel).toHaveCount(0);
});

test("map: a pinch zooms and the list view works on a phone", async ({ page }) => {
  await page.goto("/?mock=1#/map");
  const canvas = page.getByTestId("map-canvas");
  await expect(canvas).toHaveAttribute("data-settled", "true", { timeout: 10_000 });
  const zoom = async () => Number(await canvas.getAttribute("data-zoom"));
  const before = await zoom();
  await canvas.evaluate((el) => el.scrollIntoView({ block: "start" }));
  const box = (await canvas.boundingBox())!;
  // two touch points moving apart, through the DevTools protocol
  const cdp = await page.context().newCDPSession(page);
  const cx = box.x + box.width / 2;
  const cy = box.y + box.height / 2;
  const touch = (type: "touchStart" | "touchMove" | "touchEnd", d: number) =>
    cdp.send("Input.dispatchTouchEvent", {
      type,
      touchPoints: type === "touchEnd" ? [] : [{ x: cx - d, y: cy, id: 1 }, { x: cx + d, y: cy, id: 2 }],
    });
  await touch("touchStart", 30);
  for (const d of [45, 60, 80, 100]) await touch("touchMove", d);
  await touch("touchEnd", 100);
  await expect.poll(zoom).toBeGreaterThan(before * 1.8);

  await page.getByTestId("map-list-toggle").click();
  await expect(page.getByTestId("map-list-item").first()).toBeVisible();
  await noHorizontalScroll(page);
  await page.getByTestId("map-list-item").first().click();
  await expect(page.getByTestId("map-panel")).toBeVisible();
});
