import { expect, test } from "@playwright/test";

// T-25: the Projects view lists every project (quiet ones, Work, nested folders, totals-only),
// in mock mode. `role=server` mimics the VM, which also lists the Mac's projects.

const LOCAL = "/?mock=1#/projects";
const SERVER = "/?mock=1&role=server&session=1#/projects";

const row = (page: import("@playwright/test").Page, name: string) =>
  page.getByTestId("project-row").filter({ has: page.getByTestId("project-row-name").filter({ hasText: name }) });

test("the rail links to the Projects view", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  await page.getByRole("navigation", { name: "Sections" }).getByRole("link", { name: "Projects" }).click();
  await expect(page).toHaveURL(/#\/projects/);
  await expect(page.getByRole("heading", { name: "Projects", level: 1 })).toBeVisible();
  await expect(page).toHaveTitle(/Projects/);
});

test("lists every project as a tree by workspace and folder, with counts", async ({ page }) => {
  await page.goto(LOCAL);
  const ws = page.getByTestId("workspace-group");
  await expect(ws).toHaveCount(2);
  await expect(ws.nth(0).getByRole("heading", { level: 2 })).toContainText("Private");
  await expect(ws.nth(1).getByRole("heading", { level: 2 })).toContainText("Work");
  // 9 tracked + 6 quiet extras; Private 5 + 3, Work 4 + 3, all listed (the Network hides the quiet ones)
  await expect(page.getByTestId("project-row")).toHaveCount(15);
  await expect(ws.nth(0).getByRole("button", { name: /Private/ })).toContainText("8");
  await expect(ws.nth(1).getByRole("button", { name: /Work/ })).toContainText("7");
  const folder = page.getByTestId("folder-group").filter({ hasText: "side-projects" });
  await expect(folder.getByRole("heading", { level: 3 })).toContainText("2");
  await expect(folder.getByTestId("project-row")).toHaveCount(2);
  // a project in a folder shows its leaf name, the full path is on the link title
  const timetable = row(page, "timetable");
  await expect(timetable.getByTestId("project-row-name")).toHaveAttribute("title", /side-projects\/timetable/);
  await expect(timetable.getByRole("list", { name: "Items by status" })).toContainText("2");
  await expect(timetable).toContainText("$0.40");
  await expect(timetable.locator("time")).toContainText("9d ago");
  // quiet Work project in a nested folder and one without a folder
  await expect(page.getByTestId("folder-group").filter({ hasText: "mcp-servers" }).getByTestId("project-row")).toHaveCount(2);
  await expect(row(page, "device_packages")).toBeVisible();
});

test("a group collapses and opens with its button and the keyboard", async ({ page }) => {
  await page.goto(LOCAL);
  const toggle = page.getByRole("button", { name: /side-projects/ });
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await expect(row(page, "timetable")).toBeVisible();
  await toggle.focus();
  await page.keyboard.press("Enter");
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  await expect(row(page, "timetable")).toBeHidden();
  await page.keyboard.press("Enter");
  await expect(row(page, "timetable")).toBeVisible();
  // the whole Work workspace
  await page.getByRole("button", { name: /Work/ }).click();
  await expect(page.getByTestId("project-row").filter({ visible: true })).toHaveCount(8);
});

test("search filters by name, opens collapsed groups and says when nothing matches", async ({ page }) => {
  await page.goto(LOCAL);
  await page.getByRole("button", { name: /side-projects/ }).click();
  await page.getByLabel("Search").fill("tracker");
  await expect(page.getByTestId("project-row")).toHaveCount(1);
  await expect(row(page, "tracker-mcp-server")).toBeVisible();
  await expect(page.getByTestId("workspace-group")).toHaveCount(1);
  // a search shows matches even in a group collapsed before
  await page.getByLabel("Search").fill("TIMETABLE");
  await expect(row(page, "timetable")).toBeVisible();
  await page.getByLabel("Search").fill("no-such-project");
  await expect(page.locator("p.empty")).toContainText("No project matches");
  await page.getByLabel("Search").fill("");
  await expect(page.getByTestId("project-row")).toHaveCount(15);
});

test("a search keeps groups open and their toggles do nothing; aria-controls ids are valid", async ({ page }) => {
  await page.goto(LOCAL);
  await expect(page.getByTestId("project-row")).toHaveCount(15);
  const ids = await page.locator("button[aria-controls]").evaluateAll((bs) => bs.map((b) => b.getAttribute("aria-controls") ?? ""));
  expect(ids.length).toBeGreaterThan(2);
  for (const id of ids) {
    expect(id).toMatch(/^\S+$/);
    expect(await page.locator(`[id="${id}"]`).count()).toBe(1);
  }
  await page.getByLabel("Search").fill("timetable");
  const toggle = page.getByRole("button", { name: /side-projects/ });
  await expect(toggle).toBeDisabled();
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await page.getByLabel("Search").fill("");
  await expect(toggle).toBeEnabled();
});

test("sorts by last activity or by name", async ({ page }) => {
  await page.goto(LOCAL);
  await expect(page.getByTestId("project-row")).toHaveCount(15);
  const names = () => page.getByTestId("folder-group").filter({ hasText: "side-projects" }).getByTestId("project-row-name").allTextContents();
  const clean = async () => (await names()).map((n) => n.replace(/, open on the Board$/, "").trim());
  await expect.poll(clean).toEqual(["timetable", "hamlet-site"]);
  await page.getByLabel("Sort by").selectOption("name");
  await expect.poll(clean).toEqual(["hamlet-site", "timetable"]);
});

test("a row opens the Board filtered to the project, with its details", async ({ page }) => {
  await page.goto(LOCAL);
  await row(page, "timetable").getByTestId("project-row-name").click();
  await expect(page).toHaveURL(/#\/board\?project=x-timetable/);
  await expect(page.getByTestId("project-detail")).toContainText("side-projects/timetable");
  await expect(page.locator(".board-filters").getByLabel("Project")).toHaveValue("x-timetable");
});

test("the whole row is the click target", async ({ page }) => {
  await page.goto(LOCAL);
  await page.getByLabel("Search").fill("mdm-mcp"); // keeps the row clear of the quick capture bar
  const r = row(page, "mdm-mcp-server");
  const box = (await r.boundingBox())!;
  await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
  await expect(page).toHaveURL(/#\/board\?project=x-mdm/);
});

test("a linked brain note opens in Obsidian", async ({ page }) => {
  await page.goto(LOCAL);
  const note = row(page, "timetable").getByRole("link", { name: /Note/ });
  await expect(note).toHaveAttribute("href", /^obsidian:\/\/open\?vault=Brain&file=02_Projects%2FTimetable%2FTimetable$/);
  await expect(row(page, "hamlet-site").getByRole("link", { name: /Note/ })).toHaveCount(0);
});

test("the quiet chip on the Network links to the Projects view", async ({ page }) => {
  await page.goto("/?mock=1#/network");
  const chip = page.getByRole("link", { name: /\+\d+ quiet/ });
  await expect(chip).toBeVisible();
  await chip.click();
  await expect(page).toHaveURL(/#\/projects/);
  await expect(page.getByTestId("project-row").first()).toBeVisible();
});

test("the Board picker groups projects by workspace and lists quiet ones", async ({ page }) => {
  await page.goto("/?mock=1#/board");
  const picker = page.locator(".board-filters").getByLabel("Project");
  await expect(picker.locator('optgroup[label="Private"] option')).toHaveCount(8);
  await expect(picker.locator('optgroup[label="Work"] option')).toHaveCount(7);
  await expect(picker.locator('optgroup[label="Work"] option', { hasText: "device_packages" })).toHaveCount(1);
  await picker.selectOption({ label: "mcp-servers/tracker-mcp-server" });
  await expect(page).toHaveURL(/project=x-tracker/);
  await expect(page.getByTestId("project-detail")).toBeVisible();
});

test("server role: home badges, device and a totals-only project that stays a pseudonym", async ({ page }) => {
  await page.goto(SERVER);
  // 9 tracked + 6 quiet + 2 reported by the Mac + garden_planner (a private Mac project only this view lists)
  await expect(page.getByTestId("project-row")).toHaveCount(18);
  await expect(row(page, "timetable").getByTestId("home-badge")).toHaveAttribute("data-home", "server");
  await expect(row(page, "tracker-mcp-server").getByTestId("home-badge")).toHaveAttribute("data-home", "mac");
  const totals = page.locator('[data-totals-only="true"]');
  await expect(totals).toHaveCount(1);
  await expect(totals).toContainText("work-3 (totals only)");
  await expect(totals).toContainText("$4.25");
  await expect(totals.getByRole("link")).toHaveCount(0);
  // Private Mac project, with its items counted
  await expect(row(page, "order-tracker").getByTestId("home-badge")).toHaveAttribute("data-home", "mac");
  await expect(row(page, "order-tracker").getByRole("list", { name: "Items by status" })).toBeVisible();
  // clicking the totals-only row does not leave the view
  await page.getByLabel("Search").fill("work-3");
  const box = (await totals.boundingBox())!;
  await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
  await expect(page).toHaveURL(/#\/projects/);
  // the Board picker lists it, marked
  await page.goto("/?mock=1&role=server&session=1#/board");
  await expect(page.locator(".board-filters").getByLabel("Project").locator("option", { hasText: "work-3 (totals only)" })).toHaveCount(1);
});
